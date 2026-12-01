# Single-node microVM API

The API creates Firecracker microVMs from an operator-owned `hac.toml`. Clients receive a VM ID and can execute an argv vector, read or replace guest files, list their VMs, and delete one. The server uses a dedicated containerd namespace and the Hypercore shim to reach the guest agent over vsock. The token grants control of every VM in this API namespace.

## Prepare the host

Use an x86-64 Linux host with KVM, Python 3.11+, its device-mapper thin-pool kernel module, and the system tools supplied by iproute2, nftables, iptables, dmsetup, util-linux, e2fsprogs and bc. Build this reviewed revision with `make build` and record its Linux amd64 binary digest. Obtain the guest squashfs image containing the Vistara guest agent and runc, along with its trusted digest. The [upstream image recipe](https://github.com/Vistara-Labs/firecracker-containerd/tree/1287a7cb7490/tools/image-builder) documents the guest build. This branch has no published API binary or guest image.

Run the local installer on the clean host. It verifies the supplied build and rootfs, the pinned Firecracker 1.8.0 dependency bundle, and Linux 5.10.210. For an offline installation also supply `--runtime-bundle FILE --kernel FILE`.

```sh
sudo python3 scripts/install-local.py --binary bin/containerd-shim-hypercore-example \
  --binary-sha256 "$BUILD_SHA256" --rootfs "$ROOTFS_IMAGE" --rootfs-sha256 "$ROOTFS_SHA256"
```

Create a token once outside the checkout, readable only by its owner. Start containerd and the API in separate terminals. Use `--hac /path/to/hac.toml` to select an existing operator template. Hardware, host paths and the pinned workload image belong to this template.

```sh
mkdir -p "$HOME/.config/hypercore"
(umask 077; set -C; openssl rand -hex 32 > "$HOME/.config/hypercore/runtime.token")
export HYPERCORE_TOKEN_FILE="$HOME/.config/hypercore/runtime.token"
sudo /opt/hypercore/bin/hypercore-containerd
# In a second terminal, using the same token file
sudo hypercore api --hac /opt/hypercore/hac.toml --token-file "$HOME/.config/hypercore/runtime.token"
```

The runtime serves HTTP on 127.0.0.1:8002 and gRPC on 127.0.0.1:8003. The existing cluster HTTP and gRPC defaults are 8001 and 8000 respectively. A host with multiple mutually untrusted users requires separate operator access controls. Keep the runtime API local.

## Operations

Send `Authorization: Bearer <token>` with every request. For gRPC, send the same value in the `authorization` metadata field to `hypercore.runtime.v1.Runtime`. See the [service definition](../pkg/api/proto/runtime.proto).

| HTTP | Result |
| --- | --- |
| POST /v1/vms | Creates the configured microVM. Returns its ID. |
| GET /v1/vms | Lists API-managed task IDs, including after an API restart. |
| POST /v1/vms/{id}/exec | Accepts `{"argv":["uname","-r"]}`. Returns base64 stdout, base64 stderr and a numeric exit_code. |
| GET /v1/vms/{id}/files?path=… | Returns raw guest file bytes. |
| PUT /v1/vms/{id}/files?path=… | Replaces a file in an existing guest directory using raw request bytes. |
| DELETE /v1/vms/{id} | Stops the VM and releases its resources. |

The file and output limits are 1 MiB per file or stream. The file helpers use the pinned Alpine workload's `/bin/sh`, `cat`, `head`, `mktemp`, `wc` and `mv`. Path arguments are passed separately from the shell program. File writes use a temporary file and rename inside the guest. Use separate authentication tokens and nodes for independent trust domains.

## SDK smoke

From the source checkout run either client against the local API. Each creates a VM, executes a known marker, writes and reads binary bytes, and deletes the VM. The Python client uses the standard library. The TypeScript example runs on Node 22.18+ with built-in type stripping.

```sh
export HYPERCORE_TOKEN_FILE="$HOME/.config/hypercore/runtime.token"
python3 sdk/python/smoke.py
node sdk/typescript/smoke.ts
```

## Warm pool (fast path)

A warm pool keeps Firecracker guests restored from a clean snapshot and running, so a create leases one instead of booting it. The supervisor prepares the snapshot itself from the hac's image, which must include the restore helper (`make snapshot-helper`, then `scripts/prepare-snapshot-rootfs.sh`). Run one supervisor per pool, and point the API at it:

```sh
sudo hypercore warm serve --pool default --hac /opt/hypercore/hac.toml --capacity 20 --lease-ttl 30m
sudo hypercore api --hac /opt/hypercore/hac.toml --warm-pool default --token-file "$HYPERCORE_TOKEN_FILE"
```

- `--capacity` counts ready, leased and stopping guests together, from 1 to 100. Each guest takes the hac's memory (512 MiB in the installed template). `warm serve` refuses a capacity that would leave less than 4 GiB of host memory free.
- `--lease-ttl` (default 5m) is the longest a leased guest may run before the supervisor reclaims it.
- `--boot-cold` prestarts guests by booting them with the hac's network instead of restoring a networkless snapshot. Use it for guests that need the network, behind the host's nftables guest policy.
- With `--warm-pool NAME`, `POST /v1/vms` with `{"restore_pool":"NAME"}` leases a ready guest; a create without a pool name cold-boots. Exec and file calls on that ID run in the supervisor's namespace, and `DELETE` releases the lease, after which the supervisor destroys the guest and starts a replacement.
- `sudo hypercore warm status --pool NAME` prints the pool's ready, leased and stopping counts.

### Streaming exec

`POST /v1/vms/{id}/exec?stream=1` takes the same `{"argv":[...]}` body and answers with newline-delimited JSON (`application/x-ndjson`) while the command runs. Each stdout chunk arrives as `{"stdout":"<base64>"}`. The last line is `{"exit_code":N,"stderr":"<base64>"}`, or `{"error":"..."}` if the command failed after output had started. Before the first chunk, errors use the normal HTTP status codes. A backend without streaming returns 501.

## Restoring a prepared donor

Start the server with `--restore-pool NAME` to allow clients to consume donors from that pool. A request with `{"restore_pool":"NAME"}` takes one prepared donor. The Python and TypeScript clients accept the name as the argument to `create`. An omitted name requests a cold launch. Unknown pools are rejected before runtime allocation. Prepare matching donors before the request. Each successful restore consumes one donor and starts a networkless workload.

## Per-guest egress

Guests are default-deny. The host allowlist in `/etc/hypercore/egress-allow.conf` applies to every guest. A create can add the guest's own IPv4 TCP allowlist on top of it:

```json
{"egress": ["203.0.113.10:443", "198.51.100.0/24:80"]}
```

- Entries are `address[/prefix]:port`, IPv4 only, at most 64, no broader than /8. Loopback, link-local (including cloud metadata), multicast and any address on the host are refused with `400`.
- The guest's traffic jumps to its own nftables chain, `vm_<id>` in table `inet hypercore_microvm`, through the `vm_dispatch` map keyed by its host veth. That chain has a counter on its accept rule and on its drop rule, so blocked attempts show up per guest (`nft list chain inet hypercore_microvm vm_<id>`).
- IPv6 stays dropped and replies stay allowed. A per-guest list can only widen TCP egress.
- The rules are in place before the ID is returned, and are removed when the guest is deleted.
- It needs a networked guest: a cold create, or a lease from a pool started with `--boot-cold`. Restored guests have no network, so the request fails with `409`.
- `POST /v1/groups` accepts the same `egress` field for every member.

## Private group placement

The single-node runtime accepts `POST /v1/groups` with the same bearer used for guest exec and files. Send `{"count":5}` for cold guests or include the operator-approved `restore_pool` for independent single-use donors. Python exposes `create_group(count, restore_pool)` and TypeScript exposes `createGroup(count, restorePool)`. Both return ordered IDs that the same runtime client can address. The server waits for all starts and attempts cleanup of acknowledged allocations if one fails.

The private cluster controller places groups through the cluster policy and accepts optional role names. Each eligible node must enable Firecracker with a digest-pinned, operator-owned template. The control interfaces, membership and optional workload proxy must bind to loopback. Use a separate containerd namespace, an owner-only token file and a local-only beacon configuration.

```sh
sudo ./bin/hypercore cluster --firecracker-template hac.toml --group-token-file "$HYPERCORE_TOKEN_FILE" \
  --http-bind-addr 127.0.0.1:18001 --grpc-bind-addr 127.0.0.1:18000 \
  --cluster-bind-addr 127.0.0.1:17946 --containerd-ns private-group --beacon-endpoint ''
```

Send an authenticated `POST /groups` with `{"count":5}` to the cluster HTTP control port. Capacity defaults to the host CPU count. The operator can explicitly set an oversubscribed vCPU limit with `--group-vcpu-capacity`. The response includes a group ID and each member's VM ID, workload URL and role. `GET /groups/{group_id}/peers` returns member records from observed state. Allow a membership reporting interval before expecting all entries. To enable routing to a guest service, set `--group-port` to the operator-approved listening port on both host and guest. Cluster placements use their own namespace and control token. The runtime SDK operates on IDs owned by its runtime API namespace.
