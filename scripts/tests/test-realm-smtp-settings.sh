#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-realm-smtp-settings.sh
# =============================================================================
# The kernel realm is given a mail server in every mail mode the claim allows,
# and it is always the cluster's Postfix.
#
# _keycloak_smtp_settings gives the realm its mail settings, and D-03 writes
# keycloak-smtp-credentials from them -- the Secret the operator registers the
# kernel realm's mail login from. Postfix runs on every cluster and alone
# holds the provider's login, so the settings are the same whatever the mode:
# the platform sender's own login, at submission.<kernel domain>, with
# STARTTLS.
#
# Held here:
#   - each mode of the claim's schema yields the platform sender's login at
#     submission.<kernel domain>:587 with STARTTLS;
#   - the provider's login never reaches the realm, even where one is set;
#   - without a kernel domain there are no settings.
#
# No cluster and no network.
# =============================================================================
# What the function under test reads is set here and never read here.
# shellcheck disable=SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "realm mail: every mail mode of the claim gives the kernel realm a mail server"
echo ""

# The modes, from the schema and nowhere else.
modes="$(python3 - <<'PY'
import yaml
xrd = yaml.safe_load(open("crossplane/xrds/cluster.yaml"))
spec = xrd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]
print(" ".join(spec["properties"]["mail"]["properties"]["serviceMode"]["enum"]))
PY
)"
if [[ -z "${modes}" ]]; then
    bad "the Cluster schema lists no mail.serviceMode values"
    exit 1
fi

MODE=""
# shellcheck disable=SC2317,SC2329 # called by the library under test
gentian_mail_service_mode() { printf '%s' "${MODE}"; }
# shellcheck disable=SC2317,SC2329 # called by the library under test
_derived() { printf 'derived-%s-%s' "$1" "$2"; }
eval "$(sed -n '/^_keycloak_smtp_endpoint() {/,/^}/p; /^_keycloak_smtp_settings() {/,/^}/p' scripts/lib/portal-login-bootstrap.sh)"
if ! declare -F _keycloak_smtp_settings >/dev/null; then
    bad "_keycloak_smtp_settings is not in scripts/lib/portal-login-bootstrap.sh"
    exit 1
fi

KERNEL_DOMAIN=example.org
EXTERNAL_SMTP_HOST=relay.example.org SMTP_RELAY_USERNAME=relay-user SMTP_RELAY_PASSWORD=relay-secret

for MODE in ${modes}; do
    if _keycloak_smtp_settings &&
        [[ "${KC_SMTP_HOST}" == "submission.example.org" && "${KC_SMTP_PORT}" == "587" &&
           "${KC_SMTP_STARTTLS}" == "true" && "${KC_SMTP_SSL}" == "false" &&
           "${KC_SMTP_USER}" == "gentian-system@example.org" &&
           "${KC_SMTP_PASSWORD}" == "derived-smtp-password" && "${KC_SMTP_FROM}" == "noreply@example.org" ]]; then
        ok "mail.serviceMode ${MODE}: the platform sender's login, at the cluster's Postfix, over STARTTLS"
    else
        bad "mail.serviceMode ${MODE}: got ${KC_SMTP_USER:-}@${KC_SMTP_HOST:-}:${KC_SMTP_PORT:-} starttls=${KC_SMTP_STARTTLS:-} ssl=${KC_SMTP_SSL:-}"
    fi
    if [[ "${KC_SMTP_USER:-}" == "relay-user" || "${KC_SMTP_PASSWORD:-}" == "relay-secret" ]]; then
        bad "mail.serviceMode ${MODE}: the provider's login reached the realm"
    fi
done

MODE=relay
KERNEL_DOMAIN=""
if _keycloak_smtp_settings; then
    bad "no kernel domain yields settings"
else
    ok "no kernel domain yields none"
fi

finish
