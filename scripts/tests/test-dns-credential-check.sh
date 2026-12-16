#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-dns-credential-check.sh
# =============================================================================
# C-03 issues the kernel wildcard only when the cluster has its DNS provider's
# credential. The answer must not depend on whether the installer holds an
# OpenBao token: an unattended run has none, and was told the credential was
# missing on a cluster that had it (#1860).
#
#   - A Ready ExternalSecret reading the configured vault path answers "there"
#     without any token.
#   - One that is not Ready, or reads another path, does not count.
#   - With no ExternalSecret answer and no token, the answer is "could not
#     check" (2), not "missing" (1), and install_kernel_wildcard says so.
#
# kubectl and resolve_openbao_access are shell functions; no cluster is touched.
# =============================================================================
# shellcheck disable=SC2016 # conditions are evaluated after the run
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

command -v jq >/dev/null || { echo "jq required"; exit 1; }
command -v yq >/dev/null || { echo "yq required"; exit 1; }

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT
PATH_KEY="$(yq -r '.dnsProviders.cloudflare.credential.vaultPath' kernel/platforms.yaml)"

# es <ready> <key> — the ExternalSecret as kubectl -o json.
es() {
    jq -n --arg r "$1" --arg k "$2" \
        '{spec:{data:[{secretKey:"api-token",remoteRef:{key:$k,property:"api-token"}}]},
          status:{conditions:[{type:"Ready",status:$r}]}}' > "${SANDBOX}/es.json"
}

# run <es-json-or-empty> <bao-token-or-empty> <script>
run() {
    # shellcheck disable=SC2016 # expanded by the child shell
    env -i HOME="${SANDBOX}" PATH="${PATH}" SCRIPT_DIR="${REPO}" ES="$1" TOKEN="$2" \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1
            gentian_cert_manager_namespace() { echo cert-manager; }
            resolve_openbao_access() { [[ -n "${TOKEN}" ]] || return 1; BAO_TOKEN="${TOKEN}"; export BAO_TOKEN; }
            bao() { [[ "${TOKEN}" == has-record ]]; }
            kubectl() {
                case "$1 $2" in
                    "get externalsecret") [[ -n "${ES}" ]] && cat "${ES}" ;;
                    *) return 1 ;;
                esac
            }
            '"$3" 2>&1
}

# shellcheck disable=SC2329 # called from the check conditions below
rc() { run "$1" "$2" 'r=0; gentian_dns_credential_present || r=$?; echo "rc=${r}"' | tail -1; }

echo ""
echo "DNS credential check without a vault token"

es True "${PATH_KEY}"
check "a Ready ExternalSecret on the vault path answers present, with no token" \
    '[[ "$(rc "${SANDBOX}/es.json" "")" == rc=0 ]]'

es False "${PATH_KEY}"
check "a not-Ready ExternalSecret and no token answers could-not-check" \
    '[[ "$(rc "${SANDBOX}/es.json" "")" == rc=2 ]]'

es True "some/other/path"
check "an ExternalSecret on another path does not count" \
    '[[ "$(rc "${SANDBOX}/es.json" "")" == rc=2 ]]'

check "no ExternalSecret, a token and the record: present" \
    '[[ "$(rc "" has-record)" == rc=0 ]]'

check "no ExternalSecret, a token and no record: missing" \
    '[[ "$(rc "" no-record)" == rc=1 ]]'

out="$(run "" "" 'INSTALL_CLUSTER_INFRA=1 KERNEL_DOMAIN=example.test
    gentian_kernel_wildcard_issued_by_gardener() { return 1; }
    gentian_dns_provider_solves() { return 0; }
    propagate_kernel_wildcard() { :; }
    install_kernel_wildcard')"
check "install_kernel_wildcard says it could not check, not that the credential is missing" \
    '[[ "${out}" == *"Could not check the credential"* && "${out}" != *"No credential for DNS provider"* ]]' "${out}"

finish
