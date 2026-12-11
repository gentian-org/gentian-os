#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2015,SC2034,SC2329 # sourced lib; settings the sourced functions read; ok/bad report, never fail the line; stand-ins called by the sourced functions
# The installer's questions to the edge (os #1586) and to the cluster's own
# mail server (os #1587): do they agree to the hybrid key exchange group, and
# does the edge's access log have this release's fields. All against stand-ins
# for kubectl, openssl and the Service lookup.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fail=0
ok()  { echo "  ok   $*"; }
bad() { echo "  FAIL $*"; fail=1; }

info() { echo "INFO $*"; }; warn() { echo "WARN $*"; }; success() { echo "OK $*"; }
ns_kernel() { echo kernel-edge; }
ns_system() { echo system-mail; }
gentian_mail_service_mode() { echo "${MAIL_MODE:-internal}"; }
# shellcheck source=../lib/certs.sh
source "${ROOT}/scripts/lib/certs.sh"
# shellcheck source=../lib/portal-login-bootstrap.sh
source "${ROOT}/scripts/lib/portal-login-bootstrap.sh"

# The group the installer asks for is the first the operator offers.
grep -q "edgeKeyExchangeGroups = \[\]string{\"${GENTIAN_EDGE_HYBRID_GROUP}\"," "${ROOT}/internal/controller/edge_tls.go" &&
    ok "the installer asks for the operator's first group" || bad "installer and operator name different groups"

KERNEL_DOMAIN=example.test
GROUPS_OFFERED="x25519:${GENTIAN_EDGE_HYBRID_GROUP}"
SVC=envoy-edge
ADDR=https://127.0.0.1:4443
AGREED="${GENTIAN_EDGE_HYBRID_GROUP}"
TLS_VERSION_FIELD="%DOWNSTREAM_TLS_VERSION%"
# A file: the handshake runs in a pipeline, whose variables do not come back.
ASKED="$(mktemp)"
trap 'rm -f "${ASKED}"' EXIT
kubectl() {
    case "$1 $2" in
        "get svc") echo "${SVC}" ;;
        "get envoyproxy") [[ "$3" == "${MISSING_PROXY:-}" ]] || echo "${TLS_VERSION_FIELD}" ;;
    esac
}
gentian_service_addr() { [[ -n "${ADDR}" ]] && echo "${4}://${ADDR#*://}"; }
openssl() {
    case "$1" in
        list) [[ -n "${GROUPS_OFFERED}" ]] && echo "${GROUPS_OFFERED}" || return 1 ;;
        s_client) echo "$*" >> "${ASKED}"
            [[ "$*" == *"-servername ${REFUSING_HOST:-none}"* ]] && { echo "handshake failure"; return 1; }
            echo "Negotiated TLS1.3 group: ${AGREED}" ;;
    esac
}

o="$(verify_edge_key_exchange)" && [[ "${o}" == *"id.example.test agrees"* && "${o}" == *"platform.example.test agrees"* ]] &&
    ok "both Gateways agreeing passes" || bad "agreeing edge: ${o}"
grep -q -- "-connect 127.0.0.1:4443 -servername id.example.test -groups ${GENTIAN_EDGE_HYBRID_GROUP}\$" "${ASKED}" &&
    ok "the handshake offers the hybrid group alone, at the Service" || bad "asked: $(cat "${ASKED}")"

o="$(REFUSING_HOST=id.example.test verify_edge_key_exchange)" && bad "a refusing perimeter passes" ||
    { [[ "${o}" == *"id.example.test did not agree"* && "${o}" == *"platform.example.test agrees"* ]] &&
        ok "a refusing Gateway fails and is named" || bad "refusing edge: ${o}"; }
o="$(AGREED=X25519 verify_edge_key_exchange)" && bad "another group passes" || ok "another group fails"
o="$(GROUPS_OFFERED="x25519:secp256r1" verify_edge_key_exchange)" && [[ "${o}" == *"not checked"* ]] &&
    ok "an OpenSSL without the group skips and says so" || bad "old OpenSSL: ${o}"
o="$(GROUPS_OFFERED="" verify_edge_key_exchange)" && [[ "${o}" == *"not checked"* ]] &&
    ok "an OpenSSL without the listing skips and says so" || bad "no listing: ${o}"
o="$(SVC="" verify_edge_key_exchange)" && bad "no Service passes" || ok "no data plane Service fails"
o="$(ADDR="" verify_edge_key_exchange)" && bad "unreachable Service passes" || ok "an unreachable Service fails"
o="$(KERNEL_DOMAIN="" verify_edge_key_exchange)" && [[ -z "${o}" ]] && ok "no kernel domain, nothing asked" || bad "no domain: ${o}"

# The mail server: the same question after STARTTLS, at Postfix's Service.
grep -q "tls_eecdh_auto_curves: \"${GENTIAN_EDGE_HYBRID_GROUP} X25519 " "${ROOT}/kernel/services/postfix/manifests/templates/configmap.yaml" &&
    ok "Postfix prefers the group the installer asks for" || bad "Postfix's curve list does not start with the hybrid group"
: > "${ASKED}"
o="$(verify_own_mail_key_exchange)" && [[ "${o}" == *"submission agrees"* ]] && ok "an agreeing mail server passes" || bad "agreeing mail: ${o}"
grep -q -- "-connect 127.0.0.1:4443 -servername submission.example.test -groups ${GENTIAN_EDGE_HYBRID_GROUP} -starttls smtp\$" "${ASKED}" &&
    ok "the mail handshake is STARTTLS with the hybrid group alone" || bad "asked: $(cat "${ASKED}")"
o="$(REFUSING_HOST=submission.example.test verify_own_mail_key_exchange)" && bad "a refusing mail server passes" || ok "a refusing mail server fails"
: > "${ASKED}"
# Postfix runs on every cluster, so a cluster that relays is asked as well.
o="$(MAIL_MODE=relay verify_own_mail_key_exchange)" && [[ "${o}" == *"submission agrees"* && -s "${ASKED}" ]] && ok "relay mode: Postfix is asked too" || bad "relay mode: ${o}"
o="$(GROUPS_OFFERED="x25519" verify_own_mail_key_exchange)" && [[ "${o}" == *"not checked"* ]] && ok "mail: an OpenSSL without the group skips and says so" || bad "mail, old OpenSSL: ${o}"
o="$(ADDR="" verify_own_mail_key_exchange)" && bad "unreachable mail passes" || ok "an unreachable mail Service fails"
grep -q "verify_own_mail_key_exchange" "${ROOT}/scripts/steps/D-03-portal-login.sh" && ok "D-03 asks" || bad "D-03 does not ask"

edge_access_log_current && ok "a log with the TLS version is current" || bad "current log not recognized"
TLS_VERSION_FIELD="" edge_access_log_current && bad "a log without the TLS version is current" || ok "a log without the TLS version re-runs A-05"
MISSING_PROXY=gentian-inside edge_access_log_current && bad "an inside proxy without it is current" || ok "the inside proxy counts too"

grep -q "edge_access_log_current" "${ROOT}/scripts/steps/A-05-envoy-gateway.sh" && ok "A-05 asks" || bad "A-05 does not ask"
grep -q "verify_edge_key_exchange" "${ROOT}/scripts/steps/D-05-gateway-wait.sh" && ok "D-05 asks" || bad "D-05 does not ask"

exit "${fail}"
