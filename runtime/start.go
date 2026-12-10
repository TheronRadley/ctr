// Package runtime starts a container init helper in the requested namespaces,
// attaches it to its cgroup before releasing a synchronization gate, then
// execs the configured command inside the rootfs.
package runtime

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"syscall"
	"time"

	"github.com/TheronRadley/ctr/cgroup"
	"github.com/TheronRadley/ctr/namespace"
	"github.com/TheronRadley/ctr/rootfs"
	"golang.org/x/sys/unix"
)

// Start launches container init. command overrides the command in the saved
// spec; an empty command uses Spec.Cmd.
func Start(ctx context.Context, id string, command []string, dryRun bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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
	if stateStatus(state) == "running" {
		return fmt.Errorf("container %q is already running with PID %d", id, state.PID)
	}
	if len(command) == 0 {
		command = append([]string(nil), state.Spec.Cmd...)
	} else {
		command = append([]string(nil), command...)
	}
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return fmt.Errorf("no command supplied; use --cmd or set cmd in the container spec")
	}
	state.Spec.Cmd = command
	namespaces, err := namespace.FromNames(state.Spec.Namespaces)
	if err != nil {
		return err
	}
	if !namespaces.Mount {
		return fmt.Errorf("container %q has no mount namespace; rootfs setup is unsafe", id)
	}
	if dryRun {
		fmt.Printf("DRY RUN: start container %q\n", id)
		fmt.Printf("  command:    %s\n", strings.Join(command, " "))
		fmt.Printf("  rootfs:     %s\n", state.RootFS)
		fmt.Printf("  namespaces: %s\n", strings.Join(namespaces.Names(), ", "))
		fmt.Printf("  cgroup:     %s\n", state.CgroupPath)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	readGate, writeGate, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create init synchronization pipe: %w", err)
	}
	defer readGate.Close()
	defer writeGate.Close()
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate ctr executable: %w", err)
	}
	child := exec.Command(executable, "__container-init", id)
	child.ExtraFiles = []*os.File{readGate}
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Cloneflags: namespaces.ChildCloneFlags()}
	log.Printf("clone init process for %s with namespace flags %#x", id, namespaces.ChildCloneFlags())
	if err := child.Start(); err != nil {
		return fmt.Errorf("start container init helper: %w", err)
	}
	_ = readGate.Close()

	killAndWait := func(cause error) error {
		_ = child.Process.Kill()
		waitErr := child.Wait()
		if waitErr != nil {
			log.Printf("wait for failed init helper PID %d: %v", child.Process.Pid, waitErr)
		}
		return cause
	}
	if err := cgroup.AddProcess(ctx, state.CgroupPath, child.Process.Pid); err != nil {
		return killAndWait(err)
	}
	alive, startTicks, err := processInfo(child.Process.Pid)
	if err != nil {
		return killAndWait(fmt.Errorf("read start time for init PID %d: %w", child.Process.Pid, err))
	}
	if !alive {
		return killAndWait(fmt.Errorf("container init PID %d exited before startup completed", child.Process.Pid))
	}
	state.PID = child.Process.Pid
	state.ProcessStartTicks = startTicks
	state.Status = "running"
	started := time.Now().UTC()
	state.StartedAt = &started
	log.Printf("persist running state for %s (host PID %d)", id, state.PID)
	if err := saveState(state); err != nil {
		return killAndWait(err)
	}
	if _, err := writeGate.Write([]byte{1}); err != nil {
		state.Status = "stopped"
		_ = saveState(state)
		return killAndWait(fmt.Errorf("release init helper: %w", err))
	}
	if err := writeGate.Close(); err != nil {
		log.Printf("close init synchronization pipe: %v", err)
	}
	if err := child.Process.Release(); err != nil {
		log.Printf("release init process handle for PID %d: %v", state.PID, err)
	}
	log.Printf("container %s started (host PID %d)", id, state.PID)
	return nil
}

// RunInit is the private helper entry point invoked by ctr start. The parent
// passes fd 3 as a one-byte gate and moves this process into the cgroup before
// allowing it to configure mounts or execute container code.
func RunInit(ctx context.Context, id string) error {
	gate := os.NewFile(3, "ctr-init-gate")
	if gate == nil {
		return fmt.Errorf("container init was not given its synchronization pipe")
	}
	defer gate.Close()
	var token [1]byte
	if _, err := io.ReadFull(gate, token[:]); err != nil {
		return fmt.Errorf("wait for parent to attach cgroup: %w", err)
	}
	if token[0] != 1 {
		return fmt.Errorf("invalid init synchronization token")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	state, err := loadState(id)
	if err != nil {
		return err
	}
	// unshare(CLONE_NEWNS) changes namespace membership for the calling OS
	// thread. Keep all mount setup and the final exec on that same thread.
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	if len(state.Spec.Cmd) == 0 {
		return fmt.Errorf("container %q has no command", id)
	}
	namespaces, err := namespace.FromNames(state.Spec.Namespaces)
	if err != nil {
		return err
	}
	if err := namespace.EnterInit(ctx, namespaces, state.Spec.Hostname); err != nil {
		return err
	}
	if err := rootfs.Enter(ctx, state.RootFS); err != nil {
		return err
	}
	commandPath, err := rootfs.FindExecutable(state.Spec.Cmd[0], state.Spec.Env)
	if err != nil {
		return err
	}
	log.Printf("exec container command %q", strings.Join(state.Spec.Cmd, " "))
	if err := unix.Exec(commandPath, state.Spec.Cmd, state.Spec.Env); err != nil {
		return fmt.Errorf("exec %q: %w", commandPath, err)
	}
	return nil
}
