#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-log-forwarding.sh
# =============================================================================
# The log forwarder (docs/security/audit-events.md §4) and the alert rules on
# what it counts. The forwarder is the Cluster Composition's; this reads it
# from the render fixtures, which make test-unit-render holds to the
# Composition:
#
#   - a claim with no destination composes no forwarder and no credential;
#     one with a destination composes both, restarted when the token changes;
#   - a destination inside the cluster is trusted by the CA of the
#     certificate the platform had issued for it, and only such a one;
#   - streams names which sinks exist;
#   - the chart version the Composition writes out is versions.yaml's pin;
#   - with Docker, Vector's own test runner holds the transforms to it: an
#     audit line keeps its fields and routes to the audit stream; a credential
#     -- an Authorization field, a bearer, a JWT, a code in a query -- does
#     not leave the node; a text line routes to the operations stream;
#   - monitoring is one Application of the chart the claim names, and
#     nothing of a stack or of rules is the Composition's own.
#
# Without Docker the Vector tests are skipped and said to be; in CI the image
# is pulled.
# =============================================================================
# shellcheck disable=SC2016,SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "log forwarding: rendered where a destination is named, and nothing leaves a node that should not"
echo ""
for tool in helm python3; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "  ${YELLOW}skipped${NC}: ${tool} is not installed."; exit 0; }
done
SB="$(mktemp -d "${TMPDIR:-/tmp}/glf.XXXXXX")"
trap 'rm -rf "${SB}"' EXIT
FIXTURES=crossplane/tests/unit/render

# objects <expected.yaml> — what a render fixture composes, as JSON lines, one
# per object: the manifest of a provider-kubernetes Object, else the object.
objects() {
    python3 -c '
import sys, json, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d: continue
    m = d.get("spec", {}).get("forProvider", {}).get("manifest") if d.get("kind") == "Object" else None
    print(json.dumps(m or d))' "$1"
}
# shellcheck disable=SC2317,SC2329 # called from the strings check evaluates
has() { grep -q "\"kind\": \"$1\".*\"name\": \"$2\"" <<<"$3" || grep -q "\"name\": \"$2\".*\"kind\": \"$1\"" <<<"$3"; }

off="$(objects "${FIXTURES}/cluster-bootstrap/expected.yaml")"
check "no destination: no forwarder" '! has Application log-forwarding "${off}"'
check "no destination: no credential" '! has ExternalSecret log-destination "${off}"'

on="$(objects "${FIXTURES}/cluster-log-forwarding/expected.yaml")"
check "a destination: the forwarder" 'has Application log-forwarding "${on}"'
check "a destination: its credential" 'has ExternalSecret log-destination "${on}"'
check "the endpoint keeps its comma" 'grep -q "ingest?a=1,2" <<<"${on}"'
check "streams [audit]: an audit sink and no operations sink" \
    'grep -q destination_audit <<<"${on}" && ! grep -q destination_operations <<<"${on}"'
check "a new token restarts the forwarder" \
    'grep -q "\"secret.reloader.stakater.com/reload\": \"log-destination\"" <<<"${on}"'

check "an external destination: the forwarder trusts the public roots only" '! grep -q ca_file <<<"${on}"'
inside="$(objects "${FIXTURES}/cluster-log-forwarding-in-cluster/expected.yaml")"
check "a destination in the cluster: the forwarder trusts the certificate the platform had issued for it" \
    'grep -q "\"ca_file\": \"/etc/log-destination-ca/ca.crt\"" <<<"${inside}" && grep -q "\"secretName\": \"log-destination-tls\"" <<<"${inside}"'
check "its issuer signs the platform tenant's Service names, here from the person's own CA" \
    'has ClusterIssuer gentian-ca-platform-services "${inside}" && grep -q "\"secretName\": \"acme-ca\"" <<<"${inside}"'

pin="$(sed -n '/^logForwarding:/,/^$/s/^  chart: "\(.*\)"/\1/p' versions.yaml)"
repo="$(sed -n '/^logForwarding:/,/^$/s/^  repo: \(.*\)/\1/p' versions.yaml)"
check "the Composition's chart is versions.yaml's pin (${pin})" \
    'grep -q "targetRevision: \"${pin}\"" crossplane/compositions/cluster-default.yaml && grep -q "repoURL: ${repo}\$" crossplane/compositions/cluster-default.yaml'

# Monitoring is the same Composition's: one Application of the chart the
# claim names, told what the cluster is, and nothing without a chart named.
check "monitoring off: no chart" '! has Application monitoring-chart "${off}"'
monitoring="$(objects "${FIXTURES}/cluster-monitoring/expected.yaml")"
check "monitoring on, a chart named: its Application" 'has Application monitoring-chart "${monitoring}"'
check "monitoring: the chart, its repository and its version are the claim's" \
    'grep -q "\"repoURL\": \"ghcr.io/example/charts\"" <<<"${monitoring}" && grep -q "\"targetRevision\": \"1.2.3\"" <<<"${monitoring}"'
check "monitoring: the chart is told the cluster's domain and where alerts go" \
    'grep -q "\"kernelDomain\": \"platform.example.test\"" <<<"${monitoring}" && grep -q "hooks.example.org/alerts" <<<"${monitoring}"'
check "monitoring: the platform brings no stack and no rules of its own" \
    '! grep -q "kube-prometheus-stack\|additionalPrometheusRulesMap" <<<"${monitoring}"'

printf '%s\n%s\n' "${on}" "${monitoring}" > "${SB}/on.json"
python3 - "${SB}" <<'PY'
import json, sys, yaml
sb = sys.argv[1]
for line in open(f"{sb}/on.json"):
    d = json.loads(line)
    if d.get("kind") == "Application" and d["metadata"]["name"] == "log-forwarding":
        cfg = d["spec"]["source"]["helm"]["valuesObject"]["customConfig"]
        cfg["tests"] = [
            {"name": "audit line: fields kept, credentials gone, audit stream",
             "inputs": [{"insert_at": "parsed", "type": "log", "log_fields": {
                 "message": json.dumps({"msg": "audit", "audit": True, "source": "bouncer", "kind": "decision",
                                        "outcome": "refused", "subject": "2f2a", "object": "app:acme/x",
                                        "authorization": "Bearer sekrit-a",
                                        "detail": {"note": "Bearer sekrit-b", "jwt": "eyJhbGciOiJIUzI1.eyJzdWIiOiIxMjM0.c2VrcmV0LXNpZ25h"}}),
                 "kubernetes": {"pod_namespace": "kernel-edge", "pod_name": "b", "container_name": "c"}}}],
             "outputs": [{"extract_from": "streams.audit", "conditions": [{"type": "vrl", "source":
                 'assert!(.audit == true)\nassert!(.source == "bouncer")\nassert!(!exists(.authorization))\n'
                 'assert!(!contains(encode_json(.), "sekrit"))\nassert!(!contains(encode_json(.), "eyJhbGciOiJIUzI1"))\n'
                 'assert!(.cluster_namespace == "kernel-edge")'}]}]},
            {"name": "text line: a code in a query redacted, operations stream",
             "inputs": [{"insert_at": "parsed", "type": "log", "log_fields": {
                 "message": "GET /callback?code=sekrit-code&state=1 200",
                 "kubernetes": {"pod_namespace": "tenant-acme", "pod_name": "a", "container_name": "a"}}}],
             "outputs": [{"extract_from": "streams._unmatched", "conditions": [{"type": "vrl", "source":
                 'assert!(!contains(string!(.message), "sekrit-code"))'}]}]},
        ]
        yaml.safe_dump(cfg, open(f"{sb}/vector.yaml", "w"))
PY

docker_image() {
    local image="$1"
    command -v docker >/dev/null 2>&1 || return 1
    docker image inspect "${image}" >/dev/null 2>&1 && return 0
    [[ -n "${CI:-}" ]] && docker pull -q "${image}" >/dev/null 2>&1
}
vector_image="timberio/vector:$(helm show chart vector/vector --version "${pin}" 2>/dev/null | awk '/^appVersion:/{print $2}')"
if [[ "${vector_image}" != "timberio/vector:" ]] && docker_image "${vector_image}"; then
    mkdir -p "${SB}/secret" && printf x > "${SB}/secret/token"
    out="$(docker run --rm -v "${SB}/vector.yaml:/etc/vector/vector.yaml:ro" -v "${SB}/secret:/etc/log-destination:ro" \
        "${vector_image}" test /etc/vector/vector.yaml 2>&1)"
    check "Vector's own tests of the transforms pass" '[[ "${out}" != *failed* && "${out}" == *passed* ]]' "${out}"
else
    echo "  ${YELLOW}skipped${NC}: the Vector image is not here (helm repo add vector https://helm.vector.dev; docker pull ${vector_image})."
fi

finish
