"""Validate expected executable payloads and the startup script in a release tarball."""
import os
from pathlib import Path
import sys
import tarfile

BINS = {
    "cloud-hypervisor", "containerd", "containerd-shim", "containerd-shim-runc-v2",
    "containerd-shim-hypercore-example", "firecracker", "firewall", "host-local",
    "hypercore", "hypercore-containerd", "ptp", "runc", "tc-redirect-tap",
}
expected = {"hypercore", "hypercore/bin"} | {f"hypercore/bin/{name}" for name in BINS}
private_file = os.environ.get("HYPERCORE_PRIVATE_TERMS")
terms = []
if private_file:
    terms = [line.strip().lower() for line in Path(private_file).read_bytes().splitlines()]
    if not terms or not all(terms):
        raise SystemExit("Expected a nonempty private terms file with one literal per line")
startup = Path(__file__).resolve().parents[1].joinpath("scripts/containerd.sh").read_bytes()
seen = set()
with tarfile.open(sys.argv[1], "r|gz") as archive:
    for member in archive:
        if member.name not in expected or member.name in seen:
            raise SystemExit("Unexpected or duplicate release archive entry")
        seen.add(member.name)
        if member.name in {"hypercore", "hypercore/bin"}:
            ok = member.isdir()
        elif member.name == "hypercore/bin/hypercore":
            ok = member.issym() and member.linkname == "containerd-shim-hypercore-example"
        else:
            ok = member.isfile() and member.size > 0 and member.mode & 0o111
            if ok:
                with archive.extractfile(member) as stream:
                    if member.name == "hypercore/bin/hypercore-containerd":
                        ok = member.size == len(startup) and stream.read(len(startup)) == startup
                    else:
                        # ELF64, little-endian, x86_64. Reject scripts, credentials
                        # or unexpected architectures substituted for executable files.
                        header = stream.read(20)
                        ok = header.startswith(b"\x7fELF\x02\x01") and header[18:20] == b"\x3e\x00"
                        if terms:
                            overlap = max(map(len, terms)) - 1
                            window = header.lower()
                            while True:
                                block = stream.read(1024 * 1024).lower()
                                window += block
                                if any(term in window for term in terms):
                                    raise SystemExit("Private term detected in packaged executable")
                                if not block:
                                    break
                                window = window[-overlap:] if overlap else b""
        if not ok:
            raise SystemExit(f"Invalid release payload: {member.name}")
if expected != seen:
    raise SystemExit("Required files are missing from release archive")
print("Verified release layout, script, and executable headers")
