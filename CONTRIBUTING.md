# Contributing

## License of a contribution

A contribution is licensed under the license of the files it touches:
MPL-2.0, or Apache-2.0 under `api/` and the other paths
[LICENSING.md](LICENSING.md) lists. You keep the copyright in what you
write; there is no copyright to assign.

## The contributor agreement

Every author of a pull request accepts the
[Contributor License Agreement](CLA.md), which covers all their
contributions to Gentian OS; each repository asks for it once. With it you grant the Gentian Organization, and whichever
organization looks after Gentian OS after it, a license to your
contributions that includes the right to license them under other terms.
What is included in Gentian OS stays available under the open-source
license above.

On your first pull request the check **Contributor agreement** asks for it
in a comment. To accept, answer with a comment of exactly this sentence:

```
I have read the Contributor License Agreement and I hereby sign it.
```

The check records your GitHub account on the branch `cla-signatures` and
passes; a comment `recheck` runs it again. A pull request is not merged
while one of its authors has not accepted. Who contributes for an employer
makes sure the employer agrees (§6 of the agreement).

## Sign-off

Sign off each commit with `git commit -s`, which states the
[Developer Certificate of Origin](https://developercertificate.org/).

## New files

A new Go file starts with the header its directory uses — `hack/header.txt`,
or `api/hack/header.txt` under `api/` — inside a block comment. `make lint-go`
checks it. Other files need no header.

## Before a pull request

`make verify` runs the main gates: generated files, lint, step validation
and tests. CI runs more, including the job-script, portability and
image-digest lints, `govulncheck` and the catalog conformance checks.
