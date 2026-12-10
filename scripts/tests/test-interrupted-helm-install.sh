#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-interrupted-helm-install.sh
# =============================================================================
# B-05 rolls provider-helm when its requests change. A Release it was
# installing at that moment keeps crossplane.io/external-create-pending and a
# pending-install Helm record, and Crossplane refuses it from then on.
#
# Held here, against a stand-in kubectl, for clear_interrupted_helm_installs:
#
#   - a pending mark older than the running provider pod is cleared, with the
#     Release's pending-install Helm record (by its external name);
#   - one newer than the pod (an install in progress) is left alone;
#   - one with a later recorded outcome is left alone;
#   - nothing is touched while no provider-helm pod runs, or while an old one
#     is still shutting down (it reports Running until it is gone).
#
# No cluster.
# =============================================================================
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

command -v jq >/dev/null || { echo "jq required"; exit 1; }

echo ""
echo "interrupted helm install: a create the restarted provider cannot finish is cleared"
echo ""

SB="$(mktemp -d "${TMPDIR:-/tmp}/gto.XXXXXX")"
trap 'rm -rf "${SB}"' EXIT
mkdir -p "${SB}/bin"

# get pods prints ${STATE}/pods.json, get release ${STATE}/releases.json; every
# call is logged.
cat >"${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
echo "kubectl $*" >> "${STATE}/calls.log"
case "$1 $2" in
    "get pods") cat "${STATE}/pods.json" ;;
    "get release.helm.crossplane.io") cat "${STATE}/releases.json" ;;
esac
exit 0
STUB
chmod +x "${SB}/bin/kubectl"

pods() { # <creationTimestamp>|none
    if [[ "$1" == none ]]; then echo '{"items":[]}'; return; fi
    jq -n --arg c "$1" '{items: [{metadata: {creationTimestamp: $c}, status: {phase: "Running"}},
                                {metadata: {creationTimestamp: "2026-12-10T10:00:00Z"}, status: {phase: "Succeeded"}}]}'
}

release() { # <annotations json>
    jq -n --argjson a "$1" '{items: [{metadata: {name: "postfix-staging", annotations: $a},
                                       spec: {forProvider: {namespace: "system-mail"}}}]}'
}

run_case() { # <label> <pods json> <releases json> <expect: clear|leave>
    local st="${SB}/$RANDOM"; mkdir -p "${st}"; : >"${st}/calls.log"
    printf '%s' "$2" >"${st}/pods.json"
    printf '%s' "$3" >"${st}/releases.json"
    STATE="${st}" PATH="${SB}/bin:${PATH}" bash -c '
        info() { :; }; warn() { :; }; success() { :; }; error() { :; }
        gentian_run() { "$@"; }
        source scripts/lib/common.sh
        clear_interrupted_helm_installs' >/dev/null 2>&1
    local got=leave
    if grep -q 'annotate release.helm.crossplane.io/postfix-staging crossplane.io/external-create-pending-' "${st}/calls.log"; then
        got=clear
        grep -q 'delete secret -n system-mail -l owner=helm,name=postfix-release,status=pending-install' "${st}/calls.log" \
            || got="clear without the Helm record"
    fi
    if [[ "${got}" == "$4" ]]; then ok "$1"; else bad "$1 (expected $4, got ${got})"; fi
}

pending='{"crossplane.io/external-create-pending": "2026-12-10T18:09:11Z", "crossplane.io/external-name": "postfix-release"}'

run_case "pending before the provider restarted: cleared" \
    "$(pods 2026-12-10T18:11:36Z)" "$(release "${pending}")" clear
run_case "pending after the provider started (install in progress): left alone" \
    "$(pods 2026-12-10T18:05:00Z)" "$(release "${pending}")" leave
run_case "pending with a later recorded success: left alone" \
    "$(pods 2026-12-10T18:11:36Z)" \
    "$(release "$(jq '. + {"crossplane.io/external-create-succeeded": "2026-12-10T18:09:40Z"}' <<<"${pending}")")" leave
run_case "pending with a later recorded failure: left alone" \
    "$(pods 2026-12-10T18:11:36Z)" \
    "$(release "$(jq '. + {"crossplane.io/external-create-failed": "2026-12-10T18:09:40Z"}' <<<"${pending}")")" leave
run_case "no provider-helm pod running: left alone" \
    "$(pods none)" "$(release "${pending}")" leave
run_case "an old provider pod still shutting down: left alone" \
    "$(pods 2026-12-10T18:11:36Z | jq '.items += [{metadata: {creationTimestamp: "2026-12-10T17:00:00Z",
        deletionTimestamp: "2026-12-10T18:11:36Z"}, status: {phase: "Running"}}]')" "$(release "${pending}")" leave
run_case "no pending mark: left alone" \
    "$(pods 2026-12-10T18:11:36Z)" "$(release '{"crossplane.io/external-name": "postfix-release"}')" leave

finish
