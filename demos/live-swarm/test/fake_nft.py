#!/usr/bin/env python3
"""TEST DOUBLE for `nft -j list chain inet hypercore_microvm ingress`, for verify.mjs only.
Shaped like pkg/network/policy.go's ingress chain; the counter is read from the stub's file."""
import json
import sys
from pathlib import Path

packets = int(Path(sys.argv[1]).read_text())
rule = lambda comment, n: {"rule": {"family": "inet", "table": "hypercore_microvm", "chain": "ingress", "comment": comment,
                                    "expr": [{"counter": {"packets": n, "bytes": n * 60}}, {"drop": None}]}}
print(json.dumps({"nftables": [{"metainfo": {"json_schema_version": 1}}, rule("guest-ipv6", 0),
                               rule("guest-egress-allow", 0), rule("guest-default-drop", packets)]}))
