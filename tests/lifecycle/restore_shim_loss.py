#!/usr/bin/env python3
"""Prove process and slot cleanup after loss of exactly one disposable shim on Linux."""
import argparse
import contextlib
import json
import os
from pathlib import Path
import re
import select
import signal
import subprocess
import time
import uuid

from restore import NETNS, STATE, VM_ID, first_marker, invoke

SOCKET = "/var/lib/hypercore/containerd.sock"
BUNDLES = Path("/run/hypercore/containerd/io.containerd.runtime.v2.task")
POOLS = Path("/var/lib/hypercore/pools")


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def proc(pid):
    require(pid > 1, "unexpected process identity")
    return Path("/proc") / str(pid)


def ppid(pid):
    status = (proc(pid) / "status").read_text()
    return int(re.search(r"(?m)^PPid:\s+(\d+)$", status)[1])


def cgroup(pid):
    entries = (proc(pid) / "cgroup").read_text().splitlines()
    groups = [s[3:] for s in entries if s.startswith("0::")]
    require(len(groups) == 1 and groups[0] != "/", "expected a dedicated cgroup v2 service")
    return groups[0]


def service(unit):
    require(re.fullmatch(r"[A-Za-z0-9_.@-]+\.service", unit), "invalid systemd service name")
    args = ["systemctl", "show", "--property", "MainPID,ControlGroup", unit]
    lines = subprocess.check_output(args, text=True, timeout=5).splitlines()
    values = dict(line.split("=", 1) for line in lines)
    main = int(values["MainPID"])
    group = values["ControlGroup"]
    require(cgroup(main) == group and group.endswith("/" + unit), "containerd service cgroup mismatch")
    require((proc(main) / "exe").resolve(strict=True).name == "containerd", "service main PID must be containerd")
    return main, group


def wait_for(predicate, timeout, message):
    until = time.monotonic() + timeout
    while not predicate():
        if time.monotonic() >= until:
            raise RuntimeError(message)
        time.sleep(0.05)


def check_task(cli_args):
    result = invoke(cli_args, 45)
    require(result.returncode == 0, "CLI command failed during test setup")
    return result.stdout


def verify_owned_processes(task, namespace, pool, vm, shim, daemon, group, shim_binary):
    state = STATE / ("restore-" + task)
    require((state / "restore-pool").read_text() == pool.name, "runtime state belongs to a different pool")
    require(int((state / "firecracker.pid").read_text()) == vm, "VMM pid file changed")
    require(ppid(vm) == shim and ppid(shim) in (1, daemon), "unexpected shim/VMM ancestry")
    require(cgroup(vm) == group and cgroup(shim) == group, "target outside the exact containerd cgroup")
    require((proc(vm) / "exe").samefile("/usr/bin/firecracker"), "VMM executable mismatch")
    require((proc(shim) / "exe").samefile(shim_binary), "shim executable mismatch")
    require((proc(vm) / "cwd").samefile(state), "VMM working directory mismatch")
    require((proc(shim) / "cwd").samefile(BUNDLES / namespace / task), "shim bundle does not match guest")
    argv = (proc(shim) / "cmdline").read_bytes().decode().split("\0")
    for flag, expected in (("-namespace", namespace), ("-address", SOCKET)):
        require(argv.count(flag) == 1 and argv[argv.index(flag) + 1] == expected, "shim command-line ownership mismatch")
    slots = list(pool.glob("spent-v2-" + task + "_*"))
    require(len(slots) == 1 and not list(pool.glob("ready-*")), "expected one claimed slot for the fresh guest")
    # The VMM must itself hold the lease; its shim can disappear independently.
    require(any(fd.samefile(slots[0]) for fd in (proc(vm) / "fd").iterdir()
                if fd.exists()), "VMM did not inherit its own spent-slot lease")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--hac", required=True, type=Path)
    parser.add_argument("--containerd-unit", required=True)
    parser.add_argument("--shim-binary", default="/opt/hypercore/bin/containerd-shim-hypercore-example", type=Path)
    parser.add_argument("--drive-bytes", type=int, required=True)
    args = parser.parse_args()
    require(os.geteuid() == 0 and Path("/dev/kvm").is_char_device(), "requires a dedicated Linux KVM host")
    daemon, group = service(args.containerd_unit)
    suffix = uuid.uuid4().hex
    namespace = "loss-" + suffix
    pool = POOLS / ("loss-" + suffix)
    require(not pool.exists() and not (BUNDLES / namespace).exists(), "test identifiers already in use")
    mounts = set(NETNS.glob("*"))
    require(not check_task(["list", "--containerd-ns", namespace]).strip(), "test namespace is not empty")
    prepared = invoke(["snapshot", "prepare", "--pool", pool.name, "--count", "1",
                       "--hac", str(args.hac), "--drive-bytes", str(args.drive_bytes)], 150)
    require(prepared.returncode == 0, "donor preparation failed")
    spawned = invoke(["spawn", "--provider", "firecracker", "--restore-pool", pool.name,
                      "--hac", str(args.hac), "--containerd-ns", namespace], 90)
    match = re.search(VM_ID, spawned.stdout)
    require(spawned.returncode == 0 and match, "single fresh restore failed")
    task = str(uuid.UUID(match[1].decode()))
    state = STATE / ("restore-" + task)
    try:
        first_marker(task, namespace)
        vm = int((state / "firecracker.pid").read_text())
        shim = ppid(vm)
        # Keep both identities pinned. All subsequent signaling uses pidfds.
        with contextlib.ExitStack() as held:
            vmfd = os.pidfd_open(vm)
            held.callback(os.close, vmfd)
            shimfd = os.pidfd_open(shim)
            held.callback(os.close, shimfd)
            verify_owned_processes(task, namespace, pool, vm, shim, daemon, group, args.shim_binary)
            require(service(args.containerd_unit) == (daemon, group), "containerd service changed")
            signal.pidfd_send_signal(shimfd, signal.SIGKILL)
            for fd in (shimfd, vmfd):
                poll = select.poll()
                poll.register(fd, select.POLLIN)
                require(poll.poll(10000), "owned process survived shim loss")
        wait_for(lambda: not state.exists() and not any(pool.iterdir()), 20,
                 "containerd delete did not reclaim state and the spent snapshot")
    finally:
        stopped = invoke(["stop", task, "--containerd-ns", namespace], 45)
        require(stopped.returncode in (0, 137, 143) and b"released networkless namespace" in stopped.stdout,
                "failed to release the disposable container and its namespace")
    require(not check_task(["list", "--containerd-ns", namespace]).strip(), "test namespace still has a task")
    require(set(NETNS.glob("*")) == mounts, "network namespace mounts differ after test")
    require(service(args.containerd_unit) == (daemon, group), "daemon identity changed during the test")
    pool.rmdir()
    print(json.dumps({"guests": 1, "owned_shim_exited": True, "vmm_exited": True,
                      "snapshot_and_runtime_reclaimed": True, "netns_released": True,
                      "containerd_unchanged": True}))


if __name__ == "__main__":
    main()
