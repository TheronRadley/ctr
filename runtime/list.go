// Package runtime exposes read-only list and inspect views over the durable
// state files, deriving live status from /proc rather than trusting stale JSON.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/TheronRadley/ctr/cgroup"
	"github.com/TheronRadley/ctr/config"
)

// Inspection combines persisted configuration with current cgroup counters.
type Inspection struct {
	Container  State         `json:"container"`
	Status     string        `json:"status"`
	Usage      *cgroup.Usage `json:"usage,omitempty"`
	UsageError string        `json:"usage_error,omitempty"`
}

// List reads all saved state files and computes their current status.
func List(ctx context.Context) ([]State, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(stateDir())
	if errors.Is(err, os.ErrNotExist) {
		return []State{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read state directory %q: %w", stateDir(), err)
	}
	states := make([]State, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if err := config.ValidateID(id); err != nil {
			continue
		}
		state, err := loadState(id)
		if err != nil {
			return nil, err
		}
		state.Status = stateStatus(state)
		states = append(states, state)
	}
	sort.Slice(states, func(i, j int) bool { return states[i].ID < states[j].ID })
	return states, nil
}

// Inspect returns saved container details and current memory/cpu counters.
func Inspect(ctx context.Context, id string) (Inspection, error) {
	if err := ctx.Err(); err != nil {
		return Inspection{}, err
	}
	state, err := loadState(id)
	if err != nil {
		return Inspection{}, err
	}
	state.Status = stateStatus(state)
	inspection := Inspection{Container: state, Status: state.Status}
	if usage, usageErr := cgroup.ReadUsage(ctx, state.CgroupPath); usageErr == nil {
		inspection.Usage = &usage
	} else {
		inspection.UsageError = usageErr.Error()
	}
	return inspection, nil
}
