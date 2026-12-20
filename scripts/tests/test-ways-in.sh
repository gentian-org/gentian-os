#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-ways-in.sh
# =============================================================================
# A kernel component that is told a public name of the cluster and nothing
# else is given the name in its pods' host table, at the address of the
# platform's own Service of the way in that answers it (#1894). Held here:
#
#   - the bootstrap chart gives the proxy before the API server, Headlamp and
#     the vault id.<kernelDomain> at waysIn.edge, and the vault's seal none;
#   - it hands waysIn.submission on to the ApplicationSets, whose wrapper
#     gives Keycloak submission.<kernelDomain> there;
#   - without an address, or without a kernel domain, no entry is rendered;
#   - the installer makes each way in's Service where it is missing, in the
#     namespace of the layout and at the port the way in is dialed at, leaves
#     one that exists alone, and leaves out a way in whose namespace is not
#     there yet;
#   - gentian_way_in_address prints the Service's address, or nothing.
#
# No cluster: the charts are rendered, and kubectl is a stand-in that answers
# from a directory of the objects that exist.
# =============================================================================
# The checks are strings the harness evaluates, so what they name is used there.
# shellcheck disable=SC2016,SC2034,SC2329

set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

SB="$(mktemp -d "${TMPDIR:-/tmp}/gwi.XXXXXX")"
trap 'rm -rf "${SB}"' EXIT
{ echo "namespaces:"; sed 's/^/  /' kernel/namespaces.yaml; } > "${SB}/namespaces.yaml"
{ echo "versions:"; sed 's/^/  /' versions.yaml; } > "${SB}/versions.yaml"

# bootstrap [helm arguments] -- the bootstrap chart, with the kernel realm's
# sign-in and the ApplicationSets on.
bootstrap() {
    helm template b kernel/bootstrap/chart \
        -f "${SB}/namespaces.yaml" -f "${SB}/versions.yaml" -f kernel/platforms.yaml \
        --set-string headlamp.oidc.enabled=true --set-string appsets.enabled=true \
        --set-string spec.certificates.dnsProvider=none "$@" 2>&1
}

# aliases <render> -- one line per component the chart installs: its name and
# its pods' host-table entries as JSON, null where it has none.
aliases() {
    python3 -c '
import json, sys, yaml
for doc in yaml.safe_load_all(sys.stdin):
    if not doc:
        continue
    kind, name = doc.get("kind"), doc["metadata"]["name"]
    if kind == "Deployment":
        print(name, json.dumps(doc["spec"]["template"]["spec"].get("hostAliases")))
    if kind != "Application":
        continue
    sources = doc["spec"].get("sources") or [doc["spec"]["source"]]
    values = {}
    for source in sources:
        values.update((source.get("helm") or {}).get("valuesObject") or {})
    if name == "openbao" or name == "openbao-transit":
        print(name, json.dumps((values.get("server") or {}).get("hostAliases")))
    if name == "headlamp":
        print(name, json.dumps(values.get("hostAliases")))
    if name == "gentian-appsets":
        print(name, json.dumps(values.get("submissionAddress")))
' <<<"$1"
}

# of <component> <aliases output> -- that component's line, without its name.
of() { awk -v n="$1" '$1 == n { sub(/^[^ ]+ /, ""); print }' <<<"$2"; }

echo ""
echo "the kernel's own components are given the issuer's name at the edge's address"
echo ""

WANT='[{"ip": "10.96.0.44", "hostnames": ["id.k.example"]}]'
render="$(bootstrap --set-string spec.kernelDomain=k.example --set-string waysIn.edge=10.96.0.44 --set-string waysIn.submission=10.96.0.45)"
got="$(aliases "${render}")"
for component in kube-oidc-proxy headlamp openbao; do
    check "${component} holds id.<kernelDomain> at waysIn.edge" \
        '[[ "$(of "${component}" "${got}")" == "${WANT}" ]]' "${got}"
done
check "the vault's seal is given none" '[[ "$(of openbao-transit "${got}")" == null ]]' "${got}"
check "the submission address is handed on to the ApplicationSets" \
    '[[ "$(of gentian-appsets "${got}")" == "\"10.96.0.45\"" ]]' "${got}"

render="$(bootstrap --set-string spec.kernelDomain=k.example)"
got="$(aliases "${render}")"
for component in kube-oidc-proxy headlamp openbao; do
    check "${component} without an address: no entry" '[[ "$(of "${component}" "${got}")" == null ]]' "${got}"
done
check "no hostAliases anywhere in that render" '! grep -q hostAliases <<<"${render}"' "$(grep -n hostAliases <<<"${render}")"
check "an empty submission address is handed on" '[[ "$(of gentian-appsets "${got}")" == "\"\"" ]]' "${got}"

render="$(bootstrap --set-string waysIn.edge=10.96.0.44)"
check "an address without a kernel domain: no entry" '! grep -q hostAliases <<<"${render}"' "$(grep -n hostAliases <<<"${render}")"

echo ""
echo "Keycloak is given the submission name at the submission address"
echo ""

# identity_values [helm arguments] -- the values the identity ApplicationSet
# hands Keycloak's release, as the wrapper writes them.
identity_values() {
    helm template a kernel/appsets -f "${SB}/namespaces.yaml" -f "${SB}/versions.yaml" "$@" 2>&1 |
        python3 -c '
import sys, yaml
for doc in yaml.safe_load_all(sys.stdin):
    if doc and doc["metadata"]["name"] == "gentian-identity":
        print(doc["spec"]["template"]["spec"]["source"]["helm"]["values"])
'
}

got="$(identity_values --set-string kernelDomain=k.example --set-string submissionAddress=10.96.0.45)"
check "the entry is Keycloak's hostAliases" \
    '[[ "$(jq -c ".keycloakx.hostAliases" <<<"${got}")" == "[{\"hostnames\":[\"submission.k.example\"],\"ip\":\"10.96.0.45\"}]" ]]' "${got}"
check "Argo CD's ApplicationSet templating finds nothing to evaluate in it" '[[ "${got}" != *"{{"* ]]' "${got}"
rendered="$(helm template gentian-idp-keycloak kernel/services/keycloak-idp/manifests -f <(printf '%s\n' "${got}") --set-string kernelDomain=k.example 2>&1 |
    python3 -c '
import json, sys, yaml
for doc in yaml.safe_load_all(sys.stdin):
    if doc and doc.get("kind") == "StatefulSet":
        print(json.dumps(doc["spec"]["template"]["spec"].get("hostAliases")))
')"
check "Keycloak's chart puts it in the pod's host table" \
    '[[ "${rendered}" == "[{\"hostnames\": [\"submission.k.example\"], \"ip\": \"10.96.0.45\"}]" ]]' "${rendered}"
got="$(identity_values --set-string kernelDomain=k.example)"
check "without an address: no values" '[[ "${got}" == "{}" ]]' "${got}"
got="$(identity_values --set-string submissionAddress=10.96.0.45)"
check "without a kernel domain: no values" '[[ "${got}" == "{}" ]]' "${got}"

echo ""
echo "the installer makes a way in's Service only where it is missing"
echo ""

# The stand-in keeps the cluster as files: ns/<namespace> for a namespace,
# svc/<namespace>/<name> for a Service, holding its address. A create writes
# the manifest it was handed to created/<namespace>/<name> and gives the
# Service an address; anything that would change an existing object is
# written to changed.
mkdir -p "${SB}/bin" "${SB}/cluster/ns" "${SB}/cluster/svc" "${SB}/cluster/created"
cat >"${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
C="${FAKE_CLUSTER:?}"
ns=""; args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do [[ "${args[i]}" == "-n" ]] && ns="${args[i+1]}"; done
case "$1 $2" in
    "get namespace") [[ -e "${C}/ns/$3" ]] ;;
    "get service")
        [[ -e "${C}/svc/${ns}/$3" ]] || exit 1
        [[ "$*" != *jsonpath* ]] || cat "${C}/svc/${ns}/$3" ;;
    "create -f")
        manifest="$(cat)"
        name="$(awk '$1 == "name:" { print $2; exit }' <<<"${manifest}")"
        ns="$(awk '$1 == "namespace:" { print $2; exit }' <<<"${manifest}")"
        [[ ! -e "${C}/svc/${ns}/${name}" ]] || { echo "${ns}/${name}" >> "${C}/changed"; exit 1; }
        mkdir -p "${C}/svc/${ns}" "${C}/created/${ns}"
        printf '%s\n' "${manifest}" > "${C}/created/${ns}/${name}"
        printf '10.96.1.%s' "$(( $(find "${C}/created" -type f | wc -l) ))" > "${C}/svc/${ns}/${name}" ;;
    *) echo "$*" >> "${C}/changed" ;;
esac
STUB
chmod +x "${SB}/bin/kubectl"

# run <snippet> -- the snippet with the namespace layout's functions loaded
# and the stand-in first on PATH. Prints what it printed, then rc=<n>.
run() {
    env -i HOME="${SB}" PATH="${SB}/bin:${PATH}" FAKE_CLUSTER="${SB}/cluster" \
        bash -c 'set -u; source scripts/lib/namespaces.sh
'"$1"'
echo "rc=$?"' 2>&1
}

EDGE_NS="$(awk '/function: edge$/ { print name } /- name:/ { name = $NF }' kernel/namespaces.yaml)"
MAIL_NS="$(awk '/function: mail$/ { print name } /- name:/ { name = $NF }' kernel/namespaces.yaml)"
created() { (cd "${SB}/cluster/created" && find . -type f | sort | tr '\n' ' '); }
# field <jq expression> -- read from the manifest the stand-in was last asked
# about (${manifest}).
field() {
    python3 -c 'import json, sys, yaml; print(json.dumps(yaml.safe_load(sys.stdin)))' <<<"${manifest}" | jq -rc "$1"
}

# A fresh cluster at A-01: the edge namespace is there, the mail namespace is
# the Cluster claim's and is not.
touch "${SB}/cluster/ns/${EDGE_NS}"
v="$(run gentian_ways_in_present)"
check "with a Service missing, the ways in are not present" '[[ "${v}" == "rc=1" ]]' "${v}"
v="$(run gentian_ways_in_ensure)"
check "the edge's and the inside Gateway's are made in the edge namespace" \
    '[[ "${v}" == "rc=0" && "$(created)" == "./${EDGE_NS}/in-edge ./${EDGE_NS}/in-inside " ]]' "${v} $(created)"
manifest="$(cat "${SB}/cluster/created/${EDGE_NS}/in-edge" 2>/dev/null)"
check "a ClusterIP Service with the way in's label and the platform's" \
    '[[ "$(field ".spec.type")" == ClusterIP && "$(field ".metadata.labels[\"gentianos.io/way-in\"]")" == edge && "$(field ".metadata.labels[\"app.kubernetes.io/managed-by\"]")" == gentian-os ]]' "${manifest}"
check "one port, 443, and no selector" \
    '[[ "$(field "[.spec.ports[].port]")" == "[443]" && "$(field ".spec.selector")" == null ]]' "${manifest}"
v="$(run gentian_ways_in_present)"
check "a way in whose namespace is not there yet is not waited for" '[[ "${v}" == "rc=0" ]]' "${v}"
v="$(run 'gentian_way_in_address edge')"
check "gentian_way_in_address prints the Service's address" '[[ "${v}" == "10.96.1.1"$'"'"'\n'"'"'"rc=0" ]]' "${v}"
v="$(run 'gentian_way_in_address submission')"
check "and nothing while there is no Service" '[[ "${v}" == "rc=0" ]]' "${v}"

# The claim has composed the mail namespace (C-01).
touch "${SB}/cluster/ns/${MAIL_NS}"
v="$(run 'gentian_way_in_ensure submission')"
manifest="$(cat "${SB}/cluster/created/${MAIL_NS}/in-submission" 2>/dev/null)"
check "the submission way in is made in the mail namespace, at 587" \
    '[[ "${v}" == "rc=0" && "$(field "[.spec.ports[].port]")" == "[587]" && "$(field ".metadata.labels[\"gentianos.io/way-in\"]")" == submission ]]' "${v} ${manifest}"

# A second run, with every Service in place -- the operator's selector and
# ports on them by now.
before="$(created)"
v="$(run gentian_ways_in_ensure)"
check "a Service that exists is left alone" \
    '[[ "${v}" == "rc=0" && "$(created)" == "${before}" && ! -e "${SB}/cluster/changed" ]]' "${v} $(cat "${SB}/cluster/changed" 2>/dev/null)"
v="$(run 'gentian_way_in_address edge')"
check "and keeps its address" '[[ "${v}" == "10.96.1.1"$'"'"'\n'"'"'"rc=0" ]]' "${v}"

finish
