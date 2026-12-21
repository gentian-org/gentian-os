#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-bootstrap-reads-claim.sh
# =============================================================================
# The bootstrap chart (kernel/bootstrap/chart) reads the cluster's settings
# from the Cluster claim: clusters/<cluster>/kernel/claims/cluster.yaml is
# passed as a values file as it is, and the chart reads its spec. Rendered
# with helm and no cluster:
#
#   - the claim file alone decides what the Applications are given;
#   - a field the claim leaves out has the default the Cluster XRD gives it;
#   - what the installer names on the command line (B-01, spec.<field> as
#     strings) renders the same as the file;
#   - no template reads a claim setting from anywhere but the claim.
# =============================================================================
# Every check is a string handed to eval, so what it names is expanded there,
# and the functions it calls are called there.
# shellcheck disable=SC2016,SC2329
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "bootstrap chart: the cluster's settings come from the Cluster claim"
echo ""

SB="$(mktemp -d)"
trap 'rm -rf "${SB}"' EXIT

# render [helm arguments] -- the chart with everything on, and nothing of the
# claim's named: that is what each call adds.
render() {
    helm template boot kernel/bootstrap/chart \
        -f kernel/platforms.yaml \
        --set-string appsets.enabled=true --set-string operator.enabled=true \
        --set-string operator.tag=develop-abc1234 --set-string cluster=c "$@" 2> >(grep -v 'found symbolic link in path')
}

cat > "${SB}/claim.yaml" <<'CLAIM'
apiVersion: gentianos.io/v1alpha1
kind: Cluster
metadata:
  name: c
  namespace: kernel-provisioning
spec:
  kernelDomain: k.example
  networkMode: static-ip
  tenancyMode: single
  storageClass: fast
  certificates:
    acmeEnv: staging
    dnsProvider: rfc2136
    dnsParams:
      nameserver: 192.0.2.10
      zone: example.org
      tsigKeyName: gentian-key
    dnsZones:
    - tenant.example
    dnsRecords:
    - docs.tenant.example CNAME pages.example.net
  monitoring:
    chart:
      repository: https://charts.example.net
  llm:
    enabled: true
  mail:
    serviceMode: internal
    host: smtp.example.net
    egressHost: out.example.net
    listeners:
      submission: false
  identity:
    kernelRealm: people
  networkPolicies:
    kernel: false
    stores: false
  usageStatistics:
    enabled: false
    url: https://reports.example.net/r
CLAIM

out="$(render -f "${SB}/claim.yaml")"
has() { grep -qE -- "$1" <<<"${out}"; }
check "the claim file alone renders the chart" '! grep -q "^Error" <<<"${out}"' "${out}"
check "kernelDomain reaches the kernel services and the ApplicationSets" \
    'has "^  KERNEL_DOMAIN: \"k.example\"$" && has "^        kernelDomain: \"k.example\"$"'
check "networkMode reaches the operator and external-dns" \
    'has "^        networkMode: \"static-ip\"$" && has "^          - gateway-httproute$"'
check "tenancyMode reaches the kernel services" 'has "^  TENANCY_MODE: \"single\"$"'
check "storageClass reaches the vault, the database and the ApplicationSets" \
    '[[ "$(grep -cE "^        value: \"fast\"$" <<<"${out}")" == 3 ]] && has "^        storageClass: \"fast\"$"'
check "certificates.acmeEnv decides the staging switch and the tenants'"' issuer' \
    'has "^  ACME_STAGING: \"true\"$" && has "tenantDNS01ClusterIssuer: \"letsencrypt-staging-dns01-rfc2136\""'
check "certificates.dnsProvider and its dnsParams reach external-dns" \
    'has "--rfc2136-host=192.0.2.10" && has "--rfc2136-zone=example.org" && has "--rfc2136-tsig-keyname=gentian-key"'
check "certificates.dnsZones are zones external-dns may write" 'has "--rfc2136-zone=tenant.example"'
check "certificates.dnsRecords reach the records Application" 'has "\"name\":\"docs\\.tenant\\.example\""'
check "monitoring.chart.repository is a source the project admits" 'has "^  - \"https://charts.example.net\"$"'
check "llm.enabled reaches the ApplicationSets" 'has "^        llmEnabled: \"true\"$"'
check "mail.serviceMode reaches them, and the mailboxes follow it" \
    'has "^        mailServiceMode: \"internal\"$" && has "^        mailMailboxes: \"hosted\"$"'
check "mail.host and mail.egressHost reach their readers" \
    'has "^  SMTP_HOST: \"smtp.example.net\"$" && has "^        egressHost: \"out.example.net\"$"'
check "a listener the claim switches off is off, and one it does not name is not stated" \
    'has "^        mailSubmission: \"false\"$" && has "^        mailImaps: \"\"$"'
check "identity.kernelRealm reaches the ApplicationSets, and the issuer the cluster view signs in at" \
    'has "^        kernelRealm: \"people\"$" &&
     render -f "${SB}/claim.yaml" --set-string headlamp.oidc.enabled=true | grep -q "https://id.k.example/auth/realms/people"'
check "networkPolicies.kernel reaches the operator" 'has "^        kernelNetworkPolicies: \"false\"$"'
check "networkPolicies.stores reaches the operator, the ApplicationSets and the kernel database" \
    '[[ "$(grep -c "^        storeNetworkPolicies: \"false\"$" <<<"${out}")" == "2" ]] &&
     grep -A1 "name: networkPolicy.enabled$" <<<"${out}" | grep -q "value: \"false\"$"'
check "usageStatistics.enabled and its url reach the operator" \
    'grep -A2 "^        usageStatistics:$" <<<"${out}" | tr "\n" " " | grep -q "enabled: false  *url: \"https://reports.example.net/r\""'

# A claim that states only what it must.
printf 'spec:\n  kernelDomain: k.example\n' > "${SB}/bare.yaml"
out="$(render -f "${SB}/bare.yaml")"
default_of() { python3 - "$1" <<'PY'
import sys, yaml
node = yaml.safe_load(open("crossplane/xrds/cluster.yaml"))["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]
for part in sys.argv[1].split("."):
    node = node["properties"][part]
print(node["default"])
PY
}
check "a claim that leaves networkMode out has the XRD's default" \
    'has "^        networkMode: \"$(default_of networkMode)\"$"'
check "and tenancyMode's" 'has "^  TENANCY_MODE: \"$(default_of tenancyMode)\"$"'
check "and mail.serviceMode's, with the mailboxes that follow it" \
    'has "^        mailServiceMode: \"$(default_of mail.serviceMode)\"$" && has "^        mailMailboxes: \"none\"$"'
check "and certificates.acmeEnv's and dnsProvider's" \
    '[[ "$(default_of certificates.acmeEnv)" == production ]] && has "^  ACME_STAGING: \"false\"$" &&
     has "tenantDNS01ClusterIssuer: \"letsencrypt-dns01-$(default_of certificates.dnsProvider)\""'
check "and llm.enabled's" 'has "^        llmEnabled: \"$(default_of llm.enabled | tr A-Z a-z)\"$"'
check "and identity.kernelRealm's" 'has "^        kernelRealm: \"$(default_of identity.kernelRealm)\"$"'
check "and both of networkPolicies': on" \
    '[[ "$(default_of networkPolicies.kernel) $(default_of networkPolicies.stores)" == "True True" ]] &&
     has "^        kernelNetworkPolicies: \"true\"$" && [[ "$(grep -c "^        storeNetworkPolicies: \"true\"$" <<<"${out}")" == "2" ]]'
check "and usageStatistics.enabled's: on, at the address this release names" \
    '[[ "$(default_of usageStatistics.enabled)" == "True" ]] &&
     grep -A2 "^        usageStatistics:$" <<<"${out}" | tr "\n" " " | grep -q "enabled: true  *url: \"https://statistics.aluvian.io/api/v1/usage-statistics\""'
check "the defaults the chart holds are the XRD's (make gen-cluster-setting-defaults)" \
    'python3 scripts/gen/gen-cluster-setting-defaults.py --check >/dev/null 2>&1'

# The installer names the same settings as strings on the command line.
from_file="$(render -f "${SB}/claim.yaml")"
from_flags="$(render \
    --set-string spec.kernelDomain=k.example --set-string spec.networkMode=static-ip \
    --set-string spec.tenancyMode=single --set-string spec.storageClass=fast \
    --set-string spec.certificates.acmeEnv=staging --set-string spec.certificates.dnsProvider=rfc2136 \
    --set-string spec.certificates.dnsParams.nameserver=192.0.2.10 \
    --set-string spec.certificates.dnsParams.zone=example.org \
    --set-string spec.certificates.dnsParams.tsigKeyName=gentian-key \
    --set-string 'spec.certificates.dnsZones[0]=tenant.example' \
    --set-string 'spec.certificates.dnsRecords[0]=docs.tenant.example CNAME pages.example.net' \
    --set-string spec.monitoring.chart.repository=https://charts.example.net \
    --set-string spec.llm.enabled=true --set-string spec.mail.serviceMode=internal \
    --set-string spec.mail.mailboxes= --set-string spec.mail.host=smtp.example.net \
    --set-string spec.mail.egressHost=out.example.net \
    --set-string spec.mail.listeners.submission=false --set-string spec.mail.listeners.imaps= \
    --set-string spec.identity.kernelRealm=people \
    --set-string spec.networkPolicies.kernel=false --set-string spec.networkPolicies.stores=false \
    --set-string spec.usageStatistics.enabled=false \
    --set-string spec.usageStatistics.url=https://reports.example.net/r)"
check "the settings named as strings render what the file renders" \
    '[[ "${from_file}" == "${from_flags}" ]]' "$(diff <(echo "${from_file}") <(echo "${from_flags}") | head -20)"
check "named beside the file, a setting replaces the file's" \
    'render -f "${SB}/claim.yaml" --set-string spec.networkMode=tunnel | grep -qE "^        networkMode: \"tunnel\"$"'

# One reader: the "claim" helper. A template that read .Values.spec itself
# would miss the XRD's defaults.
stray="$(grep -n '\.Values\.spec' kernel/bootstrap/chart/templates/*.yaml kernel/bootstrap/chart/templates/*.tpl | grep -v '_helpers.tpl' || true)"
check "no template reads the claim's spec past the helper" '[[ -z "${stray}" ]]' "${stray}"
check "B-01 passes the claim file to the render" \
    'grep -q "claims/cluster.yaml" scripts/steps/B-01-bootstrap-apps.sh && grep -q "claim_args\[@\]" scripts/steps/B-01-bootstrap-apps.sh'

# The repository's own files are read by the chart, not passed to it: its
# files/ directory links to them, so the chart at a revision is rendered with
# the layout, the pins and the size table of that revision.
linked=""
for pair in namespaces.yaml:kernel/namespaces.yaml versions.yaml:versions.yaml sizes.yaml:kernel/sizes.yaml; do
    [[ -L "kernel/bootstrap/chart/files/${pair%%:*}" &&
       "$(readlink -f "kernel/bootstrap/chart/files/${pair%%:*}")" == "$(readlink -f "${pair#*:}")" ]] || linked+="${pair%%:*} "
done
check "files/ of the chart links to the layout, the pins and the size table" '[[ -z "${linked}" ]]' "${linked}"
stray="$(grep -n '\.Values\.\(namespaces\|versions\|sizes\)' kernel/bootstrap/chart/templates/*.yaml kernel/bootstrap/chart/templates/*.tpl || true)"
check "no template reads them as values" '[[ -z "${stray}" ]]' "${stray}"
check "a value of that name changes nothing: the files decide" \
    '[[ "$(render -f "${SB}/claim.yaml")" == "$(render -f "${SB}/claim.yaml" --set-string versions.openbao.chart=0.0.0 --set-string sizes.openbao.cpu=9 --set-string "namespaces.kernel[0].name=other")" ]]'
check "B-01 passes none of the three" \
    '! grep -qE "NAMESPACES_FILE|GENTIAN_VERSIONS_FILE|gentian_size_row" scripts/steps/B-01-bootstrap-apps.sh'

finish
