import csv
from pathlib import Path
import tempfile
import unittest

from summarize_warm_capacity import CELLS, summarize
from warm_capacity import append_csv, initialize_csv


ENVIRONMENT = "bare metal, AX41, eu-central"


def write_cell(directory, capacity, concurrency, slow_tail=False):
    path = directory / f"pool-{capacity}-concurrency-{concurrency}.csv"
    initialize_csv(path)
    append_csv(path, ENVIRONMENT, capacity, concurrency, 0,
               {"phase": "initial-fill", "ready_count": capacity,
                "devmapper_free_bytes": 1_000_000_000_000,
                "devmapper_required_bytes": capacity * 1000,
                "filesystem_free_bytes": 1_000_000_000_000,
                "filesystem_required_bytes": capacity * 2000})
    for index in range(20):
        latency = 101 if slow_tail and index == 19 else 40
        append_csv(path, ENVIRONMENT, capacity, concurrency, index + 1,
                   {"phase": "wave-1", "guest_id": f"guest-{capacity}-{concurrency}-{index}",
                    "latency_ms": latency})
    append_csv(path, ENVIRONMENT, capacity, concurrency, 21,
               {"phase": "refill", "refilled_guests": concurrency, "refill_seconds": 1.0,
                "ready_count": capacity})
    append_csv(path, ENVIRONMENT, capacity, concurrency, 22,
               {"phase": "churn-complete", "churn_seconds_requested": 300,
                "churn_seconds_actual": 301})
    append_csv(path, ENVIRONMENT, capacity, concurrency, 23,
               {"phase": "summary", "unique_guests": 20, "checkout_count": 20,
                "checkout_p50_ms": 40, "checkout_p99_ms": 40,
                "refill_failures": 0, "error_count": 0, "ready_count": capacity,
                "churn_seconds_requested": 300, "churn_seconds_actual": 301})


class WarmCapacitySummaryTests(unittest.TestCase):
    def prepare_matrix(self, directory, slow_cell=None):
        for capacity, concurrency in CELLS:
            write_cell(directory, capacity, concurrency,
                       slow_tail=(capacity, concurrency) == slow_cell)

    def test_accepts_complete_clean_matrix(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            self.prepare_matrix(directory)
            output = directory / "summary.md"
            self.assertTrue(summarize(directory, output, ENVIRONMENT))
            report = output.read_text()
        self.assertIn("Overall: **PASS**", report)
        self.assertIn("| 100 | 50 | 20 | 40.000 | 40.000", report)

    def test_fails_100_guest_p99_target(self):
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            self.prepare_matrix(directory, slow_cell=(100, 50))
            output = directory / "summary.md"
            self.assertFalse(summarize(directory, output, ENVIRONMENT))
            report = output.read_text()
        self.assertIn("100-guest checkout target missed", report)
        self.assertIn("Overall: **FAIL**", report)


if __name__ == "__main__":
    unittest.main()
