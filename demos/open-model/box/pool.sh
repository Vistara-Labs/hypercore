#!/bin/bash
# On the agent box, as root. Networked warm pool "worlds" (boot-cold: guests boot with the hac's network, behind
# the egress allowlist) plus the /v1 API in front of it, as transient systemd units.
#   sudo HC_HOME=$HOME [POOL=worlds] bash pool.sh start <capacity> | wait <capacity> | stop | status
set -euo pipefail
H=${HC_HOME:?}; B=$H/m0/om/bin; ACT=${1:?}; N=${2:-100}; POOL=${POOL:-worlds}
case $ACT in
start)
  systemd-run --unit hc-worlds --property=KillMode=mixed --property=TimeoutStopSec=300 \
    $B/hypercore warm serve --pool "$POOL" --hac /var/lib/hypercore-demo/hac-worlds.toml --capacity $N --lease-ttl 60m --boot-cold
  systemd-run --unit hc-worlds-api $B/hypercore api --warm-pool "$POOL" --hac /var/lib/hypercore-demo/hac-worlds.toml --token-file /etc/hypercore/api-token --http-port 8022 --grpc-port 8023
  echo started ;;
wait)
  t=$(date +%s); until [ "$(pgrep -c -x firecracker || true)" -ge "$N" ]; do sleep 5; echo "fc=$(pgrep -c -x firecracker || true) $(( $(date +%s)-t ))s"; done
  echo "fill $N in $(( $(date +%s)-t ))s" ;;
stop)
  t=$(date +%s); systemctl stop hc-worlds-api 2>/dev/null || true; systemctl stop hc-worlds 2>/dev/null || true
  echo "pool stop took $(( $(date +%s)-t ))s, leftover VMMs=$(pgrep -c -x firecracker || true)" ;;
status) systemctl --no-pager status hc-worlds hc-worlds-api | head -30; echo "fc=$(pgrep -c -x firecracker || true)" ;;
esac
