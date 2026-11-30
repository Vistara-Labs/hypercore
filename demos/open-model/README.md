# Open-model demo: 100 agents, 100 worlds, model included

100 coding agents run at once, each in its own Hypercore microVM. A self-hosted open model (Qwen3.8-27B on vLLM, on one rented GPU) drives every agent, and each agent builds an animated three.js world. Each world is checked and recorded inside the agent's own VM.

The harness measures:
- pass rate
- tokens
- tok/s
- wall time
- all-in cost per build and per agent-hour

## How a take works
- **Box.** A warm pool of networked guests runs on an Intel box with nested KVM (`warm serve --boot-cold`). Each guest gets 1 GiB and 1–2 vCPU.
- **Egress.** Guests may open TCP only to the model endpoint, through Hypercore's egress allowlist (`/etc/hypercore/egress-allow.conf`). Cloud metadata, the host, other guests and the internet stay blocked. `guest/probe.mjs` records this from inside a guest.
- **The agent loop.** `host/runner.py` leases one guest per agent and writes `task.json` and the model key into the guest through the files API, never argv. It then streams `node /opt/agent/agent.mjs`. `guest/agent.mjs` has no framework and runs up to 3 rounds:
  1. Ask the model for one `index.html`.
  2. Check it with `guest/check.mjs`, using headless Chromium with SwiftShader WebGL over a CDP pipe. The check fails on any console error, on a missing WebGL context, on a blank canvas (luma stddev), or when two frames 1 s apart don't differ.
  3. On a fail, send the errors and the screenshot back for a fix.
  4. On a pass, record a 4 s `clip.webm` in the page.
- **Files kept per agent.** The runner copies `index.html`, `shot.png`, `clip.webm` and `result.json` out of each VM. It also writes `results.json`, `results.csv`, `summary.json`, and `samples.jsonl` (host CPU and memory, plus vLLM KV-cache, queue and token counters).
- **Video.** `host/make_replay.py` and `host/record_replay.mjs` turn a finished take into the grid video from its own measured timeline. The real clock is always on screen, and failed tiles stay red.
- **Cost table.** `host/compute.py` prices the measured tokens and wall time at list prices.

## Files
| | |
|---|---|
| `guest/agent.mjs`, `guest/check.mjs`, `guest/probe.mjs` | run inside each VM (Node, standard library only) |
| `guest/fixtures/` | good, blank, error and static worlds that the checker must pass or fail |
| `host/runner.py` | one take: lease, stream, collect, sample, live grid at `/` |
| `host/prompts.py`, `host/prompts.json` | 100 seeded unique world specs (10 settings × 10 moods) |
| `host/compute.py` | cost table from `summary.json` files |
| `host/make_replay.py`, `host/record_replay.mjs`, `page/grid.html` | video from a finished take |
| `host/mock_model.py`, `host/stub_api.py` | **local tests only**: a fake model and a fake `/v1` that run agents as local processes. Never used for a reported number. |
| `gpu/serve.sh`, `gpu/bench.sh` | vLLM on the GPU VM (pinned image and model revision), and `vllm bench serve` at concurrency 1, 32, 64 and 100 |
| `box/build-guest.sh`, `box/pool.sh`, `box/egress.sh`, `box/check25.sh` | guest image, pool lifecycle, allowlist, and the teardown check between takes |

## Box requirements found on the first real run
- **Devmapper base size:** containerd's devmapper `base_image_size` must be at least 2GB. The guest is Node plus Chromium, and 512MB fails to unpack.
- **WebGL package:** the guest needs Alpine's `chromium-swiftshader` package. Without it, Chromium has no software WebGL.
- **Host CPU:** 100 Chromium checks on 16 vCPUs push page loads towards 60 s. The check deadline is 150 s (`HC_CHECK_TIMEOUT_S`).
- **Local images:** `warm serve --boot-cold` uses a locally built, digest-pinned image (`hypercore image extend`) without a registry.

## Local test (no GPU, no VMs)
```
python3 -I host/mock_model.py --port 8790 &
python3 -I host/stub_api.py --guest guest --three <dir with three.module.js + three.core.js> --work /tmp/om-work --port 8791 &
echo t > /tmp/tok; echo k > /tmp/key
python3 -I host/runner.py --api http://127.0.0.1:8791 --token-file /tmp/tok --model-key-file /tmp/key \
  --prompts host/prompts.json --agents 20 --endpoint http://127.0.0.1:8790/v1 --node node --vision \
  --title "LOCAL MOCK TEST" --out /tmp/take-local --autostart --exit-when-done
python3 -I host/make_replay.py /tmp/take-local && node host/record_replay.mjs /tmp/take-local /tmp/local.mp4 1
```

Configuration comes from environment variables and flags only (`HC_GPU_ENDPOINT`, `--model-key-file`). The repo holds no endpoints, keys or project settings.
