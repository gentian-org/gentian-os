#!/usr/bin/env bash
# =============================================================================
# scripts/lint/lint-mail-policy-tag.sh
# =============================================================================
# The Postfix chart names the mail policy image by the hash of its sources
# (scripts/tools/mail-policy-tag.sh). A change to the program that left the
# line as it was would deploy the old one; this fails it and prints the line
# to write.
# =============================================================================
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

values="kernel/services/postfix/manifests/values.yaml"
want="$(bash scripts/tools/mail-policy-tag.sh)"
image="ghcr.io/gentian-org/mail-policy"
named="$(grep -oE "${image}:[A-Za-z0-9._-]+" "${values}" | sort -u)"

if [[ "${named}" != "${image}:${want}" ]]; then
    echo "lint-mail-policy-tag: ${values} names ${named:-no mail policy image}" >&2
    echo "  The program's sources hash to ${want}. Write:" >&2
    echo "    image: ${image}:${want}" >&2
    exit 1
fi
echo "OK — lint-mail-policy-tag: ${values} names ${image}:${want}"
