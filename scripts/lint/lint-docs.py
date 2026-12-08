#!/usr/bin/env python3
"""The documentation lint: links resolve, anchors exist, every page under
docs/ carries its front matter and is listed in docs/index.md, and prose is
written in American English. Beyond the pages themselves:

- A citation `page.md §N`, in any tracked file, names a page that exists and
  a section it numbers N. A page of another repository is written with that
  repository's name or address on the line, and is not checked.
- A backticked path in a page, whose directory exists here, exists too. A line
  naming a path of another repository ends with <!-- not in this repository -->.
- A YAML example of one of this repository's kinds sets only fields its CRD has.

Prose is what is left of a Markdown file after fenced code blocks, inline
code, link targets and HTML comments are removed: identifiers keep their
spelling, sentences do not.
"""
from __future__ import annotations

import glob
import os
import re
import subprocess
import sys

import yaml

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
os.chdir(ROOT)

AUDIENCES = {"customer", "operator", "app-author", "architect", "auditor", "store-vendor", "contributor"}
TYPES = {"overview", "tutorial", "guide", "reference", "concept", "decision", "release", "contributing"}
BRITISH = {
    "catalogue": "catalog", "catalogues": "catalogs", "organisation": "organization",
    "organisations": "organizations", "licence": "license", "licences": "licenses", "colour": "color",
    "colours": "colors", "centre": "center", "analyse": "analyze", "authorise": "authorize",
    "authorised": "authorized", "authorisation": "authorization", "behaviour": "behavior",
    "behaviours": "behaviors", "customise": "customize", "customised": "customized",
    "initialise": "initialize", "initialised": "initialized", "optimise": "optimize",
    "normalise": "normalize", "serialise": "serialize", "serialised": "serialized", "favour": "favor",
    "labelled": "labeled", "modelled": "modeled", "cancelled": "canceled", "artefact": "artifact",
    "artefacts": "artifacts", "fulfil": "fulfill", "fulfilment": "fulfillment", "grey": "gray",
    "programme": "program", "synchronise": "synchronize", "recognise": "recognize", "utilise": "use",
}
BRITISH_RE = re.compile(r"\b(" + "|".join(BRITISH) + r")\b", re.I)
LINK_RE = re.compile(r"\[([^\]\n]*)\]\(([^)\s]+)\)")
FM_RE = re.compile(r"\A---\n(.*?)\n---\n", re.S)

failures: list[str] = []


def fail(msg: str) -> None:
    failures.append(msg)


VENDORED = ("/manifests/charts/", "charts/infra/")  # upstream charts keep their own READMEs


def tracked_md() -> list[str]:
    out = subprocess.run(["git", "ls-files", "*.md", "**/*.md", "*.mdx", "**/*.mdx"], capture_output=True, text=True, check=True).stdout
    return sorted(f for f in set(out.split()) if not any(v in f for v in VENDORED))


def slug(heading: str) -> str:
    text = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", heading)  # link text only
    text = re.sub(r"[`*_]", "", text).strip().lower()
    text = re.sub(r"[^\w\- ]", "", text)
    return text.replace(" ", "-")


_anchors: dict[str, set[str]] = {}


def anchors(path: str) -> set[str]:
    if path in _anchors:
        return _anchors[path]
    found: set[str] = set()
    seen: dict[str, int] = {}
    in_code = False
    for line in open(path, encoding="utf-8"):
        if line.startswith("```") or line.startswith("~~~"):
            in_code = not in_code
            continue
        if in_code:
            continue
        m = re.match(r"#{1,6}\s+(.*)", line)
        if m:
            s = slug(m.group(1))
            n = seen.get(s, 0)
            seen[s] = n + 1
            found.add(s if n == 0 else f"{s}-{n}")
        for a in re.findall(r'<a\s+(?:name|id)="([^"]+)"', line):
            found.add(a)
    _anchors[path] = found
    return found


def prose(text: str, keep_comments: bool = False) -> list[tuple[int, str]]:
    """(line number, prose) pairs with code, link targets and comments removed."""
    if not keep_comments:
        text = re.sub(r"<!--.*?-->", lambda m: "\n" * m.group(0).count("\n"), text, flags=re.S)
    text = re.sub(r"`[^`]*`", lambda m: "\n" * m.group(0).count("\n"), text)  # inline code, even across lines
    out: list[tuple[int, str]] = []
    in_code = False
    for n, line in enumerate(text.split("\n"), 1):
        if line.lstrip().startswith(("```", "~~~")):
            in_code = not in_code
            continue
        if in_code or line.startswith("    "):
            continue
        line = re.sub(r"\]\([^)]*\)", "]", line)
        line = re.sub(r"\\?<[\w./-]+>", "", line)  # a <placeholder> is an identifier
        line = re.sub(r"\b[\w-]+(?:\.[\w-]+)+\b", "", line)  # so is a dotted path (spec.catalogue.storeUrl)
        line = re.sub(r"https?://\S+", "", line)
        out.append((n, line))
    return out


def check_file(path: str) -> None:
    text = open(path, encoding="utf-8").read()
    base = os.path.dirname(path)
    in_code = False
    for n, line in enumerate(text.split("\n"), 1):
        if line.lstrip().startswith(("```", "~~~")):
            in_code = not in_code
            continue
        if in_code:
            continue
        for _, url in LINK_RE.findall(line):
            if url.startswith(("http://", "https://", "mailto:")) or url.startswith("<"):
                continue
            target, _, anchor = url.partition("#")
            if "{" in target or "<" in target:  # a placeholder, not a path
                continue
            resolved = os.path.normpath(os.path.join(base, target)) if target else path
            if not os.path.exists(resolved):
                fail(f"{path}:{n}: link target does not exist: {url}")
                continue
            if anchor and resolved.endswith((".md", ".mdx")) and anchor.lower() not in anchors(resolved):
                fail(f"{path}:{n}: no heading for anchor #{anchor} in {os.path.relpath(resolved)}")
    if path.endswith(".mdx"):
        for n, line in prose(text, keep_comments=True):
            if "<!--" in line:
                fail(f"{path}:{n}: an HTML comment does not build in MDX; write {{/* ... */}}")
    for n, line in prose(text):
        for m in BRITISH_RE.finditer(line):
            word = m.group(1)
            fail(f"{path}:{n}: British spelling \"{word}\"; write \"{BRITISH[word.lower()]}\"")


def check_front_matter(path: str) -> None:
    text = open(path, encoding="utf-8").read()
    m = FM_RE.match(text)
    if not m:
        fail(f"{path}: no front matter (audience, type)")
        return
    fields = dict(re.findall(r"^(\w+):\s*(.*)$", m.group(1), re.M))
    aud = {a.strip() for a in fields.get("audience", "").split(",") if a.strip()}
    if not aud:
        fail(f"{path}: front matter names no audience")
    for a in aud - AUDIENCES:
        fail(f"{path}: unknown audience {a!r}; one of {', '.join(sorted(AUDIENCES))}")
    if fields.get("type") not in TYPES:
        fail(f"{path}: front matter type {fields.get('type')!r} is not one of {', '.join(sorted(TYPES))}")


def check_index(pages: list[str]) -> None:
    index = open("docs/index.md", encoding="utf-8").read()
    decisions = open("docs/decisions/index.md", encoding="utf-8").read()
    listed = {os.path.normpath(os.path.join("docs", u.partition("#")[0])) for _, u in LINK_RE.findall(index)}
    listed |= {os.path.normpath(os.path.join("docs/decisions", u.partition("#")[0])) for _, u in LINK_RE.findall(decisions)}
    for p in pages:
        if p in ("docs/index.md", "docs/decisions/index.md"):
            continue
        if p.startswith("docs/releases/") or p.startswith("docs/reference/store-api/") or p.startswith("docs/reference/crds/"):
            continue  # listed by directory or by their own index page
        if p not in listed:
            fail(f"{p}: not listed in docs/index.md")


CITE_RE = re.compile(r"(?:\[[^\]\n]*\]\()?((?:[\w.-]+/)*[\w.-]+\.mdx?)\)?\s?§\s?(\d+(?:\.\d+)*[a-z]?)")
OTHER_REPOS = ("gentian-apps", "gentian-ui", "github.com/")
NOT_HERE = "<!-- not in this repository -->"
CITING = (".go", ".py", ".sh", ".yaml", ".yml", ".md", ".mdx", ".tpl", ".fga", ".ts", ".json", ".txt")

_sections: dict[str, set[str]] = {}


def sections(path: str) -> set[str]:
    """The numbers a page gives its headings: "## 6. Namespaces", "### 6.2 Rules"."""
    if path not in _sections:
        found: set[str] = set()
        in_code = False
        for line in open(path, encoding="utf-8"):
            if line.startswith(("```", "~~~")):
                in_code = not in_code
                continue
            m = None if in_code else re.match(r"#{1,6}\s+(\d+(?:\.\d+)*[a-z]?)(?:[.\s:]|$)", line)
            if m:
                found.add(m.group(1))
        _sections[path] = found
    return _sections[path]


def cited_page(src: str, page: str, pages: list[str]) -> str | None:
    """The page a citation names: a path from the citing file, the root or docs/;
    a bare file name from wherever it is unique, docs/ first."""
    if "/" in page:
        page = page.removeprefix("gentian-os/")
        for c in (os.path.join(os.path.dirname(src), page), page, os.path.join("docs", page)):
            if os.path.isfile(os.path.normpath(c)):
                return os.path.normpath(c)
        return None
    named = [p for p in pages if os.path.basename(p) == page]
    return (sorted(named, key=lambda p: not p.startswith("docs/")) or [None])[0]


def check_citations(md: list[str]) -> None:
    out = subprocess.run(["git", "ls-files"], capture_output=True, text=True, check=True).stdout.split()
    for src in out:
        if any(v in src for v in VENDORED) or "/testdata/" in src or not src.endswith(CITING):
            continue
        try:
            text = open(src, encoding="utf-8").read()
        except (UnicodeDecodeError, FileNotFoundError):
            continue
        if "§" not in text:
            continue
        for n, line in enumerate(text.split("\n"), 1):
            if any(r in line for r in OTHER_REPOS):
                continue
            for m in CITE_RE.finditer(line):
                page, sec = m.group(1), m.group(2)
                target = cited_page(src, page, md)
                if target is None:
                    fail(f"{src}:{n}: cites {page} §{sec}: no such page")
                elif sec not in sections(target):
                    fail(f"{src}:{n}: cites {page} §{sec}: {target} has no section {sec}")


def tracked_tree() -> tuple[set[str], set[str]]:
    """The tracked files and the directories that hold them: what the lint
    sees must not depend on what a build left in the working tree."""
    files = set(subprocess.run(["git", "ls-files"], capture_output=True, text=True, check=True).stdout.split())
    dirs = {os.path.dirname(f) for f in files}
    for d in list(dirs):
        while d:
            d = os.path.dirname(d)
            dirs.add(d)
    return files, dirs


def ignored(path: str) -> bool:
    """A path .gitignore names, such as a generator's output, is described, not committed."""
    return subprocess.run(["git", "check-ignore", "-q", "--no-index", path]).returncode == 0


def check_paths(path: str, tops: set[str], tree: tuple[set[str], set[str]]) -> None:
    files, dirs = tree
    if path.endswith("UPSTREAM.md") or "/testdata/" in path:
        return
    path_re = re.compile(r"`((?:%s)/[\w./@-]*)`" % "|".join(sorted(map(re.escape, tops))))
    for n, line in enumerate(open(path, encoding="utf-8"), 1):
        if NOT_HERE in line:
            continue
        for m in path_re.finditer(line):
            p = m.group(1).rstrip("/").rstrip(".")
            if any(c in p for c in "<{*$…") or re.search(r"\bv?X\.Y\b", p) or "/" not in p or os.path.dirname(p) not in dirs:
                continue  # a placeholder, or a tree this repository does not have
            # As written: a trailing slash tells .gitignore it is a directory.
            if p not in files and p not in dirs and not ignored(m.group(1)):
                fail(f"{path}:{n}: `{m.group(1)}` does not exist")


def crd_schemas() -> dict[tuple[str, str], dict]:
    out = {}
    for p in glob.glob("config/crd/*.yaml"):
        d = yaml.safe_load(open(p, encoding="utf-8"))
        for v in d["spec"]["versions"]:
            out[(f"{d['spec']['group']}/{v['name']}", d["spec"]["names"]["kind"])] = v["schema"]["openAPIV3Schema"]
    return out


def unknown_fields(node, schema, path: str, out: list[str]) -> None:
    if not isinstance(schema, dict):
        return
    if isinstance(node, list):
        for i, item in enumerate(node):
            unknown_fields(item, schema.get("items"), f"{path}[{i}]", out)
        return
    if not isinstance(node, dict) or schema.get("x-kubernetes-preserve-unknown-fields"):
        return
    props, extra = schema.get("properties"), schema.get("additionalProperties")
    for key, value in node.items():
        if key in ("...", "…"):
            continue  # an example that leaves something out
        if props is not None and key in props:
            unknown_fields(value, props[key], f"{path}.{key}", out)
        elif extra not in (None, False):
            unknown_fields(value, extra, f"{path}.{key}", out)
        elif props is not None:
            out.append(f"{path}.{key}".lstrip("."))


def check_examples(path: str, schemas: dict) -> None:
    text = open(path, encoding="utf-8").read()
    for m in re.finditer(r"^```ya?ml[^\n]*\n(.*?)^```", text, re.S | re.M):
        line = text[: m.start()].count("\n") + 2
        try:
            docs = list(yaml.safe_load_all(m.group(1)))
        except yaml.YAMLError:
            continue  # a fragment with placeholders, not a manifest
        for d in docs:
            if not isinstance(d, dict) or (d.get("apiVersion"), d.get("kind")) not in schemas:
                continue
            found: list[str] = []
            body = {k: v for k, v in d.items() if k not in ("apiVersion", "kind", "metadata")}
            unknown_fields(body, schemas[(d["apiVersion"], d["kind"])], "", found)
            for f in found:
                fail(f"{path}:{line}: the {d['kind']} CRD has no field {f}")


def main() -> int:
    files = tracked_md()
    for f in files:
        check_file(f)
    pages = [f for f in files if f.startswith("docs/")]
    for p in pages:
        check_front_matter(p)
    check_index(pages)
    check_citations(files)
    tops = {p.split("/")[0] for p in subprocess.run(["git", "ls-files"], capture_output=True, text=True, check=True).stdout.split() if "/" in p}
    schemas = crd_schemas()
    tree = tracked_tree()
    for f in files:
        check_paths(f, tops, tree)
        check_examples(f, schemas)
    if failures:
        print("\n".join(failures))
        print(f"\nFAIL — lint-docs: {len(failures)} finding(s) in {len(files)} Markdown files", file=sys.stderr)
        return 1
    print(f"OK — lint-docs: {len(files)} Markdown files, {len(pages)} pages under docs/")
    return 0


if __name__ == "__main__":
    sys.exit(main())
