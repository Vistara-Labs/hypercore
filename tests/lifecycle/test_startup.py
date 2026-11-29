import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import startup


class StartupObservations(unittest.TestCase):
    def test_guest_kernel_clock(self):
        with tempfile.TemporaryDirectory() as tmp:
            serial = Path(tmp, "serial")
            serial.write_text("[    0.314159] Run /sbin/overlay-init as init process\r\n")
            self.assertEqual(startup.kernel_init_ns(serial), 314159000)
            serial.write_text("[  0.7] Linux version\n")
            with self.assertRaises(ValueError):
                startup.kernel_init_ns(serial)

    def attach(self, guest_code):
        # Replace only the CLI with a local process that exercises real pipes.
        popen = subprocess.Popen
        def open_fixture(_cmd, **kwargs):
            return popen([sys.executable, "-c", guest_code], **kwargs)
        with patch.object(startup.subprocess, "Popen", side_effect=open_fixture):
            return startup.first_marker("fixture")

    def test_echo_is_not_guest_output(self):
        with self.assertRaisesRegex(RuntimeError, "guest command marker missing"):
            self.attach("import sys; print(sys.stdin.readline(), flush=True)")

    def test_marker_split_across_reads(self):
        now = startup.time.monotonic_ns()
        observed = self.attach("""
import sys, time
command = sys.stdin.readline()
token = command.split()[-1]
sys.stdout.write("guest:")
sys.stdout.flush()
time.sleep(0.02)
print(token, flush=True)
""")
        self.assertGreaterEqual(observed, now)
        self.assertLessEqual(observed, startup.time.monotonic_ns())


if __name__ == "__main__":
    unittest.main()
