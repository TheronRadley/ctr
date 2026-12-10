#!/usr/bin/env bash
# Build a small Ubuntu root filesystem for the ctr learning runtime.
set -euo pipefail

if [[ "${EUID}" -ne 0 ]]; then
  echo "make-rootfs.sh requires root; run it with sudo." >&2
  exit 1
fi

if ! command -v debootstrap >/dev/null 2>&1; then
  echo "debootstrap is required. Install it with: apt-get install debootstrap" >&2
  exit 1
fi

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
rootfs="${1:-${script_dir}/../rootfs/ubuntu}"
suite="${2:-jammy}"
mirror="${3:-http://archive.ubuntu.com/ubuntu}"
architecture="$(dpkg --print-architecture)"

mkdir -p "${rootfs}"
if [[ -n "$(find "${rootfs}" -mindepth 1 -maxdepth 1 -print -quit)" ]]; then
  echo "Refusing to build into non-empty rootfs directory: ${rootfs}" >&2
  exit 1
fi

echo "Building Ubuntu ${suite} (${architecture}) rootfs in ${rootfs}"
# debootstrap installs only the base system; this runtime mounts /proc, /sys,
# and a minimal /dev when a container is started.
debootstrap --variant=minbase --include=hostname,procps --arch="${architecture}" "${suite}" "${rootfs}" "${mirror}"

echo "Rootfs ready: ${rootfs}"
