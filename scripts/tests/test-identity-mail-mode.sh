#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-identity-mail-mode.sh — the identity service knows how
# the cluster sends mail
# =============================================================================
# keycloak-smtp-credentials is written one of two ways: by an ExternalSecret
# from the relay credential at a relay or an external mail server, or by
# installer step D-03 with the platform's own sender on a cluster with its own
# mail. The keycloak-idp chart chooses by its value mailServiceMode, and the
# identity ApplicationSet has to hand it the cluster's: left at the chart's
# default, a cluster with its own mail got the relay form with an empty login,
# and the operator never registered the platform's sender with the mail
# server.
#
# Holds:
#   - the identity ApplicationSet passes the cluster's mail mode, for every
#     mode, and "system" (the former name) as internal;
#   - the chart renders the relay ExternalSecret for relay and external, and
#     none for internal.
# =============================================================================
# shellcheck disable=SC2016 # check evaluates its condition later
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "the identity service is told the cluster's mail mode"
echo ""

TMP="$(mktemp -d)"; trap 'rm -rf "${TMP}"' EXIT
{ echo "namespaces:"; sed 's/^/  /' "${REPO}/kernel/namespaces.yaml"; } > "${TMP}/namespaces.yaml"
{ echo "versions:"; sed 's/^/  /' "${REPO}/versions.yaml"; } > "${TMP}/versions.yaml"

# passed <mode as the cluster's values say it> -- the mailServiceMode the
# identity ApplicationSet hands the chart.
passed() {
    helm template a "${REPO}/kernel/appsets" -f "${TMP}/namespaces.yaml" -f "${TMP}/versions.yaml" \
        --set-string "mailServiceMode=$1" 2>/dev/null |
        python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") != "ApplicationSet" or "identity" not in d["metadata"]["name"]:
        continue
    spec = d["spec"]["template"]["spec"]
    for s in spec.get("sources") or [spec.get("source")]:
        for p in ((s or {}).get("helm") or {}).get("parameters") or []:
            if p["name"] == "mailServiceMode":
                print(p["value"])
'
}
for mode in relay external internal; do
    got="$(passed "${mode}")"
    check "${mode}: the identity ApplicationSet passes ${mode}" '[[ "${got}" == "${mode}" ]]' "${got}"
done
got="$(passed system)"
check "system, the former name of internal: passed as internal" '[[ "${got}" == "internal" ]]' "${got}"

# relay_secret <mode> -- whether the chart renders the relay ExternalSecret.
relay_secret() {
    helm template k "${REPO}/kernel/services/keycloak-idp/manifests" --set-string "mailServiceMode=$1" \
        --set-string kernelDomain=k.example 2>/dev/null | grep -c '^  name: keycloak-smtp-credentials$'
}
for mode in relay external; do
    got="$(relay_secret "${mode}")"
    check "${mode}: keycloak-smtp-credentials comes from the relay credential" '[[ "${got}" -ge 1 ]]' "${got}"
done
got="$(relay_secret internal)"
check "internal: no ExternalSecret writes keycloak-smtp-credentials; D-03 does" '[[ "${got}" == "0" ]]' "${got}"

finish
