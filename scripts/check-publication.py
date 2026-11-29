"""Scan the nominated Git tree, commit deltas, messages and identities before sharing."""
import argparse
import os
from pathlib import Path
import subprocess
import tempfile


def git(*args):
    return subprocess.check_output(["git", *args])


def commit(ref):
    return git("rev-parse", "--verify", "--end-of-options", ref + "^{commit}").decode().strip()


def sensitive_path(path):
    name = path.name.lower()
    return (
        bool({".aws", ".ssh", ".gnupg", ".kube", ".terraform"} & set(path.parts))
        or name in {".env", ".netrc", ".npmrc", ".pypirc", "credentials.json",
                    "application_default_credentials.json", "id_rsa", "id_ed25519"}
        or (name.startswith(".env.") and name not in {".env.example", ".env.sample", ".env.template"})
        or name.endswith((".p12", ".pfx", ".tfstate", ".tfstate.backup", ".key"))
    )


def check(base, head):
    tip = commit(head)
    revisions = tip
    if base:
        parent = commit(base)
        if subprocess.run(["git", "merge-base", "--is-ancestor", parent, tip]).returncode:
            raise SystemExit("Base must be an ancestor of the proposed head")
        revisions = parent + ".." + tip
    changed_paths = git("log", "--root", "--format=", "--no-renames",
                        "--diff-merges=first-parent", "--diff-filter=AMCT", "--name-only",
                        "-z", revisions)
    if any(sensitive_path(Path(os.fsdecode(path))) for path in changed_paths.split(b"\0") if path):
        raise SystemExit("Outgoing history contains a sensitive filename; inspect every commit locally")
    record = git("log", "--no-show-signature", "--format=%B%n%an <%ae>%n%cn <%ce>", revisions)
    added = git("log", "--format=", "--no-ext-diff", "--no-textconv", "--no-renames",
                "--diff-merges=first-parent", "--unified=0", "-p", revisions)
    additions = b"\n".join(line for line in added.splitlines() if line.startswith(b"+"))
    private_file = os.environ.get("HYPERCORE_PRIVATE_TERMS")
    terms = []
    if private_file:
        terms = Path(private_file).read_bytes().splitlines()
        if not terms or any(not term.strip() for term in terms):
            raise SystemExit("Expected a nonempty private terms file with one literal per line")
        reviewed = (record + b"\n" + additions).lower()
        terms = [term.strip().lower() for term in terms]
        if any(term in reviewed for term in terms):
            raise SystemExit("A local private term occurs in outgoing content, paths, or commit metadata")
    with tempfile.TemporaryDirectory(prefix="hypercore-publication-") as tmp:
        tmp = Path(tmp)
        config = tmp / "rules.toml"
        config.write_text("[extend]\nuseDefault = true\n")
        ignore = tmp / "empty-ignore"
        ignore.touch()
        flags = ["--redact", "--no-banner", "--config", str(config),
                 "--gitleaks-ignore-path", str(ignore), "--ignore-gitleaks-allow"]
        scanner = ["gitleaks"]
        subprocess.run(scanner + ["git", *flags, "--log-opts=" + revisions + " --diff-merges=first-parent", "."], check=True)
        subprocess.run(scanner + ["stdin", *flags], input=record, check=True)
        snapshot = tmp / "tree"
        snapshot.mkdir()
        # Scan the actual committed blobs, including export-ignored files. Treat a
        # symlink's target as plain text so inspection never follows it outside Git.
        for entry in git("ls-tree", "-rz", tip).split(b"\0"):
            if not entry:
                continue
            meta, name = entry.split(b"\t", 1)
            _, kind, oid = meta.split()
            path = Path(os.fsdecode(name))
            if sensitive_path(path):
                raise SystemExit("Snapshot contains a sensitive filename; review the candidate locally")
            if kind != b"blob":
                raise SystemExit("Unscanned submodule in release tree")
            dest = snapshot / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            blob = git("cat-file", "blob", oid)
            if terms and any(term in blob.lower() or term in name.lower() for term in terms):
                raise SystemExit("Destination tree contains a local private term")
            dest.write_bytes(blob)
        subprocess.run(scanner + ["dir", *flags, "--max-archive-depth=2", str(snapshot)], check=True)
    print("Scanned commit history, metadata, and the destination tree.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--all", action="store_true", help="scan every commit reachable from head")
    parser.add_argument("refs", nargs="+", metavar="ref")
    args = parser.parse_args()
    expected = 1 if args.all else 2
    if len(args.refs) != expected:
        parser.error("provide BASE HEAD or --all HEAD")
    check(None if args.all else args.refs[0], args.refs[-1])
