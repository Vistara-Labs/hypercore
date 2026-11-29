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

One click launches 102 microVMs: 100 agents run the Go standard library's test suite five times over, while a rogue agent tries to reach cloud metadata, the host API and a peer. Create time was 6.3 ms median (11.5 ms max), all 10,975 results matched a host reference run test-for-test, and the rogue reached none of its targets, all in 11.0 s from click to final state.

Numbers and hardware: [docs/benchmarks.md](docs/benchmarks.md). Run it yourself: [demos/live-swarm](demos/live-swarm/README.md).
<!-- video link added at launch -->

## Quickstart (`/v1`)

The API listens on loopback only (HTTP 127.0.0.1:8002, gRPC 127.0.0.1:8003). Send the token from your token file as a bearer token.

```sh
AUTH="Authorization: Bearer $(cat "$HYPERCORE_TOKEN_FILE")"

ID=$(curl -sf -X POST -H "$AUTH" http://127.0.0.1:8002/v1/vms | python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])')

curl -sf -X POST -H "$AUTH" -d '{"argv":["uname","-a"]}' http://127.0.0.1:8002/v1/vms/$ID/exec
# {"stdout":"<base64>","stderr":"","exit_code":0}

curl -sf -X DELETE -H "$AUTH" http://127.0.0.1:8002/v1/vms/$ID
```

Add `?stream=1` to the exec URL to receive stdout as newline-delimited JSON while the command runs. From another machine, tunnel the port: `ssh -N -L 8002:127.0.0.1:8002 HOST`.

## Run it on your own box

You need an x86-64 Linux host with `/dev/kvm`, Go, and a guest root filesystem (squashfs) with the Vistara guest agent and runc, built with the [upstream image recipe](https://github.com/Vistara-Labs/firecracker-containerd/tree/1287a7cb7490/tools/image-builder).

```sh
make build snapshot-helper
# Add the restore helper to the guest image, so warm-pool guests can be snapshotted and restored
sudo scripts/prepare-snapshot-rootfs.sh rootfs.img rootfs-snapshot.img bin/hypercore-restore-init
# Install the build, Firecracker 1.8.0, the pinned 5.10 kernel and the image into /opt/hypercore
sudo python3 scripts/install-local.py --binary bin/containerd-shim-hypercore-example \
  --binary-sha256 "$(sha256sum bin/containerd-shim-hypercore-example | cut -d' ' -f1)" \
  --rootfs rootfs-snapshot.img --rootfs-sha256 "$(sha256sum rootfs-snapshot.img | cut -d' ' -f1)"

# A private token, readable only by you
mkdir -p ~/.config/hypercore
(umask 077; set -C; openssl rand -hex 32 > ~/.config/hypercore/runtime.token)
export HYPERCORE_TOKEN_FILE=~/.config/hypercore/runtime.token

# Each in its own terminal
sudo /opt/hypercore/bin/hypercore-containerd
sudo hypercore warm serve --pool default --hac /opt/hypercore/hac.toml --capacity 20
sudo hypercore api --hac /opt/hypercore/hac.toml --warm-pool default --token-file "$HYPERCORE_TOKEN_FILE"
```

Each warm guest uses 512 MiB, and `warm serve` refuses a capacity that would leave less than 4 GiB of host memory free. More detail: [docs/runtime-api.md](docs/runtime-api.md).

## Usage

- [Single-node HTTP and gRPC API, warm pools, and the TypeScript and Python clients](docs/runtime-api.md)

- [Joining the hypercore cluster](docs/cluster.md)

- [Spawning applications on hypercore](docs/spawning.md)

## Getting Started

### Linux KVM development setup

Use an x86-64 Linux host with KVM and Go 1.23 or later.

```bash
ls -l /dev/kvm
git clone https://github.com/vistara-labs/hypercore.git
cd hypercore
make build
go test ./...
```

The Firecracker path requires a host kernel with device mapper thin provisioning, a Firecracker executable at `/usr/bin/firecracker`, containerd, CNI plugins and the built Hypercore shim. The repository's `scripts/containerd.sh` starts its own containerd with a devmapper snapshotter at `/var/lib/hypercore/containerd.sock`. Put the shim and helper binaries in `/opt/hypercore/bin`. Run the script as root in a separate terminal.

The guest needs a kernel and a root filesystem with overlay-init, the matching Vistara VM agent, and runc. The workload image referenced by `ref` is pulled separately. To run the CLI directly, create `hac.toml` in the directory where you run it. Fill in the host interface shown by `ip -4 route show default`.

```toml
[hardware]
cores = 1
memory = 512
kernel = "/opt/hypercore/images/vmlinux"
drive = "/opt/hypercore/images/rootfs.img"
ref = "docker.io/library/alpine@sha256:029a752048e32e843bd6defe3841186fb8d19a28dae8ec287f433bb9d6d1ad85"
interface = "<host interface>"
```

```bash
sudo ./bin/hypercore spawn --provider firecracker
# Use the ID returned by a successful spawn.
sudo ./bin/hypercore attach "$vm_id"
sudo ./bin/hypercore stop "$vm_id"
```

### Architecture Overview

- [**Hypercore CLI**](internal/hypercore): The CLI helps perform actions like creating VMs, attaching to them, and cleaning them up, leveraging [`containerd`](https://github.com/containerd/containerd) for pulling images, invoking the `devmapper` snapshotter, and talking with the shim

- [**Hypercore Shim**](pkg/shim): The shim manages the whole VM lifecycle, from provisioning the VM, communicating with the agent, and cleaning up the VM and it's associated resources

- [**VM Agent**](https://github.com/Vistara-Labs/firecracker-containerd/tree/feat-hypercore): The agent is responsible for spawning tasks inside the VM, proxying IO over VSOCK, and handling various API requests defined by containerd. Internally, all actions are directly or indirectly handed off to `runc` for another layer of sandboxing

This diagram shows how various components interact to spawn a VM:

```
               TTRPC                       TTRPC                                 TTRPC/VSOCK                               TTRPC
Hypercore CLI <-----> containerd <-----------------------> Hypercore Shim <-------------------------> VM Agent <----------------------------> runc
                       ` Pull image                         ` Create TAP device for networking         ` Prepare the environment
                                                                                                         for runc by mounting the snapshot
                       ` Invoke snapshotter for raw image   ` Spawn the VM with relevant config/args   ` Forward API requests to runc
                                                              including network interface details      ` Proxy IO for attaching to / spawning
                                                              and attaching the image snapshot           tasks, forwarding logs, etc.
                                                              as a mountable block device
                       ` Spawn shim to create VM
```

### Contributing

Contributions are what make the open-source community such an amazing place to learn, inspire, and create. Any contributions you make are greatly appreciated.


1. Fork the Project
2. Create your Feature Branch (git checkout -b feature/hypespacecore)
3. Commit your Changes (git commit -m 'Add some hypespacecore')
4. Push to the Branch (git push origin feature/hypespacecore)
5. Open a Pull Request

### Acknowledgments

1. Inspired by and builds upon concepts from the Flintlock project.
2. Thanks to all contributors who participate in this project.

## License

Apache License 2.0. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Copyright 2024-2026 Vistara Labs.
