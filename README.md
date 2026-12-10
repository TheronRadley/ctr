# ctr — a minimal Linux container runtime prototype

`ctr` is a Go learning artifact for the Linux primitives underneath a container:
namespaces, cgroup v2, mount isolation, `pivot_root`, and overlayfs. It is
intentionally small and is **not Docker, an OCI runtime, or a security sandbox**.

## Architecture

```text
┌────────────────────────── ctr CLI ───────────────────────────┐
│ create → saved spec/state    start → init helper → execve()  │
│ exec   → setns helper → child   stop → TERM / KILL           │
└───────────────┬───────────────────────────────┬───────────────┘
                │                               │
       clone(2) namespace flags          cgroup v2 files
       unshare(2) mount namespace        memory/cpu/pids limits
       setns(2) for exec                 /sys/fs/cgroup/<id>
                │                               │
                └──────────────┬────────────────┘
                               │
                 private mount namespace
                 ├── overlayfs rootfs (optional image)
                 ├── pivot_root → container root
                 ├── proc / sysfs / minimal tmpfs /dev
                 └── process enters the configured rootfs

State: /var/run/ctr/<id>.json       Images: /var/lib/ctr/images/<name>
```

The init process is started through Go's `os/exec` Linux `SysProcAttr.Cloneflags`
path, which invokes `clone(2)` using Go's safe fork/exec machinery. Current
`golang.org/x/sys/unix` releases do not expose a direct `unix.Clone` wrapper;
calling raw `clone(2)` and returning into a multithreaded Go runtime is unsafe.
`unix.Unshare` creates the mount namespace in the init helper, and `unix.Setns`
joins namespaces for `exec`.

## Prerequisites

- Linux with cgroup v2 mounted as a unified hierarchy (Ubuntu 22.04+ is the
  target).
- **Root is required** for container lifecycle operations, namespace creation,
  mounts, cgroups, and image builds. This prototype does not create a user
  namespace or remap root.
- Go 1.22 or newer.
- `debootstrap` only when creating the example Ubuntu rootfs.
- Kernel support for PID, mount, UTS, IPC, and network namespaces, cgroup v2,
  and overlayfs. The host must expose the `memory`, `cpu`, and/or `pids`
  controllers requested by a spec. Some systemd installations require a
  delegated cgroup subtree before `ctr` can enable controllers.

Check cgroup v2 with:

```bash
stat -fc %T /sys/fs/cgroup   # should print cgroup2fs
cat /sys/fs/cgroup/cgroup.controllers
```

## Build and test

```bash
make build
make test
# or directly:
go build -o ctr .
go test ./...
```

Build the sample Ubuntu rootfs (the script must run as root):

```bash
sudo apt-get install debootstrap
sudo make rootfs
# The default output is ./rootfs/ubuntu; optional arguments: ROOTFS [SUITE [MIRROR]]
sudo ./scripts/make-rootfs.sh ./rootfs/ubuntu jammy
```

`make clean` removes only the compiled `ctr` binary and coverage output; it does
not delete a rootfs, image store, container state, or cgroups.

## Usage

### Create and start a container

```bash
sudo ./ctr create demo \
  --rootfs ./rootfs/ubuntu \
  --memory 256m \
  --memory-high 220m \
  --cpu 0.5 \
  --pids 100 \
  --hostname demo-host

sudo ./ctr start demo --cmd /bin/sh
```

`create` prepares the cgroup and persists state; it does not launch a process.
`start` launches the init helper and returns after it is attached to the cgroup.
The child inherits stdin/stdout/stderr; there is no pseudo-terminal allocator.
Use arguments as separate repeatable flags when needed:

```bash
sudo ./ctr start demo --cmd /bin/sh --arg -c --arg 'echo hello; sleep 60'
sudo ./ctr exec demo --cmd /bin/ls --arg -la --arg /
sudo ./ctr stop demo
sudo ./ctr remove demo
```

`--cpu 0.5` becomes `cpu.max = "50000 100000"`. You can also pass the kernel
format directly, for example `--cpu '50000 100000'`. Memory suffixes are binary
(`128m` = 128 MiB); `memory.max` and `memory.high` are written in bytes.

### Use a JSON spec

`examples/hello.json` is a complete sample. The spec can be passed to create:

```bash
sudo ./ctr create hello --spec examples/hello.json
sudo ./ctr start hello
sudo ./ctr inspect hello
sudo ./ctr stop hello
sudo ./ctr remove hello
```

An omitted `namespaces` field uses all five namespaces; an explicit empty array
disables all of them. Rootfs operations require the mount namespace, so `ctr`
rejects a spec that disables it. The simplified schema is:

```json
{
  "id": "my-container",
  "rootfs": "/path/to/rootfs",
  "cmd": ["/bin/sh", "-c", "echo hello"],
  "hostname": "my-host",
  "env": ["PATH=/usr/bin:/bin"],
  "namespaces": ["pid", "mount", "uts", "ipc", "network"],
  "resources": {
    "memory_max": "256MiB",
    "memory_high": "220MiB",
    "cpu_max": "50000 100000",
    "pids_max": 100
  }
}
```

### Inspect and list

```bash
sudo ./ctr list
sudo ./ctr inspect demo
```

`inspect` reports the saved spec, live status, `memory.current`, and `cpu.stat`
when the host exposes those controller files.

### Dry run

Dry runs do not perform privileged syscalls or create lock/state files. The
`create` and image pull/build plans can be printed without root; lifecycle dry
runs read the existing root-owned state file, so use root if that file is not
readable by your account:

```bash
./ctr create demo --rootfs ./rootfs/ubuntu --memory 128m --cpu 0.5 --dry-run
sudo ./ctr start demo --cmd /bin/sh --dry-run
```

### Images and overlayfs

`image pull` downloads a `.tar` or `.tar.gz` rootfs layer into the local image
store. `image build` supports a small Dockerfile-like format with optional
`FROM`, plus `COPY` and `RUN`:

```bash
sudo ./ctr image pull ubuntu-base https://example.invalid/ubuntu-rootfs.tar.gz
cat > Dockerfile <<'EOF'
FROM ubuntu-base
COPY hello.sh /usr/local/bin/hello
RUN chmod +x /usr/local/bin/hello
EOF
sudo ./ctr image build hello-image --file Dockerfile --context .
sudo ./ctr create image-demo --image hello-image --hostname image-demo
sudo ./ctr start image-demo --cmd /usr/local/bin/hello
```

The builder mounts overlayfs, applies its instructions in the merged tree, and
stores a flattened read-only snapshot. Each container created with `--image`
gets its own writable upperdir and workdir under `/var/lib/ctr/containers/`;
`remove` detaches and deletes that per-container overlay. `RUN` uses a chrooted
host shell and is **not safe for untrusted build instructions**. The tar
extractor rejects path traversal, symlink-parent writes, and special device
entries; it is a small prototype rather than a production OCI layer unpacker.

## How the pieces map to Linux

| Component | Implementation | Kernel mechanism |
|---|---|---|
| Namespace setup | `namespace/namespace.go` | `clone(2)` flags for PID, UTS, IPC and network; `unshare(2)` for mount isolation; `setns(2)` for exec |
| Resource controls | `cgroup/cgroup.go` | cgroup v2 `memory.max`, `memory.high`, `cpu.max`, `pids.max`, `memory.current`, `cpu.stat`, and `cgroup.procs` |
| Root filesystem | `rootfs/rootfs.go` | private mount tree, `pivot_root(2)` with `chroot(2)` fallback, proc, read-only sysfs, minimal tmpfs `/dev` |
| Image layers | `image/image.go` | kernel overlayfs `lowerdir`, `upperdir`, and `workdir`; tar layer extraction |
| Lifecycle | `runtime/*.go` | process launch/exec, PID identity checks, `pidfd` when available, signals, and state JSON |
| Container spec | `config/config.go` | validation of a compact OCI-inspired JSON shape |

## Safety and prototype limits

- Run only on a disposable host or VM. This program runs with host root
  privileges and does not configure user namespaces, capability dropping,
  seccomp, an LSM profile, device cgroup policy, a veth pair, DNS, or a network
  bridge. A new network namespace has no configured external connectivity.
- `pivot_root` is preferred. If it fails, the prototype falls back to `chroot`,
  which is not an equivalent isolation boundary.
- The minimal `/dev` is a fresh tmpfs with `null`, `zero`, `random`, `urandom`,
  and `tty` device nodes. `/proc` is mounted inside the new PID namespace and
  `/sys` is mounted read-only; host `/dev` and `/sys` trees are not exposed as
  broad bind mounts.
- A cgroup controller must be available and delegated by the host. If writing
  `cgroup.subtree_control` fails, configure a delegated subtree with systemd
  or the host's cgroup manager; `ctr` will report the kernel error rather than
  silently skipping the requested limit.
- Container IDs and image names are restricted to safe path characters. State
  defaults to `/var/run/ctr`; `CTR_STATE_DIR`, `CTR_IMAGE_DIR`, and
  `CTR_CONTAINER_DIR` may be set for isolated development/test installations.

This is an educational runtime, not a replacement for `runc`, `crun`, or a
production container manager.
