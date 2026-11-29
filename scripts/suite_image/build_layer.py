#!/usr/bin/env python3
"""Pack a build_suite.sh suite into a reproducible gzipped tar layer rooted at /opt/suite.

    python3 -I build_layer.py SUITE_DIR OUT.tar.gz

Then add it to the pinned workload image for a warm pool:

    sudo hypercore image extend --warm-pool suite --base docker.io/library/alpine@sha256:... \
        --layer OUT.tar.gz --name localhost/hypercore-suite

and put the printed reference in that pool's hac `ref`.
"""
import gzip
import sys
import tarfile
from pathlib import Path


def add(tar, path, arc, mode):
    info = tarfile.TarInfo(arc)
    info.size, info.mode, info.mtime, info.uid, info.gid = path.stat().st_size, mode, 0, 0, 0
    with path.open("rb") as f:
        tar.addfile(info, f)


def main():
    suite, out = Path(sys.argv[1]), Path(sys.argv[2])
    with open(out, "wb") as raw, gzip.GzipFile(fileobj=raw, mode="wb", mtime=0, compresslevel=6) as gz, \
            tarfile.open(fileobj=gz, mode="w", format=tarfile.PAX_FORMAT) as tar:
        for d in ("opt", "opt/suite", "opt/suite/bin"):
            info = tarfile.TarInfo(d)
            info.type, info.mode, info.mtime = tarfile.DIRTYPE, 0o755, 0
            tar.addfile(info)
        for name in ("suite.tsv", "skip.tsv"):
            if (suite / name).exists():
                add(tar, suite / name, f"opt/suite/{name}", 0o644)
        for b in sorted((suite / "bin").iterdir()):
            add(tar, b, f"opt/suite/bin/{b.name}", 0o755)
    print(out, out.stat().st_size)


if __name__ == "__main__":
    main()
