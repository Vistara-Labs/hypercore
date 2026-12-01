<div align="center">

# Hypercore

**Give every AI agent its own computer. In 6 ms.**

Open-source, self-hosted Firecracker microVMs for AI agents. Each agent gets its own kernel, disk and network.

[![License: Apache-2.0](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![CI](https://img.shields.io/github/actions/workflow/status/Vistara-Labs/hypercore/check.yml?branch=main&label=CI)](https://github.com/Vistara-Labs/hypercore/actions/workflows/check.yml)
[![GitHub stars](https://img.shields.io/github/stars/Vistara-Labs/hypercore?style=flat)](https://github.com/Vistara-Labs/hypercore/stargazers)

[Quickstart](#quickstart-v1) | [Benchmarks](docs/benchmarks.md) | [Live demo](demos/live-swarm/README.md) | [API](docs/runtime-api.md)

</div>

https://github.com/user-attachments/assets/4c4a0b6d-b549-4f61-b3bc-cc055de6d83b

## Why

- **Its own kernel, not a shared one.** A container shares the host kernel with every other container; each Hypercore agent boots its own Linux kernel inside a Firecracker microVM, so no agent shares a kernel with the host or with another agent.
- **About 6 ms per computer.** `hypercore warm serve` keeps microVMs restored and running, so `POST /v1/vms` hands one out from a warm pool instead of booting it.
- **Blocked by default.** A host nftables policy drops guest traffic to cloud metadata, the host and other agents unless you allow it.

## 100 agents, live

One click launches 102 microVMs: 100 agents run the tests of 69 Go standard-library packages (2,195 tests, `-test.short`) five times over, while a rogue agent tries to reach cloud metadata, the host API and a peer. Create time was 6.3 ms median (11.5 ms max), all 10,975 results matched a host reference run test-for-test, and the rogue reached none of its targets, all in 11.0 s from click to final state.

Numbers and hardware: [docs/benchmarks.md](docs/benchmarks.md). Run it yourself: [demos/live-swarm](demos/live-swarm/README.md).

## Quickstart (`/v1`)

The API listens on loopback only (HTTP 127.0.0.1:8002, gRPC 127.0.0.1:8003). Send the token from your token file as a bearer token.

```sh
AUTH="Authorization: Bearer $(cat "$HYPERCORE_TOKEN_FILE")"

ID=$(curl -sf -X POST -H "$AUTH" -d '{"restore_pool":"default"}' http://127.0.0.1:8002/v1/vms | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')

curl -sf -X POST -H "$AUTH" -d '{"argv":["uname","-a"]}' http://127.0.0.1:8002/v1/vms/$ID/exec
# {"stdout":"<base64>","stderr":"","exit_code":0}

curl -sf -X DELETE -H "$AUTH" http://127.0.0.1:8002/v1/vms/$ID
```

Add `?stream=1` to the exec URL to receive stdout as newline-delimited JSON while the command runs. From another machine, tunnel the port: `ssh -N -L 8002:127.0.0.1:8002 HOST`.

## Run it on your own box

**Requirements**
- Linux only; it does not run directly on macOS.
- An x86-64 Linux host with KVM (`ls -l /dev/kvm`), Go 1.23 or later and Python 3.11 or later.
- Host tools: `ip`, `nft`, `iptables`, `dmsetup`, `losetup`, `blockdev`, `mkfs.ext4`, `bc`, and squashfs-tools.
- A guest root filesystem (squashfs) with the Vistara guest agent and runc, built with the [upstream image recipe](https://github.com/Vistara-Labs/firecracker-containerd/tree/1287a7cb7490/tools/image-builder).

`scripts/install-local.py` installs Firecracker 1.8.0, containerd, runc, the CNI plugins and the pinned 5.10 guest kernel, all checksum-verified. `hypercore-containerd` starts containerd with a devmapper thin pool backed by sparse files under `/var/lib/hypercore`.

```sh
git clone https://github.com/Vistara-Labs/hypercore.git && cd hypercore
make build snapshot-helper
# Add the restore helper to the guest image, so warm-pool guests can be snapshotted and restored
sudo scripts/prepare-snapshot-rootfs.sh rootfs.img rootfs-snapshot.img bin/hypercore-restore-init
# Install the build, Firecracker, containerd, the kernel and the image into /opt/hypercore
sudo python3 scripts/install-local.py --binary bin/containerd-shim-hypercore-example \
  --binary-sha256 "$(sha256sum bin/containerd-shim-hypercore-example | cut -d' ' -f1)" \
  --rootfs rootfs-snapshot.img --rootfs-sha256 "$(sha256sum rootfs-snapshot.img | cut -d' ' -f1)"

# A private token, readable only by you
mkdir -p ~/.config/hypercore
(umask 077; set -C; openssl rand -hex 32 > ~/.config/hypercore/runtime.token)
export HYPERCORE_TOKEN_FILE=~/.config/hypercore/runtime.token

# Each in its own terminal
sudo /opt/hypercore/bin/hypercore-containerd
sudo hypercore warm serve --pool default --hac /opt/hypercore/hac.toml --capacity 4
sudo hypercore api --hac /opt/hypercore/hac.toml --warm-pool default --token-file "$HYPERCORE_TOKEN_FILE"
```

Each warm guest uses 512 MiB, and `warm serve` refuses a capacity that would leave less than 4 GiB of host memory free, so `--capacity 4` needs about 6 GiB available. A create leases a warm guest whether or not it names the pool (`{"restore_pool":"default"}`); if none is ready it fails rather than cold-booting. More detail: [docs/runtime-api.md](docs/runtime-api.md).

### Low-level CLI

Without the API, the CLI creates one VM from a `hac.toml` in the current directory. Set `interface` to the host interface shown by `ip -4 route show default`.

```toml
[hardware]
cores = 1
memory = 512
kernel = "/opt/hypercore/images/vmlinux"
drive = "/opt/hypercore/images/rootfs.img"
ref = "docker.io/library/alpine@sha256:029a752048e32e843bd6defe3841186fb8d19a28dae8ec287f433bb9d6d1ad85"
interface = "<host interface>"
```

```sh
sudo hypercore spawn --provider firecracker   # use the VM ID it returns
sudo hypercore attach "$vm_id"
sudo hypercore stop "$vm_id"
```

## Use it with agents

- Python: [`sdk/python/hypercore.py`](sdk/python/hypercore.py), a single-file `/v1` client (create, exec, streamed exec, files, delete).
- TypeScript: [`sdk/typescript/hypercore.ts`](sdk/typescript/hypercore.ts), the same API for Node.
- An MCP server so Claude, Codex and other agents can use Hypercore VMs as tools is planned; it does not exist yet.

## How it works

```mermaid
flowchart LR
    A["/v1 API"] --> W["Warm pool<br/>(hypercore warm serve)"]
    W --> C[containerd]
    C --> S[Hypercore shim]
    S --> F[Firecracker microVM]
    F --> G[Guest agent]
    G --> R[runc]
```

- **Warm pool.** `hypercore warm serve` keeps guests restored and running, so `POST /v1/vms` leases one instead of booting it, and `DELETE` destroys it.
- **Snapshot restore.** Pool guests restore from a clean Firecracker snapshot, each with its own identity and private disk. Guests that need the network are booted cold instead (`warm serve --boot-cold`).
- **nftables isolation.** A host policy drops guest traffic to cloud metadata, the host and other guests by default.

The shim creates the TAP device and starts the VM with the image snapshot attached as a block device. The guest agent talks to the shim over vsock and runs commands through runc.

## Docs

- [Runtime API](docs/runtime-api.md): `/v1` over HTTP and gRPC, warm pools, streamed exec
- [Benchmarks](docs/benchmarks.md): measured numbers, hardware and how to reproduce them
- [Live demo](demos/live-swarm/README.md): the 100-agent run in the video
- [Cluster](docs/cluster.md): joining several hosts
- [Spawning applications](docs/spawning.md)

## Contributing

Open an issue first for anything bigger than a small fix, so we can agree on the approach.
Run `make prepush` before you push; the real-VM tests in `tests/` need a host with `/dev/kvm`.
PRs are welcome.

## Acknowledgments

- Inspired by and builds on concepts from [Flintlock](https://github.com/liquidmetal-dev/flintlock).
- The guest agent comes from Vistara's fork of [firecracker-containerd](https://github.com/Vistara-Labs/firecracker-containerd).

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Copyright 2024-2026 Vistara Labs.
