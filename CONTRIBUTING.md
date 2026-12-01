# Contributing to Hypercore

Thanks for helping. Small fixes can go straight to a pull request. For anything bigger, open an issue first so we can agree on the approach before you write it.

## Set up

Hypercore runs Firecracker microVMs, so the full runtime needs Linux with `/dev/kvm`. Follow [Run it on your own box](README.md#run-it-on-your-own-box) to build and install it.

You can work on most of the code without KVM:

| Where you are | What runs |
|---|---|
| Linux, no KVM (a laptop VM, CI) | Build, `go vet`, all Go unit tests, the Python unit tests |
| macOS | Packages that don't import containerd or netlink, such as `pkg/network` policy rendering and `internal/warmpool`. Cross-check the rest with `GOOS=linux go vet ./...` |
| Linux with KVM, as root | Everything above, plus the real-VM suites in `tests/` |

Go and Python versions: the Go version in `go.mod`, and Python 3.9 or newer.

## Before you push

Run this on Linux from a clean tree (commit or set aside your changes first):

```sh
make prepush            # or: make prepush BASE=upstream/main
```

`prepush` runs what CI runs:

- `scripts/check-publication.py BASE HEAD` scans every outgoing commit with [gitleaks](https://github.com/gitleaks/gitleaks), and checks for private hosts, cloud IDs and local paths. Install gitleaks first.
- `go mod verify`, `go vet ./...` and `go test -race ./...`.
- The Python unit tests under `tests/`, `make build` and `make snapshot-helper`.

Also run `make lint` (golangci-lint). CI runs it on every pull request.

## Real-VM tests

The suites in `tests/isolation` and `tests/lifecycle` boot real Firecracker guests. They need a dedicated Linux host with `/dev/kvm`, root, and Hypercore installed as in the README. Without KVM they exit with code 77, which means skipped, not passed. CI cannot run them, so a change to the shim, networking, snapshots or the warm pool should say in the pull request which suites you ran, on what kind of host, and the result.

- `sudo python3 tests/isolation/firecracker.py`: guest network isolation and the egress allowlist. See [tests/isolation/README.md](tests/isolation/README.md).
- `tests/lifecycle/*.py`: cold start, snapshot restore, warm pools and recovery. Most scripts take `--help` for their inputs; the rest describe them in their docstring.

The `test_*.py` files next to them are plain unit tests and run anywhere (`make test-python`).

## Pull requests

- One change per pull request, with tests for new behavior. For a bug, add a test that fails without the fix.
- Measured numbers in docs or pull requests need the machine, the span measured and the number of runs next to them, as in [docs/benchmarks.md](docs/benchmarks.md).
- Don't commit tokens, keys, cloud project IDs, private hostnames or home-directory paths. `prepush` checks for these.
- By contributing, you agree that your contribution is licensed under the [Apache License 2.0](LICENSE).
