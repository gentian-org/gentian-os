#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-dns-provider-infomaniak.sh
# =============================================================================
# A zone at Infomaniak (certificates.dnsProvider: infomaniak). Neither
# cert-manager nor external-dns has Infomaniak built in, so the provider's
# entry in kernel/platforms.yaml brings a webhook for each, and one API token
# serves both. Held here, with no cluster and no network:
#
#   - the issuer's solver names Infomaniak's cert-manager webhook and the
#     token the way that webhook reads it;
#   - step A-09 installs that webhook, pinned, before the issuers, and only
#     where the provider has one;
#   - external-dns runs the webhook provider as a container of its pod, its
#     image named by tag and digest, with the token and the zones it may look
#     at, and is itself handed no credential;
#   - the token is asked for at install and checked scope by scope against a
#     stand-in for the API;
#   - a provider the table does not carry is refused, not installed.
# =============================================================================
# Checks are strings handed to eval; child shells expand their own variables.
# shellcheck disable=SC2016,SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"
# shellcheck source=scripts/lib/yq.sh
source scripts/lib/yq.sh

for tool in helm yq jq; do
    command -v "${tool}" >/dev/null || { echo "${tool} required"; exit 1; }
done

echo ""
echo "DNS provider infomaniak: a webhook for the solver, a webhook for the names, one token"
echo ""

SB="$(mktemp -d)"
trap 'rm -rf "${SB}"' EXIT
mkdir -p "${SB}/home" "${SB}/bin"
{ echo "namespaces:"; sed 's/^/  /' kernel/namespaces.yaml; } > "${SB}/ns.yaml"

# --- the charts ---------------------------------------------------------------
helm template gentian-cert-manager kernel/manifests/cert-manager/chart -f kernel/platforms.yaml \
    --set-string kernelDomain=k.example.org --set-string dnsProvider=infomaniak > "${SB}/issuers.yaml" 2>&1
solver="$(yq_json "${SB}/issuers.yaml" | jq -c 'select(.kind == "ClusterIssuer") | .spec.acme.solvers[]?.dns01.webhook | select(. != null)' | head -1)"
check "the DNS-01 issuer names Infomaniak's webhook by its own group and solver" \
    '[[ "$(jq -r "[.groupName, .solverName] | join(\" \")" <<<"${solver}")" == "acme.infomaniak.com infomaniak" ]]' "${solver}"
check "and the token as that webhook reads it (apiTokenSecretRef)" \
    '[[ "$(jq -r ".config.apiTokenSecretRef | [.name, .key] | join(\" \")" <<<"${solver}")" == "infomaniak-dns-credentials api-token" ]]' "${solver}"

boot() {
    helm template boot kernel/bootstrap/chart -f "${SB}/ns.yaml" -f kernel/platforms.yaml \
        --set-string spec.kernelDomain=k.example.org --set-string cluster=c \
        --set-string versions.headlamp.chart=0.0.0 --set-string versions.headlamp.repo=https://example.invalid \
        -s templates/external-dns.yaml "$@" 2>&1
}
boot --set-string spec.certificates.dnsProvider=infomaniak --set 'spec.certificates.dnsZones={tenant.example}' > "${SB}/boot.yaml"
yq_json "${SB}/boot.yaml" | jq -r 'select(.kind == "Application" and .metadata.name == "external-dns") | .spec.sources[] | select(.helm.values != null) | .helm.values' > "${SB}/values.yaml"
values="$(yq_json "${SB}/values.yaml")"
v() { jq -c "$1" <<<"${values}" 2>/dev/null; }

check "external-dns reaches Infomaniak through its webhook provider" \
    '[[ "$(v .provider.name)" == "\"webhook\"" && "$(v .provider.webhook.image.repository)" == *"external-dns-webhook-infomaniak\"" ]]' "${values}"
check "the webhook's image is named by tag and digest" \
    '[[ "$(v .provider.webhook.image.tag)" =~ ^\"v[0-9.]+@sha256:[0-9a-f]{64}\"$ ]]' "$(v .provider.webhook.image)"
check "the token reaches the webhook under the variable it reads, from the provider's Secret" \
    '[[ "$(v ".provider.webhook.env[] | select(.name == \"INFOMANIAK_API_TOKEN\") | .valueFrom.secretKeyRef | [.name, .key] | join(\" \")")" == "\"infomaniak-dns-credentials api-token\"" ]]' \
    "$(v .provider.webhook.env)"
check "the webhook is told the zones external-dns may write, and no others" \
    '[[ "$(v ".provider.webhook.env[] | select(.name == \"DOMAIN_FILTER\") | .value")" == "\"k.example.org,example.org,tenant.example\"" && "$(v ".domainFilters | join(\",\")")" == "\"k.example.org,example.org,tenant.example\"" ]]' \
    "$(v .provider.webhook.env)"
check "its container runs unprivileged on a read-only root" \
    '[[ "$(v ".provider.webhook.securityContext | [.runAsNonRoot, .readOnlyRootFilesystem, .allowPrivilegeEscalation] | join(\" \")")" == "\"true true false\"" ]]' \
    "$(v .provider.webhook.securityContext)"
check "external-dns itself is handed no credential" '[[ "$(v .env)" == "null" ]]' "$(v .env)"
check "records are published with the TTL Infomaniak accepts" \
    '[[ "$(v ".extraArgs | join(\" \")")" == *"--min-ttl=60s"* ]]' "$(v .extraArgs)"
check "nothing but the token is asked for: the provider requires no params" \
    '[[ "$(yq_json kernel/platforms.yaml | jq -r ".dnsProviders.infomaniak.requiredParams | length")" == "0" ]]'
check "cloudflare gets no webhook container" \
    '! boot --set-string spec.certificates.dnsProvider=cloudflare | grep -q "webhook:"'
out="$(boot --set-string spec.certificates.dnsProvider=route53)"
check "a provider the table does not carry stops the render, by name" \
    '[[ "${out}" == *"unknown dnsProvider \"route53\""* ]]' "${out}"

# --- the installer ------------------------------------------------------------
# kubectl and helm stand in for the cluster: helm records what it was asked to
# install; nothing is deployed yet.
cat > "${SB}/bin/helm" <<'STUB'
#!/usr/bin/env bash
case "$1" in
    list)    echo '[]' ;;
    upgrade) printf '%s\n' "$*" >> "${STATE}/helm" ;;
esac
exit 0
STUB
cat > "${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB
chmod +x "${SB}/bin/helm" "${SB}/bin/kubectl"

run() { # [VAR=value ...] -- <script>
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    env -i HOME="${SB}/home" PATH="${PATH}" SCRIPT_DIR="${REPO}" STATE="${SB}" KERNEL_DOMAIN=k.example.org \
        ${envs[@]+"${envs[@]}"} \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; '"$1" 2>&1
}
step='source scripts/steps/A-09-cluster-issuers.sh; '

check "the solver webhook's release and pin are read from the provider's entry" \
    '[[ "$(run DNS_PROVIDER=infomaniak -- "echo \"\$(gentian_dns_solver_webhook release) \$(gentian_dns_solver_webhook pin)\"")" == "infomaniak-webhook infomaniak-dns-webhook" ]]'
check "a provider cert-manager has built in has none" \
    '[[ "$(run DNS_PROVIDER=cloudflare -- "echo \"[\$(gentian_dns_solver_webhook release)]\"")" == "[]" ]]'
check "A-09 wants it under acme-dns01 on infomaniak" \
    '[[ "$(run DNS_PROVIDER=infomaniak CERT_ISSUER_MODE=acme-dns01 -- "${step}"'"'"'_v5_solver_webhook_wanted; echo "rc=$?"'"'"')" == "rc=0" ]]'
check "and not on cloudflare, nor under HTTP-01" \
    '[[ "$(run DNS_PROVIDER=cloudflare CERT_ISSUER_MODE=acme-dns01 -- "${step}"'"'"'_v5_solver_webhook_wanted; echo "rc=$?"'"'"')" == "rc=1" &&
        "$(run DNS_PROVIDER=none CERT_ISSUER_MODE=acme-http01 -- "${step}"'"'"'_v5_solver_webhook_wanted; echo "rc=$?"'"'"')" == "rc=1" ]]'

rm -f "${SB}/helm"
run PATH="${SB}/bin:${PATH}" DNS_PROVIDER=infomaniak CERT_ISSUER_MODE=acme-dns01 -- \
    "${step}"'gentian_cert_manager_namespace() { ns_kernel edge; }; _v5_apply_solver_webhook' >"${SB}/apply.log" 2>&1
asked="$(cat "${SB}/helm" 2>/dev/null || true)"
edge="$(run -- 'ns_kernel edge')"
chart="$(run -- 'gentian_pin infomaniak-dns-webhook chart')"
check "A-09 installs Infomaniak's chart at its pinned version, in the edge namespace" \
    '[[ "${asked}" == *"upgrade --install infomaniak-webhook --namespace ${edge} --version ${chart} "*"oci://ghcr.io/infomaniak/cert-manager-webhook-infomaniak/infomaniak-webhook"* ]]' \
    "${asked}$(cat "${SB}/apply.log")"
check "with its image by tag and digest" \
    '[[ "${asked}" =~ image\.tag=[0-9.]+@sha256:[0-9a-f]{64} ]]' "${asked}"
check "for cert-manager's account there, the group the issuer names, and the one Secret it may read" \
    '[[ "${asked}" == *"groupName=acme.infomaniak.com"* && "${asked}" == *"certManager.namespace=${edge}"* && "${asked}" == *"secretsNames[0]=infomaniak-dns-credentials"* ]]' \
    "${asked}"

# --- the token ----------------------------------------------------------------
check "the token is collected at install, where the wildcard needs it" \
    '[[ "$(run DNS_PROVIDER=infomaniak -- "catalogue_names bootstrap | grep -c \"^acme-dns-infomaniak\$\"")" == "1" ]]'

# curl plays the API: example.org is the account's zone. DENY names the scope
# the token lacks (dns:read, domain:read or dns:write), TOKEN=bad a token the
# API does not know. The token is read from the header file curl is handed, as
# the real API reads it: a header that never reaches curl is a 401. Every call
# is recorded.
cat > "${SB}/bin/curl" <<'STUB'
#!/usr/bin/env bash
method=GET; url=""; auth=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -X) method="$2"; shift ;;
        -H) [[ "$2" == @* ]] && auth="$(cat "${2#@}" 2>/dev/null)"; shift ;;
        -w|--max-time|--data) shift ;;
        http*) url="$1" ;;
    esac
    shift
done
path="${url#https://api.infomaniak.com}"
echo "${method} ${path}" >> "${STATE}/calls"
scope() { printf '{"result":"error","error":{"code":"all_scopes","description":"This method require this specific scope: \\"%s\\""}}\n403' "$1"; exit 0; }
[[ "${auth}" == "Authorization: Bearer tok" ]] || { printf '{"result":"error","error":{"code":"not_authorized"}}\n401'; exit 0; }
[[ "${TOKEN:-}" == bad ]] && { printf '{"result":"error","error":{"code":"not_authorized"}}\n401'; exit 0; }
case "${method} ${path}" in
    "GET /2/zones/example.org/exists") [[ "${DENY:-}" == dns:read ]] && scope dns:read
        printf '{"result":"success","data":true}\n200' ;;
    "GET /2/zones/"*"/exists")         [[ "${DENY:-}" == dns:read ]] && scope dns:read
        printf '{"result":"error","error":{"code":"object_not_found","description":"Object not found"}}\n404' ;;
    "GET /2/domains/domains")          [[ "${DENY:-}" == domain:read ]] && scope domain:read
        printf '{"result":"success","data":[{"name":"example.org"}]}\n200' ;;
    "POST /2/zones/example.org/records") [[ "${DENY:-}" == dns:write ]] && scope dns:write
        printf '{"result":"success","data":{"id":4711}}\n200' ;;
    "DELETE /2/zones/example.org/records/4711") printf '{"result":"success","data":true}\n200' ;;
    *) printf '{"result":"error","error":{"code":"unexpected"}}\n500' ;;
esac
STUB
chmod +x "${SB}/bin/curl"
probe() { # [VAR=value ...] — the validator's output, its status and the calls made
    : > "${SB}/calls"
    run PATH="${SB}/bin:${PATH}" "$@" -- 'validate_infomaniak_dns k.example.org tok; echo "rc=$?"' | sed 's/\x1b\[[0-9;]*m//g'
    echo "calls=$(tr '\n' ',' < "${SB}/calls")"
}
out="$(probe)"
check "a token with all three scopes passes: the zone is found up the labels, the domains listed, a record written and removed" \
    '[[ "${out}" == *"rc=0"* && "${out}" == *"Infomaniak zone for k.example.org: example.org"* &&
        "${out}" == *"calls=GET /2/zones/k.example.org/exists,GET /2/zones/example.org/exists,GET /2/domains/domains,POST /2/zones/example.org/records,DELETE /2/zones/example.org/records/4711,"* ]]' "${out}"
out="$(probe TOKEN=bad)"
check "a token the API does not know is rejected, once" \
    '[[ "${out}" == *"token rejected (HTTP 401)"* && "${out}" == *"rc=1"* && "${out}" == *"calls=GET /2/zones/k.example.org/exists," ]]' "${out}"
out="$(probe DENY=dns:read)"
check "without dns:read: the API's refusal is shown, not \"no such zone\"" \
    '[[ "${out}" == *"cannot read DNS zones"* && "${out}" == *"dns:read"* && "${out}" == *"rc=1"* && "${out}" != *"no Infomaniak DNS zone"* ]]' "${out}"
out="$(probe DENY=domain:read)"
check "without domain:read: named, with what it is for" \
    '[[ "${out}" == *"cannot list the account'"'"'s domains"* && "${out}" == *"domain:read"* && "${out}" == *"rc=1"* ]]' "${out}"
out="$(probe DENY=dns:write)"
check "without dns:write: a token that only reads does not pass" \
    '[[ "${out}" == *"cannot write DNS records in example.org"* && "${out}" == *"rc=1"* ]]' "${out}"
: > "${SB}/calls"
out="$(run PATH="${SB}/bin:${PATH}" -- 'validate_infomaniak_dns k.elsewhere.test tok; echo "rc=$?"' | sed 's/\x1b\[[0-9;]*m//g')"
check "a zone of another account: said so, and the public suffix is never asked about" \
    '[[ "${out}" == *"no Infomaniak DNS zone found for k.elsewhere.test"* && "${out}" == *"rc=1"* && "$(tr "\n" "," < "${SB}/calls")" == "GET /2/zones/k.elsewhere.test/exists,GET /2/zones/elsewhere.test/exists," ]]' \
    "${out}$(cat "${SB}/calls")"
out="$(run PATH="${SB}/bin:${PATH}" DNS_PROVIDER=infomaniak GENTIAN_DNS_API_TOKEN=tok DENY=dns:write -- \
    '_validate_requirement acme-dns-infomaniak >/dev/null 2>&1; echo "rc=$?"')"
check "the install's own check of the requirement runs it" '[[ "${out}" == "rc=1" ]]' "${out}"

finish
