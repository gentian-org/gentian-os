#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-reset-after-b05.sh
# =============================================================================
# The failed-release reset belongs after B-05, not in the pre-flight.
#
# A Release deleted there is recreated by Argo CD, and provider-helm starts
# installing at once. B-05 then applies its DeploymentRuntimeConfigs, Crossplane
# rolls the provider pod, and the install is interrupted with the Helm record
# left pending-install and the Release carrying
# crossplane.io/external-create-pending (#1797).
#
# This runs B-05's apply() against a stand-in that records what it asks of
# kubectl, and checks the reset is made after the provider-helm wait and
# rollout. It also checks the pre-flight no longer makes that call at all.
# =============================================================================
# The checks are strings handed to the harness's eval, so what they name is
# expanded there.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

SB="$(mktemp -d)"
trap 'rm -rf "${SB}"' EXIT
mkdir -p "${SB}/bin" "${SB}/home"
CALLS="${SB}/calls"

cat > "${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >> "${CALLS}"
case "$*" in
    *"get crd"*"jsonpath={.status.conditions"*) echo True ;;
    *"get crd -o json"*) echo '{"items":[]}' ;;
    *"get pods"*"pkg.crossplane.io/provider=provider-helm"*) echo provider-helm-abc ;;
    *"get pod provider-helm-abc"*) echo provider-helm-abc-rs ;;
    *"get replicaset provider-helm-abc-rs"*) echo provider-helm-abc ;;
    *"get configmap kube-root-ca.crt"*) echo Y2E= ;;
    *"create secret"*) echo 'apiVersion: v1' ;;
esac
exit 0
STUB
chmod +x "${SB}/bin/kubectl"

# run -- B-05's apply(), with the library under it and the stand-in above.
run() {
    : > "${CALLS}"
    env -i HOME="${SB}/home" PATH="${SB}/bin:${PATH}" SCRIPT_DIR="${REPO}" CALLS="${CALLS}" \
        bash -c '
            source "${SCRIPT_DIR}/scripts/lib/log.sh"
            source "${SCRIPT_DIR}/scripts/lib/compat.sh"
            source "${SCRIPT_DIR}/scripts/lib/versions.sh"
            source "${SCRIPT_DIR}/scripts/lib/sizes.sh"
            source "${SCRIPT_DIR}/scripts/lib/namespaces.sh"
            # The pin lookup needs yq; the step does not use the pins it would
            # read, so the loader is given an answer and not a YAML parser.
            gentian_pin() { echo pinned; }
            source "${SCRIPT_DIR}/scripts/lib/common.sh"
            source "${SCRIPT_DIR}/scripts/steps/B-05-crossplane-providers.sh"
            trap - ERR; set +e
            # The files B-05 reads are real; these stand in for the two answers
            # it asks of them, and for the reset the test is following.
            yq_get() {
                case "$*" in
                    *"spec.activate"*) : ;;
                    *ManagedResourceActivationPolicy*) echo gentian-platform ;;
                    *Function*) : ;;
                esac
            }
            gentian_size() { echo 100m; }
            force_reconcile_failed_helm_releases() { echo reset >> "${CALLS}"; }
            apply
            echo "rc=$?"
        ' 2>&1
}

out="$(run)"
line() { grep -n -- "$1" "${CALLS}" | head -1 | cut -d: -f1; }
wait_line="$(line "wait provider.pkg.crossplane.io/provider-helm")"
roll_line="$(line "rollout status")"
reset_line="$(line "reset")"

check "B-05 makes the failed-release reset after it has applied its runtime configs" \
    '[[ -n "${reset_line}" && "${out}" == *"rc=0"* ]]' "${out}"
check "the reset follows the provider-helm Healthy wait" \
    '[[ -n "${wait_line}" && -n "${reset_line}" && "${wait_line}" -lt "${reset_line}" ]]' \
    "wait=${wait_line:-none} reset=${reset_line:-none}"
check "and the provider-helm rollout that wait does not cover" \
    '[[ -n "${roll_line}" && -n "${reset_line}" && "${roll_line}" -lt "${reset_line}" ]]' \
    "rollout=${roll_line:-none} reset=${reset_line:-none}"

# The pre-flight must not make the call: it runs before B-05 can roll the
# provider, which is the race this test exists for.
preflight="$(sed -n '/^check_prereqs() {/,/^}/p' "${REPO}/scripts/lib/common.sh")"
if [[ "${preflight}" != *force_reconcile_failed_helm_releases* ]]; then
    ok "the pre-flight does not reset failed Releases"
else
    bad "the pre-flight does not reset failed Releases"
fi

finish
