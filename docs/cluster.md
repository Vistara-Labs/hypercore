## Introduction

Hypercore uses Serf for cluster membership, places workloads on eligible nodes and routes requests to them through an HTTP reverse proxy.

## Requirements

- Routable addresses between participating members
- Ingress DNS and TLS certificate for public HTTPS deployments
- KVM support for microVM placement
- `dmsetup` (for the `containerd` snapshotter https://github.com/containerd/containerd/blob/main/docs/snapshotters/devmapper.md)

## Prerequisite Setup

For exposing services to the outside world, hypercore has a built-in reverse proxy that proxies all incoming traffic over HTTPS and routes it to the correct workload, for it to work securely we need a wildcard subdomain and it’s corresponding TLS certificate:

- Say we own the domain `vistara.dev`, we can create a wildcard subdomain entry, `*.deployments.vistara.dev` pointing to our node’s public IP
- Now, on the node, we can generate TLS certificates for the domain using [`certbot`](https://certbot.eff.org/instructions?ws=nginx&os=pip&tab=wildcard)
    - After following the linked installation steps, simply run `certbot certonly -d '*.my.domain'`
    - If your domain nameservers are not supported by `certbot`, this step would fail. Instead, the manual method can be used where a TXT entry is manually added for verification: `certbot certonly -d '*.my.domain' --manual`
    - The certificate and private key will be stored at `/etc/letsencrypt/live/my.domain`

For some context, each deployed workload will be exposed through the wildcard domain via an identifier. Using a wildcard domain prevents us from creating several new subdomains for each new deployed workload.

Let’s say we deploy a workload `X`, it will be publicly exposed via a unique identifier, such as `497b6ad8-11a3-4701-8b6a-11396e11ca7d.deployments.vistara.dev` and internally routed from the reverse proxy

```
             Browser                                 Hypercore Reverse Proxy                        Internal Workload IP
https://497b---.deployments.vistara.dev -> Host Header: 497b---.deployments.vistara.dev  -> Identifier (497b...) -> 192.0.2.15
                                           Port: 443                                        Port (443) -> 8080
```

## Cluster operation

Build or install the matching Hypercore CLI, shim and runtime dependencies, then start the dedicated containerd and devmapper snapshotter. Keep the Serf and management listeners on trusted interfaces. The unauthenticated legacy control listeners default to all interfaces. Public wildcard DNS and a matching certificate apply when exposing workload URLs through a public ingress. For local tests, use a name that resolves to the loopback ingress.

The legacy cluster uses runc. To join a trusted cluster, pass a known member's Serf address as the positional argument to `hypercore cluster`. The first member can start without that argument. `hypercore cluster spawn` submits a request to the selected management node. The scheduler evaluates placement policy and available members; the returned hostname identifies the workload at its ingress. TLS certificate and key paths are supplied with `--cluster-tls-cert` and `--cluster-tls-key`.

### Private Firecracker groups

Start the cluster with a trusted HAC template and a private operator token file. All three bind addresses must be explicit loopback addresses in this mode. The template fixes the digest-pinned workload, kernel, rootfs, CPU and memory settings. The optional `--group-port` admits a specific service port.

```sh
hypercore cluster \
  --cluster-bind-addr 127.0.0.1:7946 \
  --http-bind-addr 127.0.0.1:8001 \
  --grpc-bind-addr 127.0.0.1:8000 \
  --cluster-base-url vm.localhost \
  --firecracker-template hac.toml \
  --group-token-file "$TOKEN_FILE"
```

Submit groups to `POST /groups` on the cluster HTTP listener. Use `GET /groups/{group}/peers` to retrieve workload IDs, roles and URLs. The private runtime API also has its own group endpoint and SDKs. [Runtime API](runtime-api.md)

### Workload URL recovery

With `--respawn-on-node-failure`, the ingress that admitted a remote placement remembers its request in memory. A Serf leave, a failed member or three missed workload heartbeat intervals triggers a local replacement. The surviving ingress keeps the original hostname and port; DNS must continue to point there. A replacement uses its own containerd ID. Repeated loss notifications or route-publication retries reuse that replacement.

One-host tests verified graceful leave and abrupt death of a separately bound Serf member with a live HTTP backend. A surviving ingress returned replacement output at the exact original URL. Cross-host Firecracker recovery, durable recovery after ingress restart and writable-disk migration require further verification or implementation. A network partition can leave the old workload running while the ingress serves the replacement.

## Security boundaries

- Serf membership and legacy management endpoints require trusted network access. The private group mode binds to loopback and authenticates control requests. A workload TLS certificate protects the public ingress connection.
- The local Firecracker CNI runtime defaults to dropping new guest-initiated IP connections, with established replies allowed. Live nested-GCP tests blocked IPv4 TCP from guests to host and peer listeners and to the real GCP metadata address, with positive controls and observed filter counters. Firecracker MMDS is disabled by default. The host netns drops all guest IPv6 in both directions, and admits guest-initiated IPv4 TCP only to an operator allowlist (intended for the model endpoint and package mirror). Both were verified with positive controls, counted drops and sabotage checks; the pinned guest kernel has no IPv6, so IPv6 was exercised from an IPv6-capable uplink in the microVM interface group. Restored guests, the cluster bridge and an IPv6-enabled guest kernel still need live evidence. Warm-pool group members are networkless.
- Operators of the selected node control the workload, its configuration and memory. Treat them as trusted when supplying credentials.
