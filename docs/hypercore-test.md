# `hypercore test`

Splits a Go repository's test suite across warm-pool microVMs, one shard per guest, and merges the results.

## Bake once per revision

On the Linux host that serves the pool, from a clean checkout:

```sh
sudo hypercore test bake --repo ~/src/project --pool proj --hac /opt/hypercore/hac.toml
sudo hypercore warm serve --pool proj --hac ~/.cache/hypercore/test/proj/hac.toml --capacity 50
```

`bake` compiles every test package as a static linux/amd64 binary (`CGO_ENABLED=0 go test -c`). It asks each binary for its top-level tests with `-test.list`, which runs nothing. Then it packs the binaries, the tracked repository tree (for `testdata`) and a manifest into one layer under `/opt/hctest`. Finally it bakes that layer into the pool's image with `hypercore image extend` and writes a hac pointing at the new image. Dependencies are compiled into the binaries, so guests run with no network. `--memory` and `--cores` set the guest size in the written hac.

## Run

```sh
hypercore test --pool proj --token-file "$HYPERCORE_TOKEN_FILE" --shards 50 -- go test ./...
```

- **Split.** Packages are balanced on measured time from earlier runs, kept in `timings.json` next to the bake. A package heavier than an even share is split: some parts select exact tests with `-test.run`, and one part skips those with `-test.skip`, so every test runs exactly once. The plan is checked for this before anything starts.
- **Run.** Each shard is one streamed exec in its own leased guest. Only top-level `--- PASS/FAIL/SKIP` lines, panics and unit markers stream back. A unit that exits non-zero also sends the last 64 KiB of its output.
- **Retry.** A shard that crashes, times out or loses its guest is retried once on a fresh guest. If it fails again, it is reported red with the reason. Failing tests are not retried.
- **Check.** A guest whose image does not hold the baked revision is refused.
- **Summary.** Passed, failed and skipped counts of top-level tests (subtests are not counted), each failing test with its own output, listed tests that reported nothing, the slowest shards, and wall time. `--json` prints the merged result.

The command exits non-zero if any test failed or any shard did not complete.
