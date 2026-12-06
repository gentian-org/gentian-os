#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-credential-catalogue-wanted.sh
# =============================================================================
# C-04 applies a catalog requirement only where no Repository claim declares
# the same vault path. The claim composes its own requirement only once the
# CRD exists, which C-04 installs, so the claim itself is what counts: on a
# fresh install the composed one is not there yet (#1750).
#
# No cluster, no network: kubectl is a stub reading files.
# =============================================================================
# The checks are strings the harness evaluates.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT

# wanted <requirements.json> <repositories.json> -- C-04's answer, one name a line.
wanted() {
    env -i HOME="${SANDBOX}" PATH="${PATH}" SCRIPT_DIR="${REPO}" \
        REQS="$1" REPOS="$2" GENTIAN_DEPLOYMENTS_AUTH=basic \
        bash -c '
            source "${SCRIPT_DIR}/scripts/lib/load.sh" >/dev/null 2>&1
            trap - ERR; set +e
            kubectl() {
                case "$2" in
                    credentialrequirements) cat "${REQS}" ;;
                    repositories.gentianos.io) cat "${REPOS}" ;;
                    *) return 1 ;;
                esac
            }
            eval "$(sed -n "/^_cc_composed_paths()/,/^}/p; /^_cc_wanted()/,/^}/p" \
                "${SCRIPT_DIR}/scripts/steps/C-04-credential-catalogue.sh")"
            _cc_wanted
        ' 2>&1
}

none='{"items":[]}'
claim='{"items":[{"spec":{"credential":{"vaultPath":"gentian-os/kernel/repositories/deployments"}}}]}'
composed='{"items":[{"metadata":{"ownerReferences":[{"kind":"XRepository"}]},"spec":{"vaultPath":"gentian-os/kernel/repositories/deployments"}}]}'
printf '%s' "${none}" > "${SANDBOX}/none.json"
printf '%s' "${claim}" > "${SANDBOX}/claim.json"
printf '%s' "${composed}" > "${SANDBOX}/composed.json"

out="$(wanted "${SANDBOX}/none.json" "${SANDBOX}/none.json")"
check "no claim declares it: the catalog's deployments-repository is wanted" \
    '[[ $'"'"'\n'"'"'"${out}"$'"'"'\n'"'"' == *$'"'"'\ndeployments-repository\n'"'"'* ]]' "${out}"

out="$(wanted "${SANDBOX}/none.json" "${SANDBOX}/claim.json")"
check "the Repository claim declares it, not yet composed: not wanted" \
    '[[ -n "${out}" && "${out}" != *"deployments-repository"* ]]' "${out}"

out="$(wanted "${SANDBOX}/composed.json" "${SANDBOX}/claim.json")"
check "and the same once Crossplane has composed it" \
    '[[ -n "${out}" && "${out}" != *"deployments-repository"* ]]' "${out}"

out="$(wanted "${SANDBOX}/none.json" "${SANDBOX}/none.json")"
check "the other requirements are unaffected (master-password stays wanted)" \
    '[[ "${out}" == *"master-password"* ]]' "${out}"

finish
