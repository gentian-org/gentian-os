#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-edge-annotations.sh — A-05 sees the edge Service's annotations
# =============================================================================
# The edge's Service carries the annotations of its platform's entry in
# kernel/platforms.yaml and the claim's lbAnnotations, through the edge's
# EnvoyProxy. A-05 applies the chart only when its check() says there is work
# to do, so a new annotation in an entry reaches a cluster installed before it
# only if the check sees the EnvoyProxy lacks it (#2003).
#
# Held here:
#   - an EnvoyProxy with what the chart renders is current, on a LoadBalancer
#     and on a ClusterIP;
#   - one missing an annotation of its entry, with another value, with one the
#     chart no longer renders, or missing entirely, is not current;
#   - the claim's lbAnnotations are asked for too;
#   - A-05's check() asks.
#
# The chart is rendered with helm; kubectl is a stand-in. No cluster.
# =============================================================================
# shellcheck disable=SC2016,SC2034 # check evaluates its condition later; the settings are read by the functions under test
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"
# shellcheck source=scripts/lib/yq.sh
source scripts/lib/yq.sh

echo ""
echo "A-05: the edge Service's annotations are the chart's"
echo ""

SCRIPT_DIR="$(pwd)"
GENTIAN_GATEWAY_CONTROLLER_NAME=gentianos.io/gateway-controller
# shellcheck disable=SC2317,SC2329 # called by the functions under test
ns_kernel() { echo "kernel-$1"; }
# shellcheck disable=SC2317,SC2329
error() { printf 'error: %s\n' "$*" >&2; }
# shellcheck disable=SC2317,SC2329
warn() { printf 'warn: %s\n' "$*" >&2; }
# shellcheck disable=SC2317,SC2329
gentian_gateway_size_args() {
    local fleet
    for fleet in edge inside outgoing; do
        printf '%s\n' --set-string "envoy.resources.${fleet}.requests.cpu=100m" \
            --set-string "envoy.resources.${fleet}.requests.memory=128Mi"
    done
}
# shellcheck disable=SC2317,SC2329
gentian_dns_provider() { echo cloudflare; }
# shellcheck disable=SC2317,SC2329
gentian_platforms_values() { echo kernel/platforms.yaml; }
for fn in gentian_set_args_from_pairs _detect_platform edge_envoyproxy_manifest edge_annotations_current; do
    eval "$(sed -n "/^${fn}() {/,/^}/p" scripts/lib/certs.sh)"
    if ! declare -F "${fn}" >/dev/null; then
        bad "${fn} is not in scripts/lib/certs.sh"
        finish
    fi
done

# The stand-in: the cluster's edge EnvoyProxy has the annotations in HAVE (a
# JSON object), or there is none when HAVE is empty. Nodes say PROVIDER_ID.
HAVE=""
PROVIDER_ID="openstack:///abc"
# shellcheck disable=SC2317,SC2329
kubectl() {
    case "$1 $2" in
        "get nodes") printf '%s' "${PROVIDER_ID}" ;;
        "get envoyproxy")
            [[ "$3 $5" == "gentian-edge kernel-edge" && -n "${HAVE}" ]] || return 1
            jq -n --argjson a "${HAVE}" '{spec: {provider: {kubernetes: {envoyService: {annotations: $a}}}}}' ;;
        *) return 1 ;;
    esac
}

# rendered — the annotations the chart gives the edge's Service, as JSON.
rendered() {
    local out
    out="$(mktemp)"
    edge_envoyproxy_manifest >"${out}" 2>/dev/null
    yq_json "${out}" | jq -c 'select(.kind == "EnvoyProxy" and .metadata.name == "gentian-edge")
        | .spec.provider.kubernetes.envoyService.annotations // {}'
    rm -f "${out}"
}

NETWORK_MODE=static-ip
NODE_IP=192.0.2.1
unset PLATFORM
want="$(rendered)"
check "the openstack entry gives the edge's Service the PROXY annotation" \
    '[[ "$(jq -r ".\"loadbalancer.openstack.org/proxy-protocol\"" <<<"${want}")" == true ]]' "${want}"

HAVE="${want}"
check "the chart's annotations are current" 'edge_annotations_current'
HAVE="$(jq -c 'del(."loadbalancer.openstack.org/proxy-protocol")' <<<"${want}")"
check "one missing an annotation of its entry is not current" '! edge_annotations_current'
HAVE="$(jq -c '."loadbalancer.openstack.org/proxy-protocol" = "false"' <<<"${want}")"
check "one with another value is not current" '! edge_annotations_current'
HAVE="$(jq -c '."example.org/left-behind" = "x"' <<<"${want}")"
check "one with an annotation the chart no longer renders is not current" '! edge_annotations_current'
HAVE=""
check "no edge EnvoyProxy is not current" '! edge_annotations_current'

PLATFORM=openstack
HAVE="${want}"
check "a claim that names the platform asks for the same" 'edge_annotations_current'
unset PLATFORM

LB_ANNOTATIONS="example.org/from-claim=yes"
check "the claim's lbAnnotations are asked for" '! edge_annotations_current'
HAVE="$(rendered)"
check "and with them it is current" \
    '[[ "$(jq -r ".\"example.org/from-claim\"" <<<"${HAVE}")" == yes ]] && edge_annotations_current' "${HAVE}"
unset LB_ANNOTATIONS

NETWORK_MODE=tunnel
HAVE="$(rendered)"
check "a ClusterIP edge has no annotations, and is current without them" \
    '[[ "${HAVE}" == "{}" ]] && edge_annotations_current' "${HAVE}"
HAVE="${want}"
check "a ClusterIP edge with a load balancer's annotations is not current" '! edge_annotations_current'

got="$(sed -n '/^check() {/,/^}/p' scripts/steps/A-05-envoy-gateway.sh | grep -c 'edge_annotations_current &&')"
check "A-05's check() asks" '[[ "${got}" == "1" ]]' "${got}"

finish
