#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-sizes.sh
# =============================================================================
# A cluster's size is one word on its claim, and every component reads its
# requests from the row of kernel/sizes.yaml that word names. Held here:
#
#   table   every size has a row, every row names the same components, each
#           with a cpu and a memory, and the same ones with a memory limit;
#           the sizes are the Cluster XRD's enum.
#   lib     scripts/lib/sizes.sh answers from the row CLUSTER_SIZE names, from
#           the XRD's default when it is unset, and fails on a word that is no
#           size and on a component the table does not know.
#   override  the claim's spec.requests wins over the row for the component
#           and the figure it names, reaches the row the charts are rendered
#           with, and fails on a component or a figure the table has not.
#   charts  step B-01 renders the bootstrap chart with the size's row; the
#           chart sets kernel-postgres' and the vault's requests from it and
#           hands it to the ApplicationSets' chart, which fills Keycloak's and
#           OpenFGA's; rendered with no row, every chart keeps its own.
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
        if set(r) - {"memoryLimit"} != {"cpu", "memory"}: print(f"{size}/{component} is not a cpu and a memory, with or without a memoryLimit")
    limited = {c for c, r in row.items() if "memoryLimit" in r}
    if limited != {c for c, r in table[want[0]].items() if "memoryLimit" in r}: print(f"{size} gives a memoryLimit to other components than {want[0]}")
PY
)"
check "table: one row per size of the XRD's enum, the same components in each, a cpu and a memory for each" '[[ -z "${out}" ]]' "${out}"

# --- lib ---------------------------------------------------------------------
check "lib: unset, the size is the XRD's default" '[[ "$(unset CLUSTER_SIZE; gentian_cluster_size)" == "small" ]]'
check "lib: a request comes from the row the size names" \
    '[[ "$(CLUSTER_SIZE=large gentian_size provider-helm memory)" == "768Mi" && "$(CLUSTER_SIZE=small gentian_size provider-helm memory)" == "256Mi" ]]'
check "lib: both requests, as kubectl set resources takes them" \
    '[[ "$(CLUSTER_SIZE=small gentian_size_requests argocd-repo-server)" == "cpu=50m,memory=512Mi" ]]'
check "lib: a word that is no size fails" '! CLUSTER_SIZE=huge gentian_size provider-helm cpu >/dev/null 2>&1'
check "lib: a component the table does not know fails" '! gentian_size no-such-component cpu >/dev/null 2>&1'

# --- override ----------------------------------------------------------------
# The claim's spec.requests, as the installer flattens it (CLUSTER_REQUESTS).
check "override: what the claim says for a component wins over its row, and only for what it names" \
    '[[ "$(CLUSTER_SIZE=small CLUSTER_REQUESTS="keycloak.memory=2Gi,openbao.cpu=1" gentian_size keycloak memory)" == "2Gi" &&
        "$(CLUSTER_SIZE=small CLUSTER_REQUESTS="keycloak.memory=2Gi,openbao.cpu=1" gentian_size keycloak cpu)" == "200m" &&
        "$(CLUSTER_SIZE=small CLUSTER_REQUESTS="keycloak.memory=2Gi,openbao.cpu=1" gentian_size openfga memory)" == "128Mi" ]]'
check "override: it is in the row the charts are rendered with" \
    '[[ "$(CLUSTER_SIZE=small CLUSTER_REQUESTS="keycloak.memory=2Gi" gentian_size_row | grep "^  keycloak:")" == "  keycloak: {cpu: \"200m\", memory: \"2Gi\", memoryLimit: \"1536Mi\"}" ]]'
check "override: a component the table does not know fails, naming it" \
    '[[ "$(CLUSTER_REQUESTS="keyclok.memory=1Gi" gentian_size keycloak memory 2>&1)" == *"keyclok.memory"* ]] && ! CLUSTER_REQUESTS="keyclok.memory=1Gi" gentian_size_row >/dev/null 2>&1'
check "override: a memory limit is taken for a component the table gives one, and refused for one it gives none" \
    '[[ "$(CLUSTER_REQUESTS="keycloak.memoryLimit=2Gi" gentian_size keycloak memoryLimit)" == "2Gi" ]] && ! CLUSTER_REQUESTS="openbao.memoryLimit=2Gi" gentian_size openbao cpu >/dev/null 2>&1'
check "override: anything but a cpu, a memory or a memory limit fails" '! CLUSTER_REQUESTS="keycloak.disk=1Gi" gentian_size keycloak cpu >/dev/null 2>&1'
CLAIM="$(mktemp)"
printf 'spec:\n  size: medium\n  requests:\n    keycloak: {cpu: 500m, memory: 1Gi}\n    openbao:\n      memory: 2Gi\n' > "${CLAIM}"
out="$(env -i PATH="${PATH}" HOME="${HOME}" bash -c '
    source "$1/scripts/lib/load.sh" >/dev/null 2>&1
    claim_requests_setting CLUSTER_REQUESTS "$2"; printf "%s" "${CLUSTER_REQUESTS:-}"' _ "${REPO}" "${CLAIM}" 2>&1)"
rm -f "${CLAIM}"
check "override: the installer reads the claim's map of maps into that shape" \
    '[[ "${out}" == "keycloak.cpu=500m,keycloak.memory=1Gi,openbao.memory=2Gi" ]]' "${out}"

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
    '[[ "${out}" == "helm-config 100m 768Mi;keycloak-config 200m 1Gi;kubernetes-config 100m 192Mi;vault-config 500m 1Gi;" ]] &&
     [[ "$(diff <(CLUSTER_SIZE=large _b05_sized "${PROVIDERS}") "${PROVIDERS}" | grep -c "^[<>]")" == "16" ]]' "${out}"
check "B-05: a file without runtime configs passes through unchanged" \
    'diff <(CLUSTER_SIZE=large _b05_sized "${REPO}/crossplane/providers/provider-configs.yaml") "${REPO}/crossplane/providers/provider-configs.yaml" >/dev/null'
check "B-05: a word that is no size yields nothing to apply" '! CLUSTER_SIZE=huge _b05_sized "${PROVIDERS}" >/dev/null 2>&1'

# --- charts ------------------------------------------------------------------
# The bootstrap chart reads the table itself and picks the row the claim's
# size names; it hands the row to each component's own chart as its requests.
# The row as a values document (sizes.sh row) is what the ApplicationSets'
# chart is rendered with here, the way the bootstrap chart hands it on.
TMP="$(mktemp -d)"; trap 'rm -rf "${TMP}"' EXIT
{ echo "namespaces:"; sed 's/^/  /' "${REPO}/kernel/namespaces.yaml"; } > "${TMP}/namespaces.yaml"
{ echo "versions:"; sed 's/^/  /' "${REPO}/versions.yaml"; } > "${TMP}/versions.yaml"
CLUSTER_SIZE=large bash "${REPO}/scripts/lib/sizes.sh" row > "${TMP}/large.yaml"
check "row: the size's row as a values document, every component of the table in it" \
    '[[ "$(grep -c "^  [a-z]" "${TMP}/large.yaml")" == "$(python3 -c "import yaml,sys; print(len(yaml.safe_load(open(sys.argv[1]))[\"cluster\"][\"large\"]))" "${TABLE}")" ]] &&
     python3 -c "import yaml,sys; a=yaml.safe_load(open(sys.argv[1]))[\"sizes\"]; b=yaml.safe_load(open(sys.argv[2]))[\"cluster\"][\"large\"]; sys.exit(a!=b)" "${TMP}/large.yaml" "${TABLE}"'

bootstrap() { helm template b "${REPO}/kernel/bootstrap/chart" -f "${REPO}/kernel/platforms.yaml" --set-string spec.certificates.dnsProvider=none "$@" 2> >(grep -v 'found symbolic link in path'); }
requests() { grep -A1 'resources.requests' | grep -v '^--' | awk '{print $NF}' | tr '\n' ' '; }
out="$(bootstrap --set-string spec.size=large | requests)"
check "bootstrap chart: kernel-postgres and the vault get the requests of the row the claim's size names" \
    '[[ "${out}" == "resources.requests.cpu \"500m\" resources.requests.memory \"2Gi\" server.resources.requests.cpu \"500m\" server.resources.requests.memory \"2Gi\" " ]]' "${out}"
out="$(bootstrap | requests)"
check "bootstrap chart: a claim that names no size gets the row of the Cluster XRD's default, small" \
    '[[ "${out}" == "resources.requests.cpu \"50m\" resources.requests.memory \"320Mi\" server.resources.requests.cpu \"200m\" server.resources.requests.memory \"768Mi\" " ]]' "${out}"
out="$(bootstrap --set-string spec.size=large --set-string spec.requests.openbao.memory=3Gi | requests)"
check "bootstrap chart: what the claim's requests say for a component wins over its row, and only for what it names" \
    '[[ "${out}" == "resources.requests.cpu \"500m\" resources.requests.memory \"2Gi\" server.resources.requests.cpu \"500m\" server.resources.requests.memory \"3Gi\" " ]]' "${out}"
out="$(bootstrap --set-string spec.requests.keyclok.memory=1Gi)"
check "bootstrap chart: a request for a component the table does not know fails the render, naming it" \
    '[[ "${out}" == *"keyclok.memory is no cpu, memory or memoryLimit"* ]]' "${out}"
check "bootstrap chart: so does a memory limit for a component the table gives none, and anything but cpu, memory or a memory limit" \
    '[[ "$(bootstrap --set-string spec.requests.openbao.memoryLimit=2Gi)" == *"openbao.memoryLimit is no cpu"* &&
        "$(bootstrap --set-string spec.requests.keycloak.disk=1Gi)" == *"keycloak.disk is no cpu"* ]]'
out="$(bootstrap --set-string spec.size=huge)"
check "bootstrap chart: a word that is no size fails the render" '[[ "${out}" == *"\"huge\" is no size"* ]]' "${out}"
out="$(bootstrap --set-string spec.size=large --set appsets.enabled=true | python3 -c '
import sys, yaml
for d in yaml.safe_load_all(sys.stdin):
    if d and d.get("metadata", {}).get("name") == "gentian-appsets":
        for src in d["spec"].get("sources", [d["spec"].get("source")]):
            sizes = ((src or {}).get("helm") or {}).get("valuesObject", {}).get("sizes")
            if sizes: print(yaml.safe_dump(sizes, default_flow_style=True, width=100000).strip())' 2>&1)"
check "bootstrap chart: the whole row reaches the ApplicationSets' chart, every value a string" \
    'python3 -c "
import sys, yaml
got = yaml.safe_load(sys.argv[1]); want = yaml.safe_load(open(sys.argv[2]))[\"cluster\"][\"large\"]
sys.exit(got != {c: {k: str(v) for k, v in r.items()} for c, r in want.items()})" "${out}" "${TABLE}"' "${out:0:300}"

# A chart rendered with no row has to mean size small, so each chart's own
# requests are held to the table's small row.
out="$(python3 - "${TABLE}" "${REPO}" <<'PY'
import sys, yaml
small = yaml.safe_load(open(sys.argv[1]))["cluster"]["small"]
own = {
    "keycloak": ("kernel/services/keycloak-idp/manifests/values.yaml", "keycloakx.resources.requests"),
    "openfga": ("kernel/services/openfga/manifests/values.yaml", "openfga.resources.requests"),
    "kernel-postgres": ("kernel/data/kernel-postgres/values.yaml", "resources.requests"),
    "openbao": ("kernel/openbao/values.yaml", "server.resources.requests"),
    "tenant-postgres": ("kernel/data/tenant-postgres/values.yaml", "resources.requests"),
    "infra-mariadb": ("kernel/services/infra-mariadb/manifests/values.yaml", "resources.requests"),
    "infra-cache": ("kernel/services/infra-cache/manifests/values.yaml", "resources.requests"),
    "infra-seaweedfs": ("kernel/services/infra-seaweedfs/manifests/values.yaml", "resources.requests"),
    "gateway-edge": ("kernel/manifests/gateway/chart/values.yaml", "envoy.resources.edge.requests"),
    "gateway-inside": ("kernel/manifests/gateway/chart/values.yaml", "envoy.resources.inside.requests"),
    "gateway-outgoing": ("kernel/manifests/gateway/chart/values.yaml", "envoy.resources.outgoing.requests"),
}
for component, (path, key) in own.items():
    node = yaml.safe_load(open(f"{sys.argv[2]}/{path}"))
    values = yaml.safe_load(open(f"{sys.argv[2]}/{path}"))
    for part in key.split("."): node = node[part]
    have = {k: str(v) for k, v in node.items()}
    if "memoryLimit" in small[component]:
        limits = values
        for part in key.replace("requests", "limits").split("."): limits = limits[part]
        have["memoryLimit"] = str(limits["memory"])
    if have != {k: str(v) for k, v in small[component].items()}:
        print(f"{path} {key} and its memory limit are {have}, the table's small row says {small[component]}")
PY
)"
check "charts: each chart's own requests are the table's small row" '[[ -z "${out}" ]]' "${out}"

appsets() { helm template a "${REPO}/kernel/appsets" -f "${TMP}/namespaces.yaml" -f "${TMP}/versions.yaml" "$@" 2>&1; }
out="$(python3 - "${TABLE}" "${REPO}/kernel/appsets/values.yaml" <<'PY'
import sys, yaml
small = yaml.safe_load(open(sys.argv[1]))["cluster"]["small"]
for component, r in yaml.safe_load(open(sys.argv[2]))["sizes"].items():
    if small.get(component) != r: print(f"{component}: {r} is not the table's {small.get(component)}")
PY
)"
check "appsets chart: the requests it falls back on are the table's small row" '[[ -z "${out}" ]]' "${out}"

# The providers: the gentian-providers Application lays the row over the
# figures crossplane/providers/providers.yaml carries. Built here as Argo CD
# builds it: the directory's kustomization, with the patches the Application
# names at size large.
out="$(appsets -f "${TMP}/large.yaml" | python3 -c '
import sys, yaml
for doc in yaml.safe_load_all(sys.stdin):
    if doc and doc.get("kind") == "ApplicationSet" and doc["metadata"]["name"] == "gentian-providers":
        print(yaml.safe_dump({"patches": doc["spec"]["template"]["spec"]["source"]["kustomize"]["patches"]}))' 2>&1)"
mkdir -p "${TMP}/providers"
cp "${REPO}"/crossplane/providers/*.yaml "${TMP}/providers/"
printf '%s\n' "${out}" >> "${TMP}/providers/kustomization.yaml"
if kubectl kustomize "${TMP}/providers" > "${TMP}/providers.out" 2> "${TMP}/providers.err"; then
    out="$(python3 - "${TABLE}" "${TMP}/providers.out" "${REPO}/crossplane/providers" <<'PY'
import sys, yaml
large = yaml.safe_load(open(sys.argv[1]))["cluster"]["large"]
built = [d for d in yaml.safe_load_all(open(sys.argv[2])) if d]
seen = 0
for d in built:
    if d["kind"] != "DeploymentRuntimeConfig": continue
    seen += 1
    c = d["spec"]["deploymentTemplate"]["spec"]["template"]["spec"]["containers"][0]
    want = large["provider-" + d["metadata"]["name"].removesuffix("-config")]
    if c["name"] != "package-runtime" or c["resources"]["requests"] != want:
        print(f'{d["metadata"]["name"]}: {c["name"]} requests {c["resources"]["requests"]}, the row says {want}')
if seen != 4: print(f"{seen} runtime configs built, not 4")
files = sum(len([d for d in yaml.safe_load_all(open(f"{sys.argv[3]}/{n}")) if d])
            for n in ("activation.yaml", "providers.yaml", "provider-rbac.yaml", "provider-configs.yaml"))
if len(built) != files: print(f"{len(built)} objects built, the four files hold {files}")
PY
)"
    check "providers: Argo CD builds every object of the four files, each runtime config with the row's requests" '[[ -z "${out}" ]]' "${out}"
else
    bad "providers: the directory builds with the Application's patches" "$(cat "${TMP}/providers.err")"
fi
out="$(appsets | grep -c 'size\.provider-[a-z]*\.[a-z]*\.placeholder')"
check "providers: no size placeholder is left where the bootstrap chart passed no row" '[[ "${out}" == 0 ]]' "${out}"
out="$(appsets -f "${TMP}/large.yaml" | grep -A4 "requests: keycloakx\|requests: openfga" | grep "cpu:\|memory:\|memoryLimit:" | awk '{print $2}' | tr '\n' ' ')"
check "appsets chart: Keycloak and OpenFGA are rendered with the row's requests and memory limit" \
    "[[ \"\${out}\" == \"'1' '3Gi' '4Gi' '1' '512Mi' '2Gi' \" ]]" "${out}"

# The stores of the data plane take their requests from the same row.
out="$(appsets -f "${TMP}/large.yaml" | grep -A4 "app: tenant-postgres\|app: infra-cache" | grep "cpu:\|memory:" | awk '{print $2}' | tr '\n' ' ')"
check "appsets chart: the stores are rendered with the row's requests" \
    "[[ \"\${out}\" == \"'2' '8Gi' '250m' '128Mi' \" ]]" "${out}"
check "store charts: a request passed as a parameter is the one the server is installed with" \
    '[[ "$(helm template x "${REPO}/kernel/services/infra-cache/manifests" --set-string resources.requests.memory=64Mi | grep -A2 "requests:" | grep -c "memory: \"64Mi\"")" == "1" ]]'

# --- A-04, A-05 --------------------------------------------------------------
# shellcheck disable=SC1090
source <(sed -n '/^_a04_size_args()/,/^}/p' "${REPO}/scripts/steps/A-04-crossplane.sh")
# shellcheck disable=SC1090
source <(sed -n '/^gentian_gateway_size_args()/,/^}/p' "${REPO}/scripts/lib/certs.sh")
out="$(CLUSTER_SIZE=medium _a04_size_args | paste -sd' ' -)"
check "A-04: Crossplane's requests and memory limit, and its RBAC manager's requests, are the row's" \
    '[[ "${out}" == "--set-string resourcesCrossplane.requests.cpu=250m --set-string resourcesCrossplane.requests.memory=1Gi --set-string resourcesCrossplane.limits.memory=2Gi --set-string resourcesRBACManager.requests.cpu=50m --set-string resourcesRBACManager.requests.memory=96Mi" ]]' "${out}"
# The crossplane Application takes the chart over from A-04, so it has to be
# given what A-04 gives it: the same values under the same names.
a04="$(CLUSTER_SIZE=medium _a04_size_args | grep -v '^--set-string$' | sort | paste -sd' ' -)"
app="$(bootstrap --set-string spec.size=medium | awk '/^  name: crossplane$/{p=1} p&&/^  destination:/{exit} p')"
out="$(awk '/- name: /{n=$3} /value: /{gsub(/"/,"",$2); print n "=" $2}' <<<"${app}" | sort | paste -sd' ' -)"
check "the crossplane Application names the requests A-04 installs Crossplane with" '[[ -n "${out}" && "${out}" == "${a04}" ]]' "${out} / ${a04}"
check "and no policy that activates every provider resource type, as A-04" \
    'grep -A1 "^        provider:$" <<<"${app}" | grep -q "^          defaultActivations: \[\]$"' "${app}"
check "at the version versions.yaml pins, from a repository the project admits" \
    'grep -q "targetRevision: \"$(bash "${REPO}/scripts/lib/versions.sh" crossplane chart)\"" <<<"${app}" && [[ "$(bootstrap | grep -c "$(bash "${REPO}/scripts/lib/versions.sh" crossplane repo)")" == 2 ]]' "${app}"
out="$(CLUSTER_SIZE=medium gentian_gateway_size_args | paste -sd' ' - | grep -o 'envoy[^ ]*' | paste -sd' ' -)"
check "A-05: each fleet of proxies is rendered with the row's requests" \
    '[[ "${out}" == "envoy.resources.edge.requests.cpu=250m envoy.resources.edge.requests.memory=384Mi envoy.resources.inside.requests.cpu=100m envoy.resources.inside.requests.memory=192Mi envoy.resources.outgoing.requests.cpu=100m envoy.resources.outgoing.requests.memory=192Mi" ]]' "${out}"

# --- the desktop --------------------------------------------------------------
# The one component the OS ships itself states its own values per tenant size.
out="$(helm template x "${REPO}/charts/gentian-os" --set desktop.enabled=true | awk '/^kind: ComponentProfile/{p=1} p' | sed -n '/^    sizes:/,/^  [a-z]/p' | grep -c "^      medium:\|^      large:")"
check "operator chart: the desktop's profile carries a block for medium and for large" \
    '[[ "${out}" == "2" ]]' "${out}"

finish
