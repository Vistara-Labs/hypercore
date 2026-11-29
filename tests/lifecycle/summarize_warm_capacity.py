"""Validate and summarize a complete bare-metal warm-pool capacity matrix."""
import argparse
import csv
import math
from pathlib import Path
import statistics


CELLS = ((1, 1), (20, 1), (20, 10), (100, 1), (100, 10), (100, 50))


def percentile(values, percentile):
    ordered = sorted(values)
    return ordered[math.ceil(percentile * len(ordered)) - 1]


def read_cell(input_dir, capacity, concurrency, environment):
    path = input_dir / f"pool-{capacity}-concurrency-{concurrency}.csv"
    with path.open(newline="") as source:
        rows = list(csv.DictReader(source))
    summary_rows = [row for row in rows if row["phase"] == "summary"]
    if len(summary_rows) != 1:
        raise ValueError(f"expected one summary row, found {len(summary_rows)}")
    summary = summary_rows[0]
    if any(row["hardware"] != environment for row in rows):
        raise ValueError("hardware labels do not match the requested environment")
    if any(int(row["capacity"]) != capacity or int(row["concurrency"]) != concurrency for row in rows):
        raise ValueError("CSV contains an unexpected capacity/concurrency label")

    checkout_rows = [row for row in rows if row["latency_ms"]]
    latency_ms = [float(row["latency_ms"]) for row in checkout_rows]
    guest_ids = [row["guest_id"] for row in checkout_rows]
    if not latency_ms or any(not guest_id for guest_id in guest_ids):
        raise ValueError("missing successful checkout samples or guest IDs")
    if len(latency_ms) < 20:
        raise ValueError(f"only {len(latency_ms)} checkout samples; require at least 20")

    errors = [row["error"] for row in rows if row["error"]]
    unique_guests = int(summary["unique_guests"])
    checkout_count = int(summary["checkout_count"])
    refill_failures = int(summary["refill_failures"] or 0)
    error_count = int(summary["error_count"])
    last_refill_error = summary.get("last_refill_error", "")
    final_ready = int(summary["ready_count"])
    requested_churn = float(summary["churn_seconds_requested"] or 0)
    actual_churn = float(summary["churn_seconds_actual"] or 0)
    churn_rows = [row for row in rows if row["phase"] == "churn-complete"]
    if len(churn_rows) != 1:
        raise ValueError("missing unique churn-complete observation")
    if (float(churn_rows[0]["churn_seconds_requested"] or 0) != requested_churn or
            float(churn_rows[0]["churn_seconds_actual"] or 0) != actual_churn):
        raise ValueError("churn duration does not match the raw completion row")
    refill_rows = [row for row in rows if row["phase"] in {"refill", "churn-refill"}]
    initial_rows = [row for row in rows if row["phase"] == "initial-fill"]
    if len(initial_rows) != 1 or int(initial_rows[0]["ready_count"] or 0) != capacity:
        raise ValueError("initial pool did not fill to the requested capacity")
    initial = initial_rows[0]
    devmapper_free = int(initial["devmapper_free_bytes"] or 0)
    devmapper_required = int(initial["devmapper_required_bytes"] or 0)
    filesystem_free = int(initial["filesystem_free_bytes"] or 0)
    filesystem_required = int(initial["filesystem_required_bytes"] or 0)
    if devmapper_free < devmapper_required or filesystem_free < filesystem_required:
        raise ValueError("initial storage preflight did not meet the recorded capacity requirement")
    refill_rates = []
    for row in refill_rows:
        elapsed = float(row["refill_seconds"] or 0)
        ready = int(row["ready_count"] or 0)
        filled = int(row["refilled_guests"] or 0)
        if elapsed <= 0 or ready != capacity or filled <= 0:
            raise ValueError("a refill did not reach full capacity or lacks rate data")
        refill_rates.append(filled / elapsed)

    failures = []
    if checkout_count != len(latency_ms) or unique_guests != len(set(guest_ids)) or unique_guests != checkout_count:
        failures.append("checkout count/guest uniqueness mismatch")
    if errors or refill_failures or error_count:
        failures.append("checkout or refill errors recorded")
    if last_refill_error:
        failures.append("last refill error: " + last_refill_error)
    if final_ready != capacity:
        failures.append(f"final ready count {final_ready} != capacity {capacity}")
    if requested_churn < 300 or actual_churn < 300:
        failures.append(f"five-minute churn incomplete ({actual_churn:.1f}s)")

    p50_ms = statistics.median(latency_ms)
    p99_ms = percentile(latency_ms, 0.99)
    if capacity == 100 and (p50_ms > 50 or p99_ms > 100):
        failures.append("100-guest checkout target missed")

    return {
        "capacity": capacity,
        "concurrency": concurrency,
        "samples": len(latency_ms),
        "unique_guests": unique_guests,
        "p50_ms": p50_ms,
        "p99_ms": p99_ms,
        "refill_median_per_second": statistics.median(refill_rates) if refill_rates else 0,
        "devmapper_free_gib": devmapper_free / (1 << 30),
        "filesystem_free_gib": filesystem_free / (1 << 30),
        "refills": len(refill_rows),
        "churn_seconds": actual_churn,
        "errors": error_count,
        "last_refill_error": last_refill_error,
        "failures": failures,
    }


def summarize(input_dir, output, environment):
    results = []
    for capacity, concurrency in CELLS:
        try:
            results.append(read_cell(input_dir, capacity, concurrency, environment))
        except (OSError, ValueError, KeyError) as exc:
            results.append({"capacity": capacity, "concurrency": concurrency,
                            "samples": 0, "unique_guests": 0, "p50_ms": 0,
                            "p99_ms": 0, "refill_median_per_second": 0,
                            "devmapper_free_gib": 0, "filesystem_free_gib": 0,
                            "refills": 0, "churn_seconds": 0, "errors": 0,
                            "last_refill_error": "",
                            "failures": [str(exc)]})

    environment_ok = "bare metal" in environment.casefold() and "ax41" in environment.casefold()
    all_pass = environment_ok and all(not result["failures"] for result in results)
    lines = ["# Warm-pool capacity matrix", "", f"Hardware: {environment}",
             "", "| Pool | Concurrent | Samples | p50 ms | p99 ms | Refill median guests/s | Churn s | Errors | Thin-pool free GiB | Filesystem free GiB | Status |",
             "| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | :--- |"]
    for result in results:
        passed = not result["failures"] and environment_ok
        lines.append(f"| {result['capacity']} | {result['concurrency']} | {result['samples']} "
                     f"| {result['p50_ms']:.3f} | {result['p99_ms']:.3f} "
                     f"| {result['refill_median_per_second']:.3f} | {result['churn_seconds']:.1f} "
                     f"| {result['errors']} | {result['devmapper_free_gib']:.2f} "
                     f"| {result['filesystem_free_gib']:.2f} | {'PASS' if passed else 'FAIL'} |")
        for failure in result["failures"]:
            lines.append(f"\n- `{result['capacity']}/{result['concurrency']}`: {failure}")
    lines.extend(["", f"Overall: **{'PASS' if all_pass else 'FAIL'}**",
                  "", "100-guest acceptance requires p50 <= 50 ms and p99 <= 100 ms "
                  "in every 100-guest concurrency cell, full-pool refill, zero errors, "
                  "unique guest IDs, at least 20 checkout samples per cell, and at least "
                  "300 seconds of churn. The environment label must identify bare metal AX41.", ""])
    output.parent.mkdir(parents=True, exist_ok=True)
    output.write_text("\n".join(lines))
    return all_pass


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--input-dir", required=True, type=Path)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--environment", required=True)
    args = parser.parse_args()
    if not summarize(args.input_dir, args.output, args.environment):
        raise SystemExit(1)


if __name__ == "__main__":
    main()
