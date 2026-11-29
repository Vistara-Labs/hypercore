#!/usr/bin/env bash

set -Eeuo pipefail

if [[ $# -ne 7 ]]; then
	echo "Usage: sudo $0 HAC DRIVE_BYTES ENVIRONMENT KERNEL_SHA256 ROOTFS_SHA256 AGENT_REVISION OUTPUT_DIR" >&2
	exit 2
fi
if (( EUID != 0 )); then
	echo "Run this script as root (normally with sudo)" >&2
	exit 2
fi
if [[ ! -c /dev/kvm ]]; then
	echo "KVM is unavailable at /dev/kvm" >&2
	exit 77
fi
for dependency in go make python3 pgrep dmsetup; do
	if ! command -v "$dependency" >/dev/null 2>&1; then
		echo "Required host dependency is missing: $dependency" >&2
		exit 2
	fi
done
for dependency in containerd firecracker runc host-local ptp firewall tc-redirect-tap; do
	if [[ ! -x "/opt/hypercore/bin/$dependency" ]]; then
		echo "Install the pinned Hypercore host dependency at /opt/hypercore/bin/$dependency first" >&2
		exit 2
	fi
done

script_dir=$(cd -- "$(dirname -- "$0")" && pwd)
repo_dir=$(cd -- "$script_dir/.." && pwd)
state_root=/var/lib/hypercore
socket="$state_root/containerd.sock"
pool_name=hypercore-dev-thinpool
log_file="/tmp/hypercore-ax41-containerd-${BASHPID}.log"

if [[ -S "$socket" ]] || pgrep -x containerd >/dev/null 2>&1; then
	echo "containerd is already running; stop it before using this clean-host runner" >&2
	exit 2
fi
if pgrep -x containerd-shim-hypercore-example >/dev/null 2>&1; then
	echo "Hypercore guest shims are still running; clean them up before using this runner" >&2
	exit 2
fi
if dmsetup info "$pool_name" >/dev/null 2>&1; then
	echo "device-mapper pool $pool_name is already active; inspect it before running this clean-host runner" >&2
	exit 2
fi

make -C "$repo_dir" build
install -m 0755 "$repo_dir/bin/containerd-shim-hypercore-example" \
	/opt/hypercore/bin/containerd-shim-hypercore-example

export HYPERCORE_DEVMAPPER_DATA_BYTES="${HYPERCORE_DEVMAPPER_DATA_BYTES:-85899345920}"
"$repo_dir/scripts/containerd.sh" >"$log_file" 2>&1 &
containerd_pid=$!

cleanup() {
	if kill -0 "$containerd_pid" 2>/dev/null; then
		kill -TERM "$containerd_pid" 2>/dev/null || true
	fi
	wait "$containerd_pid" 2>/dev/null || true
}
trap cleanup EXIT

ready=false
for _ in $(seq 1 60); do
	if [[ -S "$socket" ]] && dmsetup info "$pool_name" >/dev/null 2>&1; then
		ready=true
		break
	fi
	if ! kill -0 "$containerd_pid" 2>/dev/null; then
		cat "$log_file" >&2
		echo "containerd exited before becoming ready; log: $log_file" >&2
		exit 1
	fi
	sleep 1
done
if [[ "$ready" != true ]]; then
	cat "$log_file" >&2
	echo "containerd did not become ready within 60 seconds; log: $log_file" >&2
	exit 1
fi

"$repo_dir/tests/lifecycle/run_warm_capacity_matrix.sh" "$@"
