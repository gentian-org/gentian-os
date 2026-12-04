#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-identity-mail-mode.sh — every cluster runs Postfix, and
# the identity service sends through it
# =============================================================================
# Postfix is a system engine on every cluster; Dovecot and the mail edge run
# only where mailboxes are hosted. Realms and apps always submit to Postfix
# with their workspace's login, and only Postfix holds the provider's. So
# keycloak-smtp-credentials is written by installer step D-03 alone, with the
# platform's own sender, on every cluster: no ExternalSecret projects the
# provider's login next to Keycloak.
#
# Holds:
#   - the keycloak-idp chart renders no keycloak-smtp-credentials, whatever
#     the mode, and the identity ApplicationSet passes it no mail setting;
#   - the mail ApplicationSet selects Postfix on every cluster, and Dovecot
#     and the mail edge only where the mailboxes are hosted: by
#     mail.mailboxes, or by the serviceMode shorthand ("system", the former
#     name of internal, included);
#   - Postfix is told where the mailboxes are and what its last hop is.
# =============================================================================
# shellcheck disable=SC2016 # check evaluates its condition later
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "every cluster runs Postfix; the identity service sends through it"
echo ""

TMP="$(mktemp -d)"; trap 'rm -rf "${TMP}"' EXIT
{ echo "namespaces:"; sed 's/^/  /' "${REPO}/kernel/namespaces.yaml"; } > "${TMP}/namespaces.yaml"
{ echo "versions:"; sed 's/^/  /' "${REPO}/versions.yaml"; } > "${TMP}/versions.yaml"

# appsets <helm --set-string args...> -- the rendered kernel ApplicationSets.
appsets() {
    local args=() a
    for a in "$@"; do args+=(--set-string "${a}"); done
    helm template a "${REPO}/kernel/appsets" -f "${TMP}/namespaces.yaml" -f "${TMP}/versions.yaml" \
        "${args[@]}" 2>/dev/null
}

# mail_apps <args...> -- the apps the mail ApplicationSet selects, sorted.
mail_apps() {
    appsets "$@" | python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") != "ApplicationSet" or d["metadata"]["name"] != "gentian-mail":
        continue
    for g in d["spec"]["generators"]:
        m = g.get("matrix")
        if not m:
            continue
        want = set()
        for e in (g.get("selector") or {}).get("matchExpressions") or []:
            if e["key"] == "needs" and e["operator"] == "In":
                want |= set(e["values"])
        apps = []
        for sub in m["generators"]:
            for el in (sub.get("list") or {}).get("elements") or []:
                if "app" in el and el.get("needs") in want:
                    apps.append(el["app"])
        print(" ".join(sorted(apps)))
'
}

# mail_param <name> <args...> -- a Helm parameter the mail ApplicationSet
# hands its charts.
mail_param() {
    local name="$1"; shift
    appsets "$@" | python3 -c '
import sys, yaml
name = sys.argv[1]
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") != "ApplicationSet" or d["metadata"]["name"] != "gentian-mail":
        continue
    spec = d["spec"]["template"]["spec"]
    for s in spec.get("sources") or [spec.get("source")]:
        for p in ((s or {}).get("helm") or {}).get("parameters") or []:
            if p["name"] == name:
                print(p["value"])
' "${name}"
}

for mode in relay external; do
    got="$(mail_apps "mailServiceMode=${mode}")"
    check "${mode}: Postfix alone" '[[ "${got}" == "postfix" ]]' "${got}"
done
for mode in internal system; do
    got="$(mail_apps "mailServiceMode=${mode}")"
    check "${mode}: Postfix, Dovecot and the mail edge" '[[ "${got}" == "dovecot mail-edge postfix" ]]' "${got}"
done
got="$(mail_apps mailServiceMode=relay mailMailboxes=hosted)"
check "mail.mailboxes hosted wins over the shorthand" '[[ "${got}" == "dovecot mail-edge postfix" ]]' "${got}"
got="$(mail_apps mailServiceMode=internal mailMailboxes=none)"
check "mail.mailboxes none wins over the shorthand" '[[ "${got}" == "postfix" ]]' "${got}"

got="$(mail_param mailboxes mailServiceMode=external)"
check "external: Postfix is told the mailboxes are outside" '[[ "${got}" == "outside" ]]' "${got}"
got="$(mail_param lastHop mailServiceMode=relay relayHost=smtp.example.org)"
check "relay: the last hop is the provider" '[[ "${got}" == "provider" ]]' "${got}"
got="$(mail_param lastHop mailServiceMode=internal)"
check "internal without a provider: the last hop is direct" '[[ "${got}" == "direct" ]]' "${got}"
got="$(mail_param lastHop mailServiceMode=internal relayHost=smtp.example.org)"
check "internal with a provider: the last hop is the provider" '[[ "${got}" == "provider" ]]' "${got}"

# The identity ApplicationSet passes no mail setting any more.
got="$(appsets mailServiceMode=relay | python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if not d or d.get("kind") != "ApplicationSet" or "identity" not in d["metadata"]["name"]:
        continue
    spec = d["spec"]["template"]["spec"]
    for s in spec.get("sources") or [spec.get("source")]:
        for p in ((s or {}).get("helm") or {}).get("parameters") or []:
            if p["name"] in ("mailServiceMode", "relayHost"):
                print(p["name"])
')"
check "the identity ApplicationSet passes no mail setting" '[[ -z "${got}" ]]' "${got}"

for mode in relay external internal; do
    got="$(helm template k "${REPO}/kernel/services/keycloak-idp/manifests" --set-string "mailServiceMode=${mode}" \
        --set-string kernelDomain=k.example 2>/dev/null | grep -c '^  name: keycloak-smtp-credentials$')"
    check "${mode}: no ExternalSecret writes keycloak-smtp-credentials; D-03 does" '[[ "${got}" == "0" ]]' "${got}"
done

finish
