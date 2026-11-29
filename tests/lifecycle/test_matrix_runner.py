from pathlib import Path
import subprocess
import tempfile
import unittest


class MatrixRunnerTests(unittest.TestCase):
    def test_refuses_existing_output_to_prevent_stale_summary(self):
        repo = Path(__file__).resolve().parents[2]
        script = repo / "tests/lifecycle/run_warm_capacity_matrix.sh"
        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory) / "results"
            output.mkdir()
            (output / "summary.md").write_text("stale result")
            result = subprocess.run(
                ["bash", str(script), "hac.toml", "536870912", "bare metal, AX41, test",
                 "kernel", "rootfs", "agent", "results"],
                capture_output=True, text=True, check=False, cwd=directory)

        self.assertEqual(2, result.returncode)
        self.assertIn("choose a fresh output directory", result.stderr)


if __name__ == "__main__":
    unittest.main()
