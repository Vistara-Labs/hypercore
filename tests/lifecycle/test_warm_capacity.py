import csv
from pathlib import Path
import tempfile
import unittest

from warm_capacity import append_csv, initialize_csv


class AppendCSVTests(unittest.TestCase):
    def test_appends_raw_failure_and_summary_without_rewriting_header(self):
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "capacity.csv"
            initialize_csv(output)
            append_csv(output, "nested GCP, n2-standard-4", 20, 10, 1,
                       {"phase": "wave-1", "guest_id": "guest-1", "error": "command timeout"})
            append_csv(output, "nested GCP, n2-standard-4", 20, 10, 2,
                       {"phase": "summary", "error_count": 1, "checkout_count": 0})

            with output.open(newline="") as source:
                rows = list(csv.DictReader(source))

        self.assertEqual(["wave-1", "summary"], [row["phase"] for row in rows])
        self.assertEqual("command timeout", rows[0]["error"])
        self.assertEqual("1", rows[1]["error_count"])
        self.assertEqual("20", rows[1]["capacity"])
        self.assertEqual("10", rows[1]["concurrency"])


if __name__ == "__main__":
    unittest.main()
