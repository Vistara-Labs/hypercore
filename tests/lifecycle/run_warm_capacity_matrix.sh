#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 7 ]]; then
    echo "Usage: sudo $0 HAC DRIVE_BYTES ENVIRONMENT KERNEL_SHA256 ROOTFS_SHA256 AGENT_REVISION OUTPUT_DIR" >&2
    exit 2
fi

hac=$1
drive_bytes=$2
environment=$3
kernel_sha=$4
rootfs_sha=$5
agent_revision=$6
output_dir=$7
script_dir=$(cd -- "$(dirname -- "$0")" && pwd)
repo_dir=$(cd -- "$script_dir/../.." && pwd)

mkdir -p -- "$output_dir"
output_dir=$(cd -- "$output_dir" && pwd)
if [[ "$hac" != /* ]]; then
    hac="$PWD/$hac"
fi
cd -- "$repo_dir"

for name in summary.md \
    pool-1-concurrency-1.csv \
    pool-20-concurrency-1.csv \
    pool-20-concurrency-10.csv \
    pool-100-concurrency-1.csv \
    pool-100-concurrency-10.csv \
    pool-100-concurrency-50.csv; do
    if [[ -e "$output_dir/$name" ]]; then
        echo "Output already exists: $output_dir/$name (choose a fresh output directory)" >&2
        exit 2
    fi
done

matrix_status=0
for cell in "1 1" "20 1" "20 10" "100 1" "100 10" "100 50"; do
    read -r capacity concurrency <<<"$cell"
    output="$output_dir/pool-${capacity}-concurrency-${concurrency}.csv"
    echo "Running capacity=$capacity concurrency=$concurrency on $environment"
    if ! python3 "$script_dir/warm_capacity.py" \
        --hac "$hac" \
        --drive-bytes "$drive_bytes" \
        --capacity "$capacity" \
        --concurrency "$concurrency" \
        --environment "$environment" \
        --kernel-sha256 "$kernel_sha" \
        --rootfs-sha256 "$rootfs_sha" \
        --agent-revision "$agent_revision" \
        --output "$output"; then
        matrix_status=1
    fi
done

if ! python3 "$script_dir/summarize_warm_capacity.py" \
    --input-dir "$output_dir" \
    --output "$output_dir/summary.md" \
    --environment "$environment"; then
    matrix_status=1
fi
exit "$matrix_status"
