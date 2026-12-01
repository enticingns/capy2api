"""Scan every blob in every commit reachable from any ref, not just HEAD.

A leak in an old commit stays retrievable by SHA even after the file is fixed,
so history has to be checked separately from the working tree.
"""
import os
import re
import subprocess
import sys

RULES: list[tuple[str, str]] = [
    ("jwt", r"eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\."),
    ("api-key", r"\bsk-[A-Za-z0-9-]{24,}\b"),
    ("capy-session", r"\bsess_[A-Za-z0-9]{20,}\b"),
    ("capy-user", r"\buser_[A-Za-z0-9]{20,}\b"),
    ("capy-org", r"\borg_[A-Za-z0-9]{20,}\b"),
    ("capy-device", r"\bdevice_[A-Za-z0-9]{20,}\b"),
    ("capy-jam", r"\bjam_[0-9A-HJKMNP-TV-Z]{23,}\b"),
    ("capy-device-token", r"\bcapyd_[A-Za-z0-9]{20,}\b"),
    # example.com/.org/.net are the reserved documentation domains: test
    # fixtures and UI placeholders use them, so they are not a leak.
    ("email", r"[A-Za-z0-9._%+-]+@(?!(?:example\.(?:com|org|net)|localhost)\b)"
              r"[A-Za-z0-9.-]+\.(?:com|cn|net|org|io|dev|ai)\b"),
    # Public addresses only: loopback, RFC1918 and link-local are expected in
    # docs and script defaults (127.0.0.1 is everywhere) and are not a leak.
    ("public-ipv4", r"\b(?!10\.|127\.|0\.|169\.254\.|192\.168\.|172\.(?:1[6-9]|2\d|3[01])\.)"
                    r"(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}"
                    r"(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b"),
    ("windows-profile", r"[A-Za-z]:\\+Users\\+[^\\\s\"']+"),
]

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
