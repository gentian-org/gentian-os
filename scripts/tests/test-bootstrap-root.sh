#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-bootstrap-root.sh
# =============================================================================
# The root Application (kernel/bootstrap/chart/templates/bootstrap-root.yaml):
# from the moment the operator, the ApplicationSets and Headlamp's OIDC are
# all on, the installer hands the bootstrap chart to Argo CD, which renders it
# from the repository and the Cluster claim. With helm, the installer's own
# functions (scripts/steps/B-01-bootstrap-apps.sh) and a stand-in for the
# cluster:
#
#   - what Argo CD renders for the root Application is what the installer
#     renders, line for line, for a claim that states everything and for one
#     that states only its domain;
#   - a run whose environment disagrees with the claim is refused, and told
#     which setting;
#   - the installer goes on applying the two objects that are its own, and
#     Argo CD is never handed them;
#   - before all three are on, the installer applies the chart itself.
# =============================================================================
# Every check is a string handed to eval, so what it names is expanded there.
# shellcheck disable=SC2016,SC2034,SC2329
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "bootstrap chart: the root Application"
echo ""

SB="$(mktemp -d)"
trap 'rm -rf "${SB}"' EXIT
mkdir -p "${SB}/bin" "${SB}/home" "${SB}/live" "${SB}/dep/clusters/c1/kernel/claims" "${SB}/dep/clusters/c1/kernel/signing"

printf 'GENTIAN_SIGNING_KEY_DIRECTOR=AAAAAAAAAAAAAAAA\nGENTIAN_SIGNING_KEY_BREAK_GLASS=BBBBBBBBBBBBBBBB\n' \
    > "${SB}/dep/clusters/c1/kernel/signing/keys.env"

# The cluster: the Services of the ways in, the installer's user, a filled
# Headlamp kubeconfig, and the Applications named in ${LIVE} (a file per
# Application; absent is not found). What is applied is kept in ${APPLIED}.
cat > "${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
all="$*"
case "${all}" in
    "auth whoami"*) printf 'installer@example' ;;
    *"get service in-edge"*) printf '10.0.0.5' ;;
    *"get service in-submission"*) printf '10.0.0.6' ;;
    *"get secret headlamp-kubeconfig"*) printf 'client-secret: derived' | base64 ;;
    *"get application "*)
        name="$(awk '{for (i = 1; i <= NF; i++) if ($i == "application") print $(i + 1)}' <<<"${all}")"
        [[ -f "${LIVE}/${name}.json" ]] || exit 1
        case "${all}" in
            *"-o json") cat "${LIVE}/${name}.json" ;;
            *"status.sync.status"*) printf 'Synced' ;;
        esac ;;
    "apply -f -"*) cat >> "${APPLIED}" ;;
    "apply -f "*) cat "$3" >> "${APPLIED}" ;;
    "get "*) exit 1 ;;
esac
exit 0
STUB
chmod +x "${SB}/bin/kubectl"

# installer <shell> -- run it as a step of the installer would, with B-01
# loaded and the claim read into the environment; more variables before it.
installer() {
    env -i HOME="${SB}/home" PATH="${SB}/bin:${PATH}" SCRIPT_DIR="$(pwd)" \
        LIVE="${SB}/live" APPLIED="${SB}/applied.yaml" \
        GENTIAN_DEPLOYMENTS_PATH="${SB}/dep" GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1 \
        GENTIAN_DEPLOYMENTS_REPO="${DEPLOYMENTS_REPO-https://git.example/deployments.git}" \
        GENTIAN_OS_BRANCH=develop GENTIAN_OS_IMAGE_TAG=develop-abc1234 \
        ${EXTRA:+${EXTRA}} \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e
source scripts/steps/B-01-bootstrap-apps.sh
openbao_storage_for_render() { echo raft; }
gentian_os_revision() { echo 1111111111111111111111111111111111111111; }
load_deployments_cluster_settings >/dev/null 2>&1
resolve_kernel_domain_from_claim >/dev/null 2>&1
'"$1" 2>&1
}

CLAIM="${SB}/dep/clusters/c1/kernel/claims/cluster.yaml"
full_claim() {
    cat > "${CLAIM}" <<'CLAIM'
apiVersion: gentianos.io/v1alpha1
kind: Cluster
metadata:
  name: c1
  namespace: kernel-provisioning
spec:
  kernelDomain: k.example
  size: medium
  requests:
    kernel-postgres:
      memory: 3Gi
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
  openbao:
    storage: raft
CLAIM
}
bare_claim() { printf 'apiVersion: gentianos.io/v1alpha1\nkind: Cluster\nmetadata:\n  name: c1\nspec:\n  kernelDomain: k.example\n' > "${CLAIM}"; }

# --- the root Application ----------------------------------------------------
full_claim
root="$(installer '_v5_root_manifest')"
has() { grep -qE -- "$1" <<<"${root}"; }
check "the installer renders one Application, gentian-bootstrap, on the chart" \
    '[[ "$(grep -c "^kind: Application$" <<<"${root}")" == 1 ]] && has "^  name: gentian-bootstrap$" && has "^    path: kernel/bootstrap/chart$"' "${root}"
check "it follows the revision this run names" 'has "^    targetRevision: \"1111111111111111111111111111111111111111\"$"'
check "its values files are the table of DNS providers and the claim in the deployments repository" \
    'has "^      - /kernel/platforms.yaml$" && has "^      - \"\\\$deployments/clusters/c1/kernel/claims/cluster.yaml\"$" && has "^    ref: deployments$"'
check "it is in the gentian project, syncs by itself and prunes nothing" \
    'has "^  project: gentian$" && has "^      selfHeal: true$" && has "^      prune: false$"'
check "it carries what the installer read from the cluster: the ways in, the backend of each vault, the keys" \
    'has "^          edge: 10.0.0.5$" && has "^          submission: 10.0.0.6$" && has "^          storage: raft$" && has "^          transitStorage: raft$" && has "^          - AAAAAAAAAAAAAAAA$" && has "^          - BBBBBBBBBBBBBBBB$"'
check "it turns the three switches on and leaves the objects of the installer out" \
    '[[ "$(grep -c "^ *enabled: true$" <<<"${root}")" == 3 ]] && has "^          applies: false$"'
check "it names no setting of the claim" '! has "^        spec:$"' "${root}"

# --- Argo CD renders what the installer renders -------------------------------
out="$(installer 't="$(mktemp)"; _v5_root_manifest > "${t}"; _v5_root_agrees "${t}"; echo "rc=$?"')"
check "a claim that states everything: Argo CD renders what the installer renders" '[[ "${out}" == "rc=0" ]]' "${out}"

rendered="$(installer 't="$(mktemp)"; _v5_root_manifest > "${t}"; _v5_render_as_root "${t}"')"
check "what Argo CD renders has the operator and the ApplicationSets" \
    'grep -q "^  name: gentian-os$" <<<"${rendered}" && grep -q "^  name: gentian-appsets$" <<<"${rendered}"'
check "and neither the namespace tier guard nor the kubeconfig of Headlamp" \
    '! grep -q "ValidatingAdmissionPolicy" <<<"${rendered}" && ! grep -q "^  name: headlamp-kubeconfig$" <<<"${rendered}"'
# Argo CD takes a stated default off the live Application; the root Application
# would then differ from it after every sync, and never be Synced.
check "and no Application states a source directory that is not recursed into, which Argo CD drops" \
    '! grep -q "recurse: false" <<<"${rendered}"'
check "nor the root Application itself" '! grep -q "^  name: gentian-bootstrap$" <<<"${rendered}"'

bare_claim
out="$(EXTRA="STORAGE_CLASS=standard" installer 't="$(mktemp)"; _v5_root_manifest > "${t}"; _v5_root_agrees "${t}"; echo "rc=$?"')"
check "a claim that states only its domain: the same" '[[ "${out}" == "rc=0" ]]' "${out}"
root="$(EXTRA="STORAGE_CLASS=standard" installer '_v5_root_manifest')"
check "the default StorageClass of the cluster goes into the Application where the claim names none" \
    'grep -A1 "^        spec:$" <<<"${root}" | grep -q "^          storageClass: standard$"' "${root}"

# --- the environment against the claim ----------------------------------------
out="$(EXTRA="NETWORK_MODE=static-ip" installer 't="$(mktemp)"; _v5_root_manifest > "${t}"; _v5_root_agrees "${t}"; echo "rc=$?"')"
check "a run whose environment names another networkMode is refused" '[[ "$(tail -1 <<<"${out}")" == "rc=1" ]]' "${out}"
check "and told to change the claim, with the lines that differ" \
    'grep -q "the claim is where the setting is changed" <<<"${out}" && grep -q "networkMode: \"static-ip\"" <<<"${out}"' "${out}"

# --- who applies what -----------------------------------------------------------
: > "${SB}/applied.yaml"
out="$(installer '_v5_deliver >/dev/null; echo "rc=$?"')"
check "before the three are on, the installer applies the chart itself" \
    '[[ "$(tail -1 <<<"${out}")" == "rc=0" ]] && grep -q "^  name: reloader$" "${SB}/applied.yaml" && ! grep -q "^  name: gentian-bootstrap$" "${SB}/applied.yaml"' "${out}"

: > "${SB}/applied.yaml"
out="$(DEPLOYMENTS_REPO="" installer 'V5_APPSETS=true V5_OPERATOR=true V5_HEADLAMP_OIDC=true _v5_by_root; echo "rc=$?"')"
check "nor is a cluster without a deployments repository handed to Argo CD" '[[ "${out}" == "rc=1" ]]' "${out}"

# The last step of an install turns the third switch on.
: > "${SB}/applied.yaml"
echo '{}' > "${SB}/live/gentian-appsets.json"; echo '{}' > "${SB}/live/gentian-os.json"
out="$(installer '_v5_root_exists() { [[ -s "${APPLIED}" ]] && grep -q "name: gentian-bootstrap" "${APPLIED}"; }
kubectl() { case "$*" in *"get application gentian-bootstrap"*"status.sync.status"*) printf Synced ;; *"get application gentian-bootstrap"*) : ;; *) command kubectl "$@" ;; esac; }
V5_APPSETS=true V5_OPERATOR=true V5_HEADLAMP_OIDC=true _v5_deliver >/dev/null; echo "rc=$?"')"
check "with all three on, the installer applies the root Application" \
    '[[ "$(tail -1 <<<"${out}")" == "rc=0" ]] && grep -q "^  name: gentian-bootstrap$" "${SB}/applied.yaml"' "${out}"
check "and its own two objects, and nothing else of the chart" \
    'grep -q "^kind: ValidatingAdmissionPolicy$" "${SB}/applied.yaml" && grep -q "^  name: headlamp-kubeconfig$" "${SB}/applied.yaml" && ! grep -q "^  name: reloader$" "${SB}/applied.yaml" && [[ "$(grep -c "^kind: Application$" "${SB}/applied.yaml")" == 1 ]]'
check "the tier guard still names the user of the installer" 'grep -q "installer@example" "${SB}/applied.yaml"'

# A later run of a step that fills nothing in.
installer '_v5_root_manifest' | bash -c 'source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; t="$(mktemp)"; cat > "${t}"; yq_json "${t}"; rm -f "${t}"' > "${SB}/live/gentian-bootstrap.json"
: > "${SB}/applied.yaml"
out="$(installer '_v5_deliver >/dev/null; echo "rc=$?"')"
check "a later run applies the root Application and the tier guard, and leaves the kubeconfig of Headlamp alone" \
    '[[ "$(tail -1 <<<"${out}")" == "rc=0" ]] && grep -q "^  name: gentian-bootstrap$" "${SB}/applied.yaml" && grep -q "^kind: ValidatingAdmissionPolicy$" "${SB}/applied.yaml" && ! grep -q "headlamp-kubeconfig" "${SB}/applied.yaml"' "${out}"
out="$(installer '_v5_reached appsets; _v5_reached operator; _v5_reached headlamp-oidc' | tr '\n' ' ')"
check "with the root Application there, every switch reads as reached" '[[ "${out}" == "true true true " ]]' "${out}"

# --- is the root Application current? -----------------------------------------
out="$(installer '_v5_root_current; echo "rc=$?"')"
check "the root Application as this run would write it, synced: current" '[[ "${out}" == "rc=0" ]]' "${out}"
out="$(installer 'gentian_os_revision() { echo 2222222222222222222222222222222222222222; }; _v5_root_current; echo "rc=$?"')"
check "a run from another commit: not current" '[[ "${out}" == "rc=1" ]]' "${out}"
out="$(EXTRA="NETWORK_MODE=static-ip" installer '_v5_root_current; echo "rc=$?"')"
check "an environment that disagrees with the claim: not current, so the step runs and refuses" '[[ "${out}" == "rc=1" ]]' "${out}"

finish
