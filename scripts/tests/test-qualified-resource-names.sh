#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-qualified-resource-names.sh
# =============================================================================
# What scripts/lint/lint-qualified-resource-names.py refuses and what it
# leaves alone, on small files of its own: a kubectl command naming one of our
# resources without its group is refused wherever the resource word stands;
# the qualified form, other groups' resources, the CLI and comments pass.
# =============================================================================
# The expected outputs hold literal ${...} on purpose.
# shellcheck disable=SC2016,SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "kubectl commands name our resources with their group"
echo ""

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT

lint() { # <file content> <suffix> : the lint's findings, without color
    printf '%s\n' "$1" > "${SANDBOX}/f$2"
    python3 scripts/lint/lint-qualified-resource-names.py "${SANDBOX}/f$2" 2>&1 | sed 's/\x1b\[[0-9;]*m//g'
}
refused() { # <what> <content> <qualified form it asks for> [suffix]
    local out want="$3"
    out="$(lint "$2" "${4:-.sh}")"
    check "$1" '[[ "${out}" == *"-> write ${want}"* ]]' "${out}"
}
passed() { # <what> <content> [suffix]
    local out
    out="$(lint "$2" "${3:-.sh}")"
    check "$1" '[[ "${out}" == OK* ]]' "${out}"
}

refused "a singular name" 'kubectl get tenant demo' "tenants.gentianos.io"
refused "a claim's kind" 'kubectl get cluster -A' "clusters.gentianos.io"
refused "a short name" 'kubectl get comp -n x' "components.gentianos.io"
refused "after flags, before the verb too" 'kubectl -n tenant-x get --show-labels component app' "components.gentianos.io"
refused "kind/object, after a --for with its value apart" 'kubectl wait --for condition=Ready tenantrestore/r1' "tenantrestores.gentianos.io/r1"
refused "one of a comma list" 'kubectl get pods,tenantexports -n x' "tenantexports.gentianos.io"
refused "inside \$( ) and on a continued line" 'x="$(kubectl get -n "${ns}" \
    integrationbinding "${n}" -o json)"' "integrationbindings.gentianos.io"
refused "in a document, in backticks" 'Run `kubectl describe tenantexport n -n t`.' "tenantexports.gentianos.io" .md
passed "the qualified form" 'kubectl get tenants.gentianos.io demo; kubectl wait clusters.gentianos.io/c'
passed "another group's resource" 'kubectl get deployments.apps -A; kubectl get pods -n x; kubectl get clusters.postgresql.cnpg.io'
passed "the CLI" 'kubectl gentian tenant create demo'
passed "apply names no resource" 'kubectl apply -f tenant.yaml'
passed "a comment quoting the wrong form" '# then `kubectl delete app` means applications.argoproj.io'

finish
