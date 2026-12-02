"""Scan every blob in every commit reachable from any ref, not just HEAD.

A leak in an old commit stays retrievable by SHA even after the file is fixed,
so history has to be checked separately from the working tree.
"""
import os
import re
import subprocess
import sys

# One rule set, shared with the working-tree scanner.
#
# This file used to carry its own copy, and the copies drifted: a documentation
# address range was exempted in one and not the other, so the same tree passed
# one check and failed the other. Importing removes that failure mode.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from privacy_scan import RULES as _SHARED_RULES  # noqa: E402

# Drop the human-readable description; this scanner only reports the rule name.
RULES: list[tuple[str, str]] = [(name, pattern) for name, pattern, *_ in _SHARED_RULES]

# Project-specific values (this deployment's SSH password, a particular
# machine's client id) must never be written here: this file is committed, so a
# literal secret in it becomes the leak it is meant to catch. Put them in
# scripts/.local-secrets instead — one `name=regex` per line, gitignored.
LOCAL_SECRETS = os.path.join(os.path.dirname(os.path.abspath(__file__)), ".local-secrets")


def load_local_rules() -> list[tuple[str, str]]:
    """Read gitignored, project-specific patterns if present."""
    if not os.path.isfile(LOCAL_SECRETS):
        return []
    rules: list[tuple[str, str]] = []
    with open(LOCAL_SECRETS, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line or line.startswith("#") or "=" not in line:
                continue
            name, pattern = line.split("=", 1)
            rules.append((f"local:{name.strip()}", pattern.strip()))
    return rules


def run(*args: str) -> bytes:
    out = subprocess.run(["git", *args], capture_output=True)
    if out.returncode != 0:
        raise RuntimeError(out.stderr.decode("utf-8", "replace").strip())
    return out.stdout


def main() -> int:
    commits = run("rev-list", "--all").decode().split()
    print(f"commits reachable: {len(commits)}")

    rules = RULES + load_local_rules()
    if load_local_rules():
        print(f"local rules loaded: {len(load_local_rules())} (from scripts/.local-secrets)")

    # Map every blob to the paths/commits that carry it, so a hit names its commit.
    seen: set[str] = set()
    failures = 0
    blobs = run("rev-list", "--all", "--objects").decode("utf-8", "replace").splitlines()
    checked = 0
    for line in blobs:
        parts = line.split(maxsplit=1)
        if len(parts) != 2:
            continue
        sha, path = parts
        if sha in seen:
            continue
        seen.add(sha)
        if path.endswith((".png", ".jpg", ".webp", ".ico", ".wasm", ".gz", ".zst")):
            continue
        try:
            content = run("cat-file", "-p", sha).decode("utf-8", "strict")
        except (RuntimeError, UnicodeDecodeError):
            continue
        checked += 1
        for name, pattern in rules:
            for m in re.finditer(pattern, content):
                line_no = content.count("\n", 0, m.start()) + 1
                failures += 1
                print(f"HIT  {path}@blob{sha[:7]}:{line_no}  [{name}]")

    print()
    if not checked:
        print("ERROR: no blobs examined — refusing to report OK.")
        return 2
    if failures:
        print(f"FAILED: {failures} hit(s) across {checked} blob(s) in history.")
        return 1
    print(f"OK: {checked} blob(s) across {len(commits)} commit(s), no leaks.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
