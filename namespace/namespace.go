// Package namespace translates the spec's namespace list into Linux namespace
// operations. The runtime uses os/exec's safe fork/exec path for clone(2), and
// uses unix.Unshare and unix.Setns for mount isolation and exec-in-container.
package namespace

import (
	"context"
	"fmt"
	"log"
	"strings"

	"golang.org/x/sys/unix"
)

// Config is the set of kernel namespaces requested for a container.
type Config struct {
	PID     bool
	Mount   bool
	UTS     bool
	IPC     bool
	Network bool
}

// All returns the default namespace configuration for this prototype.
func All() Config {
	return Config{PID: true, Mount: true, UTS: true, IPC: true, Network: true}
}

// FromNames converts the JSON list into a namespace configuration. A nil or
// empty list disables every namespace; callers that want defaults should use
// All or config.Normalize before calling this function.
func FromNames(names []string) (Config, error) {
	var cfg Config
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if _, ok := seen[name]; ok {
			return Config{}, fmt.Errorf("duplicate namespace %q", name)
		}
		seen[name] = struct{}{}
		switch name {
		case "pid":
			cfg.PID = true
		case "mount":
			cfg.Mount = true
		case "uts":
			cfg.UTS = true
		case "ipc":
			cfg.IPC = true
		case "network":
			cfg.Network = true
		case "":
			return Config{}, fmt.Errorf("namespace name must not be empty")
		default:
			return Config{}, fmt.Errorf("unknown namespace %q (valid: pid, mount, uts, ipc, network)", name)
		}
	}
	return cfg, nil
}

// Names returns enabled namespaces in the stable order used in state files.
func (cfg Config) Names() []string {
	var names []string
	if cfg.PID {
		names = append(names, "pid")
	}
	if cfg.Mount {
		names = append(names, "mount")
	}
	if cfg.UTS {
		names = append(names, "uts")
	}
	if cfg.IPC {
		names = append(names, "ipc")
	}
	if cfg.Network {
		names = append(names, "network")
	}
	return names
}

// CloneFlags returns the kernel CLONE_NEW* flags for all requested
// namespaces. The PID namespace must be selected when the child is created;
// unshare(CLONE_NEWPID) only affects future children.
func (cfg Config) CloneFlags() uintptr {
	var flags uintptr
	if cfg.PID {
		flags |= unix.CLONE_NEWPID
	}
	if cfg.Mount {
		flags |= unix.CLONE_NEWNS
	}
	if cfg.UTS {
		flags |= unix.CLONE_NEWUTS
	}
	if cfg.IPC {
		flags |= unix.CLONE_NEWIPC
	}
	if cfg.Network {
		flags |= unix.CLONE_NEWNET
	}
	return flags
}

// ChildCloneFlags returns all clone flags except the mount namespace. The
// init helper creates its mount namespace with unix.Unshare so it can also
// make mount propagation private before touching the root filesystem.
func (cfg Config) ChildCloneFlags() uintptr {
	return cfg.CloneFlags() &^ uintptr(unix.CLONE_NEWNS)
}

// EnterInit prepares namespaces in the init helper. PID, UTS, IPC, and network
// namespaces were selected in clone(2) by os/exec. A mount namespace is
// unshared here, then made recursively private so mounts cannot propagate to
// the host or other containers.
func EnterInit(ctx context.Context, cfg Config, hostname string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !cfg.Mount {
		return fmt.Errorf("the mount namespace is required for safe rootfs setup")
	}
	log.Printf("unshare mount namespace")
	if err := unix.Unshare(unix.CLONE_NEWNS); err != nil {
		return fmt.Errorf("unshare mount namespace: %w", err)
	}
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make mount propagation private: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if cfg.UTS && hostname != "" {
		log.Printf("set container hostname to %q", hostname)
		if err := unix.Sethostname([]byte(hostname)); err != nil {
			return fmt.Errorf("set hostname %q: %w", hostname, err)
		}
	}
	return nil
}

// Join attaches the calling helper to the selected namespaces of pid. PID is
// joined last because setns(CLONE_NEWPID) applies only to subsequently-created
// children; the exec helper forks the requested process after this function.
func Join(ctx context.Context, pid int, cfg Config) error {
	return JoinWithCheck(ctx, pid, cfg, nil)
}

// JoinWithCheck opens every namespace handle first, invokes beforeJoin while
// those handles still identify the target process, then applies setns in the
// required order. The callback can verify a pidfd/start-time identity to avoid
// joining namespaces from a reused PID.
func JoinWithCheck(ctx context.Context, pid int, cfg Config, beforeJoin func() error) error {
	if pid <= 0 {
		return fmt.Errorf("invalid container PID %d", pid)
	}
	type target struct {
		name    string
		nsType  int
		enabled bool
	}
	targets := []target{
		{name: "mnt", nsType: unix.CLONE_NEWNS, enabled: cfg.Mount},
		{name: "uts", nsType: unix.CLONE_NEWUTS, enabled: cfg.UTS},
		{name: "ipc", nsType: unix.CLONE_NEWIPC, enabled: cfg.IPC},
		{name: "net", nsType: unix.CLONE_NEWNET, enabled: cfg.Network},
		{name: "pid", nsType: unix.CLONE_NEWPID, enabled: cfg.PID},
	}
	type namespaceFD struct {
		name   string
		nsType int
		fd     int
	}
	var opened []namespaceFD
	closeOpened := func() {
		for _, item := range opened {
			if item.fd < 0 {
				continue
			}
			if err := unix.Close(item.fd); err != nil {
				log.Printf("close %s namespace fd: %v", item.name, err)
			}
		}
	}
	for _, ns := range targets {
		if !ns.enabled {
			continue
		}
		if err := ctx.Err(); err != nil {
			closeOpened()
			return err
		}
		path := fmt.Sprintf("/proc/%d/ns/%s", pid, ns.name)
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			closeOpened()
			return fmt.Errorf("open %s namespace for PID %d: %w", ns.name, pid, err)
		}
		opened = append(opened, namespaceFD{name: ns.name, nsType: ns.nsType, fd: fd})
	}
	if beforeJoin != nil {
		if err := beforeJoin(); err != nil {
			closeOpened()
			return err
		}
	}
	for i, ns := range opened {
		if err := ctx.Err(); err != nil {
			closeOpened()
			return err
		}
		log.Printf("join %s namespace from PID %d", ns.name, pid)
		setnsErr := unix.Setns(ns.fd, ns.nsType)
		closeErr := unix.Close(ns.fd)
		opened[i].fd = -1
		if setnsErr != nil {
			closeOpened()
			return fmt.Errorf("setns %s (PID %d): %w", ns.name, pid, setnsErr)
		}
		if closeErr != nil {
			closeOpened()
			return fmt.Errorf("close %s namespace fd: %w", ns.name, closeErr)
		}
	}
	return nil
}
