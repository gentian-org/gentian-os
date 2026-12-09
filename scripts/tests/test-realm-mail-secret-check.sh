#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-realm-mail-secret-check.sh — D-03 sees the kernel realm's
# mail Secret
# =============================================================================
# D-03 writes keycloak-smtp-credentials on every cluster: the platform
# sender's login at the cluster's Postfix, and no ExternalSecret beside it.
# The step's apply() runs only when its check() says there is work to do, so
# the check has to tell that Secret from one an earlier install left: another
# host, the provider's login, or an ExternalSecret's projection.
#
# Held here, in every mail mode of the claim:
#   - what _apply_keycloak_smtp_secret writes is what
#     keycloak_smtp_secret_current accepts, so a run of the step settles it;
#   - a missing Secret, another host, sender or mail mode, an ExternalSecret
#     of the name, and a Secret an ExternalSecret owns are each work to do,
#     and each is settled by one apply, which writes a Secret of its own
#     rather than over the one the garbage collector is about to delete;
#   - the check needs no master password, and reads the kernel domain from
#     the claim when the run has not resolved it;
#   - D-03's check() asks on every cluster.
#
# kubectl is a stand-in that keeps the Secret in a file. No cluster.
# =============================================================================
# shellcheck disable=SC2016,SC2034 # check evaluates its condition later; the library reads what is set here
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "D-03: keycloak-smtp-credentials is the Secret the step writes"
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
    finish
fi

STATE="$(mktemp -d)"
trap 'rm -rf "${STATE}"' EXIT

# The cluster, as far as these functions ask: the Secret's data, one
# key=value a line, in ${STATE}/secret; the kinds of its owners in
# ${STATE}/owners; an ExternalSecret of the name while ${STATE}/externalsecret
# exists. Deleting the ExternalSecret leaves the Secret it owns, as the
# cluster does until the garbage collector comes by, and a Secret written
# over an existing one keeps its owners.
# shellcheck disable=SC2317,SC2329 # called by the library under test
kubectl() {
    local arg key keys
    case "$1 $2" in
        "get externalsecret") [[ -e "${STATE}/externalsecret" ]] ;;
        "delete externalsecret") rm -f "${STATE}/externalsecret" ;;
        "delete secret") rm -f "${STATE}/secret" "${STATE}/owners" ;;
        "create secret")
            : > "${STATE}/secret"
            for arg in "$@"; do
                case "${arg}" in
                    --from-literal=*) printf '%s\n' "${arg#--from-literal=}" >> "${STATE}/secret" ;;
                esac
            done ;;
        "apply -f") cat >/dev/null ;;
        "get secret")
            [[ -e "${STATE}/secret" ]] || return 1
            case "$*" in *ownerReferences*) cat "${STATE}/owners" 2>/dev/null; return 0 ;; esac
            # The data keys of the jsonpath, in its order.
            keys="$(printf '%s\n' "$*" | grep -o '{\.data\.[a-z_]*}' | sed 's/^{\.data\.//; s/}$//')"
            for key in ${keys}; do
                printf '%s ' "$(sed -n "s/^${key}=//p" "${STATE}/secret" | tr -d '\n' | base64 | tr -d '\n')"
            done ;;
        *) return 1 ;;
    esac
}

MODE=""
CLAIM_DOMAIN=""
# shellcheck disable=SC2317,SC2329 # called by the library under test
{
    info() { :; }; warn() { :; }; success() { :; }; error() { :; }
    ns_kernel() { echo "kernel-$1"; }
    gentian_mail_service_mode() { printf '%s' "${MODE}"; }
    _derived() { printf 'derived-%s-%s' "$1" "$2"; }
    resolve_kernel_domain_from_claim() {
        [[ -z "${CLAIM_DOMAIN}" ]] || export KERNEL_DOMAIN="${CLAIM_DOMAIN}"
    }
}
# shellcheck source=scripts/lib/portal-login-bootstrap.sh
source scripts/lib/portal-login-bootstrap.sh
set +e

NS=kernel-authentication
KERNEL_DOMAIN=example.org
# What clusters of the provider's login were left with.
SMTP_RELAY_USERNAME=relay-user SMTP_RELAY_PASSWORD=relay-secret EXTERNAL_SMTP_HOST=relay.example.org

# secret <mode> <host> <user> [owner kind] -- a Secret as an install left it.
secret() {
    printf '%s\n' "mail_service_mode=$1" "smtp_configure=true" "smtp_host=$2" "smtp_port=587" \
        "smtp_user=$3" "smtp_from=noreply@example.org" > "${STATE}/secret"
    rm -f "${STATE}/owners"
    [[ -z "${4:-}" ]] || printf '%s' "$4" > "${STATE}/owners"
}
# settled <what> -- what is there now is work to do, and one apply settles it.
settled() {
    if keycloak_smtp_secret_current "${NS}"; then
        bad "$1: reported as current"
        return 0
    fi
    _apply_keycloak_smtp_secret "${NS}" >/dev/null 2>&1
    if keycloak_smtp_secret_current "${NS}"; then
        ok "$1: work to do, and one apply settles it"
    else
        bad "$1: still work to do after apply" "$(cat "${STATE}/secret" 2>/dev/null)"
    fi
}

for MODE in ${modes}; do
    rm -f "${STATE}"/*
    settled "${MODE}, no Secret"

    secret "${MODE}" mail.example.org gentian-system@example.org
    settled "${MODE}, the Secret names another host"

    secret "${MODE}" submission.example.org relay-user
    settled "${MODE}, the Secret holds another login"

    secret other submission.example.org gentian-system@example.org
    settled "${MODE}, the Secret names another mail mode"

    secret "${MODE}" relay.example.org relay-user ExternalSecret
    : > "${STATE}/externalsecret"
    settled "${MODE}, an ExternalSecret projects the provider's login"

    secret "${MODE}" submission.example.org gentian-system@example.org
    : > "${STATE}/externalsecret"
    settled "${MODE}, an ExternalSecret of the name beside the step's Secret"

    secret "${MODE}" submission.example.org gentian-system@example.org ExternalSecret
    settled "${MODE}, a Secret whose ExternalSecret is gone and that waits for the garbage collector"
    check "${MODE}, the Secret written is a new one, with no owner" '[[ ! -e "${STATE}/owners" ]]'

    secret "${MODE}" submission.example.org gentian-system@example.org Tenant
    check "${MODE}, another owner is not what the check asks about" 'keycloak_smtp_secret_current "${NS}"'
done

# The check runs where there is no master password: a status pass.
MODE=relay
secret relay submission.example.org gentian-system@example.org
check "no master password: the check still answers" \
    '( unset -f _derived; keycloak_smtp_secret_current "${NS}" )'

# And where the kernel domain was not resolved: the claim has it.
KERNEL_DOMAIN=""
CLAIM_DOMAIN=example.org
check "no kernel domain in the run: read from the claim" 'keycloak_smtp_secret_current "${NS}"'
check "the domain read for the check stays the check's" '[[ -z "${KERNEL_DOMAIN}" ]]' "${KERNEL_DOMAIN}"
CLAIM_DOMAIN=example.net
check "a Secret for another kernel domain is work to do" '! keycloak_smtp_secret_current "${NS}"'
CLAIM_DOMAIN=""
check "no kernel domain anywhere: work to do, as apply writes no Secret" '! keycloak_smtp_secret_current "${NS}"'

body="$(sed -n '/^check() {/,/^}/p' scripts/steps/D-03-portal-login.sh)"
got="$(grep -c 'keycloak_smtp_secret_current "${IDENTITY_NAMESPACE}" || return "${CHECK_MISSING}"' <<<"${body}")"
check "D-03's check() asks" '[[ "${got}" == "1" ]]' "${got}"
got="$(grep -c 'gentian_mail_service_mode' <<<"${body}")"
check "and asks whatever the mail mode" '[[ "${got}" == "0" ]]' "${got}"

finish
