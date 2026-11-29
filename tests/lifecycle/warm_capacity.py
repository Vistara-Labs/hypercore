"""Run concurrent prestarted-guest checkouts and timed churn on a KVM host."""
import argparse
import csv
import hashlib
import json
import math
import os
from pathlib import Path
import signal
import statistics
import subprocess
import sys
import threading
import time
import tomllib
import uuid
from concurrent.futures import ThreadPoolExecutor, as_completed

from devmapper_capacity import query_thinpool, require_capacity
from storage_capacity import query_filesystem, require_filesystem_capacity
from startup import CLI, first_marker


CSV_FIELDS = ("hardware", "capacity", "concurrency", "trial", "phase", "guest_id",
              "latency_ms", "refilled_guests", "refill_seconds", "ready_count", "error",
              "refill_failures", "unique_guests", "checkout_count", "checkout_p50_ms",
              "checkout_p99_ms", "error_count", "last_refill_error", "churn_seconds_requested",
              "churn_seconds_actual", "devmapper_total_bytes", "devmapper_free_bytes",
              "devmapper_required_bytes", "filesystem_total_bytes", "filesystem_free_bytes",
              "filesystem_required_bytes")


def append_csv(path, hardware, capacity, concurrency, trial, row):
    """Append and flush one observation so an interrupted run retains its raw data."""
    with path.open("a", newline="") as output:
        writer = csv.DictWriter(output, fieldnames=CSV_FIELDS)
        writer.writerow({"hardware": hardware, "capacity": capacity,
                         "concurrency": concurrency, "trial": trial, **row})
        output.flush()
        os.fsync(output.fileno())


def initialize_csv(path):
    """Create the raw-data file and persist its column names before the run."""
    with path.open("x", newline="") as output:
        csv.DictWriter(output, fieldnames=CSV_FIELDS).writeheader()
        output.flush()
        os.fsync(output.fileno())


def invoke(*args, data=None, timeout=10):
    return subprocess.run([CLI, "warm", *args], input=data, capture_output=True, timeout=timeout)


def status(pool):
    result = invoke("status", "--pool", pool)
    if result.returncode:
        raise RuntimeError("warm-pool status unavailable")
    return json.loads(result.stdout)


def wait_ready(pool, supervisor, needed, timeout=900):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if supervisor.poll() is not None:
            raise RuntimeError("warm supervisor exited while preparing capacity")
        try:
            current = status(pool)
        except RuntimeError:
            # The supervisor creates its control socket after parsing config and
            # acquiring the pool lock. Treat that short startup window as not ready.
            time.sleep(0.2)
            continue
        if current["ready"] >= needed:
            return current
        time.sleep(0.2)
    raise TimeoutError(f"pool did not reach {needed} ready guests")


def checkout(pool, unique, lock, phase):
    began = time.monotonic_ns()
    lease_raw = None
    guest = ""
    error = ""
    try:
        result = invoke("acquire", "--pool", pool)
        if result.returncode:
            raise RuntimeError("lease acquisition failed: " + result.stderr.decode(errors="replace")[:300])
        lease_raw = result.stdout
        lease = json.loads(lease_raw)
        guest = str(uuid.UUID(lease["id"]))
        with lock:
            if guest in unique:
                raise RuntimeError("guest identity was reused")
            unique.add(guest)
        ready = first_marker(guest, lease["namespace"])
        row = {"phase": phase, "guest_id": guest, "latency_ms": (ready - began) / 1e6,
               "error": ""}
    except Exception as exc:
        error = type(exc).__name__ + ": " + str(exc)
        row = {"phase": phase, "guest_id": guest, "latency_ms": "", "error": error}
    finally:
        if lease_raw is not None:
            released = invoke("release", "--pool", pool, data=lease_raw)
            if released.returncode:
                row["error"] = (row["error"] + "; " if row["error"] else "") + "lease release failed"
    return row


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hac", required=True, type=Path)
    parser.add_argument("--drive-bytes", required=True, type=int)
    parser.add_argument("--capacity", required=True, type=int, choices=(1, 5, 10, 20, 50, 100))
    parser.add_argument("--concurrency", required=True, type=int, choices=(1, 10, 50))
    parser.add_argument("--churn-seconds", type=int, default=300)
    parser.add_argument("--environment", required=True)
    parser.add_argument("--kernel-sha256", required=True)
    parser.add_argument("--rootfs-sha256", required=True)
    parser.add_argument("--agent-revision", required=True)
    parser.add_argument("--output", required=True, type=Path)
    args = parser.parse_args()
    if os.geteuid() or not Path("/dev/kvm").is_char_device():
        parser.error("requires root on a Linux KVM host")
    if args.concurrency > args.capacity:
        parser.error("concurrency cannot exceed pool capacity")
    cfg = tomllib.loads(args.hac.read_text())["hardware"]
    for key, expected in (("kernel", args.kernel_sha256), ("drive", args.rootfs_sha256)):
        with open(cfg[key], "rb") as image:
            if hashlib.file_digest(image, "sha256").hexdigest() != expected:
                parser.error(f"{key} checksum mismatch")
    try:
        pool_info = query_thinpool()
        thinpool_required = require_capacity(pool_info, args.capacity, args.drive_bytes)
        filesystem_info = query_filesystem()
        filesystem_required = require_filesystem_capacity(
            filesystem_info, args.capacity, args.drive_bytes, int(cfg["memory"]))
    except (OSError, subprocess.SubprocessError, ValueError) as exc:
        parser.error(str(exc))

    pool = "capacity-" + uuid.uuid4().hex[:20]
    unique, lock, rows = set(), threading.Lock(), []
    args.output.parent.mkdir(parents=True, exist_ok=True)
    if args.output.exists():
        parser.error("output file already exists")
    initialize_csv(args.output)
    trial = 0

    def record(row):
        nonlocal trial
        trial += 1
        rows.append(row)
        append_csv(args.output, args.environment, args.capacity, args.concurrency, trial, row)

    summary_written = False
    churn_seconds_actual = 0.0
    supervisor = subprocess.Popen([CLI, "warm", "serve", "--pool", pool, "--capacity", str(args.capacity),
                                   "--drive-bytes", str(args.drive_bytes), "--hac", str(args.hac)])
    try:
        fill_started = time.monotonic()
        initial = wait_ready(pool, supervisor, args.capacity)
        record({"phase": "initial-fill", "guest_id": "", "latency_ms": "", "error": "",
                "refill_seconds": round(time.monotonic() - fill_started, 6),
                "refilled_guests": initial["ready"], "ready_count": initial["ready"],
                "devmapper_total_bytes": pool_info["total_bytes"],
                "devmapper_free_bytes": pool_info["free_bytes"],
                "devmapper_required_bytes": thinpool_required,
                "filesystem_total_bytes": filesystem_info["total_bytes"],
                "filesystem_free_bytes": filesystem_info["free_bytes"],
                "filesystem_required_bytes": filesystem_required})
        waves = max(1, args.capacity // args.concurrency)
        with ThreadPoolExecutor(max_workers=args.concurrency) as workers:
            for wave in range(waves):
                futures = [workers.submit(checkout, pool, unique, lock, f"wave-{wave + 1}")
                           for _ in range(args.concurrency)]
                for future in as_completed(futures):
                    record(future.result())
                refill_started = time.monotonic()
                refilled = wait_ready(pool, supervisor, args.capacity)
                record({"phase": "refill", "guest_id": "", "latency_ms": "", "error": "",
                        "refill_seconds": round(time.monotonic() - refill_started, 6),
                        "refilled_guests": len(futures), "ready_count": refilled["ready"]})

            churn_started = time.monotonic()
            deadline = churn_started + args.churn_seconds
            while time.monotonic() < deadline:
                futures = [workers.submit(checkout, pool, unique, lock, "five-minute-churn")
                           for _ in range(min(args.concurrency, args.capacity))]
                for future in as_completed(futures):
                    record(future.result())
                refill_started = time.monotonic()
                refilled = wait_ready(pool, supervisor, args.capacity, timeout=900)
                record({"phase": "churn-refill", "guest_id": "", "latency_ms": "", "error": "",
                        "refill_seconds": round(time.monotonic() - refill_started, 6),
                        "refilled_guests": len(futures), "ready_count": refilled["ready"]})
            churn_seconds_actual = time.monotonic() - churn_started
            record({"phase": "churn-complete", "churn_seconds_requested": args.churn_seconds,
                    "churn_seconds_actual": round(churn_seconds_actual, 3), "error": ""})
        final = status(pool)
        checkout_ms = sorted(float(row["latency_ms"]) for row in rows if row.get("latency_ms"))
        error_count = sum(bool(row.get("error")) for row in rows) + int(final["refill_failures"])
        p50 = statistics.median(checkout_ms) if checkout_ms else ""
        p99 = checkout_ms[math.ceil(len(checkout_ms) * .99) - 1] if checkout_ms else ""
        record({"phase": "summary", "refill_failures": final["refill_failures"],
                "last_refill_error": final.get("last_refill_error", ""),
                "unique_guests": len(unique), "checkout_count": len(checkout_ms),
                "checkout_p50_ms": p50, "checkout_p99_ms": p99, "error_count": error_count,
                "ready_count": final["ready"], "churn_seconds_requested": args.churn_seconds,
                "churn_seconds_actual": round(churn_seconds_actual, 3)})
        summary_written = True
        if not checkout_ms:
            raise RuntimeError("run completed without a successful checkout sample")
        if args.capacity == 100 and "bare metal" in args.environment.casefold():
            if p50 > 50 or p99 > 100:
                raise RuntimeError("100-guest bare-metal checkout target failed: require p50 <= 50 ms and p99 <= 100 ms")
        if final["refill_failures"]:
            raise RuntimeError("refill failure recorded; inspect retained CSV")
        if any(row.get("error") for row in rows):
            raise RuntimeError("one or more checkout rows failed; inspect retained CSV")
        checkout_rows = [row for row in rows if row.get("latency_ms")]
        checkout_ms = sorted(float(row["latency_ms"]) for row in checkout_rows)
        refill_rates = [row["refilled_guests"] / row["refill_seconds"] for row in rows
                        if row.get("refill_seconds", 0) > 0]
        if len(unique) != len(checkout_rows):
            raise RuntimeError("checkout count and unique guest count differ")
        print(json.dumps({"capacity": args.capacity, "concurrency": args.concurrency,
            "unique_guests": len(unique), "checkouts": len(checkout_rows), "refill_failures": final["refill_failures"],
            "initial_ready": initial["ready"], "final_ready": final["ready"],
            "checkout_p50_ms": statistics.median(checkout_ms),
            "checkout_p99_ms": checkout_ms[math.ceil(len(checkout_ms) * .99) - 1],
            "refill_guests_per_second": refill_rates,
            "csv": str(args.output)}))
    finally:
        if not summary_written:
            try:
                final = status(pool)
            except (OSError, RuntimeError, ValueError, subprocess.SubprocessError):
                final = {}
            checkout_ms = sorted(float(row["latency_ms"]) for row in rows if row.get("latency_ms"))
            error_count = sum(bool(row.get("error")) for row in rows) + int(final.get("refill_failures", 0))
            p50 = statistics.median(checkout_ms) if checkout_ms else ""
            p99 = checkout_ms[math.ceil(len(checkout_ms) * .99) - 1] if checkout_ms else ""
            record({"phase": "summary", "refill_failures": final.get("refill_failures", ""),
                    "unique_guests": len(unique), "checkout_count": len(checkout_ms),
                    "checkout_p50_ms": p50, "checkout_p99_ms": p99, "error_count": error_count,
                    "ready_count": final.get("ready", ""),
                    "churn_seconds_requested": args.churn_seconds,
                    "churn_seconds_actual": round(churn_seconds_actual, 3)})
        if supervisor.poll() is None:
            supervisor.send_signal(signal.SIGTERM)
            try:
                rc = supervisor.wait(timeout=(args.capacity + 1) * 45)
            except subprocess.TimeoutExpired:
                supervisor.kill()
                raise RuntimeError("warm supervisor failed to drain its owned guests")
            if rc:
                raise RuntimeError(f"warm supervisor exited {rc}, cleanup needs inspection")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, TimeoutError) as exc:
        sys.exit(str(exc))
