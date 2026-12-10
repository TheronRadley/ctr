// Package runtime stops container init with SIGTERM and a bounded grace
// period, then escalates to SIGKILL if the process has not exited.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"golang.org/x/sys/unix"
)

const stopGracePeriod = 5 * time.Second

// Stop sends SIGTERM, waits up to five seconds, and then sends SIGKILL.
func Stop(ctx context.Context, id string, dryRun bool) error {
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
	if state.PID == 0 || !processMatches(state) {
		if dryRun {
			fmt.Printf("DRY RUN: container %q is not running; no signal would be sent\n", id)
			return nil
		}
		if state.PID != 0 && state.Status != "stopped" {
			state.Status = "stopped"
			if err := saveState(state); err != nil {
				return err
			}
		}
		log.Printf("container %s is already stopped", id)
		return nil
	}
	if dryRun {
		fmt.Printf("DRY RUN: send SIGTERM to PID %d, wait %s, then SIGKILL if needed\n", state.PID, stopGracePeriod)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pidfd := -1
	openedPIDFD, pidfdErr := unix.PidfdOpen(state.PID, 0)
	if pidfdErr == nil {
		pidfd = openedPIDFD
		defer func() {
			if err := unix.Close(pidfd); err != nil {
				log.Printf("close pidfd for PID %d: %v", state.PID, err)
			}
		}()
		alive, ticks, err := processInfo(state.PID)
		if err != nil || !alive || (state.ProcessStartTicks != 0 && ticks != state.ProcessStartTicks) {
			return markStopped(state)
		}
	} else if !errors.Is(pidfdErr, unix.ENOSYS) && !errors.Is(pidfdErr, unix.EINVAL) && !errors.Is(pidfdErr, unix.EPERM) {
		return fmt.Errorf("open pidfd for PID %d: %w", state.PID, pidfdErr)
	}

	log.Printf("send SIGTERM to container %s (host PID %d)", id, state.PID)
	if err := sendSignal(state, pidfd, unix.SIGTERM); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("send SIGTERM to container %q: %w", id, err)
	}
	if exited, err := waitForProcess(ctx, state, stopGracePeriod); err != nil {
		return err
	} else if exited {
		return markStopped(state)
	}
	log.Printf("SIGTERM grace period elapsed; send SIGKILL to container %s (host PID %d)", id, state.PID)
	if err := sendSignal(state, pidfd, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("send SIGKILL to container %q: %w", id, err)
	}
	if exited, err := waitForProcess(ctx, state, 2*time.Second); err != nil {
		return err
	} else if !exited {
		return fmt.Errorf("container %q (PID %d) did not exit after SIGKILL", id, state.PID)
	}
	return markStopped(state)
}

func sendSignal(state State, pidfd int, signal unix.Signal) error {
	if pidfd >= 0 {
		return unix.PidfdSendSignal(pidfd, signal, nil, 0)
	}
	if !processMatches(state) {
		return unix.ESRCH
	}
	return unix.Kill(state.PID, signal)
}

func waitForProcess(ctx context.Context, state State, timeout time.Duration) (bool, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !processMatches(state) {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return !processMatches(state), nil
		case <-ticker.C:
		}
	}
}

func markStopped(state State) error {
	state.Status = "stopped"
	if err := saveState(state); err != nil {
		return fmt.Errorf("persist stopped state for %q: %w", state.ID, err)
	}
	log.Printf("container %s stopped", state.ID)
	return nil
}
