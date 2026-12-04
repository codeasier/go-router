#!/usr/bin/env python3
"""Scan the whole git history for credential-shaped material.

`internal/repohygiene` guards the working tree; this guards every commit that
still exists in the repository, including content that was later removed. It
reports two classes of finding:

* a path that was ever committed whose name or extension implies a credential,
  a private key or a local database;
* an added line whose text matches a real credential shape.

Reviewed exceptions live in docs/security/history-scan-allowlist.txt, one
`rule<TAB>sha256:<hex>` per line, with the reason recorded in
docs/security/SECURITY-CHECKLIST.md. An entry stores the digest of the matched
text, never the text itself, so the allowlist cannot reintroduce a
credential-shaped string into the working tree. A finding whose digest is
listed is printed as REVIEWED and does not fail the run; anything else exits 1
and prints the digest to add once a human has reviewed it.

Usage: scripts/scan-secrets.py [--allowlist PATH] [--quiet]
"""
import argparse
import hashlib
from pathlib import Path
import re
import subprocess
import sys

REPO = Path(__file__).resolve().parent.parent

# Mirrors internal/repohygiene; keep the two in step.
RULES = [
    ("openai-style secret key", re.compile(r"sk-[A-Za-z0-9_-]{20,}")),
    ("aws access key id", re.compile(r"(AKIA|ASIA)[0-9A-Z]{16}")),
    ("github token", re.compile(r"gh[pousr]_[A-Za-z0-9]{36}")),
    ("github fine-grained token", re.compile(r"github_pat_[A-Za-z0-9_]{22,}")),
    ("slack token", re.compile(r"xox[baprs]-[A-Za-z0-9-]{10,}")),
    ("google api key", re.compile(r"AIza[0-9A-Za-z_-]{35}")),
    ("gitlab token", re.compile(r"glpat-[A-Za-z0-9_-]{20,}")),
    ("npm token", re.compile(r"npm_[A-Za-z0-9]{36}")),
    ("stripe live key", re.compile(r"[sr]k_live_[A-Za-z0-9]{16,}")),
    ("json web token", re.compile(r"eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}")),
    ("private key block", re.compile(r"-----BEGIN (RSA|EC|DSA|OPENSSH|PGP) PRIVATE KEY-----")),
    ("personal home path", re.compile(r"/(home|Users)/[A-Za-z][A-Za-z0-9._-]*/")),
]

FORBIDDEN_NAMES = {
    ".env", ".netrc", ".npmrc", ".pypirc", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519",
    "credentials", "secrets.yaml", "secrets.yml", "secrets.json",
}
FORBIDDEN_EXTENSIONS = {
    ".pem", ".key", ".p12", ".pfx", ".jks", ".keystore", ".sqlite", ".sqlite3", ".db", ".env",
}


def load_allowlist(path):
    entries = set()
    if not path or not path.is_file():
        return entries
    for raw in path.read_text(encoding="utf-8").splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split("\t")
        if len(parts) != 2 or not parts[1].startswith("sha256:"):
            sys.exit(f"malformed allowlist entry: {raw!r}")
        entries.add((parts[0], parts[1][len("sha256:"):]))
    return entries


def digest(text):
    return hashlib.sha256(text.encode()).hexdigest()


def forbidden_path(path):
    name = path.rsplit("/", 1)[-1].lower()
    if name in FORBIDDEN_NAMES or name.startswith(".env."):
        return True
    suffix = name[name.rfind("."):] if "." in name else ""
    return suffix in FORBIDDEN_EXTENSIONS


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--allowlist", default=str(REPO / "docs/security/history-scan-allowlist.txt"))
    parser.add_argument("--quiet", action="store_true")
    args = parser.parse_args()
    allowlist = load_allowlist(Path(args.allowlist))

    findings = []
    objects = subprocess.run(["git", "rev-list", "--objects", "--all"], cwd=REPO,
                             capture_output=True, text=True, check=True).stdout
    paths = 0
    for line in objects.splitlines():
        parts = line.split(" ", 1)
        if len(parts) != 2:
            continue
        paths += 1
        path = parts[1]
        if forbidden_path(path):
            findings.append(("path", "", path, "forbidden file name"))

    log = subprocess.Popen(["git", "log", "--all", "-p", "--no-color", "-U0"], cwd=REPO,
                           stdout=subprocess.PIPE, text=True)
    commit, path, added, commits = "", "", 0, set()
    for line in log.stdout:
        if line.startswith("commit "):
            commit = line.split()[1][:12]
            commits.add(commit)
        elif line.startswith("+++ b/"):
            path = line[6:].rstrip("\n")
        elif line.startswith("+") and not line.startswith("+++"):
            added += 1
            text = line[1:]
            for name, pattern in RULES:
                match = pattern.search(text)
                if match:
                    findings.append((commit, path, text.strip()[:160], name, digest(match.group(0))))
    log.wait()
    if log.returncode != 0:
        sys.exit("git log failed")

    unreviewed = 0
    for commit, path, text, name, found in findings:
        if (name, found) in allowlist:
            if not args.quiet:
                print(f"REVIEWED {name}: {path} sha256:{found}")
            continue
        unreviewed += 1
        print(f"FINDING {name}: {commit or '-'} {path}: {text}")
        print(f"  add after review: {name}\tsha256:{found}")
    print(f"scanned {len(commits)} commits, {paths} object paths, {added} added lines, "
          f"{len(findings)} findings, {unreviewed} unreviewed")
    if unreviewed:
        sys.exit(1)


if __name__ == "__main__":
    main()
