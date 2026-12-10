// Package runtime implements `exec` by launching a short-lived helper,
// attaching it to the container cgroup, joining its namespaces, and forking
// the requested command after setns(CLONE_NEWPID).
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	goruntime "runtime"
	"strings"
	"syscall"

	"github.com/TheronRadley/ctr/cgroup"
	"github.com/TheronRadley/ctr/namespace"
	"github.com/TheronRadley/ctr/rootfs"
	"golang.org/x/sys/unix"
)

// Exec launches command in a running container and waits for its exit status.
func Exec(ctx context.Context, id string, command []string, dryRun bool) error {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return errors.New("exec requires a command, for example: ctr exec ID --cmd /bin/ls")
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
	}
	unlock := func() {
		if lock != nil {
			if err := lock.Unlock(); err != nil {
				log.Printf("unlock state for %s: %v", id, err)
			}
			lock = nil
		}
	}
	state, err := loadState(id)
	if err != nil {
		unlock()
		return err
	}
	if !processMatches(state) {
		unlock()
		return fmt.Errorf("container %q is not running", id)
	}
	namespaces, err := namespace.FromNames(state.Spec.Namespaces)
	if err != nil {
		unlock()
		return err
	}
	if !namespaces.Mount {
		unlock()
		return fmt.Errorf("container %q has no mount namespace", id)
	}
	if dryRun {
		unlock()
		fmt.Printf("DRY RUN: exec in container %q\n", id)
		fmt.Printf("  command:    %s\n", strings.Join(command, " "))
		fmt.Printf("  target PID: %d\n", state.PID)
		fmt.Printf("  cgroup:     %s\n", state.CgroupPath)
		return nil
	}
	if err := ctx.Err(); err != nil {
		unlock()
		return err
	}
	readGate, writeGate, err := os.Pipe()
	if err != nil {
		unlock()
		return fmt.Errorf("create exec synchronization pipe: %w", err)
	}
	defer readGate.Close()
	defer writeGate.Close()
	executable, err := os.Executable()
	if err != nil {
		unlock()
		return fmt.Errorf("locate ctr executable: %w", err)
	}
	args := append([]string{"__container-exec", id}, command...)
	helper := exec.Command(executable, args...)
	helper.ExtraFiles = []*os.File{readGate}
	helper.Stdin = os.Stdin
	helper.Stdout = os.Stdout
	helper.Stderr = os.Stderr
	helper.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	log.Printf("start exec helper for container %s", id)
	if err := helper.Start(); err != nil {
		unlock()
		return fmt.Errorf("start exec helper: %w", err)
	}
	_ = readGate.Close()
	failHelper := func(cause error) error {
		_ = helper.Process.Kill()
		waitErr := helper.Wait()
		if waitErr != nil {
			log.Printf("wait for failed exec helper PID %d: %v", helper.Process.Pid, waitErr)
		}
		unlock()
		return cause
	}
	if err := cgroup.AddProcess(ctx, state.CgroupPath, helper.Process.Pid); err != nil {
		return failHelper(err)
	}
	if _, err := writeGate.Write([]byte{1}); err != nil {
		return failHelper(fmt.Errorf("release exec helper: %w", err))
	}
	if err := writeGate.Close(); err != nil {
		log.Printf("close exec synchronization pipe: %v", err)
	}
	unlock()
	log.Printf("execute %q in container %s", strings.Join(command, " "), id)
	if err := helper.Wait(); err != nil {
		return err
	}
	return nil
}

// RunExec is the private helper entry point used by `ctr exec`. The command is
// forked only after setns(CLONE_NEWPID), because joining a PID namespace does
// not move the calling helper into it; it affects only future children.
func RunExec(ctx context.Context, id string, command []string) error {
	if len(command) == 0 {
		return errors.New("exec helper received no command")
	}
	gate := os.NewFile(3, "ctr-exec-gate")
	if gate == nil {
		return errors.New("exec helper was not given its synchronization pipe")
	}
	defer gate.Close()
	var token [1]byte
	if _, err := io.ReadFull(gate, token[:]); err != nil {
		return fmt.Errorf("wait for parent to attach exec helper to cgroup: %w", err)
	}
	if token[0] != 1 {
		return errors.New("invalid exec synchronization token")
	}
	state, err := loadState(id)
	if err != nil {
		return err
	}
	if !processMatches(state) {
		return fmt.Errorf("container %q stopped before exec could enter it", id)
	}
	namespaces, err := namespace.FromNames(state.Spec.Namespaces)
	if err != nil {
		return err
	}

	pidfd := -1
	openedPIDFD, pidfdErr := unix.PidfdOpen(state.PID, 0)
	if pidfdErr == nil {
		pidfd = openedPIDFD
		defer func() {
			if err := unix.Close(pidfd); err != nil {
				log.Printf("close init pidfd: %v", err)
			}
		}()
	} else if !errors.Is(pidfdErr, unix.ENOSYS) && !errors.Is(pidfdErr, unix.EINVAL) && !errors.Is(pidfdErr, unix.EPERM) {
		return fmt.Errorf("open pidfd for container PID %d: %w", state.PID, pidfdErr)
	}
	rootFD, err := rootfs.OpenProcessRoot(ctx, state.PID)
	if err != nil {
		return err
	}
	defer func() {
		if err := unix.Close(rootFD); err != nil {
			log.Printf("close container root fd: %v", err)
		}
	}()
	// setns applies to one OS thread. Locking this goroutine ensures the
	// subsequent fork/exec inherits the joined namespaces. The root fd was
	// opened before switching mount namespaces so it remains unambiguous.
	goruntime.LockOSThread()
	defer goruntime.UnlockOSThread()
	verifyTarget := func() error {
		if pidfd >= 0 {
			if err := unix.PidfdSendSignal(pidfd, 0, nil, 0); err != nil {
				return fmt.Errorf("container init process exited before setns: %w", err)
			}
		}
		if !processMatches(state) {
			return fmt.Errorf("container %q changed PID before setns", id)
		}
		return nil
	}
	if err := namespace.JoinWithCheck(ctx, state.PID, namespaces, verifyTarget); err != nil {
		return err
	}
	if err := rootfs.ChrootFD(ctx, rootFD); err != nil {
		return err
	}
	commandPath, err := rootfs.FindExecutable(command[0], state.Spec.Env)
	if err != nil {
		return err
	}
	child := exec.CommandContext(ctx, commandPath, command[1:]...)
	child.Env = state.Spec.Env
	child.Dir = "/"
	child.Stdin = os.Stdin
	child.Stdout = os.Stdout
	child.Stderr = os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	log.Printf("exec container process %q", strings.Join(command, " "))
	if err := child.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr
		}
		return fmt.Errorf("run command in container: %w", err)
	}
	return nil
}
