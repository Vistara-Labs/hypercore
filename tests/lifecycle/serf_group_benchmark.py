#!/usr/bin/env python3
"""Measure one authenticated Firecracker Serf group request through first guest commands."""

import argparse
import concurrent.futures
import csv
import json
import os
from pathlib import Path
import select
import subprocess
import time
import urllib.error
import urllib.request
import uuid


FIELDS = (
    "hardware", "candidate", "mode", "group_size", "group_id", "phase", "guest_id",
    "role", "group_request_ms", "vmm_started_ms", "agent_connected_ms",
    "first_command_ms", "cleanup_exit", "error",
)


def phase_ms(state_root, guest_id, phase, group_started_ns):
    for marker in state_root.glob("*/" + phase):
        try:
            task_id, stamp = marker.read_text().split()
            if task_id == guest_id:
                return (int(stamp) - group_started_ns) / 1e6
        except (OSError, ValueError):
            continue
    return ""


def first_exec(cli, guest_id, namespace, state_root, group_started_ns):
    """Run the first command as an independent exec with its own FIFOs."""
    marker = uuid.uuid4().hex
    expected = f"hypercore-group:{marker}"
    error = ""
    try:
        result = subprocess.run(
            [cli, "exec", guest_id, "--containerd-ns", namespace, "--",
             "/bin/sh", "-c", 'printf "hypercore-group:%s\\n" "$1"', "group-first", marker],
            stdin=subprocess.DEVNULL, capture_output=True, timeout=30,
        )
        latency = (time.monotonic_ns() - group_started_ns) / 1e6
        if result.returncode == 0 and result.stdout.decode(errors="replace").splitlines() == [expected]:
            return (latency, "", phase_ms(state_root, guest_id, "vmm-started", group_started_ns),
                    phase_ms(state_root, guest_id, "agent-connected", group_started_ns))
        error = (f"exec exit {result.returncode}: "
                 + (result.stdout + result.stderr).decode(errors="replace")[-300:])
    except subprocess.TimeoutExpired:
        error = "exec timed out after 30 s"
    return ("", error, phase_ms(state_root, guest_id, "vmm-started", group_started_ns),
            phase_ms(state_root, guest_id, "agent-connected", group_started_ns))


def first_command(cli, guest_id, namespace, state_root, group_started_ns):
    """Legacy probe: attach shares the primary task FIFOs with the log sink."""
    output = bytearray()
    exit_code = "unknown"
    for attempt in range(3):
        marker = uuid.uuid4().hex
        expected = f"hypercore-group:{marker}".encode()
        process = subprocess.Popen(
            [cli, "attach", guest_id, "--containerd-ns", namespace],
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=subprocess.STDOUT,
        )
        try:
            process.stdin.write(f"printf 'hypercore-group:%s\\n' {marker}\n".encode())
            process.stdin.flush()
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                readable, _, _ = select.select([process.stdout], [], [], max(0, deadline - time.monotonic()))
                if not readable:
                    break
                chunk = os.read(process.stdout.fileno(), 4096)
                if not chunk:
                    break
                output.extend(chunk)
                if expected in output.splitlines():
                    return ((time.monotonic_ns() - group_started_ns) / 1e6, "",
                            phase_ms(state_root, guest_id, "vmm-started", group_started_ns),
                            phase_ms(state_root, guest_id, "agent-connected", group_started_ns))
            exit_code = process.poll()
        finally:
            if process.poll() is None:
                process.kill()
            process.wait(timeout=5)
        if attempt < 2:
            time.sleep(0.25)
    return ("", f"guest command marker missing after 3 attach attempts (exit {exit_code}): "
            + output.decode(errors="replace")[-300:],
            phase_ms(state_root, guest_id, "vmm-started", group_started_ns),
            phase_ms(state_root, guest_id, "agent-connected", group_started_ns))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--url", default="http://127.0.0.1:18001/groups")
    parser.add_argument("--token-file", required=True, type=Path)
    parser.add_argument("--cli", default="./bin/hypercore")
    parser.add_argument("--namespace", default="private-group")
    parser.add_argument("--count", default=5, type=int)
    parser.add_argument("--hardware", required=True)
    parser.add_argument("--candidate", required=True)
    parser.add_argument("--state-root", type=Path, default=Path("/run/hypercore/shim"))
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--mode", choices=("cold", "warm"), default="cold",
                        help="label for the server's group backend; warm members carry their namespace")
    parser.add_argument("--probe", choices=("exec", "attach"), default="exec",
                        help="first-command probe; attach is kept only to reproduce the shared-FIFO race")
    args = parser.parse_args()
    if not 1 <= args.count <= 5:
        parser.error("group count must be between 1 and 5")
    if args.output.exists():
        parser.error("output already exists")

    args.output.parent.mkdir(parents=True, exist_ok=True)
    rows = []
    group_id = ""
    members = []
    request_ms = ""
    baseline_markers = set(args.state_root.glob("*/vmm-started"))
    probe = first_exec if args.probe == "exec" else first_command
    token = args.token_file.read_text().strip()
    group_started = time.monotonic_ns()
    try:
        request = urllib.request.Request(
            args.url,
            data=json.dumps({"count": args.count, "roles": [f"worker-{i}" for i in range(args.count)]}).encode(),
            headers={
                "Authorization": "Bearer " + token,
                "Content-Type": "application/json",
            },
            method="POST",
        )
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                request_ms = (time.monotonic_ns() - group_started) / 1e6
                body = json.load(response)
        except urllib.error.HTTPError as exc:
            raise RuntimeError(f"group request returned HTTP {exc.code}: {exc.read().decode(errors='replace')[:300]}") from exc

        group_id = body["group_id"]
        members = body["members"]
        ids = [member["id"] for member in members]
        if len(ids) != args.count or len(set(ids)) != args.count:
            raise RuntimeError("group response did not contain the requested distinct guest IDs")

        with concurrent.futures.ThreadPoolExecutor(max_workers=args.count) as workers:
            futures = {
                workers.submit(probe, args.cli, member["id"], member.get("namespace") or args.namespace,
                               args.state_root, group_started): member
                for member in members
            }
            for future in concurrent.futures.as_completed(futures):
                member = futures[future]
                latency, error, vmm_started, agent_connected = future.result()
                rows.append({
                    "hardware": args.hardware,
                    "candidate": args.candidate,
                    "mode": args.mode,
                    "group_size": args.count,
                    "group_id": group_id,
                    "phase": "first-command",
                    "guest_id": member["id"],
                    "role": member.get("role", ""),
                    "group_request_ms": round(request_ms, 3),
                    "vmm_started_ms": round(vmm_started, 3) if vmm_started != "" else "",
                    "agent_connected_ms": round(agent_connected, 3) if agent_connected != "" else "",
                    "first_command_ms": round(latency, 3) if latency != "" else "",
                    "cleanup_exit": "",
                    "error": error,
                })
    except Exception as exc:
        rows.append({
            "hardware": args.hardware, "candidate": args.candidate, "mode": args.mode,
            "group_size": args.count, "group_id": group_id, "phase": "request-error", "guest_id": "", "role": "",
            "group_request_ms": round(request_ms, 3) if request_ms != "" else "",
            "vmm_started_ms": "", "agent_connected_ms": "", "first_command_ms": "",
            "cleanup_exit": "", "error": type(exc).__name__ + ": " + str(exc),
        })
    finally:
        # A timed-out HTTP request can leave the server finishing a concurrent
        # group after the client has lost its response. Inventory VMM startup
        # markers created during this exclusive-host run to clean those guests.
        released = None
        if args.mode == "warm" and group_id:
            # Warm members are leases; the agent releases them and the
            # supervisor destroys each guest. They are never reissued.
            try:
                delete = urllib.request.Request(
                    args.url.rstrip("/") + "/" + group_id, method="DELETE",
                    headers={"Authorization": "Bearer " + token})
                with urllib.request.urlopen(delete, timeout=60) as response:
                    released = response.status
            except Exception as exc:  # recorded per row below
                released = type(exc).__name__ + ": " + str(exc)
            for row in rows:
                row["cleanup_exit"] = released
                if released != 204:
                    row["error"] = (row["error"] + "; " if row["error"] else "") + "group release failed"
        if args.mode != "warm" and (not members or any(row.get("error") for row in rows)):
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                new_markers = set(args.state_root.glob("*/vmm-started")) - baseline_markers
                if len(new_markers) >= args.count:
                    break
                time.sleep(0.25)

        discovered = {}
        for marker in set(args.state_root.glob("*/vmm-started")) - baseline_markers:
            try:
                guest_id = marker.read_text().split()[0]
                uuid.UUID(guest_id)
                discovered[guest_id] = marker
            except (OSError, IndexError, ValueError):
                continue

        cleanup_members = {} if args.mode == "warm" else {member["id"]: member for member in members}
        for guest_id in discovered:
            cleanup_members.setdefault(guest_id, {"id": guest_id, "role": ""})

        for guest_id, member in cleanup_members.items():
            stopped = subprocess.run(
                [args.cli, "stop", guest_id, "--containerd-ns", args.namespace],
                capture_output=True,
                timeout=60,
            )
            for row in rows:
                if row.get("guest_id") == guest_id:
                    row["cleanup_exit"] = stopped.returncode
                    if stopped.returncode not in (0, 137, 143):
                        row["error"] = (row["error"] + "; " if row["error"] else "") + "guest cleanup failed"
            if guest_id in discovered and guest_id not in {item["id"] for item in members}:
                rows.append({
                    "hardware": args.hardware, "candidate": args.candidate, "mode": args.mode,
                    "group_size": args.count, "group_id": group_id,
                    "phase": "orphan-cleanup", "guest_id": guest_id,
                    "role": member.get("role", ""), "group_request_ms": request_ms,
                    "vmm_started_ms": phase_ms(args.state_root, guest_id, "vmm-started", group_started),
                    "agent_connected_ms": phase_ms(args.state_root, guest_id, "agent-connected", group_started),
                    "first_command_ms": "", "cleanup_exit": stopped.returncode,
                    "error": "" if stopped.returncode in (0, 137, 143) else "guest cleanup failed",
                })
        with args.output.open("x", newline="") as output:
            writer = csv.DictWriter(output, fieldnames=FIELDS)
            writer.writeheader()
            writer.writerows(rows)

    errors = sum(bool(row.get("error")) for row in rows)
    successful = [float(row["first_command_ms"]) for row in rows if row.get("first_command_ms")]
    print(json.dumps({
        "hardware": args.hardware,
        "candidate": args.candidate,
        "mode": args.mode,
        "probe": args.probe,
        "all_first_commands_ms": max(successful) if len(successful) == args.count else None,
        "group_size": args.count,
        "group_request_ms": request_ms,
        "first_command_ms": successful,
        "errors": errors,
        "csv": str(args.output),
    }, sort_keys=True))
    if errors or len(successful) != args.count:
        raise SystemExit(1)


if __name__ == "__main__":
    main()
