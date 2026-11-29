"""Run twenty real cold starts on a dedicated Linux KVM host."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import select
import statistics
import subprocess
import sys
import time
import tomllib
import uuid

CLI = "./bin/hypercore"
STATE = Path("/run/hypercore/shim")
NETNS = Path("/run/netns")
VM_ID = rb'ID: ([a-f0-9-]{36})'


def stamp(path):
    task_id, value = path.read_text().split()
    return str(uuid.UUID(task_id)), int(value)


def kernel_init_ns(serial):
    # printk timestamps use the guest's clock. Keep this on its own axis.
    match = re.search(rb'\[\s*(\d+)\.(\d{1,9})\]\s+Run /sbin/overlay-init as init process',
                      serial.read_bytes())
    if match is None:
        raise ValueError("guest kernel-to-init marker missing from serial output")
    return int(match[1]) * 1_000_000_000 + int(match[2].ljust(9, b"0"))


def first_marker(task_id, namespace=None):
    token = uuid.uuid4().hex
    marker = ("guest:" + token + "\n").encode()
    args = [CLI, "attach", task_id]
    if namespace:
        args += ["--containerd-ns", namespace]
    with subprocess.Popen(args, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as attach:
        try:
            attach.stdin.write(f"printf 'guest:%s\\n' {token}\n".encode())
            attach.stdin.flush()
            deadline = time.monotonic() + 15
            data = b""
            while time.monotonic() < deadline:
                if not select.select([attach.stdout], [], [], max(0, deadline - time.monotonic()))[0]:
                    break
                chunk = os.read(attach.stdout.fileno(), 4096)
                if not chunk:
                    break
                data += chunk
                if marker in data.splitlines(keepends=True):
                    return time.monotonic_ns()
            raise RuntimeError("guest command marker missing")
        finally:
            attach.kill()


def sample(hac, row):
    previous = set(STATE.glob("*/vmm-started"))
    task_id = None
    begin = time.monotonic_ns()
    with subprocess.Popen([CLI, "spawn", "--provider", "firecracker", "--hac", hac],
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as spawn:
        try:
            deadline = time.monotonic() + 90
            markers = set()
            while time.monotonic() < deadline:
                markers = set(STATE.glob("*/vmm-started")) - previous
                if markers or spawn.poll() is not None:
                    break
                time.sleep(0.005)
            if len(markers) != 1 or spawn.poll() is not None:
                raise RuntimeError("missing unique startup observation during spawn")
            vmm_file = markers.pop()
            # A just-opened observation file can still be empty.
            while not vmm_file.stat().st_size and time.monotonic() < deadline:
                time.sleep(0.001)
            observed_id, vmm = stamp(vmm_file)
            list_start = time.monotonic_ns()
            subprocess.run([CLI, "list"], check=True, stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=15)
            list_done = time.monotonic_ns()
            output = spawn.communicate(timeout=90)[0]
            match = re.search(VM_ID, output)
            if not match or spawn.returncode:
                raise RuntimeError(f"spawn failed (status {spawn.returncode})")
            task_id = str(uuid.UUID(match[1].decode()))
            if task_id != observed_id:
                raise RuntimeError("concurrent host activity invalidated this trial")
            marker = first_marker(task_id)
            ready_id, ready = stamp(vmm_file.with_name("agent-connected"))
            if ready_id != task_id or not begin <= vmm <= list_start <= list_done <= ready <= marker:
                raise RuntimeError("list did not complete in the startup window")
            row.update(vmm_started_ns=vmm - begin,
                       agent_connected_ns=ready - begin, first_marker_ns=marker - begin,
                       list_start_ns=list_start - begin, list_done_ns=list_done - begin,
                       guest_kernel_to_init_ns=kernel_init_ns(vmm_file.with_name("firecracker.stdout")))
        finally:
            # Allow an already-requested spawn to finish so it can be identified
            # and stopped even if observing the test events failed.
            if not task_id:
                try:
                    output = spawn.communicate(timeout=90)[0]
                    match = re.search(VM_ID, output or b"")
                    if match:
                        task_id = str(uuid.UUID(match[1].decode()))
                except subprocess.TimeoutExpired:
                    spawn.kill()
            if task_id:
                stopped = subprocess.run([CLI, "stop", task_id], capture_output=True, timeout=30)
                if stopped.returncode not in (0, 137, 143) or b"released CNI network resources" not in stopped.stderr:
                    raise RuntimeError("guest cleanup failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hac", type=Path, default=Path("hac.toml"))
    parser.add_argument("--kernel-sha256", required=True)
    parser.add_argument("--rootfs-sha256", required=True)
    parser.add_argument("--agent-revision", required=True, help="build provenance for the pinned rootfs")
    parser.add_argument("--environment", required=True, help="machine shape, location and virtualization class")
    parser.add_argument("--output", type=Path, required=True, help="new local JSONL output file")
    args = parser.parse_args()
    if not Path("/dev/kvm").is_char_device() or os.geteuid() != 0:
        sys.exit("requires root on the dedicated KVM host")
    with args.hac.open("rb") as f:
        hardware = tomllib.load(f)["hardware"]
    if not re.fullmatch(r".+@sha256:[0-9a-f]{64}", hardware["ref"]):
        sys.exit("pin the workload manifest digest in hac.toml")
    if not re.fullmatch(r"[0-9a-f]{12,40}", args.agent_revision):
        sys.exit("supply the pinned guest agent source revision")
    for key, expected in (("kernel", args.kernel_sha256), ("drive", args.rootfs_sha256)):
        with open(hardware[key], "rb") as f:
            if hashlib.file_digest(f, "sha256").hexdigest() != expected:
                sys.exit(f"{key} checksum mismatch")
    results = []
    with args.output.open("x") as out:
        evidence = dict(environment=args.environment, kernel_sha256=args.kernel_sha256,
                        rootfs_sha256=args.rootfs_sha256, agent_revision=args.agent_revision,
                        workload=hardware["ref"], vcpus=hardware["cores"], memory_mib=hardware["memory"])
        print(json.dumps(evidence), file=out, flush=True)
        for trial in range(1, 21):
            row = {"trial": trial}
            try:
                before = set(NETNS.glob("*"))
                try:
                    sample(args.hac, row)
                finally:
                    after = set(NETNS.glob("*"))
                    row["netns_added_after_teardown"] = len(after - before)
                    row["netns_removed_after_teardown"] = len(before - after)
                if after != before:
                    raise RuntimeError("network namespace set changed after teardown")
                results.append(row["first_marker_ns"])
            except BaseException as exc:
                row["failed"] = type(exc).__name__ + ": " + str(exc)
                raise
            finally:
                print(json.dumps(row), file=out, flush=True)
        print(json.dumps({"completed": len(results), "median_first_marker_ns": statistics.median(results)}),
              file=out)


if __name__ == "__main__":
    main()
