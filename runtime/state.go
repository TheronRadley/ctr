// Package runtime stores durable container metadata and serializes lifecycle
// operations with per-container advisory locks.
package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/TheronRadley/ctr/config"
	ctrimage "github.com/TheronRadley/ctr/image"
	"golang.org/x/sys/unix"
)

const defaultStateDir = "/var/run/ctr"

// State is the on-disk record for one container. ProcessStartTicks guards
// against accidentally signaling a different process if the saved PID is
// reused by the host after a container exits.
type State struct {
	ID                string                  `json:"id"`
	RootFS            string                  `json:"rootfs"`
	PID               int                     `json:"pid,omitempty"`
	ProcessStartTicks uint64                  `json:"process_start_ticks,omitempty"`
	CgroupPath        string                  `json:"cgroup_path"`
	CreatedAt         time.Time               `json:"created_at"`
	StartedAt         *time.Time              `json:"started_at,omitempty"`
	Status            string                  `json:"status"`
	Spec              config.Spec             `json:"spec"`
	Image             string                  `json:"image,omitempty"`
	Overlay           *ctrimage.ContainerRoot `json:"overlay,omitempty"`
}

type stateLock struct {
	file *os.File
}

func stateDir() string {
	dir := os.Getenv("CTR_STATE_DIR")
	if dir == "" {
		dir = defaultStateDir
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return filepath.Clean(absolute)
}

func ensureStateDir() error {
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return fmt.Errorf("create state directory %q: %w", stateDir(), err)
	}
	info, err := os.Lstat(stateDir())
	if err != nil {
		return fmt.Errorf("inspect state directory %q: %w", stateDir(), err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("state path %q must be a real directory", stateDir())
	}
	if err := os.Chmod(stateDir(), 0700); err != nil {
		return fmt.Errorf("secure state directory %q: %w", stateDir(), err)
	}
	return nil
}

func statePath(id string) string {
	return filepath.Join(stateDir(), id+".json")
}

func lockPath(id string) string {
	return filepath.Join(stateDir(), id+".lock")
}

func lockState(ctx context.Context, id string) (*stateLock, error) {
	if err := config.ValidateID(id); err != nil {
		return nil, err
	}
	if err := ensureStateDir(); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(lockPath(id), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open container lock for %q: %w", id, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return &stateLock{file: file}, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			_ = file.Close()
			return nil, fmt.Errorf("lock container %q: %w", id, err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (lock *stateLock) Unlock() error {
	if lock == nil || lock.file == nil {
		return nil
	}
	unlockErr := unix.Flock(int(lock.file.Fd()), unix.LOCK_UN)
	closeErr := lock.file.Close()
	if unlockErr != nil {
		return fmt.Errorf("unlock container state: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close container lock: %w", closeErr)
	}
	return nil
}

func loadState(id string) (State, error) {
	if err := config.ValidateID(id); err != nil {
		return State{}, err
	}
	file, err := os.Open(statePath(id))
	if err != nil {
		return State{}, fmt.Errorf("open container state for %q: %w", id, err)
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var state State
	if err := decoder.Decode(&state); err != nil {
		return State{}, fmt.Errorf("decode container state for %q: %w", id, err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return State{}, fmt.Errorf("container state for %q contains trailing JSON", id)
		}
		return State{}, fmt.Errorf("read trailing container state for %q: %w", id, err)
	}
	if state.ID != id {
		return State{}, fmt.Errorf("state file ID %q does not match requested ID %q", state.ID, id)
	}
	state.Spec = config.Normalize(state.Spec)
	return state, nil
}

func saveState(state State) error {
	if err := config.ValidateID(state.ID); err != nil {
		return err
	}
	if err := ensureStateDir(); err != nil {
		return err
	}
	file, err := os.CreateTemp(stateDir(), "."+state.ID+"-*.json")
	if err != nil {
		return fmt.Errorf("create temporary state file: %w", err)
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return fmt.Errorf("secure temporary state file: %w", err)
	}
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(state); err != nil {
		_ = file.Close()
		return fmt.Errorf("encode state for %q: %w", state.ID, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync state for %q: %w", state.ID, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close state file for %q: %w", state.ID, err)
	}
	if err := os.Rename(tempPath, statePath(state.ID)); err != nil {
		return fmt.Errorf("install state for %q: %w", state.ID, err)
	}
	dir, err := os.Open(stateDir())
	if err != nil {
		log.Printf("open state directory for sync: %v", err)
		return nil
	}
	if err := dir.Sync(); err != nil {
		log.Printf("sync state directory: %v", err)
	}
	if err := dir.Close(); err != nil {
		log.Printf("close state directory: %v", err)
	}
	return nil
}

func stateStatus(state State) string {
	if state.PID == 0 {
		return "created"
	}
	alive, ticks, err := processInfo(state.PID)
	if err != nil || !alive {
		return "stopped"
	}
	if state.ProcessStartTicks != 0 && ticks != state.ProcessStartTicks {
		return "stopped"
	}
	return "running"
}

func processInfo(pid int) (bool, uint64, error) {
	if pid <= 0 {
		return false, 0, nil
	}
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if errors.Is(err, os.ErrNotExist) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("read /proc/%d/stat: %w", pid, err)
	}
	line := string(data)
	end := strings.LastIndex(line, ")")
	if end < 0 || end+1 >= len(line) {
		return false, 0, fmt.Errorf("malformed /proc/%d/stat", pid)
	}
	fields := strings.Fields(line[end+1:])
	// fields[0] is stat field 3 (state); starttime is field 22.
	if len(fields) <= 19 {
		return false, 0, fmt.Errorf("short /proc/%d/stat", pid)
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return false, 0, nil
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return false, 0, fmt.Errorf("parse process start time for PID %d: %w", pid, err)
	}
	return true, ticks, nil
}

func processMatches(state State) bool {
	alive, ticks, err := processInfo(state.PID)
	if err != nil || !alive {
		return false
	}
	return state.ProcessStartTicks == 0 || state.ProcessStartTicks == ticks
}
