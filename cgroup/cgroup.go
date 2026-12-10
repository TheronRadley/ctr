// Package cgroup creates and manages cgroup v2 directories for container
// resource limits. It writes the kernel's cgroup control files directly and
// intentionally does not depend on a container-management library.
package cgroup

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/TheronRadley/ctr/config"
	"golang.org/x/sys/unix"
)

const (
	// Root is the unified cgroup v2 mount on supported Ubuntu hosts.
	Root = "/sys/fs/cgroup"
)

// Usage contains counters read from cgroup v2's memory and CPU interfaces.
type Usage struct {
	MemoryCurrent uint64            `json:"memory_current_bytes"`
	CPUStat       map[string]uint64 `json:"cpu_stat"`
}

// Path returns the cgroup directory for a validated container ID.
func Path(id string) string {
	return filepath.Join(Root, id)
}

// ParseMemoryBytes parses Docker-style binary memory suffixes. A bare number
// is interpreted as bytes; for example, "128m" and "128MiB" both mean 128
// mebibytes. This is used before writing a numeric value to memory.max/high.
func ParseMemoryBytes(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, errors.New("memory value is empty")
	}
	cut := 0
	for cut < len(value) && value[cut] >= '0' && value[cut] <= '9' {
		cut++
	}
	if cut == 0 {
		return 0, fmt.Errorf("invalid memory value %q", value)
	}
	n, err := strconv.ParseInt(value[:cut], 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("memory value %q must be a positive integer with an optional unit", value)
	}
	suffix := strings.ToLower(strings.TrimSpace(value[cut:]))
	multiplier := int64(1)
	switch suffix {
	case "", "b":
	case "k", "kb", "ki", "kib":
		multiplier = 1 << 10
	case "m", "mb", "mi", "mib":
		multiplier = 1 << 20
	case "g", "gb", "gi", "gib":
		multiplier = 1 << 30
	case "t", "tb", "ti", "tib":
		multiplier = 1 << 40
	default:
		return 0, fmt.Errorf("unsupported memory unit %q in %q", suffix, value)
	}
	if n > math.MaxInt64/multiplier {
		return 0, fmt.Errorf("memory value %q overflows int64", value)
	}
	return n * multiplier, nil
}

// ParseCPUMax accepts either the cgroup v2 quota/period form ("50000 100000")
// or a positive number of CPUs such as "0.5". Decimal CPU values use a fixed
// 100000 microsecond period, so 0.5 becomes "50000 100000".
func ParseCPUMax(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("CPU limit is empty")
	}
	fields := strings.Fields(value)
	if len(fields) == 2 {
		if fields[0] != "max" {
			quota, err := strconv.ParseInt(fields[0], 10, 64)
			if err != nil || quota <= 0 {
				return "", fmt.Errorf("invalid CPU quota %q", fields[0])
			}
		}
		period, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || period <= 0 {
			return "", fmt.Errorf("invalid CPU period %q", fields[1])
		}
		return fields[0] + " " + fields[1], nil
	}
	if len(fields) != 1 {
		return "", fmt.Errorf("CPU limit %q must be a CPU count or 'quota period'", value)
	}
	cpus, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || math.IsNaN(cpus) || math.IsInf(cpus, 0) || cpus <= 0 {
		return "", fmt.Errorf("invalid CPU count %q", fields[0])
	}
	quotaFloat := cpus * 100000
	if quotaFloat > math.MaxInt64 {
		return "", fmt.Errorf("CPU count %q is too large", fields[0])
	}
	quota := int64(math.Round(quotaFloat))
	if quota < 1 {
		return "", fmt.Errorf("CPU count %q is below the minimum quota", fields[0])
	}
	return fmt.Sprintf("%d 100000", quota), nil
}

// Create creates the cgroup and applies any configured resource limits. The
// caller is responsible for deleting it if persisting container state fails.
func Create(ctx context.Context, id string, limits config.Resources) (string, error) {
	if err := config.ValidateID(id); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := checkUnifiedHierarchy(); err != nil {
		return "", err
	}
	controllers, err := neededControllers(limits)
	if err != nil {
		return "", err
	}
	if err := enableControllers(ctx, Root, controllers); err != nil {
		return "", err
	}
	path := Path(id)
	log.Printf("create cgroup %s", path)
	if err := os.Mkdir(path, 0755); err != nil {
		return "", fmt.Errorf("create cgroup %q: %w", path, err)
	}
	if err := ctx.Err(); err != nil {
		if cleanupErr := os.Remove(path); cleanupErr != nil {
			log.Printf("remove canceled cgroup %s: %v", path, cleanupErr)
		}
		return "", err
	}
	if err := applyLimits(ctx, path, limits); err != nil {
		if cleanupErr := os.Remove(path); cleanupErr != nil {
			log.Printf("remove partially configured cgroup %s: %v", path, cleanupErr)
		}
		return "", err
	}
	return path, nil
}

// AddProcess moves pid into an existing cgroup. The start/exec helpers wait
// on a pipe until this call succeeds so untrusted container code cannot run
// outside its resource limits even for a short interval.
func AddProcess(ctx context.Context, path string, pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid process ID %d", pid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := validatePath(path)
	if err != nil {
		return err
	}
	log.Printf("attach PID %d to cgroup %s", pid, path)
	return writeControlFile(filepath.Join(path, "cgroup.procs"), strconv.Itoa(pid))
}

// Remove removes an empty cgroup. It deliberately refuses to kill processes;
// callers must stop the container first.
func Remove(ctx context.Context, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := validatePath(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	procs, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read cgroup process list %q: %w", path, err)
	}
	if strings.TrimSpace(string(procs)) != "" {
		return fmt.Errorf("cgroup %q still contains processes; stop the container before removing it", path)
	}
	log.Printf("remove cgroup %s", path)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove cgroup %q: %w", path, err)
	}
	return nil
}

// ReadUsage reads memory.current and the key/value counters in cpu.stat.
func ReadUsage(ctx context.Context, path string) (Usage, error) {
	if err := ctx.Err(); err != nil {
		return Usage{}, err
	}
	path, err := validatePath(path)
	if err != nil {
		return Usage{}, err
	}
	memory, err := readUint(filepath.Join(path, "memory.current"))
	if err != nil {
		return Usage{}, fmt.Errorf("read memory.current for %q: %w", path, err)
	}
	cpuFile, err := os.ReadFile(filepath.Join(path, "cpu.stat"))
	if err != nil {
		return Usage{}, fmt.Errorf("read cpu.stat for %q: %w", path, err)
	}
	cpu := make(map[string]uint64)
	for _, line := range strings.Split(string(cpuFile), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return Usage{}, fmt.Errorf("malformed cpu.stat line %q", line)
		}
		value, parseErr := strconv.ParseUint(fields[1], 10, 64)
		if parseErr != nil {
			return Usage{}, fmt.Errorf("parse cpu.stat value %q: %w", fields[1], parseErr)
		}
		cpu[fields[0]] = value
	}
	return Usage{MemoryCurrent: memory, CPUStat: cpu}, nil
}

func checkUnifiedHierarchy() error {
	var stat unix.Statfs_t
	if err := unix.Statfs(Root, &stat); err != nil {
		return fmt.Errorf("inspect cgroup mount %q: %w (is cgroup v2 mounted?)", Root, err)
	}
	if uint64(stat.Type) != uint64(unix.CGROUP2_SUPER_MAGIC) {
		return fmt.Errorf("%q is not a cgroup v2 unified hierarchy", Root)
	}
	return nil
}

// ValidateResources validates all limit syntax without touching the cgroup
// filesystem. It is also used by --dry-run to fail early on malformed values.
func ValidateResources(limits config.Resources) error {
	_, err := neededControllers(limits)
	return err
}

func neededControllers(limits config.Resources) ([]string, error) {
	var controllers []string
	if limits.MemoryMax != "" || limits.MemoryHigh != "" {
		if limits.MemoryMax != "max" {
			if _, err := ParseMemoryBytes(limits.MemoryMax); err != nil {
				return nil, fmt.Errorf("memory_max: %w", err)
			}
		}
		if limits.MemoryHigh != "" && limits.MemoryHigh != "max" {
			if _, err := ParseMemoryBytes(limits.MemoryHigh); err != nil {
				return nil, fmt.Errorf("memory_high: %w", err)
			}
		}
		controllers = append(controllers, "memory")
	}
	if limits.CPUMax != "" {
		if _, err := ParseCPUMax(limits.CPUMax); err != nil {
			return nil, fmt.Errorf("cpu_max: %w", err)
		}
		controllers = append(controllers, "cpu")
	}
	if limits.PidsMax < 0 {
		return nil, errors.New("pids_max must not be negative")
	}
	if limits.PidsMax > 0 {
		controllers = append(controllers, "pids")
	}
	return controllers, nil
}

func enableControllers(ctx context.Context, parent string, requested []string) error {
	if len(requested) == 0 {
		return nil
	}
	availableBytes, err := os.ReadFile(filepath.Join(parent, "cgroup.controllers"))
	if err != nil {
		return fmt.Errorf("read cgroup.controllers under %q: %w", parent, err)
	}
	available := make(map[string]bool)
	for _, name := range strings.Fields(string(availableBytes)) {
		available[name] = true
	}
	subtreePath := filepath.Join(parent, "cgroup.subtree_control")
	enabledBytes, err := os.ReadFile(subtreePath)
	if err != nil {
		return fmt.Errorf("read cgroup.subtree_control under %q: %w", parent, err)
	}
	enabled := make(map[string]bool)
	for _, name := range strings.Fields(string(enabledBytes)) {
		enabled[name] = true
	}
	var changes []string
	for _, name := range requested {
		if !available[name] {
			return fmt.Errorf("cgroup controller %q is not available under %q", name, parent)
		}
		if !enabled[name] {
			changes = append(changes, "+"+name)
		}
	}
	if len(changes) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("enable cgroup controllers %s under %s", strings.Join(changes, " "), parent)
	if err := writeControlFile(subtreePath, strings.Join(changes, " ")); err != nil {
		return fmt.Errorf("enable controllers under %q: %w (the cgroup subtree may not be delegated to this process)", parent, err)
	}
	return nil
}

func applyLimits(ctx context.Context, path string, limits config.Resources) error {
	if limits.MemoryMax != "" {
		value := "max"
		if limits.MemoryMax != "max" {
			bytes, err := ParseMemoryBytes(limits.MemoryMax)
			if err != nil {
				return fmt.Errorf("parse memory_max: %w", err)
			}
			value = strconv.FormatInt(bytes, 10)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		log.Printf("set %s/memory.max=%s", path, value)
		if err := writeControlFile(filepath.Join(path, "memory.max"), value); err != nil {
			return fmt.Errorf("set memory.max for %q: %w", path, err)
		}
	}
	if limits.MemoryHigh != "" {
		value := "max"
		if limits.MemoryHigh != "max" {
			bytes, err := ParseMemoryBytes(limits.MemoryHigh)
			if err != nil {
				return fmt.Errorf("parse memory_high: %w", err)
			}
			value = strconv.FormatInt(bytes, 10)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		log.Printf("set %s/memory.high=%s", path, value)
		if err := writeControlFile(filepath.Join(path, "memory.high"), value); err != nil {
			return fmt.Errorf("set memory.high for %q: %w", path, err)
		}
	}
	if limits.CPUMax != "" {
		value, err := ParseCPUMax(limits.CPUMax)
		if err != nil {
			return fmt.Errorf("parse cpu_max: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		log.Printf("set %s/cpu.max=%s", path, value)
		if err := writeControlFile(filepath.Join(path, "cpu.max"), value); err != nil {
			return fmt.Errorf("set cpu.max for %q: %w", path, err)
		}
	}
	if limits.PidsMax > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		value := strconv.FormatInt(limits.PidsMax, 10)
		log.Printf("set %s/pids.max=%s", path, value)
		if err := writeControlFile(filepath.Join(path, "pids.max"), value); err != nil {
			return fmt.Errorf("set pids.max for %q: %w", path, err)
		}
	}
	return nil
}

func validatePath(path string) (string, error) {
	if filepath.Clean(path) != path {
		return "", fmt.Errorf("invalid cgroup path %q", path)
	}
	root, err := filepath.Abs(Root)
	if err != nil {
		return "", fmt.Errorf("resolve cgroup root: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve cgroup path %q: %w", path, err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("cgroup path %q is outside %q", path, Root)
	}
	return abs, nil
}

func writeControlFile(path, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, writeErr := file.WriteString(value)
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return nil
}

func readUint(path string) (uint64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	value, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, err
	}
	return value, nil
}
