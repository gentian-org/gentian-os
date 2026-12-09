#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-edge-spread.sh — A-05 sees the edge proxies' spread
# =============================================================================
# The edge's two proxies never share a node: the chart gives the edge's
# EnvoyProxy a spread rule that is DoNotSchedule and counts only the nodes a
# proxy may run on (nodeTaintsPolicy: Honor). A-05 applies the chart only
# when its check() says there is work to do, so the check has to see an
# EnvoyProxy that carries another rule.
#
# Held here:
#   - what the chart renders for the edge is what edge_spread_current accepts,
#     with either kind of Service;
#   - an EnvoyProxy with the preference only, with the rule but every node
#     counted, or without a rule, is not current, and neither is a missing one;
#   - the edge's EnvoyProxy alone is asked: the chart gives the inside and
#     outgoing fleets a preference;
#   - A-05's check() asks.
#
# The chart is rendered with helm; kubectl is a stand-in. No cluster.
# =============================================================================
# shellcheck disable=SC2016 # check evaluates its condition later
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "A-05: the edge proxies' spread is the chart's"
echo ""

# shellcheck disable=SC2317,SC2329 # called by the function under test
ns_kernel() { echo "kernel-$1"; }
eval "$(sed -n '/^edge_spread_current() {/,/^}/p' scripts/lib/certs.sh)"
if ! declare -F edge_spread_current >/dev/null; then
    bad "edge_spread_current is not in scripts/lib/certs.sh"
    finish
fi

# rendered_spread <EnvoyProxy> <Service type> -- the spread rules the chart
# gives a fleet, as the jsonpath of edge_spread_current prints them.
rendered_spread() {
    helm template gentian-edge kernel/manifests/gateway/chart \
        -f kernel/platforms.yaml \
        --set namespace=kernel-edge \
        --set-string "envoy.serviceType=$2" 2>/dev/null |
        python3 -c '
import sys, yaml
for doc in yaml.safe_load_all(sys.stdin):
    if doc and doc.get("kind") == "EnvoyProxy" and doc["metadata"]["name"] == sys.argv[1]:
        pod = doc["spec"]["provider"]["kubernetes"]["envoyDeployment"].get("pod") or {}
        print("".join("%s>%s " % (c.get("whenUnsatisfiable", ""), c.get("nodeTaintsPolicy", ""))
                      for c in pod.get("topologySpreadConstraints") or []), end="")
' "$1"
}

# The stand-in: the EnvoyProxy named in PROXIES answers with SPREAD, and what
# was asked for is kept in a file, because the question is put in a command
# substitution.
ASKED="$(mktemp)"
trap 'rm -f "${ASKED}"' EXIT
PROXIES="gentian-edge gentian-inside gentian-outgoing"
SPREAD=""
# shellcheck disable=SC2317,SC2329 # called by the function under test
kubectl() {
    [[ "$1 $2" == "get envoyproxy" ]] || return 1
    echo "$3 $5" >> "${ASKED}"
    [[ " ${PROXIES} " == *" $3 "* ]] || return 1
    printf '%s' "${SPREAD}"
}

for service in LoadBalancer ClusterIP; do
    SPREAD="$(rendered_spread gentian-edge "${service}")"
    check "the chart's edge EnvoyProxy (${service}) is current" \
        '[[ -n "${SPREAD}" ]] && edge_spread_current' "${SPREAD}"
done
check "the namespace asked is the edge's, and the EnvoyProxy the edge's alone" \
    '[[ "$(sort -u "${ASKED}")" == "gentian-edge kernel-edge" ]]' "$(cat "${ASKED}")"

SPREAD="ScheduleAnyway> "
check "a preference only is not current" '! edge_spread_current'
SPREAD="DoNotSchedule> "
check "the rule with every node counted is not current" '! edge_spread_current'
SPREAD="DoNotSchedule>Ignore "
check "the rule with tainted nodes counted is not current" '! edge_spread_current'
SPREAD=""
check "no rule is not current" '! edge_spread_current'
SPREAD="DoNotSchedule>Honor "
PROXIES="gentian-inside gentian-outgoing"
check "no edge EnvoyProxy is not current" '! edge_spread_current'

for fleet in gentian-inside gentian-outgoing; do
    got="$(rendered_spread "${fleet}" LoadBalancer)"
    check "the chart gives ${fleet} a preference, which the check does not ask for" \
        '[[ "${got}" == "ScheduleAnyway> " ]]' "${got}"
done

got="$(sed -n '/^check() {/,/^}/p' scripts/steps/A-05-envoy-gateway.sh | grep -c 'edge_spread_current &&')"
check "A-05's check() asks" '[[ "${got}" == "1" ]]' "${got}"

finish
