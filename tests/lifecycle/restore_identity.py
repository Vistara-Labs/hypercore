"""Untimed identity, private disk, and network checks for two concurrent restored guests."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import time
import uuid

from restore import CLI, NETNS, STATE, VM_ID, invoke

# Use the same attach transport and bounded marker parsing as the isolation suite.
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "isolation"))
from firecracker import command


def failed_stage(output):
    # Keep host paths, registry URLs and guest data out of shareable reports.
    for fragment, stage in (
        (b"guest clock synchronization failed", "bootstrap clock sync"),
        (b"guest workload disk invalidation or ext4 check failed", "bootstrap block cache/ext4 check"),
        (b"dial snapshot guest bootstrap", "bootstrap vsock dial"),
        (b"snapshot guest bootstrap:", "bootstrap handshake"),
        (b"restored guest agent readiness RPC", "restored guest readiness RPC"),
        (b"failed to create task: ttrpc: closed", "guest Create RPC: transport closed"),
        (b"failed to dial vsock connection", "restored vsock dial"),
        (b"failed to create IO Proxy", "host I/O proxy setup"),
        (b"failed to create task:", "guest Create RPC"),
        (b"failed to exec under ns", "Firecracker startup or snapshot load"),
        (b"failed to create new container", "containerd container allocation"),
        (b"failed to start task for container", "containerd task creation/start"),
    ):
        if fragment in output:
            return stage
    return "unclassified CLI error"


@contextlib.contextmanager
def dedicated_pool(name):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{0,63}", name):
        raise ValueError("invalid pool name")
    pool = Path("/var/lib/hypercore/pools") / name
    pool.parent.mkdir(mode=0o700, exist_ok=True)
    pool.mkdir(mode=0o700)  # Exclusive creation prevents accidental reuse.
    mounts = set(NETNS.glob("*"))
    try:
        yield
    finally:
        # Ready slots are unused donors created by this test. A spent slot
        # may still back a running VMM and must remain for runtime cleanup.
        for slot in pool.glob("ready-*"):
            if re.fullmatch(r"ready-[0-9a-f-]{36}", slot.name) and not slot.is_symlink():
                shutil.rmtree(slot)
        states = [f for f in STATE.glob("restore-*/restore-pool")
                  if f.is_file() and f.read_text() == name]
        residual = list(pool.iterdir())
        if residual or states or set(NETNS.glob("*")) != mounts:
            raise RuntimeError(f"restore teardown incomplete: slots={len(residual)}, "
                               f"runtime_dirs={len(states)}, namespace_delta={len(set(NETNS.glob('*')) ^ mounts)}")
        pool.rmdir()


@contextlib.contextmanager
def restored_guest(pool, hac, ordinal):
    result = invoke(["spawn", "--provider", "firecracker", "--restore-pool", pool, "--hac", str(hac)], 90)
    match = re.search(VM_ID, result.stdout)
    if result.returncode or match is None:
        raise RuntimeError(f"restore guest {ordinal} failed at {failed_stage(result.stdout)} (exit {result.returncode})")
    guest_id = str(uuid.UUID(match[1].decode()))
    try:
        with subprocess.Popen([CLI, "attach", guest_id], stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as shell:
            try:
                yield shell
            finally:
                shell.kill()
    finally:
        result = invoke(["stop", guest_id], 45)
        if result.returncode not in (0, 137, 143) or not any(msg in result.stdout for msg in (b"released networkless namespace", b"released CNI network resources")):
            raise RuntimeError(f"guest {ordinal} teardown failed (exit {result.returncode})")


def guest_identity(shell):
    begin = time.time()
    reply = command(shell, """(
        set -eu
        test -e /sys/class/net/lo
        test "$(printf '%s ' /sys/class/net/*)" = '/sys/class/net/lo '
        test -z "$(ip route show default)"
        test -z "$(ip -6 route show default)"
        boot=$(cat /proc/sys/kernel/random/boot_id)
        sample=$(od -An -v -tx1 -N32 /dev/urandom | tr -d '[:space:]')
        machine=""
        if test -s /etc/machine-id; then machine=$(cat /etc/machine-id); fi
        printf '%s\\n%s\\n%s\\n%s\\n' "$boot" "$sample" "$(date +%s)" "${machine:-unset}"
    )""")
    end = time.time()
    boot, sample, wall, machine = reply.splitlines()
    if not re.fullmatch(r"[0-9a-f]{64}", sample):
        raise RuntimeError("guest RNG sample missing")
    wall = int(wall)
    if not begin-5 <= wall <= end+5:
        raise RuntimeError("restored guest wall clock differs from host by more than 5 seconds")
    return str(uuid.UUID(boot)), sample, machine


def validate_pair(first, second):
    identities = []
    for ordinal, shell in enumerate((first, second), 1):
        try:
            identities.append(guest_identity(shell))
        except (RuntimeError, ValueError, OSError) as exc:
            # Attach errors may contain guest output, including identity bytes.
            if str(exc) == "restored guest wall clock differs from host by more than 5 seconds":
                raise RuntimeError(f"guest {ordinal}: {exc}") from None
            raise RuntimeError(f"guest {ordinal}: identity or network read failed") from None
    left, right = identities
    if left[0] == right[0] or left[1] == right[1]:
        raise RuntimeError("separate donors returned duplicate boot IDs or RNG samples")
    if left[2] == right[2] and left[2] != "unset":
        raise RuntimeError("workload image exposed the same machine ID in both guests")
    # Use the workload's root directory rather than a tmpfs. Identical paths
    # must independently retain different bytes while both guests are active.
    path = "/.hypercore-restore-check-" + uuid.uuid4().hex
    marks = (uuid.uuid4().hex, uuid.uuid4().hex)
    for shell, marker in ((first, marks[0]), (second, marks[1])):
        command(shell, f"test ! -e {path} && printf '%s' {marker} > {path} && sync")
    if command(first, f"cat {path}") != marks[0] or command(second, f"cat {path}") != marks[1]:
        raise RuntimeError("workload files were not private to each restored guest")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pool", required=True, help="a new dedicated one-use snapshot pool")
    parser.add_argument("--hac", type=Path, required=True)
    parser.add_argument("--drive-bytes", type=int, required=True)
    parser.add_argument("--hold-seconds", type=int, default=0,
                        help="hold freshly prepared donors before both restores")
    args = parser.parse_args()
    if not 0 <= args.hold_seconds <= 86400:
        parser.error("--hold-seconds must be in [0, 86400]")
    if os.geteuid() or not Path("/dev/kvm").is_char_device():
        parser.error("requires root on a dedicated Linux KVM host")
    with dedicated_pool(args.pool):
        result = invoke(["snapshot", "prepare", "--pool", args.pool, "--count", "2", "--hac", str(args.hac),
                         "--drive-bytes", str(args.drive_bytes)], 240)
        if result.returncode:
            raise RuntimeError("could not prepare two independent donors")
        time.sleep(args.hold_seconds)
        with restored_guest(args.pool, args.hac, 1) as first, restored_guest(args.pool, args.hac, 2) as second:
            validate_pair(first, second)
    print(json.dumps({"result": "pass", "guests": 2, "distinct_boot_ids": True, "distinct_rng_samples": True,
                      "private_workload_files": True, "network_interfaces": ["lo"],
                      "minimum_snapshot_hold_seconds": args.hold_seconds, "wall_clock_tolerance_seconds": 5}))


if __name__ == "__main__":
    main()
