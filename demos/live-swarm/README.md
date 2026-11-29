# Hypercore live swarm

One click starts every microVM the host can hold. Each one runs a real slice of the Go standard library's
test suite, while a rogue agent tries to break out. Every number on the page comes from a live `/v1` call
made through `serve.py` on the host. There is no replay data and there are no fallback values.

## What happens on Launch

1. **Spawn.** `serve.py` sends every `POST /v1/vms` at once from the host and times each one there. Test
   guests come from a warm pool (`hc-api --warm-pool suite`): already restored, already running microVMs.
   The rogue and its peer come from a networked warm pool (`--warm-pool wnet` on a second API) that sits
   behind the host's nftables guest policy.
2. **Test.** Each test guest runs one shard of the suite baked into its image (`/opt/suite/bin`), as one
   streamed exec (`POST /v1/vms/{id}/exec?stream=1`). The tile counts `--- PASS` lines as the guest prints
   them. When every shard is done, the union of all guest results is compared test-for-test with a host
   reference run (`plan_suite.py`). Any missing, extra, duplicated or different result fails the run, and
   the page shows it.
3. **Rogue, in parallel.** From inside its guest, the rogue probes cloud metadata, the host API on its
   gateway, and the peer's listener, one after another. A probe is **BLOCKED** only when it times out *and*
   the host policy's `guest-default-drop` counter rises. The peer reads **ISOLATED** when no packet leaves
   (ARP for the peer fails). The rogue then runs `rm -rf` on its own workspace, is deleted through `/v1`,
   and is confirmed gone from the inventory. The peer then proves its listener still answers: **INTACT**.

HUD: **MACHINES** (live microVMs), **SPAWN** (median host-measured create time), **TESTS PASSED** (live
count, then parity with the host reference), **ISOLATION**.

## Set up a host

```sh
# 1) Build the suite: static Go stdlib test binaries that pass in a BusyBox-like sandbox
scripts/suite_image/build_suite.sh ~/suite /path/to/go
scripts/suite_image/mem_filter.sh ~/suite             # tests that need more than a 512 MiB guest -> skip.tsv

# 2) Bake it into the pinned workload image in the warm pool's containerd namespace
python3 -I scripts/suite_image/build_layer.py ~/suite suite-layer.tar.gz
sudo hypercore image extend --warm-pool suite --base docker.io/library/alpine@sha256:... \
    --layer suite-layer.tar.gz --name localhost/hypercore-suite
#    put the printed localhost/hypercore-suite@sha256:... in a copy of your hac as `ref` (hac-suite.toml)

# 3) Pools and APIs
sudo hypercore warm serve --pool suite --hac hac-suite.toml --capacity 20 --lease-ttl 60m
sudo hypercore warm serve --pool wnet --boot-cold --hac hac-net.toml --capacity 2 --lease-ttl 60m
sudo hypercore api --hac hac-suite.toml --warm-pool suite --token-file /etc/hypercore/api-token --http-port 8002 --grpc-port 8003
sudo hypercore api --hac hac-net.toml --warm-pool wnet --token-file /etc/hypercore/api-token --http-port 8004 --grpc-port 8005

# 4) Host reference run and shard plan, then the page
sudo python3 -I demos/live-swarm/plan_suite.py ~/suite --shards 20 --out plan.json
sudo python3 -I demos/live-swarm/serve.py --port 8790 --api http://127.0.0.1:8002 --cold-api http://127.0.0.1:8004 \
    --token-file /etc/hypercore/api-token --restore-pool suite --cold-pool wnet --count 22 --concurrency all \
    --nft-counters --skip-pool-check --suite-plan plan.json
```

Tunnel only the page port (`ssh -N -L 8790:127.0.0.1:8790 HOST`) and open `http://127.0.0.1:8790/`.
`Space` launches and `X` resets (deleting every guest). `?record` hides the controls.

Size `--capacity` and `--shards` to the host. Each guest is 512 MiB, and `warm serve` refuses a capacity
that leaves less than 4 GiB free.

## Scale: 100 agents

`--suite-reps K` runs the whole suite K times, one shard per guest, so 20 shards x 5 runs is 100 test agents
(plus the rogue and peer). Each run is checked against the host reference on its own, and TESTS PASSED is the
total. When tiles get narrower than about 190 px (100 agents at 1080p), the page switches to a dense wall: each agent shows its package, its run (`#3`)
and a live pass count.

```sh
sudo hypercore warm serve --pool suite --hac hac-suite.toml --capacity 100 --lease-ttl 60m
sudo python3 -I demos/live-swarm/serve.py ... --count 102 --suite-reps 5 --suite-plan plan.json
```

Each warm guest keeps a 512 MiB memory snapshot under `/var/lib/hypercore/pools`. At 100 guests, that is
about 50 GiB written. On a slow disk, mount a size-limited tmpfs there first (`mount -t tmpfs -o size=60g,mode=0700
hc-pools /var/lib/hypercore/pools`). Its contents are gone after unmount or reboot, and the pool rebuilds them.

Under load, every shard pays the same fixed cost to start its exec, so the slowest shard decides when the run
ends. `plan_suite.py --calibrate OLD_PLAN RUN_JSON` fits `guest time = a + b x binaries + c x host seconds`
from a recorded take (the recorder's `*-run.json`) and balances on that prediction. It keeps tiles near the
same test count as long as no shard's predicted time passes a cap just above the mean. If one binary is still
the long pole, it moves that shard's heaviest test into the shard predicted to finish first. The test runs
there alone (`-test.run '^Name$'`) and is skipped where it was, so every test still runs exactly once.

## Record a take

```sh
node demos/live-swarm/record.mjs http://127.0.0.1:8790 1920x1080 recordings/take.mp4
```

The video opens on the frame before the click, ends one second after the final HUD, and is encoded as
1080p30 H.264 with faststart. The recorder fails the take unless every shard passed, parity matched,
metadata and the host API were BLOCKED by the firewall, the peer was ISOLATED and INTACT, the inventory was
empty after reset, and the console was clean. It writes the beat timeline, stills and results to
`live-shots/`.

## Harness

`node demos/live-swarm/test/verify.mjs` drives the page against `test/stub_api.py`, a test double, at phone,
720p and 1080p sizes. It checks the full flow, layout (no clipping or overflow), breach detection with the
policy off, that a failing shard is shown as FAIL, cleanup on reset mid-launch, and that the server serves
nothing but the page. It needs Node 22 or newer and Google Chrome.
