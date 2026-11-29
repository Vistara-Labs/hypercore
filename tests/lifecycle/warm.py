"""Measure a prestarted-guest checkout through a new command, excluding standby refill."""
import argparse
import hashlib
import json
import math
import os
from pathlib import Path
import re
import signal
import statistics
import subprocess
import time
import tomllib
import uuid

from startup import CLI, first_marker


def invoke(*args, data=None):
    return subprocess.run([CLI, "warm", *args], input=data, capture_output=True, timeout=10)


def await_guest(pool, supervisor, row=None):
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        if supervisor.poll() is not None:
            raise RuntimeError("warm supervisor stopped before a guest was ready")
        status = invoke("status", "--pool", pool)
        if status.returncode == 0:
            inventory = json.loads(status.stdout)
            if row is not None:
                row["cumulative_refill_failures"] = inventory["refill_failures"]
            if inventory["ready"] == 1:
                return
        time.sleep(0.1)
    raise RuntimeError("no prestarted guest became ready before the deadline")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hac", type=Path, required=True)
    parser.add_argument("--drive-bytes", type=int, required=True)
    parser.add_argument("--count", type=int, choices=range(1, 21), default=20)
    parser.add_argument("--environment", required=True)
    parser.add_argument("--kernel-sha256", required=True)
    parser.add_argument("--rootfs-sha256", required=True)
    parser.add_argument("--agent-revision", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if os.geteuid() or not Path("/dev/kvm").is_char_device():
        parser.error("requires a dedicated Linux KVM test host and root")
    cfg = tomllib.loads(args.hac.read_text())["hardware"]
    if not re.fullmatch(r".+@sha256:[0-9a-f]{64}", cfg["ref"]):
        parser.error("pin workload image by digest")
    if not re.fullmatch(r"[0-9a-f]{12,40}", args.agent_revision):
        parser.error("pin the guest agent revision")
    for key, expected in (("kernel", args.kernel_sha256), ("drive", args.rootfs_sha256)):
        with open(cfg[key], "rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() != expected:
                parser.error("invalid digest for " + key)
    pool = "bench-" + uuid.uuid4().hex
    seen = set()
    times = []
    with args.output.open("x") as out:
        def write(record):
            print(json.dumps(record), file=out, flush=True)

        write(dict(mode="prestarted single-use guest checkout", environment=args.environment,
                   capacity=1, workload=cfg["ref"], memory_mib=cfg["memory"], vcpu=cfg["cores"],
                   kernel_sha256=args.kernel_sha256, rootfs_sha256=args.rootfs_sha256,
                   guest_agent=args.agent_revision, drive_bytes=args.drive_bytes))
        with subprocess.Popen([CLI, "warm", "serve", "--pool", pool, "--capacity", "1",
                               "--drive-bytes", str(args.drive_bytes), "--hac", str(args.hac)]) as supervisor:
            try:
                for attempt in range(1, args.count + 1):
                    row = {"trial": attempt}
                    try:
                        wait_start = time.monotonic_ns()
                        await_guest(pool, supervisor, row)
                        begin = time.monotonic_ns()
                        row["wait_for_refill_and_teardown_ns"] = begin - wait_start
                        result = invoke("acquire", "--pool", pool)
                        checkout = time.monotonic_ns()
                        if result.returncode:
                            raise RuntimeError("ready checkout failed")
                        lease = json.loads(result.stdout)
                        try:
                            task = str(uuid.UUID(lease["id"]))
                            if task in seen:
                                raise RuntimeError("prestarted guest delivered twice")
                            seen.add(task)
                            end = first_marker(task, lease["namespace"])
                            row.update(checkout_ns=checkout-begin, first_marker_ns=end-begin)
                            times.append(end - begin)
                        finally:
                            if invoke("release", "--pool", pool, data=result.stdout).returncode:
                                raise RuntimeError("lease release failed")
                    except BaseException as exc:
                        row["error"] = type(exc).__name__ + ": " + str(exc)
                        raise
                    finally:
                        write(row)
            finally:
                supervisor.send_signal(signal.SIGTERM)
                try:
                    rc = supervisor.wait(timeout=180)
                except subprocess.TimeoutExpired as exc:
                    supervisor.kill()
                    raise RuntimeError("supervisor failed to drain; recover its reserved namespace before retrying") from exc
                if rc:
                    raise RuntimeError("supervisor reported an incomplete cleanup")
        write(dict(completed=len(times), unique_guests=len(seen),
                   median_first_marker_ns=statistics.median(times),
                   p95_first_marker_ns=sorted(times)[math.ceil(len(times)*0.95)-1]))


if __name__ == "__main__":
    main()
