#!/usr/bin/env bash
# Find the tests that cannot run in a 512 MiB guest. Each binary runs under a cgroup memory cap that matches
# the guest's usable RAM (about 440 MiB free), one test at a time (-test.parallel=1), so the last top-level
# test started before a kill or Go OOM is the one that needed the memory. That test is recorded in skip.tsv
# and the binary is retried. Host baseline and guest shards both pass skip.tsv to -test.skip, so they run the
# same set.
#   mem_filter.sh SUITE_DIR [CAP]
set -uo pipefail
d=${1:?suite dir}; cap=${2:-420M}
: > "$d/skip.tsv"
while IFS=$'\t' read -r pkg bin n secs; do
  skip=""
  for attempt in $(seq 1 20); do
    sb=$(mktemp -d); cp "$d/bin/$bin" "$sb/t"; chmod 755 "$sb" "$sb/t"
    args=(-test.count=1 -test.v -test.parallel=1); [ -n "$skip" ] && args+=(-test.skip "^($skip)\$")
    out=$(sudo systemd-run --scope -q -p MemoryMax=$cap -p MemorySwapMax=0 unshare -n setpriv --reuid=nobody --regid=nogroup --clear-groups \
          env -i HOME=/tmp PATH=/usr/bin:/bin sh -c 'cd "$1" && shift && ./t "$@"' sh "$sb" "${args[@]}" 2>&1); rc=$?
    rm -rf "$sb"
    [ $rc -eq 0 ] && break
    last=$(printf '%s\n' "$out" | grep -E '^=== RUN   [^/ ]+$' | tail -1 | awk '{print $3}')
    if [ -z "$last" ] || printf '%s' "|$skip|" | grep -q "|$last|"; then echo "!! $bin: fails under cap and no culprit found (rc=$rc)"; break; fi
    echo "$bin: $last needs more than $cap (rc=$rc)"
    skip=${skip:+$skip|}$last
  done
  [ -n "$skip" ] && printf '%s\t%s\n' "$bin" "$skip" >> "$d/skip.tsv"
done < "$d/suite.tsv"
echo "skip list:"; cat "$d/skip.tsv"
