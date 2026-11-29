"""Preflight filesystem space for per-guest drives and snapshot memory files."""
import math
import os
from pathlib import Path


HEADROOM_PERCENT = 25
DEFAULT_STATE_PATH = Path("/var/lib/hypercore")
BYTES_PER_MIB = 1 << 20


def required_filesystem_bytes(capacity, drive_bytes, guest_memory_mib):
    if capacity < 1 or drive_bytes < 1 or guest_memory_mib < 1:
        raise ValueError("capacity, drive size, and guest memory must be positive")
    payload = capacity * (drive_bytes + guest_memory_mib * BYTES_PER_MIB)
    return math.ceil(payload * (100 + HEADROOM_PERCENT) / 100)


def query_filesystem(path=DEFAULT_STATE_PATH):
    stat = os.statvfs(path)
    return {
        "total_bytes": stat.f_blocks * stat.f_frsize,
        "free_bytes": stat.f_bavail * stat.f_frsize,
    }


def require_filesystem_capacity(info, capacity, drive_bytes, guest_memory_mib):
    required = required_filesystem_bytes(capacity, drive_bytes, guest_memory_mib)
    if info["free_bytes"] < required:
        raise ValueError(
            f"filesystem has {info['free_bytes']} bytes free; capacity {capacity} at "
            f"{drive_bytes} drive bytes and {guest_memory_mib} MiB memory per guest "
            f"requires at least {required} bytes including {HEADROOM_PERCENT}% headroom")
    return required
