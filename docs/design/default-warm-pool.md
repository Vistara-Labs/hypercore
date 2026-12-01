# Decision: a create with no pool leases from `--warm-pool` (#36)

Status: proposed, implemented on branch `issue-36-default-warm-pool`, waiting for a maintainer's yes.

## Problem

With `hypercore api --warm-pool NAME`, `POST /v1/vms` with no body cold-boots a VM. Only `{"restore_pool":"NAME"}` leases a ready guest. The README leads with millisecond creates, so the simplest call people try first is the slow one, and the docs had said both things.

## Options

| | Plain create on a warm-enabled API | Cold boot on that API | Cost |
|---|---|---|---|
| A. Lease by default (recommended) | leases; `413` if none ready | not available; run an API without `--warm-pool` | 3 lines |
| B. A plus `{"cold": true}` | leases; `413` if none ready | explicit opt-in | proto field, SDK args, docs |
| C. Keep today's behavior, document it | cold boot | default | docs only |
| D. Lease, fall back to cold when empty | leases, else cold | implicit | 3 lines |

## Recommendation: A

- The fast path should be the default path. An operator who starts `--warm-pool` has already said how guests should be served.
- No silent fallback (rules out D). A cold boot costs seconds, a restore image and host memory outside the pool's capacity check. Under load, D would turn a full pool into a burst of cold boots, exactly when the host has least room. `413` tells the client to back off or retry.
- Mixed cold and warm serving on one API has no user yet. If one appears, B is additive: add `cold` later without changing A's default.
- A named restore pool (`--restore-pool`) and unknown-pool rejection are unchanged.

## What changed

- `WarmBackend.Create` treats an empty pool as its own pool (`pkg/api/warm.go`).
- Tests in `pkg/api/warm_test.go`: plain create and plain group create lease; an empty pool returns `ResourceExhausted` with no cold boot; a named restore pool still reaches the inner backend; without `--warm-pool` a plain create still cold-boots.
- `README.md` and `docs/runtime-api.md` describe the new default.

## Compatibility

A client that relied on a plain create cold-booting against a warm-enabled API now gets a warm guest, or `413` when the pool is empty. The SDKs' `create()` default (`restore_pool=""`) follows the API, so no SDK change is needed.
