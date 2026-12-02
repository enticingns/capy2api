#!/usr/bin/env python3
"""privacy_scan.py — block credentials and personal data from entering the repo.

Run before every commit, push, tag and release:

    python scripts/privacy_scan.py            # scan tracked + staged files
    python scripts/privacy_scan.py --all      # scan the whole working tree
    python scripts/privacy_scan.py --msg "commit message here"

Exit code 1 means a hit: stop, fix it, re-run. "Probably fine" is not a pass.

The patterns are deliberately generic. This file is public, so it must not
contain any of the real values it is looking for — otherwise the checker itself
becomes the leak. It also never prints a matched value, only file:line and the
name of the rule.
"""
from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys

# (rule name, regex, note)
RULES: list[tuple[str, str, str]] = [
    # --- platform identifiers -------------------------------------------------
    ("capy-session-id", r"\bsess_[A-Za-z0-9]{20,}\b",
     "Clerk session id"),
    ("capy-user-id", r"\buser_[A-Za-z0-9]{20,}\b",
     "Capy user id"),
    ("capy-org-id", r"\borg_[A-Za-z0-9]{20,}\b",
     "Capy organization id"),
    ("capy-device-id", r"\bdevice_[A-Za-z0-9]{20,}\b",
     "Capy device id"),
    ("capy-jam-id", r"\bjam_[0-9A-HJKMNP-TV-Z]{23,}\b",
     "Capy thread id"),

    # --- credentials ----------------------------------------------------------
    ("jwt", r"\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.",
     "a JWT (header.payload)"),
    ("gateway-api-key", r"\bsk-[A-Za-z0-9-]{24,}\b",
     "an API key"),
    ("capy-device-token", r"\bcapyd_[A-Za-z0-9]{20,}\b",
     "Capy device token"),
    ("bearer-literal", r"\bBearer\s+[A-Za-z0-9._-]{30,}",
     "a literal bearer token"),
    ("private-key", r"-----BEGIN (?:RSA |EC |OPENSSH |PGP )?PRIVATE KEY-----",
     "a private key block"),

    # --- personal / infrastructure -------------------------------------------
    # example.com/.org/.net are the reserved documentation domains, so test
    # fixtures and UI placeholders use them and they are not a leak.
    ("email", r"\b[A-Za-z0-9._%+-]+@(?!(?:example\.(?:com|org|net)|localhost)\b)"
              r"[A-Za-z0-9.-]+\.(?:com|net|org|cn|io|dev|ai)\b",
     "an email address"),
    # Private ranges, plus the three RFC 5737 blocks reserved for documentation
    # (192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24). A documentation address
    # cannot be a real host, so flagging it would only push test fixtures toward
    # using real addresses, which is the opposite of what this rule wants.
    ("public-ipv4", r"\b(?!10\.|127\.|0\.|169\.254\.|192\.168\.|192\.0\.2\.|198\.51\.100\.|203\.0\.113\.)"
                    r"(?:(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\.){3}"
                    r"(?:25[0-5]|2[0-4]\d|1\d\d|[1-9]?\d)\b",
     "a public IPv4 address"),
    ("windows-user-path", r"[A-Za-z]:\\+Users\\+[^\\\s\"']+",
     "a local Windows profile path"),
    # Only a quoted literal counts. Assignments like
    # `const password = $('x').value` are code, not a credential.
    ("inline-password", r"(?i)\b(?:sshpass|password|passwd)\s*[:=]\s*[\"'][^\"']{8,}[\"']",
     "an inline password literal"),
]

# Files that legitimately contain identifier-shaped strings.
ALLOWLIST_SUFFIXES = (
    ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico",
    ".woff", ".woff2", ".ttf", ".wasm",
    ".zst", ".gz", ".zip", ".pdf",
)

# Directories never scanned even with --all.
SKIP_DIRS = {
    ".git", "node_modules", "__pycache__", "dist",
    "out", "auths", "data", "_test", "_re",
}

# Files never scanned even with --all: this is where project-specific patterns
# live, so scanning it would always report the patterns themselves.
SKIP_FILES = {"scripts/.local-secrets", "scripts/privacy_scan.py",
              "scripts/scan_history.py"}

# Rules that are too noisy to apply to this project's own docs/tests.
# model ids look like "vendor/model"; ipv4 in docs is often a placeholder.
SKIP_PATH_RULES: dict[str, set[str]] = {
    "scripts/privacy_scan.py": {"public-ipv4", "email", "bearer-literal"},
}


def _git(root: str | None, *args: str) -> bytes:
    """Run git and return raw stdout bytes.

    Never use text=True here: on Windows that decodes with the system locale
    (cp936 on a Chinese install) while git emits UTF-8, so a non-ASCII path
    comes back mangled. A mangled repo root made os.walk see zero files and the
    scan reported "OK" for an empty sweep — the worst possible failure mode for
    a privacy checker.
    """
    cmd = ["git"]
    if root:
        cmd += ["-C", root]
    cmd += list(args)
    out = subprocess.run(cmd, capture_output=True, check=False)
    if out.returncode != 0:
        raise RuntimeError(out.stderr.decode("utf-8", "replace").strip())
    return out.stdout


def repo_root() -> str:
    try:
        return _git(None, "rev-parse", "--show-toplevel").decode("utf-8", "replace").strip()
    except Exception:
        return os.path.dirname(os.path.dirname(os.path.abspath(__file__)))


def tracked_files(root: str) -> list[str]:
    """Files git would include: tracked plus staged."""
    files: set[str] = set()
    for args in (("ls-files", "-z"),
                 ("diff", "--cached", "--name-only", "--diff-filter=ACMR", "-z")):
        try:
            raw = _git(root, *args)
        except Exception:
            continue
        for name in raw.split(b"\0"):
            if name:
                files.add(name.decode("utf-8", "replace"))
    return sorted(files)


def walk_files(root: str) -> list[str]:
    """Every file in the working tree, minus skips and ignored paths."""
    result: list[str] = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = [d for d in dirnames if d not in SKIP_DIRS and not d.startswith(".git")]
        for name in filenames:
            rel = os.path.relpath(os.path.join(dirpath, name), root)
            if rel.replace("\\", "/") in SKIP_FILES:
                continue
            result.append(rel)
    return sorted(result)


def scan_text(rel: str, text: str) -> list[tuple[str, int, str]]:
    hits: list[tuple[str, int, str]] = []
    skip = SKIP_PATH_RULES.get(rel.replace("\\", "/"), set())
    for rule, pattern, note in RULES:
        if rule in skip:
            continue
        for m in re.finditer(pattern, text):
            line = text.count("\n", 0, m.start()) + 1
            hits.append((rule, line, note))
    return hits


def scan_file(root: str, rel: str) -> list[tuple[str, int, str]]:
    if rel.lower().endswith(ALLOWLIST_SUFFIXES):
        return []
    path = os.path.join(root, rel)
    try:
        if os.path.getsize(path) > 4 * 1024 * 1024:
            return []
        with open(path, "r", encoding="utf-8", errors="strict") as f:
            text = f.read()
    except (UnicodeDecodeError, OSError):
        return []  # binary or unreadable: suffix rules already cover the risky kinds
    return scan_text(rel, text)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--all", action="store_true", help="scan the whole working tree")
    ap.add_argument("--msg", default="", help="also scan a commit message")
    args = ap.parse_args()

    root = repo_root()
    if not os.path.isdir(root):
        print(f"ERROR: resolved repo root does not exist: {root!r}")
        return 2

    files = walk_files(root) if args.all else tracked_files(root)
    if not files and not args.all:
        # No git index yet: fall back to the working tree.
        files = walk_files(root)

    # A scan that examined nothing must never look like a pass. This is the
    # exact failure that hid a broken repo-root lookup: os.walk saw zero files
    # because the path was mangled, and the scan still printed OK.
    if not files:
        print(f"ERROR: no files to scan under {root!r} — refusing to report OK.")
        return 2

    failures = 0
    for rel in files:
        for rule, line, note in scan_file(root, rel):
            failures += 1
            print(f"HIT  {rel}:{line}  [{rule}]  {note}")

    if args.msg:
        for rule, line, note in scan_text("<commit-message>", args.msg):
            failures += 1
            print(f"HIT  <commit-message>:{line}  [{rule}]  {note}")

    print()
    if failures:
        print(f"FAILED: {failures} potential leak(s) across {len(files)} file(s).")
        print("Values are not printed on purpose. Fix the files, re-run, then commit.")
        return 1
    print(f"OK: scanned {len(files)} file(s), no leaks.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
