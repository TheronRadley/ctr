// Package config defines and validates the small OCI-inspired container spec
// used by ctr. It contains no Linux-specific operations so its parsing rules
// can be tested without root privileges.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

var (
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	validNamespaces = map[string]struct{}{
		"pid": {}, "mount": {}, "uts": {}, "ipc": {}, "network": {},
	}
)

// Resources holds cgroup v2 limits. Empty strings and a zero process limit
// mean that the corresponding controller is left unlimited.
type Resources struct {
	MemoryMax  string `json:"memory_max,omitempty"`
	MemoryHigh string `json:"memory_high,omitempty"`
	CPUMax     string `json:"cpu_max,omitempty"`
	PidsMax    int64  `json:"pids_max,omitempty"`
}

// Spec is the persisted, deliberately small container configuration. Cmd may
// be omitted at create time and supplied later to `ctr start --cmd`.
type Spec struct {
	ID         string    `json:"id"`
	RootFS     string    `json:"rootfs"`
	Cmd        []string  `json:"cmd,omitempty"`
	Hostname   string    `json:"hostname,omitempty"`
	Env        []string  `json:"env,omitempty"`
	Namespaces []string  `json:"namespaces,omitempty"`
	Resources  Resources `json:"resources,omitempty"`
}

// DefaultNamespaces returns the namespace set used by `ctr create` when no
// spec overrides it. An explicit empty JSON array still means no namespaces.
func DefaultNamespaces() []string {
	return []string{"pid", "mount", "uts", "ipc", "network"}
}

// DefaultSpec returns a safe starting point for the CLI. Create callers can
// override every field before validating or persisting the spec.
func DefaultSpec(id, rootfs string) Spec {
	return Spec{
		ID:         id,
		RootFS:     rootfs,
		Hostname:   id,
		Env:        []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
		Namespaces: DefaultNamespaces(),
	}
}

// ValidateID checks that an ID is safe to use as a state-file or cgroup name.
func ValidateID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("invalid container ID %q: use 1-64 letters, digits, '.', '_' or '-' and start with a letter or digit", id)
	}
	return nil
}

// Normalize fills defaults for fields omitted in JSON while preserving an
// explicitly empty namespaces array (which disables all namespace flags).
func Normalize(spec Spec) Spec {
	if spec.Namespaces == nil {
		spec.Namespaces = DefaultNamespaces()
	}
	if spec.Hostname == "" && spec.ID != "" {
		spec.Hostname = spec.ID
	}
	if len(spec.Env) == 0 {
		spec.Env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}
	return spec
}

// Validate checks all fields that are independent of host state. Resource
// syntax is validated by the cgroup package before any cgroup is created.
func (spec Spec) Validate() error {
	if err := ValidateID(spec.ID); err != nil {
		return err
	}
	if strings.TrimSpace(spec.RootFS) == "" {
		return errors.New("rootfs path is required")
	}
	if strings.IndexByte(spec.RootFS, 0) >= 0 {
		return errors.New("rootfs path contains a NUL byte")
	}
	if len(spec.Cmd) > 0 {
		for i, arg := range spec.Cmd {
			if strings.IndexByte(arg, 0) >= 0 {
				return fmt.Errorf("command argument %d contains a NUL byte", i)
			}
		}
	}
	if len(spec.Hostname) > 64 || strings.ContainsAny(spec.Hostname, "\x00/ \t\n") {
		return fmt.Errorf("invalid hostname %q (maximum 64 characters; no whitespace or slashes)", spec.Hostname)
	}
	for i, entry := range spec.Env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok || key == "" || strings.ContainsAny(key, "=\x00") || strings.IndexByte(entry, 0) >= 0 {
			return fmt.Errorf("invalid environment entry at index %d: expected KEY=value", i)
		}
	}
	seen := make(map[string]struct{}, len(spec.Namespaces))
	for _, name := range spec.Namespaces {
		if _, ok := validNamespaces[name]; !ok {
			return fmt.Errorf("unknown namespace %q (valid: pid, mount, uts, ipc, network)", name)
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("duplicate namespace %q", name)
		}
		seen[name] = struct{}{}
	}
	if spec.Resources.PidsMax < 0 {
		return errors.New("pids_max must be zero (unlimited) or a positive integer")
	}
	return nil
}

// Load reads, decodes, normalizes, and validates a JSON spec file.
func Load(path string) (Spec, error) {
	file, err := os.Open(path)
	if err != nil {
		return Spec{}, fmt.Errorf("open spec %q: %w", path, err)
	}
	defer file.Close()
	return Decode(file)
}

// Decode parses one JSON object and rejects trailing data.
func Decode(reader io.Reader) (Spec, error) {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	var spec Spec
	if err := decoder.Decode(&spec); err != nil {
		return Spec{}, fmt.Errorf("decode container spec: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Spec{}, errors.New("container spec contains more than one JSON value")
		}
		return Spec{}, fmt.Errorf("read trailing data in container spec: %w", err)
	}
	spec = Normalize(spec)
	if err := spec.Validate(); err != nil {
		return Spec{}, fmt.Errorf("invalid container spec: %w", err)
	}
	return spec, nil
}
