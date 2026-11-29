"""Recover a crashed capacity-one supervisor, expire a lease, and verify teardown."""
import argparse
import json
import os
from pathlib import Path
import signal
import subprocess
import uuid

from warm import CLI, await_guest, first_marker, invoke


def acquire(pool):
    result = invoke("acquire", "--pool", pool)
    if result.returncode:
        raise RuntimeError("ready pool failed checkout")
    return json.loads(result.stdout)


def inventory(namespace):
    result = subprocess.run([CLI, "list", "--containerd-ns", namespace], capture_output=True, timeout=10)
    if result.returncode:
        raise RuntimeError("could not inspect owned namespace")
    return result.stdout + result.stderr


def verify(args):
    pool = "check-" + uuid.uuid4().hex
    server = [CLI, "warm", "serve", "--pool", pool, "--capacity", "1", "--lease-ttl", "4s",
              "--drive-bytes", str(args.drive_bytes), "--hac", str(args.hac)]
    with subprocess.Popen(server) as original:
        try:
            await_guest(pool, original)
            stale = acquire(pool)
            if not invoke("acquire", "--pool", pool).returncode:
                raise RuntimeError("one guest was checked out twice")
        finally:
            # Simulate abrupt loss while an outstanding tenant lease exists.
            original.kill()
            original.wait(timeout=10)
    with subprocess.Popen(server) as recovered:
        try:
            await_guest(pool, recovered)
            lease = acquire(pool)
            if stale["namespace"] != lease["namespace"] or stale["id"] == lease["id"]:
                raise RuntimeError("restart did not replace the outstanding lease")
            if stale["id"].encode() in inventory(lease["namespace"]):
                raise RuntimeError("previously leased guest survived namespace recovery")
            first_marker(lease["id"], lease["namespace"])
            if not invoke("release", "--pool", pool, data=json.dumps(stale).encode()).returncode:
                raise RuntimeError("previous incarnation accepted stale lease")
            # No release. The supervisor must retire this guest on expiry and
            # replenish the same capacity-one pool before another checkout.
            await_guest(pool, recovered)
            last = acquire(pool)
            if last["id"] in (stale["id"], lease["id"]) or lease["id"].encode() in inventory(last["namespace"]):
                raise RuntimeError("expired guest survived or was recycled")
            if invoke("release", "--pool", pool, data=json.dumps(last).encode()).returncode:
                raise RuntimeError("fresh lease failed release")
        finally:
            recovered.send_signal(signal.SIGTERM)
            if recovered.wait(timeout=120):
                raise RuntimeError("could not drain recovered supervisor")
    if inventory(stale["namespace"]).strip():
        raise RuntimeError("owned namespace still contains a workload")
    return {"crash_recovered": True, "empty_rejected": True, "expired_guest_replaced": True,
            "stale_lease_rejected": True, "drained": True}


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hac", type=Path, required=True)
    parser.add_argument("--drive-bytes", type=int, required=True)
    args = parser.parse_args()
    if os.geteuid() or not Path("/dev/kvm").is_char_device():
        parser.error("requires root on the dedicated KVM host")
    print(json.dumps(verify(args)))
