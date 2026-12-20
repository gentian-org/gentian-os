#!/usr/bin/env python3
"""A step says `# credentials: none` exactly when it reads no credential.

A forward run asks for the bootstrap credentials only when one of its selected
steps may read one (`selected_steps_read_credentials`, scripts/lib/driver.sh).
That decision rests on the step's own header, so the header has to be true:
a step that says `credentials: none` and reads the master password runs with
it unset, and a step that reads nothing but lacks the line makes a run like
`--only A-01,B-01` ask for a master password it never uses.

## How a read is found

A step reads a credential when its file, or any function it reaches through
scripts/lib, names one of:

- a variable the installer fills from the bootstrap catalog: every field of
  credentials.yaml with `phase: bootstrap` and every provider credential in
  kernel/platforms.yaml, named by the installer's own `_env_var_for`;
- MASTER_PASSWORD and DERIVATION_SALT, the root of every derived value;
- `_env_var_for` or `_repo_credential`, which read those variables by a name
  built at runtime.

A script under scripts/ that a reached body names (seed-openbao.sh) runs with
the step's environment, so a credential it names counts as the step's read.

Reach is decided as lint-unreachable.py decides it: a function is reached when
its name appears in a reached body, comments and quoted heredocs aside. That
over-approximates, and in the safe direction: a step it wrongly thinks reads a
credential is asked for one, as every step was before.

Usage:
    python3 scripts/lint/lint-step-credentials.py [--steps DIR]
"""

from __future__ import annotations

import collections
import importlib.util
import os
import pathlib
import re
import subprocess
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parent.parent.parent

_spec = importlib.util.spec_from_file_location("unreachable", ROOT / "scripts/lint/lint-unreachable.py")
_unreachable = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(_unreachable)
shell_only = _unreachable.shell_only
DEF = _unreachable.DEF

# Read every credential variable through a name built at runtime.
LOOKUPS = {"_env_var_for", "_repo_credential"}
ALWAYS = {"MASTER_PASSWORD", "DERIVATION_SALT"}
SCRIPT = re.compile(r"scripts/[A-Za-z0-9_./-]+\.(?:sh|py)")
HEADER = re.compile(r"^# credentials:[ \t]*(\S*)", re.M)

RED, GREEN, NC = "\033[0;31m", "\033[0;32m", "\033[0m"


def credential_variables() -> set[str]:
    """Every variable the bootstrap catalog fills, as _env_var_for names it."""
    pairs: list[str] = []
    catalog = yaml.safe_load((ROOT / "credentials.yaml").read_text())
    for req in catalog["requirements"]:
        if req.get("phase") == "bootstrap":
            pairs += [f"{req['name']} {f['key']}" for f in req.get("fields", [])]
    platforms = yaml.safe_load((ROOT / "kernel/platforms.yaml").read_text())
    for table, prefix in (("dnsProviders", "acme-dns"), ("edgeIngress", "edge-ingress")):
        for provider, entry in (platforms.get(table) or {}).items():
            cred = (entry or {}).get("credential") or {}
            pairs += [f"{prefix}-{provider} {f['key']}" for f in cred.get("fields", [])]
    script = (
        "source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; "
        'while read -r r k; do _env_var_for "$r" "$k"; done'
    )
    env = {"HOME": os.environ.get("HOME", "/tmp"), "PATH": os.environ["PATH"], "SCRIPT_DIR": str(ROOT)}
    out = subprocess.run(["bash", "-c", script], input="\n".join(pairs) + "\n",
                         capture_output=True, text=True, cwd=ROOT, env=env).stdout
    found = {v for v in out.split() if v}
    # A table that came back empty would make every step read nothing.
    if "GENTIAN_DEPLOYMENTS_GIT_TOKEN" not in found or "CF_API_TOKEN" not in found:
        sys.exit(f"{RED}FAIL{NC} — _env_var_for named only {sorted(found)}: "
                 "this lint is not reading the catalog and would pass forever.")
    return found | ALWAYS


def library_bodies() -> dict[str, list[str]]:
    bodies: dict[str, list[str]] = collections.defaultdict(list)
    for path in sorted((ROOT / "scripts/lib").glob("*.sh")):
        lines = shell_only(path).split("\n")
        starts = [i for i, line in enumerate(lines) if DEF.match(line)]
        for k, i in enumerate(starts):
            j = starts[k + 1] if k + 1 < len(starts) else len(lines)
            bodies[DEF.match(lines[i]).group(1)].append("\n".join(lines[i:j]))
    return bodies


def reads(step: pathlib.Path, bodies, words, marker) -> list[str]:
    """Where the step reaches a credential: 'NAME in fn', or empty."""
    def refs(blob: str) -> set[str]:
        return {n for n, w in words.items() if w.search(blob)}

    def run_scripts(blob: str, where: str) -> list[str]:
        # A script it runs inherits the environment, credentials included.
        found = []
        for rel in sorted(set(SCRIPT.findall(blob))):
            path = ROOT / rel
            if rel.startswith("scripts/lib/") or not path.is_file():
                continue
            found += [f"{m} in {rel}, run by {where}" for m in sorted(set(marker.findall(path.read_text())))]
        return found

    text = shell_only(step)
    hits = [f"{m} in the step" for m in sorted(set(marker.findall(text)))] + run_scripts(text, "the step")
    stack, seen = list(refs(text)), set()
    while stack:
        name = stack.pop()
        if name in seen:
            continue
        seen.add(name)
        for body in bodies.get(name, []):
            hits += [f"{m} in {name}" for m in sorted(set(marker.findall(body)))] + run_scripts(body, name)
            stack.extend(refs(body) - seen)
    return hits


def main() -> int:
    steps_dir = ROOT / "scripts/steps"
    if "--steps" in sys.argv:
        steps_dir = pathlib.Path(sys.argv[sys.argv.index("--steps") + 1]).resolve()
    names = credential_variables() | LOOKUPS
    marker = re.compile(r"(?<![A-Za-z0-9_])(" + "|".join(sorted(map(re.escape, names))) + r")(?![A-Za-z0-9_])")
    bodies = library_bodies()
    words = {n: re.compile(rf"(?<![A-Za-z0-9_]){re.escape(n)}(?![A-Za-z0-9_])") for n in bodies}

    bad = 0
    steps = sorted(steps_dir.glob("[A-Z]-[0-9][0-9]-*.sh"))
    print()
    print("Step credentials — does `credentials: none` say what the step reads?")
    for step in steps:
        m = HEADER.search(step.read_text())
        declared = m.group(1) if m else None
        hits = reads(step, bodies, words, marker)
        if declared not in (None, "none"):
            bad += 1
            print(f"  {RED}✗{NC} {step.name}: 'credentials: {declared}' — the only value is none.")
        elif declared == "none" and hits:
            bad += 1
            print(f"  {RED}✗{NC} {step.name}: says 'credentials: none' and reads {', '.join(hits[:4])}"
                  f"{' …' if len(hits) > 4 else ''}. Remove the line.")
        elif declared is None and not hits:
            bad += 1
            print(f"  {RED}✗{NC} {step.name}: reads no credential. Add '# credentials: none' to its header,"
                  " or a run of it alone asks for the master password.")
    if bad:
        print(f"\n{RED}{bad} step header(s) to fix.{NC}")
        return 1
    print(f"{GREEN}OK{NC} — {len(steps)} steps; 'credentials: none' on exactly those that read none.")
    return 0


if __name__ == "__main__":
    sys.exit(main())
