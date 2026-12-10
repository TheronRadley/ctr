// Package rootfs prepares a container's mount tree and changes its filesystem
// root with pivot_root (falling back to chroot only when pivot_root fails).
package rootfs

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Enter makes root the caller's filesystem root, mounts the minimal proc, sys,
// and dev filesystems, and leaves the process in /. It must only be called
// after entering a private mount namespace.
func Enter(ctx context.Context, root string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	resolved, err := filepath.Abs(root)
	if err != nil {
		return fmt.Errorf("resolve rootfs %q: %w", root, err)
	}
	resolved, err = filepath.EvalSymlinks(resolved)
	if err != nil {
		return fmt.Errorf("resolve rootfs symlinks %q: %w", root, err)
	}
	if resolved == string(filepath.Separator) {
		return fmt.Errorf("refusing to use the host root directory as a container rootfs")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return fmt.Errorf("inspect rootfs %q: %w", resolved, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("rootfs %q is not a directory", resolved)
	}
	log.Printf("prepare rootfs %s", resolved)

	for _, name := range []string{"proc", "sys", "dev"} {
		if err := ensureMountpoint(resolved, name); err != nil {
			return err
		}
	}

	// pivot_root requires the new root to be a mount point. A recursive bind
	// makes an ordinary directory suitable and keeps nested mounts intact.
	if err := unix.Mount(resolved, resolved, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return fmt.Errorf("bind-mount rootfs %q onto itself: %w", resolved, err)
	}
	oldRoot := filepath.Join(resolved, fmt.Sprintf(".ctr-old-root-%d", os.Getpid()))
	if err := os.Mkdir(oldRoot, 0700); err != nil {
		return fmt.Errorf("create pivot_root target %q: %w", oldRoot, err)
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("pivot_root into %s", resolved)
	if err := unix.PivotRoot(resolved, oldRoot); err != nil {
		// chroot is a functional fallback for filesystems or kernels where
		// pivot_root is unavailable. It is less robust than pivot_root; see the
		// README security notes. This code runs in a private mount namespace.
		log.Printf("pivot_root failed (%v); falling back to chroot", err)
		if unmountErr := unix.Unmount(resolved, unix.MNT_DETACH); unmountErr != nil {
			return fmt.Errorf("pivot_root into %q failed: %v; detach temporary root bind mount: %w", resolved, err, unmountErr)
		}
		if removeErr := os.Remove(oldRoot); removeErr != nil {
			return fmt.Errorf("remove failed pivot_root target %q: %w", oldRoot, removeErr)
		}
		if chrootErr := unix.Chroot(resolved); chrootErr != nil {
			return fmt.Errorf("pivot_root into %q failed: %v; chroot fallback failed: %w", resolved, err, chrootErr)
		}
		if chdirErr := unix.Chdir("/"); chdirErr != nil {
			return fmt.Errorf("change directory to new root after chroot: %w", chdirErr)
		}
	} else {
		if err := unix.Chdir("/"); err != nil {
			return fmt.Errorf("change directory to new root after pivot_root: %w", err)
		}
		oldRootInNewRoot := "/" + filepath.Base(oldRoot)
		if err := unix.Unmount(oldRootInNewRoot, unix.MNT_DETACH); err != nil {
			return fmt.Errorf("detach old root %q: %w", oldRootInNewRoot, err)
		}
		if err := os.Remove(oldRootInNewRoot); err != nil {
			return fmt.Errorf("remove old root mount point %q: %w", oldRootInNewRoot, err)
		}
	}

	if err := mountPseudoFilesystems(ctx); err != nil {
		return err
	}
	return nil
}

// OpenProcessRoot opens a container process's current root directory using its
// host PID. Call it before setns(MOUNT), because the helper's later /proc view
// may expose only container PIDs.
func OpenProcessRoot(ctx context.Context, pid int) (int, error) {
	if err := ctx.Err(); err != nil {
		return -1, err
	}
	if pid <= 0 {
		return -1, fmt.Errorf("invalid process ID %d", pid)
	}
	path := fmt.Sprintf("/proc/%d/root", pid)
	fd, err := unix.Open(path, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open root directory for PID %d: %w", pid, err)
	}
	return fd, nil
}

// ChrootFD enters a root directory opened by OpenProcessRoot. The O_PATH file
// descriptor remains valid after the caller joins another mount namespace.
func ChrootFD(ctx context.Context, rootFD int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("chroot into the running container's root directory")
	if err := unix.Fchdir(rootFD); err != nil {
		return fmt.Errorf("fchdir to container root: %w", err)
	}
	if err := unix.Chroot("."); err != nil {
		return fmt.Errorf("chroot to opened container root: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("change directory to container root: %w", err)
	}
	return nil
}

// FindExecutable resolves command using the container's PATH after the caller
// has entered the container root. Commands containing a slash are left as-is.
func FindExecutable(command string, env []string) (string, error) {
	if command == "" {
		return "", fmt.Errorf("command is empty")
	}
	if strings.ContainsRune(command, '/') {
		return command, nil
	}
	pathValue := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == "PATH" {
			pathValue = value
			break
		}
	}
	for _, dir := range filepath.SplitList(pathValue) {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, command)
		info, err := os.Stat(candidate)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable %q was not found in PATH %q inside the rootfs", command, pathValue)
}

func ensureMountpoint(root, name string) error {
	path := filepath.Join(root, name)
	if err := os.MkdirAll(path, 0755); err != nil {
		return fmt.Errorf("create %s mount point %q: %w", name, path, err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect %s mount point %q: %w", name, path, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("rootfs mount point %q must be a real directory", path)
	}
	return nil
}

func mountPseudoFilesystems(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("mount proc at /proc")
	if err := unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""); err != nil {
		return fmt.Errorf("mount proc at /proc: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("mount read-only sysfs at /sys")
	if err := unix.Mount("sysfs", "/sys", "sysfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC|unix.MS_RDONLY, ""); err != nil {
		return fmt.Errorf("mount sysfs at /sys: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	log.Printf("mount minimal tmpfs /dev")
	if err := unix.Mount("tmpfs", "/dev", "tmpfs", unix.MS_NOSUID, "mode=0755,size=65536"); err != nil {
		return fmt.Errorf("mount tmpfs at /dev: %w", err)
	}
	for _, device := range []struct {
		name  string
		major uint32
		minor uint32
		mode  uint32
	}{
		{name: "null", major: 1, minor: 3, mode: 0666},
		{name: "zero", major: 1, minor: 5, mode: 0666},
		{name: "random", major: 1, minor: 8, mode: 0666},
		{name: "urandom", major: 1, minor: 9, mode: 0666},
		{name: "tty", major: 5, minor: 0, mode: 0666},
	} {
		path := "/dev/" + device.name
		dev := int(unix.Mkdev(device.major, device.minor))
		if err := unix.Mknod(path, unix.S_IFCHR|device.mode, dev); err != nil {
			return fmt.Errorf("create device node %s: %w", path, err)
		}
	}
	return nil
}
