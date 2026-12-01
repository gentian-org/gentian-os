#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-sizes.sh
# =============================================================================
# A cluster's size is one word on its claim, and every component reads its
# requests from the row of kernel/sizes.yaml that word names. Held here:
#
#   table   every size has a row, every row names the same components, each
#           with a cpu and a memory; the sizes are the Cluster XRD's enum.
#   lib     scripts/lib/sizes.sh answers from the row CLUSTER_SIZE names, from
#           the XRD's default when it is unset, and fails on a word that is no
#           size and on a component the table does not know.
#   B-05    crossplane/providers/providers.yaml carries the requests of size
#           small, and the step applies it with the requests of the cluster's
#           size; a file without runtime configs passes through unchanged.
#
# No cluster, no network.
# =============================================================================
# The checks are strings the harness evaluates.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"
# shellcheck source=scripts/lib/versions.sh
source "${REPO}/scripts/lib/versions.sh"
# shellcheck source=scripts/lib/sizes.sh
source "${REPO}/scripts/lib/sizes.sh"
# Only the function: the step file itself needs the install library.
# shellcheck disable=SC1090
source <(sed -n '/^_b05_runtime_configs()/,/^}/p; /^_b05_sized()/,/^}/p' "${REPO}/scripts/steps/B-05-crossplane-providers.sh")

TABLE="${REPO}/kernel/sizes.yaml"
XRD="${REPO}/crossplane/xrds/cluster.yaml"
PROVIDERS="${REPO}/crossplane/providers/providers.yaml"

# --- table -------------------------------------------------------------------
out="$(python3 - "${TABLE}" "${XRD}" "${GENTIAN_SIZES}" <<'PY'
import sys, yaml
table = yaml.safe_load(open(sys.argv[1]))["cluster"]
spec = yaml.safe_load(open(sys.argv[2]))["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]["size"]
want = sys.argv[3].split()
if spec["enum"] != want: print(f"XRD enum {spec['enum']} is not the library's {want}")
if list(table) != want: print(f"table rows {list(table)} are not {want}")
first = set(table[want[0]])
for size, row in table.items():
    if set(row) != first: print(f"{size} names other components than {want[0]}: {sorted(set(row) ^ first)}")
    for component, r in row.items():
        if set(r) != {"cpu", "memory"}: print(f"{size}/{component} is not a cpu and a memory")
PY
)"
check "table: one row per size of the XRD's enum, the same components in each, a cpu and a memory for each" '[[ -z "${out}" ]]' "${out}"

# --- lib ---------------------------------------------------------------------
check "lib: unset, the size is the XRD's default" '[[ "$(unset CLUSTER_SIZE; gentian_cluster_size)" == "small" ]]'
check "lib: a request comes from the row the size names" \
    '[[ "$(CLUSTER_SIZE=large gentian_size provider-helm memory)" == "256Mi" && "$(CLUSTER_SIZE=small gentian_size provider-helm memory)" == "128Mi" ]]'
check "lib: both requests, as kubectl set resources takes them" \
    '[[ "$(CLUSTER_SIZE=small gentian_size_requests argocd-repo-server)" == "cpu=50m,memory=256Mi" ]]'
check "lib: a word that is no size fails" '! CLUSTER_SIZE=huge gentian_size provider-helm cpu >/dev/null 2>&1'
check "lib: a component the table does not know fails" '! gentian_size no-such-component cpu >/dev/null 2>&1'

# --- B-05 --------------------------------------------------------------------
check "B-05: providers.yaml carries the requests of size small" \
    'diff <(CLUSTER_SIZE=small _b05_sized "${PROVIDERS}") "${PROVIDERS}" >/dev/null'
out="$(CLUSTER_SIZE=large _b05_sized "${PROVIDERS}" | python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d["kind"] == "DeploymentRuntimeConfig":
        r = d["spec"]["deploymentTemplate"]["spec"]["template"]["spec"]["containers"][0]["resources"]["requests"]
        print(d["metadata"]["name"], r["cpu"], r["memory"])' | sort | tr '\n' ';')"
check "B-05: at another size every runtime config carries that row's requests, and nothing else changes" \
    '[[ "${out}" == "helm-config 100m 256Mi;keycloak-config 200m 1Gi;kubernetes-config 100m 192Mi;vault-config 500m 768Mi;" ]] &&
     [[ "$(diff <(CLUSTER_SIZE=large _b05_sized "${PROVIDERS}") "${PROVIDERS}" | grep -c "^[<>]")" == "16" ]]' "${out}"
check "B-05: a file without runtime configs passes through unchanged" \
    'diff <(CLUSTER_SIZE=large _b05_sized "${REPO}/crossplane/providers/provider-configs.yaml") "${REPO}/crossplane/providers/provider-configs.yaml" >/dev/null'
check "B-05: a word that is no size yields nothing to apply" '! CLUSTER_SIZE=huge _b05_sized "${PROVIDERS}" >/dev/null 2>&1'

finish
