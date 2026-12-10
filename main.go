// Package main implements the ctr command-line interface and the private
// re-exec entry points used to bootstrap and exec processes in containers.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/TheronRadley/ctr/cgroup"
	"github.com/TheronRadley/ctr/config"
	ctrimage "github.com/TheronRadley/ctr/image"
	ctruntime "github.com/TheronRadley/ctr/runtime"
)

type stringList []string

func (list *stringList) String() string { return strings.Join(*list, ",") }

func (list *stringList) Set(value string) error {
	*list = append(*list, value)
	return nil
}

func main() {
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			os.Exit(exitErr.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "ctr:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		printUsage()
		return nil
	}
	switch args[0] {
	case "create":
		return runCreate(ctx, args[1:])
	case "start":
		return runStart(ctx, args[1:])
	case "exec":
		return runExec(ctx, args[1:])
	case "stop":
		return runStop(ctx, args[1:])
	case "remove", "rm":
		return runRemove(ctx, args[1:])
	case "list", "ps":
		return runList(ctx, args[1:])
	case "inspect":
		return runInspect(ctx, args[1:])
	case "image":
		return runImage(ctx, args[1:])
	case "__container-init":
		if len(args) != 2 {
			return errors.New("internal init usage error")
		}
		return ctruntime.RunInit(ctx, args[1])
	case "__container-exec":
		if len(args) < 3 {
			return errors.New("internal exec usage error")
		}
		return ctruntime.RunExec(ctx, args[1], args[2:])
	default:
		return fmt.Errorf("unknown command %q (try 'ctr help')", args[0])
	}
}

func runCreate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	rootfsPath := fs.String("rootfs", "", "root filesystem directory")
	imageName := fs.String("image", "", "local image name (mutually exclusive with --rootfs)")
	specPath := fs.String("spec", "", "JSON container spec file")
	memory := fs.String("memory", "", "hard memory limit (for example 256m or 256MiB)")
	memoryHigh := fs.String("memory-high", "", "soft memory.high limit")
	cpu := fs.String("cpu", "", "CPU count (0.5) or cgroup quota/period")
	pids := fs.Int64("pids", 0, "maximum process count (zero leaves it unlimited)")
	hostname := fs.String("hostname", "", "container hostname")
	namespaceList := fs.String("namespaces", "", "comma-separated namespaces (pid,mount,uts,ipc,network)")
	dryRun := fs.Bool("dry-run", false, "print the plan without changing system state")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	positionals := fs.Args()
	if len(positionals) != 1 {
		return errors.New("usage: ctr create <id> --rootfs /path/to/rootfs [options]")
	}
	id := positionals[0]
	var spec config.Spec
	var err error
	if *specPath != "" {
		spec, err = config.Load(*specPath)
		if err != nil {
			return err
		}
		if spec.ID != "" && spec.ID != id {
			return fmt.Errorf("spec ID %q does not match requested ID %q", spec.ID, id)
		}
		spec.ID = id
	} else {
		spec = config.DefaultSpec(id, *rootfsPath)
	}
	visited := make(map[string]bool)
	fs.Visit(func(item *flag.Flag) { visited[item.Name] = true })
	if visited["rootfs"] {
		spec.RootFS = *rootfsPath
	}
	if visited["hostname"] {
		spec.Hostname = *hostname
	}
	if visited["namespaces"] {
		spec.Namespaces = nil
		if strings.TrimSpace(*namespaceList) != "" {
			for _, name := range strings.Split(*namespaceList, ",") {
				spec.Namespaces = append(spec.Namespaces, strings.TrimSpace(name))
			}
		} else {
			spec.Namespaces = []string{}
		}
	}
	if visited["memory"] {
		spec.Resources.MemoryMax = *memory
	}
	if visited["memory-high"] {
		spec.Resources.MemoryHigh = *memoryHigh
	}
	if visited["cpu"] {
		spec.Resources.CPUMax, err = cgroup.ParseCPUMax(*cpu)
		if err != nil {
			return fmt.Errorf("--cpu: %w", err)
		}
	}
	if visited["pids"] {
		spec.Resources.PidsMax = *pids
	}
	state, err := ctruntime.Create(ctx, id, ctruntime.CreateOptions{Spec: spec, Image: *imageName, DryRun: *dryRun})
	if err != nil {
		return err
	}
	if !*dryRun {
		fmt.Printf("created %s (rootfs=%s cgroup=%s)\n", state.ID, state.RootFS, state.CgroupPath)
	}
	return nil
}

func runStart(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	command := fs.String("cmd", "", "container command (for example /bin/sh)")
	var commandArgs stringList
	fs.Var(&commandArgs, "arg", "command argument (repeatable)")
	dryRun := fs.Bool("dry-run", false, "print the plan without launching a process")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	positionals := fs.Args()
	if len(positionals) == 0 {
		return errors.New("usage: ctr start <id> --cmd /bin/sh [--arg ARG ...]")
	}
	id := positionals[0]
	cmd := make([]string, 0, 1+len(commandArgs)+len(positionals)-1)
	if *command != "" {
		cmd = append(cmd, *command)
	}
	cmd = append(cmd, commandArgs...)
	cmd = append(cmd, positionals[1:]...)
	return ctruntime.Start(ctx, id, cmd, *dryRun)
}

func runExec(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("exec", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	command := fs.String("cmd", "", "container command (for example /bin/ls)")
	var commandArgs stringList
	fs.Var(&commandArgs, "arg", "command argument (repeatable)")
	dryRun := fs.Bool("dry-run", false, "print the plan without executing a process")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	positionals := fs.Args()
	if len(positionals) == 0 {
		return errors.New("usage: ctr exec <id> --cmd /bin/ls [--arg ARG ...]")
	}
	id := positionals[0]
	cmd := make([]string, 0, 1+len(commandArgs)+len(positionals)-1)
	if *command != "" {
		cmd = append(cmd, *command)
	}
	cmd = append(cmd, commandArgs...)
	cmd = append(cmd, positionals[1:]...)
	return ctruntime.Exec(ctx, id, cmd, *dryRun)
}

func runStop(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dryRun := fs.Bool("dry-run", false, "print the signal plan without sending it")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 {
		return errors.New("usage: ctr stop <id> [--dry-run]")
	}
	return ctruntime.Stop(ctx, fs.Args()[0], *dryRun)
}

func runRemove(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dryRun := fs.Bool("dry-run", false, "print the cleanup plan without changing system state")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 {
		return errors.New("usage: ctr remove <id> [--dry-run]")
	}
	return ctruntime.Remove(ctx, fs.Args()[0], *dryRun)
}

func runList(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 0 {
		return errors.New("usage: ctr list")
	}
	if err := ctruntime.RequireRoot(); err != nil {
		return err
	}
	states, err := ctruntime.List(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("%-24s %-10s %-8s %-24s %s\n", "ID", "STATUS", "PID", "CREATED", "ROOTFS")
	for _, state := range states {
		pid := "-"
		if state.PID != 0 {
			pid = fmt.Sprint(state.PID)
		}
		fmt.Printf("%-24s %-10s %-8s %-24s %s\n", state.ID, state.Status, pid, state.CreatedAt.Format("2006-01-02T15:04:05Z"), state.RootFS)
	}
	return nil
}

func runInspect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 {
		return errors.New("usage: ctr inspect <id>")
	}
	if err := ctruntime.RequireRoot(); err != nil {
		return err
	}
	inspection, err := ctruntime.Inspect(ctx, fs.Args()[0])
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(inspection)
}

func runImage(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: ctr image <pull|build|inspect> ...")
	}
	switch args[0] {
	case "pull":
		return runImagePull(ctx, args[1:])
	case "build":
		return runImageBuild(ctx, args[1:])
	case "inspect":
		return runImageInspect(ctx, args[1:])
	default:
		return fmt.Errorf("unknown image command %q", args[0])
	}
}

func runImagePull(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image pull", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dryRun := fs.Bool("dry-run", false, "print the download plan without downloading")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 2 {
		return errors.New("usage: ctr image pull <name> <url> [--dry-run]")
	}
	if *dryRun {
		fmt.Printf("DRY RUN: download image %q from %s into %s\n", fs.Args()[0], fs.Args()[1], ctrimage.StoreRoot())
		return nil
	}
	if err := ctruntime.RequireRoot(); err != nil {
		return err
	}
	return ctrimage.Pull(ctx, fs.Args()[0], fs.Args()[1])
}

func runImageBuild(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image build", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dockerfile := fs.String("file", "Dockerfile", "Dockerfile-like build description")
	contextDir := fs.String("context", ".", "build context directory")
	base := fs.String("base", "", "optional local base image")
	dryRun := fs.Bool("dry-run", false, "print the build plan without executing it")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 {
		return errors.New("usage: ctr image build <name> --file Dockerfile --context . [--base image]")
	}
	if *dryRun {
		fmt.Printf("DRY RUN: build image %q from %s (context %s, base %q)\n", fs.Args()[0], *dockerfile, *contextDir, *base)
		return nil
	}
	if err := ctruntime.RequireRoot(); err != nil {
		return err
	}
	return ctrimage.Build(ctx, fs.Args()[0], *dockerfile, *contextDir, *base)
}

func runImageInspect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("image inspect", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if len(fs.Args()) != 1 {
		return errors.New("usage: ctr image inspect <name>")
	}
	if err := ctruntime.RequireRoot(); err != nil {
		return err
	}
	manifest, err := ctrimage.Load(fs.Args()[0])
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(manifest)
}

func parseFlags(fs *flag.FlagSet, args []string) error {
	return fs.Parse(interspersed(fs, args))
}

// interspersed moves positional arguments behind flags so command syntax can
// follow the familiar `ctr create ID --rootfs PATH` form while using only the
// Go standard flag package. Values beginning with '-' remain flag values.
func interspersed(fs *flag.FlagSet, args []string) []string {
	var flags []string
	var positionals []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positionals = append(positionals, arg)
			continue
		}
		flags = append(flags, arg)
		nameAndValue := strings.TrimLeft(arg, "-")
		name, _, hasValue := strings.Cut(nameAndValue, "=")
		if hasValue {
			continue
		}
		item := fs.Lookup(name)
		if item != nil {
			if boolFlag, ok := item.Value.(interface{ IsBoolFlag() bool }); ok && boolFlag.IsBoolFlag() {
				continue
			}
		}
		if i+1 < len(args) {
			i++
			flags = append(flags, args[i])
		}
	}
	return append(flags, positionals...)
}

func printUsage() {
	fmt.Fprintln(os.Stdout, `ctr - minimal Linux container runtime prototype

Usage:
  ctr create <id> --rootfs /path/to/rootfs [--memory 256m] [--cpu 0.5] [--pids 100]
  ctr create <id> --image <local-image>
  ctr start <id> --cmd /bin/sh [--arg ARG ...]
  ctr exec <id> --cmd /bin/ls [--arg ARG ...]
  ctr stop <id>
  ctr remove <id>
  ctr list
  ctr inspect <id>
  ctr image pull <name> <url>
  ctr image build <name> --file Dockerfile --context . [--base image]
  ctr image inspect <name>

All mutating runtime operations require root. --dry-run is available on create,
start, exec, stop, remove, and image pull/build.`)
}
