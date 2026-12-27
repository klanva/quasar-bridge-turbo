#!/usr/bin/env python3
"""Scan public tree for secrets, deployment identifiers, fork URLs, hardcoded cities, and broken links."""
import argparse
import ipaddress
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
PRIVATE_NETS = tuple(ipaddress.ip_network((base, mask)) for base, mask in (
    (0x0A000000, 8), (0xAC100000, 12), (0xC0A80000, 16)
))
PATTERNS = {
    "private key": re.compile(rb"-----BEGIN [A-Z ]*PRIVATE KEY-----"),
    "GitHub token": re.compile(rb"gh[pousr]_[A-Za-z0-9]{20,}"),
    "personal home path": re.compile(rb"/(?:Users|home)/[A-Za-z0-9_.-]+/"),
    "device serial": re.compile(rb"\bU00[A-Z0-9]{12,29}\b"),
    "device MAC": re.compile(rb"\b(?:[0-9A-Fa-f]{2}:){5}[0-9A-Fa-f]{2}\b"),
}

PERSONAL_CITY_RE = re.compile(
    r"(?:Saint\s+Petersburg|\u0421\u0430\u043d\u043a\u0442[-\s]\u041f\u0435\u0442\u0435\u0440\u0431\u0443\u0440\u0433|\b\u041f\u0438\u0442\u0435\u0440\b)",
    re.IGNORECASE,
)

FORK_REPO = "klanva/quasar-bridge-turbo"
UPSTREAM_RELEASE_RE = re.compile(
    r"(?:https?://github\.com/skrashevich/quasar-bridge"
    r"|api\.github\.com/repos/skrashevich/quasar-bridge"
    r"|/skrashevich/quasar-bridge/releases/)"
)

MD_LINK_RE = re.compile(r"!?\[[^\]]*\]\(([^)]+)\)")
HTML_ATTR_RE = re.compile(r'(?:src|srcset|href)="([^"]+)"')


def line_number(data: bytes, offset: int) -> int:
    return data[:offset].count(b"\n") + 1


def findings(data: bytes, *, allow_qemu_host: bool = False):
    result = []
    for reason, pattern in PATTERNS.items():
        for match in pattern.finditer(data):
            result.append((line_number(data, match.start()), reason))
    for match in re.finditer(rb"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])", data):
        try:
            address = ipaddress.ip_address(match.group().decode())
        except ValueError:
            continue
        # QEMU's standard host alias is part of these recorded guest commands,
        # not a deployment address. Keep the exception local to the VHS sources.
        if allow_qemu_host and address == ipaddress.ip_address(0x0A000202):
            continue
        if any(address in network for network in PRIVATE_NETS):
            result.append((line_number(data, match.start()), "private network address"))
    return result


def check_updater_repository(data: bytes):
    issues = []
    text = data.decode("utf-8", errors="replace")
    required = (
        f"https://github.com/{FORK_REPO}",
        f"https://api.github.com/repos/{FORK_REPO}/releases/latest",
        f"/{FORK_REPO}/releases/tag/",
    )
    for expected in required:
        if expected not in text:
            issues.append((1, f"self-updater missing fork URL {expected}"))
    for match in UPSTREAM_RELEASE_RE.finditer(text):
        line = text[:match.start()].count("\n") + 1
        issues.append((line, "self-updater points to upstream skrashevich/quasar-bridge"))
    return issues


def check_personal_city(name: str, data: bytes):
    if name == "scripts/check-public-tree.py":
        return []
    is_non_test_go = name.endswith(".go") and not name.endswith("_test.go")
    is_non_test_py = name.endswith(".py") and not (
        name.endswith("_test.py") or Path(name).name.startswith("test_")
    )
    if not (is_non_test_go or is_non_test_py):
        return []
    text = data.decode("utf-8", errors="replace")
    issues = []
    for match in PERSONAL_CITY_RE.finditer(text):
        line = text[:match.start()].count("\n") + 1
        issues.append((line, "hardcoded personal city string outside tests"))
    return issues


def check_markdown_links(name: str, data: bytes):
    if name != "README.md" and not (name.startswith("docs/") and name.endswith(".md")):
        return []
    text = data.decode("utf-8", errors="replace")
    base_dir = (ROOT / name).parent
    issues = []

    def inspect_target(raw_target: str, pos: int):
        target = raw_target.strip()
        if not target:
            return
        # Handle optional markdown link title: path "title"
        target = target.split()[0].strip("<>")
        if target.startswith(("http://", "https://", "mailto:", "#")):
            return
        rel = target.split("#", 1)[0].split("?", 1)[0]
        if not rel:
            return
        resolved = (base_dir / rel).resolve()
        if not resolved.exists():
            line = text[:pos].count("\n") + 1
            issues.append((line, f"broken relative Markdown link: {target}"))

    for match in MD_LINK_RE.finditer(text):
        inspect_target(match.group(1), match.start())
    for match in HTML_ATTR_RE.finditer(text):
        inspect_target(match.group(1), match.start())
    return issues


def list_files(staged: bool):
    if staged:
        names = subprocess.check_output(["git", "ls-files", "-z"], cwd=ROOT).split(b"\0")
    else:
        names = subprocess.check_output(
            ["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
            cwd=ROOT,
        ).split(b"\0")
    seen = set()
    result = []
    for raw in filter(None, names):
        name = raw.decode("utf-8")
        if name not in seen:
            seen.add(name)
            result.append(name)
    return result


def read_entry(name: str, staged: bool):
    if staged:
        return subprocess.check_output(["git", "show", ":" + name], cwd=ROOT)
    path = ROOT / name
    if not path.is_file():
        return None
    return path.read_bytes()


def main():
    parser = argparse.ArgumentParser(description="Validate public repository hygiene and links.")
    parser.add_argument(
        "--staged",
        action="store_true",
        help="Scan git index contents instead of the working tree",
    )
    args = parser.parse_args()

    failed = False
    updater_checked = False
    for name in list_files(args.staged):
        data = read_entry(name, args.staged)
        if data is None:
            continue
        allow_qemu_host = name in ("scripts/vhs/install-api.tape", "scripts/vhs/README.md")
        entry_issues = findings(data, allow_qemu_host=allow_qemu_host)
        if name == "internal/update/update.go":
            updater_checked = True
            entry_issues.extend(check_updater_repository(data))
        entry_issues.extend(check_personal_city(name, data))
        entry_issues.extend(check_markdown_links(name, data))
        for line, reason in entry_issues:
            print(f"{name}:{line}: {reason}")
            failed = True

    if not updater_checked:
        print("internal/update/update.go:1: updater source file missing")
        failed = True

    if failed:
        return 1
    scope = "Indexed tree" if args.staged else "Public tree"
    print(f"{scope} passed hygiene, fork-updater, portability, and Markdown link checks.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
