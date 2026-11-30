#!/bin/bash
# On the agent box, as root: guests may open TCP only to the model endpoint. Uses Hypercore's own allowlist
# (pkg/network/policy.go): metadata, loopback, link-local and multicast can never be allowed; everything else drops.
#   sudo bash egress.sh <gpu_internal_ip> [port]      # writes /etc/hypercore/egress-allow.conf
set -euo pipefail
IP=${1:?gpu internal ip}; PORT=${2:-8000}
install -d -m 755 /etc/hypercore
printf '%s:%s\n' "$IP" "$PORT" > /etc/hypercore/egress-allow.conf; chmod 644 /etc/hypercore/egress-allow.conf
echo "allowlist: $(wc -l < /etc/hypercore/egress-allow.conf) entry"; nft list table inet hypercore_microvm 2>/dev/null | grep -E 'egress_allow|elements|drop' || echo "(table appears with the first networked guest)"
