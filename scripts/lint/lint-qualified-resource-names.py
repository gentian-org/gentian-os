#!/usr/bin/env python3
# =============================================================================
# scripts/lint/lint-qualified-resource-names.py — our resources, with their group
# =============================================================================
# kubectl resolves a resource name without a group to whichever API group it
# finds first. Two of ours are served by other groups on clusters we run on:
# `tenants` by the KubeVirt CSI driver (tenants.csiprovisioner.kubevirt.io, on
# Kubermatic KKP) and `clusters` by CloudNativePG (clusters.postgresql.cnpg.io,
# which the platform installs itself). `kubectl get tenants.gentianos.io x` there reads the
# other group's object, or none, and a step waits for a Ready it never sees.
#
# So a kubectl command that names one of our resources names it with its group:
# `kubectl get tenants.gentianos.io x`, `kubectl wait clusters.gentianos.io/x`.
# Renaming our kinds is no answer: any name can collide with another group's
# next CRD, and the group is how Kubernetes tells them apart.
#
# Our names are read from the CRDs in charts/gentian-os/crds/ and the XRDs in
# crossplane/xrds/: plural, singular, kind and short names, of the composite
# and of its claim. A command is `kubectl [flags] <verb> [flags] <resource>`,
# its continuation lines joined; <resource> may be a comma list and may carry
# /<object>. A comment line is not read: it may quote the unqualified form to
# say why it is wrong. `kubectl gentian ...` is the CLI and takes no resource. `apply`
# and `create -f` name no resource either.
#
# Usage:
#   python3 scripts/lint/lint-qualified-resource-names.py [file...]
# =============================================================================
import pathlib
import re
import shlex
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
GROUP = "gentianos.io"

# Where a kubectl command is written for someone to run, or run.
SCAN = ["scripts", "install.sh", "kernel", "GETTING-STARTED.md", "docs"]
SUFFIXES = {".sh", ".md", ".yaml", ".yml", ".tpl", ".py", ""}

# The verbs whose first argument is a resource.
VERBS = {"get", "describe", "wait", "edit", "patch", "annotate", "label", "delete", "explain"}

# Flags that take their value as the next word (a value written with = is one
# word and needs nothing).
VALUE_FLAGS = {
    "-n", "--namespace", "-o", "--output", "-l", "--selector", "-f", "--filename",
    "--for", "--timeout", "--type", "-p", "--patch", "--field-selector", "--context",
    "--kubeconfig", "-c", "--container", "--sort-by", "--template", "-L",
    "--label-columns", "--cluster", "--user", "-s", "--server", "--request-timeout",
    "--chunk-size", "--subresource", "--grace-period", "--cascade", "--patch-file",
    "--field-manager", "--as", "--as-group", "-k", "--kustomize", "--api-version",
}

# This lint and its test hold the unqualified forms on purpose.
OWN_FILES = {pathlib.Path(__file__).resolve(),
             (ROOT / "scripts/tests/test-qualified-resource-names.sh").resolve()}

RED = "\033[0;31m"
GREEN = "\033[0;32m"
NC = "\033[0m"


def our_names() -> dict[str, str]:
    """Every name kubectl accepts for one of our resources -> its plural."""
    names: dict[str, str] = {}
    files = sorted((ROOT / "charts/gentian-os/crds").glob("*.yaml")) + sorted(
        (ROOT / "crossplane/xrds").glob("*.yaml"))
    for f in files:
        for doc in yaml.safe_load_all(f.read_text()):
            spec = (doc or {}).get("spec") or {}
            if spec.get("group") != GROUP:
                continue
            for key in ("names", "claimNames"):
                n = spec.get(key)
                if not n:
                    continue
                plural = n["plural"]
                for alias in [plural, n.get("singular"), n.get("kind"), *(n.get("shortNames") or [])]:
                    if alias:
                        names[alias.lower()] = plural
    return names


def files_to_scan(args: list[str]) -> list[pathlib.Path]:
    if args:
        return [pathlib.Path(a).resolve() for a in args]
    out: list[pathlib.Path] = []
    for entry in SCAN:
        p = ROOT / entry
        if p.is_file():
            out.append(p)
        elif p.is_dir():
            # A directory named charts holds vendored subcharts: not ours to edit.
            out += [f for f in sorted(p.rglob("*")) if f.is_file() and f.suffix in SUFFIXES
                    and "charts" not in f.relative_to(p).parts]
    return out


def logical_lines(text: str):
    """(line number, line) with continuation lines joined."""
    buf, start = "", 0
    for i, line in enumerate(text.splitlines(), 1):
        if not buf:
            start = i
        if line.rstrip().endswith("\\"):
            buf += line.rstrip()[:-1] + " "
            continue
        yield start, buf + line
        buf = ""
    if buf:
        yield start, buf


def words(segment: str) -> list[str]:
    try:
        return shlex.split(segment, comments=False, posix=True)
    except ValueError:
        return segment.split()


def resource_arg(after_kubectl: list[str]):
    """The verb and the resource word of one command, or None."""
    i, verb = 0, None
    while i < len(after_kubectl):
        w = after_kubectl[i]
        if w.startswith("-"):
            i += 2 if (w in VALUE_FLAGS and "=" not in w) else 1
            continue
        if verb is None:
            if w not in VERBS:
                return None
            verb = w
            i += 1
            continue
        return verb, w
    return None


def findings_in(path: pathlib.Path, names: dict[str, str]):
    try:
        text = path.read_text()
    except (UnicodeDecodeError, OSError):
        return
    if "kubectl" not in text:
        return
    commented = path.suffix != ".md"
    for lineno, line in logical_lines(text):
        # A comment may quote the unqualified form to say why it is wrong.
        if commented and line.lstrip().startswith("#"):
            continue
        for m in re.finditer(r"\bkubectl\b", line):
            # The command runs to the end of its pipeline stage.
            rest = re.split(r"\||;|&&|\$\(|`|\)", line[m.end():], maxsplit=1)[0]
            found = resource_arg(words(rest))
            if not found:
                continue
            verb, arg = found
            for part in arg.split(","):
                kind, _, obj = part.partition("/")
                plural = names.get(kind.lower())
                if plural and "." not in kind:
                    qualified = f"{plural}.{GROUP}" + (f"/{obj}" if obj else "")
                    yield lineno, verb, part, qualified


def main() -> int:
    names = our_names()
    bad = 0
    for f in files_to_scan(sys.argv[1:]):
        if f.resolve() in OWN_FILES:
            continue
        for lineno, verb, part, qualified in findings_in(f, names):
            bad += 1
            rel = f.relative_to(ROOT) if f.is_relative_to(ROOT) else f
            print(f"{RED}{rel}:{lineno}{NC}: kubectl {verb} {part} -> write {qualified}")
    if bad:
        print(f"\n{RED}{bad} kubectl command(s) name one of our resources without its group.{NC}")
        print("  Another API group may serve the same name (tenants: KubeVirt CSI; clusters: CloudNativePG).")
        return 1
    print(f"{GREEN}OK{NC} — every kubectl command names our resources with their group ({len(names)} names).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
