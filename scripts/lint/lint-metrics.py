#!/usr/bin/env python3
# =============================================================================
# scripts/lint/lint-metrics.py — the metrics page and the code say the same
# =============================================================================
# docs/reference/metrics.md is what a rule or a dashboard is written against,
# by people who do not read this repository's Go. A metric renamed in the
# code, or a label dropped, breaks what they built without anything here
# failing. This holds the two together: every metric the platform's programs
# register is on the page with its type and its labels, and the page lists
# none the code does not have.
#
# What it reads: every prometheus.New<Type>[Vec](prometheus.<Type>Opts{Name:
# "gentianos_…"}, []string{…}) under internal/ and cmd/, tests left out.
#
# Usage:
#   python3 scripts/lint/lint-metrics.py
# =============================================================================
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
PAGE = ROOT / "docs/reference/metrics.md"

REGISTERED = re.compile(
    r"prometheus\.New(Gauge|Counter|Histogram|Summary)(Vec)?\(\s*prometheus\.\w+Opts\{(.*?)\}\s*(?:,\s*\[\]string\{(.*?)\})?\s*\)",
    re.S,
)


def in_code():
    found = {}
    for top in ("internal", "cmd"):
        for path in sorted((ROOT / top).rglob("*.go")):
            if path.name.endswith("_test.go"):
                continue
            for m in REGISTERED.finditer(path.read_text()):
                name = re.search(r'Name:\s*"([^"]+)"', m.group(3))
                if not name or not name.group(1).startswith("gentianos_"):
                    continue
                labels = re.findall(r'"([^"]+)"', m.group(4) or "")
                found[name.group(1)] = (m.group(1).lower(), labels, path.relative_to(ROOT))
    return found


def on_page():
    listed = {}
    for line in PAGE.read_text().splitlines():
        cells = [c.strip() for c in line.strip().strip("|").split("|")]
        if len(cells) < 4 or not re.fullmatch(r"`gentianos_\w+`", cells[0]):
            continue
        listed[cells[0].strip("`")] = (cells[1], re.findall(r"`([^`]+)`", cells[2]))
    return listed


def main() -> int:
    code, page = in_code(), on_page()
    faults = []
    for name, (kind, labels, where) in sorted(code.items()):
        if name not in page:
            faults.append(f"{name} ({where}) is not on {PAGE.relative_to(ROOT)}")
            continue
        said_kind, said_labels = page[name]
        if said_kind != kind:
            faults.append(f"{name}: the page says {said_kind}, the code registers a {kind}")
        if said_labels != labels:
            faults.append(f"{name}: the page says labels {said_labels}, the code {labels}")
    for name in sorted(set(page) - set(code)):
        faults.append(f"{name} is on the page and no program registers it")
    for fault in faults:
        print(f"ERROR {fault}")
    if faults:
        print("docs/reference/metrics.md is a contract: change the page with the code, and say so in the release notes.")
        return 1
    print(f"OK — lint-metrics: {len(code)} metrics, as the page lists them")
    return 0


if __name__ == "__main__":
    sys.exit(main())
