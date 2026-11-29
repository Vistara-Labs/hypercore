#!/usr/bin/env python3
"""Install a checksum-verified x86-64 Hypercore API build on a clean Linux host."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request

BUNDLE_URL = "https://github.com/Vistara-Labs/hypercore/releases/download/0.2.0/hypercore.tar.gz"
BUNDLE_SHA = "538c906061201aeb10b704870f33f29e84e0eb9e02dc28b6f4bb1190f573d58c"
KERNEL_URL = "https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.8/x86_64/vmlinux-5.10.210"
KERNEL_SHA = "e70b306b8c26a7718171f6c39a77cc149606ba190176171fa539974bd3453b2b"
BINARIES = {"containerd", "firecracker", "runc", "host-local", "ptp", "firewall", "tc-redirect-tap", "hypercore-containerd"}
PREFIX = Path("/opt/hypercore")


def sha256(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def verified(source, url, expected, dest):
    if not re.fullmatch("[a-f0-9]{64}", expected):
        raise ValueError("Expected lowercase SHA-256 digest")
    with (source.open("rb") if source else urllib.request.urlopen(url, timeout=60)) as src, dest.open("xb") as out:
        shutil.copyfileobj(src, out)
    if sha256(dest) != expected:
        raise ValueError(f"Checksum mismatch for {dest.name}")


def install_tools(archive, bindir):
    remaining = set(BINARIES)
    with tarfile.open(archive, "r:gz") as tar:
        for member in tar:
            name = Path(member.name).name
            if member.name != f"hypercore/bin/{name}" or name not in BINARIES:
                continue
            if name not in remaining or not member.isfile():
                raise ValueError("Unexpected tool entry in verified bundle")
            remaining.remove(name)
            dst = bindir / name
            with tar.extractfile(member) as src, dst.open("xb") as out:
                shutil.copyfileobj(src, out)
            dst.chmod(0o755)
    if remaining:
        raise ValueError("Required tools missing from verified bundle")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", type=Path, required=True, help="locally built Linux amd64 unified shim/CLI")
    parser.add_argument("--binary-sha256", required=True, help="expected digest from the reviewed build")
    parser.add_argument("--rootfs", type=Path, required=True, help="squashfs containing the matching guest agent and runc")
    parser.add_argument("--rootfs-sha256", required=True)
    parser.add_argument("--runtime-bundle", type=Path, help="offline copy of the pinned dependency bundle")
    parser.add_argument("--kernel", type=Path, help="offline copy of the pinned kernel")
    parser.add_argument("--destdir", type=Path, default=Path("/"),
                        help="existing staging root for a filesystem installation rehearsal")
    args = parser.parse_args()
    destdir = args.destdir.resolve(strict=True)
    prefix = destdir / PREFIX.relative_to("/")
    if not destdir.is_dir() or destdir.stat().st_uid != 0 or destdir.stat().st_mode & 0o022:
        parser.error("Use a root-owned staging directory without group or other write access")
    if sys.platform != "linux" or platform.machine() != "x86_64" or os.geteuid() != 0:
        parser.error("Run as root on x86-64 Linux")
    required = ["ip", "nft", "dmsetup", "losetup", "blockdev", "bc", "mkfs.ext4", "iptables"]
    missing = [tool for tool in required if not shutil.which(tool)]
    if missing or not Path("/dev/kvm").is_char_device():
        parser.error("Host needs /dev/kvm and the documented system tools. Missing tools: " + ", ".join(missing))
    route = subprocess.check_output(["ip", "-j", "-4", "route", "show", "default"], text=True)
    iface = json.loads(route)[0]["dev"]
    if not re.fullmatch(r"[A-Za-z0-9_.:-]{1,15}", iface):
        parser.error("Unsupported default-route interface name")
    links = {destdir/"usr/bin/firecracker": PREFIX/"bin/firecracker", destdir/"usr/local/bin/hypercore": PREFIX/"bin/hypercore"}
    for link, target in links.items():
        if os.path.lexists(link) and (not link.is_symlink() or link.readlink() != target):
            parser.error(f"Existing installation conflicts at {link}")
    prefix.parent.mkdir(parents=True,exist_ok=True)
    with tempfile.TemporaryDirectory(prefix=".hypercore-install-", dir=prefix.parent) as tmp:
        stage = Path(tmp)/"node"
        bindir, images = stage/"bin", stage/"images"
        bindir.mkdir(parents=True); images.mkdir()
        verified(args.runtime_bundle, BUNDLE_URL, BUNDLE_SHA, Path(tmp)/"bundle.tgz")
        install_tools(Path(tmp)/"bundle.tgz", bindir)
        verified(args.kernel, KERNEL_URL, KERNEL_SHA, images/"vmlinux")
        verified(args.rootfs, None, args.rootfs_sha256, images/"rootfs.img")
        cli = bindir/"containerd-shim-hypercore-example"
        verified(args.binary, None, args.binary_sha256, cli)
        with cli.open("rb") as f:
            header = f.read(20)
        if not header.startswith(b"\x7fELF\x02\x01") or header[18:20] != b"\x3e\x00":
            raise ValueError("Provide a Linux x86-64 Hypercore build")
        cli.chmod(0o755)
        (bindir/"hypercore").symlink_to(cli.name)
        subprocess.run([bindir/"hypercore", "api", "--help"], check=True, stdout=subprocess.DEVNULL)
        (stage/"hac.toml").write_text(f"""[hardware]
cores = 1
memory = 512
kernel = "/opt/hypercore/images/vmlinux"
drive = "/opt/hypercore/images/rootfs.img"
interface = "{iface}"
ref = "docker.io/library/alpine@sha256:029a752048e32e843bd6defe3841186fb8d19a28dae8ec287f433bb9d6d1ad85"
""")
        if prefix.exists():
            # An interrupted post-install can be retried. Refuse to replace a
            # populated dev host or a different build.
            for item in stage.rglob("*"):
                dest = prefix / item.relative_to(stage)
                if item.is_dir():
                    continue
                if item.is_symlink():
                    matches = dest.is_symlink() and dest.readlink() == item.readlink()
                else:
                    matches = dest.is_file() and not dest.is_symlink() and sha256(dest) == sha256(item)
                if not matches:
                    raise ValueError(f"Existing installation differs at {dest}")
        else:
            stage.rename(prefix)
        for link, target in links.items():
            link.parent.mkdir(exist_ok=True, parents=True)
            if not link.is_symlink():
                link.symlink_to(target)
    if destdir != Path("/"):
        print("Staged installation verified. Daemons were not started.")
        return
    print("Installed. Start containerd with sudo /opt/hypercore/bin/hypercore-containerd")
    print("Then run sudo hypercore api --hac /opt/hypercore/hac.toml --token-file PATH_TO_PRIVATE_TOKEN")


if __name__ == "__main__":
    main()
