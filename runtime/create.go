// Package runtime implements the container lifecycle. create.go validates a
// spec, prepares its rootfs and cgroup, and writes the first durable state.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/TheronRadley/ctr/cgroup"
	"github.com/TheronRadley/ctr/config"
	ctrimage "github.com/TheronRadley/ctr/image"
	"github.com/TheronRadley/ctr/namespace"
)

// RequireRoot returns the user-facing privilege error used by the CLI and
// lifecycle API. A dry run is intentionally handled before this check.
func RequireRoot() error {
	if os.Geteuid() != 0 {
		return errors.New("this prototype requires root (run the command with sudo or as root)")
	}
	return nil
}

// CreateOptions supplies create-time inputs not represented by the JSON spec.
type CreateOptions struct {
	Spec   config.Spec
	Image  string
	DryRun bool
}

// Create prepares a cgroup, optionally mounts an image overlay, and persists
// state. It does not start a process; start performs that separate transition.
func Create(ctx context.Context, id string, options CreateOptions) (State, error) {
	if err := config.ValidateID(id); err != nil {
		return State{}, err
	}
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	if !options.DryRun {
		if err := RequireRoot(); err != nil {
			return State{}, err
		}
	}
	spec := config.Normalize(options.Spec)
	if spec.ID != "" && spec.ID != id {
		return State{}, fmt.Errorf("spec ID %q does not match requested ID %q", spec.ID, id)
	}
	spec.ID = id
	var overlay *ctrimage.ContainerRoot
	if options.Image != "" {
		if err := ctrimage.ValidateName(options.Image); err != nil {
			return State{}, err
		}
		if strings.TrimSpace(spec.RootFS) != "" {
			return State{}, errors.New("--rootfs and --image are mutually exclusive")
		}
		spec.RootFS = filepath.Join(ctrimage.ContainerStoreRoot(), id, "rootfs")
	} else {
		if strings.TrimSpace(spec.RootFS) == "" {
			return State{}, errors.New("rootfs path is required (use --rootfs or --image)")
		}
		root, err := filepath.Abs(spec.RootFS)
		if err != nil {
			return State{}, fmt.Errorf("resolve rootfs %q: %w", spec.RootFS, err)
		}
		spec.RootFS = root
		if !options.DryRun {
			resolved, err := filepath.EvalSymlinks(root)
			if err != nil {
				return State{}, fmt.Errorf("resolve rootfs %q: %w", root, err)
			}
			if resolved == string(filepath.Separator) {
				return State{}, errors.New("refusing to use the host root directory as a container rootfs")
			}
			info, err := os.Stat(resolved)
			if err != nil {
				return State{}, fmt.Errorf("inspect rootfs %q: %w", resolved, err)
			}
			if !info.IsDir() {
				return State{}, fmt.Errorf("rootfs %q is not a directory", resolved)
			}
			spec.RootFS = resolved
		}
	}
	if err := spec.Validate(); err != nil {
		return State{}, err
	}
	namespaces, err := namespace.FromNames(spec.Namespaces)
	if err != nil {
		return State{}, err
	}
	if !namespaces.Mount {
		return State{}, errors.New("the mount namespace cannot be disabled while using a rootfs")
	}
	if err := cgroup.ValidateResources(spec.Resources); err != nil {
		return State{}, err
	}
	if options.DryRun {
		fmt.Printf("DRY RUN: create container %q\n", id)
		fmt.Printf("  rootfs:     %s\n", spec.RootFS)
		if options.Image != "" {
			fmt.Printf("  image:      %s\n", options.Image)
		}
		fmt.Printf("  namespaces: %s\n", strings.Join(namespaces.Names(), ", "))
		fmt.Printf("  cgroup:     %s\n", cgroup.Path(id))
		fmt.Printf("  resources:  memory.max=%q memory.high=%q cpu.max=%q pids.max=%d\n",
			spec.Resources.MemoryMax, spec.Resources.MemoryHigh, spec.Resources.CPUMax, spec.Resources.PidsMax)
		fmt.Println("  actions:    create cgroup, mount private image overlay (if requested), write state JSON")
		log.Printf("dry-run create %s", id)
		return State{}, nil
	}
	lock, err := lockState(ctx, id)
	if err != nil {
		return State{}, err
	}
	defer func() {
		if err := lock.Unlock(); err != nil {
			log.Printf("unlock state for %s: %v", id, err)
		}
	}()
	if _, err := os.Stat(statePath(id)); err == nil {
		return State{}, fmt.Errorf("container %q already exists", id)
	} else if !errors.Is(err, os.ErrNotExist) {
		return State{}, fmt.Errorf("inspect existing state for %q: %w", id, err)
	}

	if options.Image != "" {
		log.Printf("prepare overlay rootfs for container %s from image %s", id, options.Image)
		mounted, err := ctrimage.MountContainerRoot(ctx, id, options.Image)
		if err != nil {
			return State{}, err
		}
		overlay = &mounted
		resolved, err := filepath.Abs(mounted.RootFS)
		if err != nil {
			if cleanupErr := ctrimage.CleanupContainerRoot(context.Background(), id, mounted); cleanupErr != nil {
				log.Printf("cleanup image overlay after create failure: %v", cleanupErr)
			}
			return State{}, fmt.Errorf("resolve image rootfs: %w", err)
		}
		spec.RootFS = resolved
	}

	cgroupPath, err := cgroup.Create(ctx, id, spec.Resources)
	if err != nil {
		if overlay != nil {
			if cleanupErr := ctrimage.CleanupContainerRoot(context.Background(), id, *overlay); cleanupErr != nil {
				log.Printf("cleanup image overlay after cgroup create failure: %v", cleanupErr)
			}
		}
		return State{}, err
	}
	state := State{
		ID:         id,
		RootFS:     spec.RootFS,
		CgroupPath: cgroupPath,
		CreatedAt:  time.Now().UTC(),
		Status:     "created",
		Spec:       spec,
		Image:      options.Image,
		Overlay:    overlay,
	}
	log.Printf("write created state for %s", id)
	if err := saveState(state); err != nil {
		if cleanupErr := cgroup.Remove(context.Background(), cgroupPath); cleanupErr != nil {
			log.Printf("cleanup cgroup after state write failure: %v", cleanupErr)
		}
		if overlay != nil {
			if cleanupErr := ctrimage.CleanupContainerRoot(context.Background(), id, *overlay); cleanupErr != nil {
				log.Printf("cleanup image overlay after state write failure: %v", cleanupErr)
			}
		}
		return State{}, err
	}
	return state, nil
}
