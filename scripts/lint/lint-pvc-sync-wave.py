#!/usr/bin/env python3
"""A PersistentVolumeClaim syncs in the wave of the workload that mounts it.

Argo CD applies one sync wave, waits until everything in it is healthy, and
only then applies the next, and it counts a Pending claim as Progressing. On
a storage class that binds on first use (volumeBindingMode:
WaitForFirstConsumer, as MicroK8s' hostpath-storage) a claim stays Pending
until a pod mounts it. A claim in an earlier wave than its workload therefore
waits for a pod that is never applied, and the application never syncs; a
claim in a later wave leaves the pod waiting for a claim that is never
applied. Within one wave Argo CD applies the claim before the workload.

The check, per service (kernel/services/<name>/) or per directory elsewhere:
every claim's wave is a wave some workload there is in (Deployment,
StatefulSet, DaemonSet, or a Helm Release that renders one). A claim of a
directory without a workload is not checked. Templates are read as text, so
Helm expressions do not matter; a document without the annotation is wave 0.
"""
from __future__ import annotations

import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
os.chdir(ROOT)

WORKLOADS = {"Deployment", "StatefulSet", "DaemonSet", "Release"}
KIND_RE = re.compile(r"^kind:\s*(\w+)\s*$", re.M)
WAVE_RE = re.compile(r"argocd\.argoproj\.io/sync-wave:\s*[\"']?(-?\d+)[\"']?")
NAME_RE = re.compile(r"^  name:\s*(.+?)\s*$", re.M)


def group_of(path: str) -> str:
    parts = path.split("/")
    if parts[:2] == ["kernel", "services"] and len(parts) > 3:
        return "/".join(parts[:3])
    return os.path.dirname(path)


def documents(text: str):
    for doc in re.split(r"^---\s*$", text, flags=re.M):
        kind = KIND_RE.search(doc)
        if not kind:
            continue
        wave = WAVE_RE.search(doc)
        name = NAME_RE.search(doc)
        line = text[: text.find(doc)].count("\n") + 1 + doc[: kind.start()].count("\n")
        yield kind.group(1), int(wave.group(1)) if wave else 0, name.group(1) if name else "?", line


def main() -> int:
    files = subprocess.run(["git", "ls-files", "kernel", "charts"], capture_output=True, text=True, check=True).stdout.split()
    claims: dict[str, list[tuple[str, int, str, int]]] = {}
    workloads: dict[str, set[int]] = {}
    for path in files:
        if not path.endswith((".yaml", ".yml")) or path.startswith("charts/infra/"):
            continue
        try:
            text = open(path, encoding="utf-8").read()
        except (UnicodeDecodeError, FileNotFoundError):
            continue
        group = group_of(path)
        for kind, wave, name, line in documents(text):
            if kind == "PersistentVolumeClaim":
                claims.setdefault(group, []).append((path, wave, name, line))
            elif kind in WORKLOADS:
                workloads.setdefault(group, set()).add(wave)
    failures = []
    for group, found in sorted(claims.items()):
        waves = workloads.get(group)
        if not waves:
            continue
        for path, wave, name, line in found:
            if wave not in waves:
                failures.append(
                    f"{path}:{line}: PersistentVolumeClaim {name} is in sync wave {wave}, its workloads in "
                    f"{', '.join(map(str, sorted(waves)))}: put it in the wave of the workload that mounts it")
    if failures:
        print("\n".join(failures))
        print(f"\nFAIL — lint-pvc-sync-wave: {len(failures)} claim(s)", file=sys.stderr)
        return 1
    print(f"OK — lint-pvc-sync-wave: {sum(len(v) for v in claims.values())} claims")
    return 0


if __name__ == "__main__":
    sys.exit(main())
