#!/usr/bin/env python3
"""Run the baked Go test suite once on the host as the parity reference, and split it into shards.

    sudo python3 -I plan_suite.py SUITE_DIR --shards 20 --out plan.json

SUITE_DIR comes from scripts/sharded_ci/build_suite.sh (bin/, suite.tsv, skip.tsv). The reference runs
every binary in -test.short mode, pinned to one CPU to match a 1-vCPU guest, with no network, as nobody,
in an empty directory. plan.json holds every (binary, test) -> status from that run and the shards:
whole packages balanced by test count, each shard labeled by its largest package, no label repeated.
Every test lands in exactly one shard.
"""
import argparse
import json
import os
import re
import shutil
import subprocess
import tempfile
import time
from pathlib import Path

RESULT = re.compile(r"^--- (PASS|FAIL|SKIP): (\S+) \(([\d.]+)s\)$")
START_S = 0.05     # process start and binary load per exec, on top of the tests' own durations
FLAGS = "-test.short -test.count=1 -test.v"


def load_suite(d):
    skips = {}
    if (d / "skip.tsv").exists():
        for row in (d / "skip.tsv").read_text().splitlines():
            b, names = row.split("\t")
            skips.setdefault(b, set()).update(names.split("|"))
    suite = []
    for row in (d / "suite.tsv").read_text().splitlines():
        pkg, binary, _, _ = row.split("\t")
        out = subprocess.run([str(d / "bin" / binary), "-test.list", ".*"], capture_output=True, text=True, check=True).stdout
        skip = sorted(skips.get(binary, ()))
        names = [n for n in out.split() if re.fullmatch(r"(Test|Example|Fuzz)\w*", n) and n not in skip]
        suite.append({"pkg": pkg, "bin": binary, "names": names, "skip": skip})
    return suite


def skip_flag(skip):
    return f" -test.skip '^({'|'.join(skip)})$'" if skip else ""


def reference(d, suite):
    """Every binary, one after another, on CPU 0 only (Go sizes GOMAXPROCS from the affinity mask)."""
    statuses, t0 = {}, time.monotonic()
    for b in suite:
        sb = Path(tempfile.mkdtemp())
        shutil.copy(d / "bin" / b["bin"], sb / "t")
        os.chmod(sb, 0o755); os.chmod(sb / "t", 0o755)
        p = subprocess.run(["taskset", "-c", "0", "unshare", "-n", "setpriv", "--reuid=nobody", "--regid=nogroup", "--clear-groups",
                            "env", "-i", "HOME=/tmp", "PATH=/usr/bin:/bin", "sh", "-c",
                            f"cd \"$1\" && ./t {FLAGS}{skip_flag(b['skip'])}", "sh", str(sb)], capture_output=True, text=True)
        shutil.rmtree(sb, ignore_errors=True)
        got = {m[2]: (m[1], float(m[3])) for m in map(RESULT.match, (p.stdout + p.stderr).splitlines()) if m}
        if p.returncode != 0 or set(got) != set(b["names"]):
            raise SystemExit(f"reference run of {b['bin']} is not clean: rc={p.returncode}, "
                             f"{len(got)} results for {len(b['names'])} tests")
        for name, st in got.items():
            statuses[(b["bin"], name)] = st
    return time.monotonic() - t0, statuses


def fit_guest_model(old_plan, run, secs):
    """Least-squares fit of measured guest shard time = a + b * binaries + c * host seconds, from a recorded
    take (record.mjs run JSON) of old_plan. Returns (a, b, c) in seconds."""
    shards = {s["label"]: s for s in old_plan["shards"]}
    rows = []
    for r in run["shards"]:
        s = shards.get(r["label"])
        if s and r.get("ok") and r.get("ms"):
            bins = [u["bin"] for u in s["units"]]
            rows.append((1.0, float(len(bins)), sum(secs[b] for b in bins), r["ms"] / 1000))
    if len(rows) < 3:
        raise SystemExit("calibration run has too few passing shards of this plan")
    m = [[sum(x[i] * x[j] for x in rows) for j in range(3)] for i in range(3)]
    v = [sum(x[i] * x[3] for x in rows) for i in range(3)]
    for i in range(3):   # Gauss-Jordan on the 3x3 normal equations
        piv = max(range(i, 3), key=lambda r: abs(m[r][i])); m[i], m[piv], v[i], v[piv] = m[piv], m[i], v[piv], v[i]
        for r in range(3):
            if r != i and m[i][i]:
                f = m[r][i] / m[i][i]; m[r] = [a - f * b for a, b in zip(m[r], m[i])]; v[r] -= f * v[i]
    a, b, c = (v[i] / m[i][i] for i in range(3))
    return a, max(b, 0.0), max(c, 0.0)


def plan(suite, statuses, n, model=None):
    """Whole packages only. The n largest packages seed one shard each, so every shard is labeled by a
    different package. Without a model, the rest go, largest first, to the shard with the fewest tests.
    With a guest model (a, b, c) fitted from a recorded take, they go to the shard with the lowest
    predicted guest time, so the slowest guest finishes as early as possible."""
    pkgs = sorted(suite, key=lambda b: (-len(b["names"]), b["pkg"]))
    if len(pkgs) < n:
        raise SystemExit(f"{len(pkgs)} packages cannot fill {n} shards with distinct labels")
    secs = {b["bin"]: sum(statuses[(b["bin"], t)][1] for t in b["names"]) + START_S for b in suite}
    shards = [{"units": [b], "tests": len(b["names"]), "s": secs[b["bin"]]} for b in pkgs[:n]]
    if model:
        a, kb, kc = model
        guest = lambda s: a + kb * len(s["units"]) + kc * s["s"]
        # Fewest tests first, as long as the shard's predicted guest time stays under a cap just above the mean;
        # otherwise the shard that would finish soonest. Tiles stay near the same test count and no guest runs long.
        cap = 1.06 * (n * a + kb * len(pkgs) + kc * sum(secs.values())) / n
        for b in sorted(pkgs[n:], key=lambda b: (-(kb + kc * secs[b["bin"]]), b["pkg"])):
            add = kb + kc * secs[b["bin"]]
            fits = [s for s in shards if guest(s) + add <= cap]
            s = min(fits, key=lambda s: (s["tests"], guest(s))) if fits else min(shards, key=lambda s: (guest(s) + add, s["tests"]))
            s["units"].append(b); s["tests"] += len(b["names"]); s["s"] += secs[b["bin"]]
        # One heavy binary can still be the long pole (crypto/cipher). While it helps, move the slowest shard's
        # heaviest single test to the shard predicted to finish first: it runs there alone (-test.run '^Name$')
        # and is skipped where it was (-test.skip), so it still runs exactly once.
        for _ in range(8):
            hi, lo = max(shards, key=guest), min(shards, key=guest)
            cands = [(statuses[(u["bin"], t)][1], i, t) for i, u in enumerate(hi["units"]) for t in u["names"] if len(u["names"]) > 1]
            if not cands or hi is lo:
                break
            dur, i, t = max(cands)
            if max(guest(hi) - kc * dur, guest(lo) + kb + kc * dur) > guest(hi) - 0.3:
                break
            u = hi["units"][i]
            hi["units"][i] = {**u, "names": [x for x in u["names"] if x != t], "skip": sorted(set(u["skip"]) | {t})}
            hi["tests"] -= 1; hi["s"] -= dur
            lo["units"].append({**u, "names": [t], "run": [t]}); lo["tests"] += 1; lo["s"] += dur + START_S
        for s in shards:
            s["guest_s"] = round(guest(s), 2)
    cap = max(max(s["s"] for s in shards), 1.5 * sum(secs.values()) / n)   # keep slow packages off the long pole
    for b in ([] if model else pkgs[n:]):
        fits = [s for s in shards if s["s"] + secs[b["bin"]] <= cap] or shards
        s = min(fits, key=lambda s: (s["tests"], s["s"]))
        s["units"].append(b); s["tests"] += len(b["names"]); s["s"] += secs[b["bin"]]
    out = []
    for s in shards:
        units = s["units"]
        expect = {f"{b['bin']}\t{t}": statuses[(b["bin"], t)][0] for b in units for t in b["names"]}
        est = sum(statuses[(b["bin"], t)][1] for b in units for t in b["names"]) + START_S * len(units)
        out.append({"label": units[0]["pkg"], "pkgs": list(dict.fromkeys(b["pkg"] for b in units)),
                    "units": [{"bin": b["bin"], "pkg": b["pkg"], "run": b.get("run"), "skip": b["skip"]} for b in units],
                    "tests": len(expect), "est_s": round(est, 2), **({"guest_s": s["guest_s"]} if "guest_s" in s else {}), "expect": expect})
    return sorted(out, key=lambda s: s["label"])


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("suite", type=Path)
    ap.add_argument("--shards", type=int, default=20)
    ap.add_argument("--out", type=Path, required=True)
    ap.add_argument("--calibrate", nargs=2, type=Path, metavar=("OLD_PLAN", "RUN_JSON"),
                    help="balance by guest time fitted from a recorded take (record.mjs run JSON) of OLD_PLAN")
    a = ap.parse_args()
    suite = load_suite(a.suite)
    wall, statuses = reference(a.suite, suite)
    model = None
    if a.calibrate:
        secs = {b["bin"]: sum(statuses[(b["bin"], t)][1] for t in b["names"]) + START_S for b in suite}
        model = fit_guest_model(json.loads(a.calibrate[0].read_text()), json.loads(a.calibrate[1].read_text()), secs)
        print(f"guest model: {model[0]:.2f}s + {model[1]:.2f}s per binary + {model[2]:.2f} x host seconds")
    shards = plan(suite, statuses, a.shards, model)
    seen = [k for s in shards for k in s["expect"]]
    assert len(seen) == len(set(seen)) == len(statuses), "every test must land in exactly one shard"
    counts = {s: sum(1 for v in statuses.values() if v[0] == s) for s in ("PASS", "SKIP", "FAIL")}
    doc = {"flags": FLAGS, "reference": {"where": "host, 1 CPU (taskset -c 0), no network, as nobody", "wall_s": round(wall, 2),
                                          **{k.lower(): v for k, v in counts.items()}},
           "total": len(statuses), "packages": len(suite), "shards": shards}
    a.out.write_text(json.dumps(doc, indent=1))
    print(f"reference: {len(statuses)} tests in {len(suite)} packages, {counts}, {wall:.1f}s on 1 CPU")
    for s in shards:
        print(f"  {s['label']:<24} +{len(s['pkgs']) - 1:<2} {s['tests']:>4} tests  ~{s['est_s']:.2f}s host"
              + (f"  ~{s['guest_s']:.1f}s guest" if "guest_s" in s else ""))


if __name__ == "__main__":
    main()
