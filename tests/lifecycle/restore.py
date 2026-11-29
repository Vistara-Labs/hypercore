"""Measure single-use Hypercore restore through the normal CLI and guest attach."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import statistics
import subprocess
import time
import tomllib

from startup import CLI, NETNS, STATE, VM_ID, first_marker, stamp


def invoke(args, timeout):
    return subprocess.run([CLI, *args], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)


def trial(args, row):
    mounts = set(NETNS.glob("*"))
    start_prep = time.monotonic_ns()
    prepared = invoke(["snapshot", "prepare", "--pool", args.pool, "--count", "1",
                       "--hac", str(args.hac), "--drive-bytes", str(args.drive_bytes)], 120)
    if prepared.returncode:
        raise RuntimeError(prepared.stdout.decode(errors="replace"))
    row["prepare_ns"] = time.monotonic_ns() - start_prep
    start = time.monotonic_ns()
    spawned = invoke(["spawn", "--provider", "firecracker", "--restore-pool", args.pool,
                      "--hac", str(args.hac)], 90)
    match = re.search(VM_ID, spawned.stdout)
    if spawned.returncode or not match:
        raise RuntimeError(spawned.stdout.decode(errors="replace"))
    task = match[1].decode()
    try:
        end = first_marker(task)
        row["first_marker_ns"] = end - start
        stamps = [p for p in STATE.glob("*/snapshot-load-begin") if stamp(p)[0] == task]
        if len(stamps) != 1:
            raise RuntimeError("missing unique snapshot load evidence for this guest")
        prev = start
        for name in ("snapshot-load-begin", "snapshot-loaded", "snapshot-resumed", "agent-connected"):
            owner, when = stamp(stamps[0].with_name(name))
            if owner != task or not prev <= when <= end:
                raise RuntimeError("invalid phase record: " + name)
            row[name + "_ns"] = when - start
            prev = when
    finally:
        stopped = invoke(["stop", task], 45)
        if stopped.returncode not in (0, 137, 143) or not any(msg in stopped.stdout for msg in (b"released networkless namespace", b"released CNI network resources")):
            raise RuntimeError("restore teardown: " + stopped.stdout.decode(errors="replace"))
    if set(NETNS.glob("*")) != mounts:
        raise RuntimeError("network namespaces changed after restore and teardown")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--pool", required=True, help="a dedicated empty development pool")
    parser.add_argument("--hac", type=Path, default=Path("hac.toml"))
    parser.add_argument("--drive-bytes", type=int, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--kernel-sha256", required=True)
    parser.add_argument("--rootfs-sha256", required=True)
    parser.add_argument("--agent-revision", required=True)
    parser.add_argument("--environment", required=True)
    parser.add_argument("--count", type=int, choices=range(1, 21), default=20)
    args = parser.parse_args()
    if os.geteuid() or not Path("/dev/kvm").is_char_device():
        parser.error("requires root on a dedicated Linux KVM host")
    cfg = tomllib.loads(args.hac.read_text())["hardware"]
    if not re.fullmatch(r".+@sha256:[0-9a-f]{64}", cfg["ref"]):
        parser.error("workload must be digest pinned")
    for k, expected in (("kernel", args.kernel_sha256), ("drive", args.rootfs_sha256)):
        with open(cfg[k], "rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() != expected:
                parser.error(k + " digest mismatch")
    with args.output.open("x") as out:
        def record(obj):
            print(json.dumps(obj), file=out, flush=True)
        record(dict(environment=args.environment, kernel=args.kernel_sha256, rootfs=args.rootfs_sha256,
                    agent_revision=args.agent_revision, workload=cfg["ref"], vcpu=cfg["cores"],
                    memory_mib=cfg["memory"], drive_bytes=args.drive_bytes, mode="single-use restore"))
        totals = []
        for i in range(args.count):
            row = {"trial": i + 1}
            try:
                trial(args, row)
                totals.append(row["first_marker_ns"])
            except BaseException as exc:
                row["error"] = str(exc)
                raise
            finally:
                record(row)
        import math
        record(dict(completed=len(totals), median_first_marker_ns=statistics.median(totals),
                    p95_first_marker_ns=sorted(totals)[math.ceil(0.95*len(totals))-1]))


if __name__ == "__main__":
    main()
