#!/usr/bin/env bash
# =============================================================================
# scripts/tools/mail-policy-tag.sh [REPO_ROOT]
# =============================================================================
# Prints the mail policy image's tag: src-<12 hex>, a hash of its tracked
# files (path and content), as scripts/tools/listener-tag.sh does for the
# Keycloak event listener. The image is named by what it is built from, so a
# build that leaves it alone leaves Postfix's pod alone -- no restart, and no
# wait on an image a failed build never published.
#
# The Postfix chart names this tag (kernel/services/postfix/manifests/values.yaml,
# held by lint-mail-policy-tag), CI builds it once (.github/workflows/ci.yaml),
# and the installer's pre-flight asks for it (check_build_images).
# =============================================================================
set -euo pipefail

root="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}"
dir="kernel/images/mail-policy"
cd "${root}"

if command -v sha256sum >/dev/null 2>&1; then
    sum() { sha256sum "$@"; }
else
    sum() { shasum -a 256 "$@"; }
fi

files=()
while IFS= read -r -d '' f; do
    files+=("${f}")
done < <(git ls-files -z -- "${dir}" | LC_ALL=C sort -z)
[[ ${#files[@]} -gt 0 ]] || { echo "mail-policy-tag: no tracked files under ${dir}" >&2; exit 1; }

printf 'src-%s\n' "$(sum "${files[@]}" | sum | cut -c1-12)"
