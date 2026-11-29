# Benchmarks

Every number here comes from a live run of [`demos/live-swarm`](../demos/live-swarm/README.md). Each run is one
click, recorded continuously. The page shows only values returned by live `/v1` calls, and the run is checked
test-for-test against a host reference.

**Create time** is the host-measured duration of `POST /v1/vms` against `hypercore api --warm-pool`. That
call leases a Firecracker microVM that the warm pool has already restored and started, so it measures handing
out a running VM, not booting one. Every guest is a 512 MiB Firecracker microVM running Linux 5.10.

## 100 agents

Hardware: a 32-vCPU, 128 GiB cloud VM with nested KVM, Ubuntu 24.04.

| | |
| --- | --- |
| microVMs per launch | 102: 100 test agents, 1 rogue, 1 peer |
| Create time (n = 102) | median 6.3 ms, max 11.5 ms |
| Work | The Go standard library's tests (2,195 tests in 69 packages, `-test.short`), run 5 times as 20 shards each |
| Results | 10,975: 10,875 PASS, 100 SKIP, 0 FAIL |
| Parity with the host reference | 10,975 / 10,975, checked separately for each of the 5 runs |
| Launch to final state | 11.0 s (all tests done at 10.9 s) |

The rogue agent, in parallel with the tests:

| Probe | Result |
| --- | --- |
| Cloud metadata (169.254.169.254) | BLOCKED: timed out, and the host's nftables `guest-default-drop` counter rose by 1 |
| Host API on its gateway | BLOCKED: timed out, and the drop counter rose by 1 |
| Peer microVM's listener | ISOLATED: no packet left the guest (ARP for the peer fails) |
| Its own disk | WIPED with `rm -rf`, then the VM was deleted through `/v1` and confirmed gone from the inventory |
| Peer afterwards | INTACT: its listener still answered |

Three consecutive takes finished in 14.3 s, 11.2 s and 11.0 s. The first used shards balanced by test count.
The other two balanced on guest time measured in an earlier run (`plan_suite.py --calibrate`).

## 20 agents

Hardware: a 4-vCPU, 16 GB cloud VM with nested KVM, Ubuntu 24.04.

| | |
| --- | --- |
| microVMs per launch | 22: 20 test agents, 1 rogue, 1 peer |
| Create time (n = 22) | median 5.8 ms, max 10.5 ms |
| Results | 2,195: 2,175 PASS, 20 SKIP, 0 FAIL |
| Parity with the host reference | 2,195 / 2,195 |
| Launch to final state | 10.4 s |
| Rogue | the same verdicts as above: BLOCKED, BLOCKED, ISOLATED, WIPED, peer INTACT |

## Reproduce

[`demos/live-swarm/README.md`](../demos/live-swarm/README.md) has the full host setup: the suite image, the warm
pools, the two APIs, the shard plan and the page. `node demos/live-swarm/test/verify.mjs` checks the page itself
against a stub server.

The host isolation policy has its own live suite, [`tests/isolation/firecracker.py`](../tests/isolation/README.md).
