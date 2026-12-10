// Package runtime removes stopped containers by deleting their cgroup,
// detaching any image overlay, and finally removing the state JSON.
package runtime

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/TheronRadley/ctr/cgroup"
	ctrimage "github.com/TheronRadley/ctr/image"
)

// Remove cleans up a stopped container. It never kills processes; callers
// must use `ctr stop` first so an active workload cannot lose its state.
func Remove(ctx context.Context, id string, dryRun bool) error {
	if !dryRun {
		if err := RequireRoot(); err != nil {
			return err
		}
	}
	var lock *stateLock
	var err error
	if !dryRun {
		lock, err = lockState(ctx, id)
		if err != nil {
			return err
		}
		defer func() {
			if err := lock.Unlock(); err != nil {
				log.Printf("unlock state for %s: %v", id, err)
			}
		}()
	}
	state, err := loadState(id)
	if err != nil {
		return err
	}
	if processMatches(state) {
		return fmt.Errorf("container %q is still running; stop it before removing", id)
	}
	if dryRun {
		fmt.Printf("DRY RUN: remove container %q\n", id)
		fmt.Printf("  cgroup:     %s\n", state.CgroupPath)
		if state.Overlay != nil {
			fmt.Printf("  overlay:    %s\n", state.Overlay.RootFS)
		}
		fmt.Printf("  state:      %s\n", statePath(id))
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("remove cgroup for container %s", id)
	if err := cgroup.Remove(ctx, state.CgroupPath); err != nil {
		return err
	}
	if state.Overlay != nil {
		if err := ctrimage.CleanupContainerRoot(ctx, id, *state.Overlay); err != nil {
			return err
		}
	}
	log.Printf("remove state for container %s", id)
	if err := os.Remove(statePath(id)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove state file for %q: %w", id, err)
	}
	return nil
}
