"""Read device-mapper thin-pool space and guard a warm-pool campaign."""
import argparse
import subprocess


SECTOR_BYTES = 512
HEADROOM_PERCENT = 25
DEFAULT_POOL = "hypercore-dev-thinpool"


def _thin_pool_fields(output):
    for line in output.splitlines():
        fields = line.split()
        if "thin-pool" in fields:
            return fields, fields.index("thin-pool")
    raise ValueError("device-mapper thin-pool status is missing")


def parse_thinpool(status_output, table_output):
    status_fields, status_index = _thin_pool_fields(status_output)
    table_fields, table_index = _thin_pool_fields(table_output)
    try:
        used_data, total_data = (int(value) for value in status_fields[status_index + 3].split("/"))
        block_sectors = int(table_fields[table_index + 3])
    except (IndexError, ValueError) as exc:
        raise ValueError("unrecognized device-mapper thin-pool status format") from exc
    if used_data < 0 or total_data <= 0 or used_data > total_data or block_sectors <= 0:
        raise ValueError("invalid device-mapper thin-pool data counters")
    if "out_of_data_space" in status_fields:
        raise ValueError("device-mapper thin-pool is already out of data space")
    block_bytes = block_sectors * SECTOR_BYTES
    return {
        "used_bytes": used_data * block_bytes,
        "total_bytes": total_data * block_bytes,
        "free_bytes": (total_data - used_data) * block_bytes,
        "block_bytes": block_bytes,
    }


def query_thinpool(pool=DEFAULT_POOL):
    status = subprocess.run(["dmsetup", "status", "--target", "thin-pool", pool],
                            check=True, capture_output=True, text=True, timeout=10)
    table = subprocess.run(["dmsetup", "table", pool], check=True,
                           capture_output=True, text=True, timeout=10)
    return parse_thinpool(status.stdout, table.stdout)


def required_data_bytes(capacity, drive_bytes):
    if capacity < 1 or drive_bytes < 1:
        raise ValueError("capacity and drive size must be positive")
    requested = capacity * drive_bytes
    return (requested * (100 + HEADROOM_PERCENT) + 99) // 100


def require_capacity(pool_info, capacity, drive_bytes):
    required = required_data_bytes(capacity, drive_bytes)
    if pool_info["free_bytes"] < required:
        raise ValueError(
            f"devmapper pool has {pool_info['free_bytes']} bytes free; "
            f"capacity {capacity} at {drive_bytes} bytes per guest requires "
            f"at least {required} bytes including {HEADROOM_PERCENT}% headroom")
    return required


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--capacity", required=True, type=int)
    parser.add_argument("--drive-bytes", required=True, type=int)
    parser.add_argument("--pool", default=DEFAULT_POOL)
    args = parser.parse_args()
    info = query_thinpool(args.pool)
    required = require_capacity(info, args.capacity, args.drive_bytes)
    print(f"pool={args.pool} total_bytes={info['total_bytes']} free_bytes={info['free_bytes']} "
          f"required_bytes={required} headroom_percent={HEADROOM_PERCENT}")


if __name__ == "__main__":
    try:
        main()
    except (OSError, subprocess.SubprocessError, ValueError) as exc:
        raise SystemExit(str(exc))
