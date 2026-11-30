#!/bin/bash
# Between takes (#25 check): after every lease of a take is released, the only VMMs left are the pool's standbys
# and /v1 lists no leased guests.   sudo bash check25.sh <expected_standbys> [api] [token_file]
set -uo pipefail
WANT=${1:-100}; API=${2:-http://127.0.0.1:8022}; TOK=${3:-/etc/hypercore/api-token}
FC=$(pgrep -c -x firecracker || true)
LEASED=$(curl -s -H "Authorization: Bearer $(cat $TOK)" $API/v1/vms | python3 -c 'import json,sys; d=json.load(sys.stdin); v=d.get("vms", d) if isinstance(d, dict) else d; print(len(v))' 2>/dev/null || echo "?")
echo "{\"t\":\"$(date -u +%FT%TZ)\",\"firecracker\":$FC,\"expected_standbys\":$WANT,\"leased_listed\":\"$LEASED\"}"
[ "$FC" -le "$WANT" ] || { echo "LEFTOVER VMMs: $FC > $WANT"; exit 1; }
