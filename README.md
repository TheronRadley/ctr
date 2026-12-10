# CTR

A minimal container runtime written in Go. Built from scratch using raw Linux
syscalls: namespaces, cgroups v2, overlayfs, and pivot_root, just the kernel.

---

## Requirements

| Dependency   | Notes                          |
|--------------|--------------------------------|
| Linux        | Ubuntu 22.04+ (cgroup v2)      |
| Root         | Required for all operations    |
| Go           | 1.22+                          |
| debootstrap  | Only needed for `make rootfs`  |

## Build

```bash
make build   
