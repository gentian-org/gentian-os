#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-kernel-chart-single-writer.sh
# =============================================================================
# The bootstrap chart (B-01, kernel/bootstrap/chart) and the operator's chart
# (charts/gentian-os, delivered by the Application the bootstrap chart renders)
# both reach the kernel namespaces. An object both of them render has two
# writers: the installer's apply and Argo CD's sync, and the live object is
# whichever ran last. Rendered with every phase switch on, no kind, namespace
# and name may come out of both.
# =============================================================================
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT
{ echo "namespaces:"; sed 's/^/  /' kernel/namespaces.yaml; } > "${TMP}/ns.yaml"

if ! helm template boot kernel/bootstrap/chart -f "${TMP}/ns.yaml" -f kernel/platforms.yaml \
    --set-string appsets.enabled=true --set-string operator.enabled=true \
    --set-string operator.tag=develop-abc1234 --set-string headlamp.oidc.enabled=true \
    --set-string spec.kernelDomain=k.example --set-string cluster=c \
    --set-string versions.headlamp.chart=0.0.0 \
    --set-string versions.headlamp.repo=https://example.invalid > "${TMP}/boot.yaml" 2>&1; then
    bad "the bootstrap chart renders" "$(head -5 "${TMP}/boot.yaml")"; finish
fi

# The operator's chart with the values the bootstrap chart's Application hands
# it. The value files it also names live in the deployments repository and
# change no object's name or namespace.
python3 - "${TMP}/boot.yaml" > "${TMP}/os-values.yaml" <<'PY'
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get("kind") == "Application" and d["metadata"]["name"] == "gentian-os":
        for src in d["spec"].get("sources") or [d["spec"]["source"]]:
            if "valuesObject" in src.get("helm", {}):
                print(yaml.safe_dump(src["helm"]["valuesObject"]))
                sys.exit(0)
sys.exit("no gentian-os Application with helm values in the bootstrap render")
PY
[[ -s "${TMP}/os-values.yaml" ]] || { bad "the bootstrap chart renders the gentian-os Application"; finish; }

if ! helm template gentian-os charts/gentian-os -n "$(python3 -c "import yaml; print(next(n['name'] for n in yaml.safe_load(open('kernel/namespaces.yaml'))['kernel'] if n['function'] == 'control'))")" \
    -f "${TMP}/os-values.yaml" > "${TMP}/os.yaml" 2>&1; then
    bad "the operator's chart renders with the bootstrap chart's values" "$(head -5 "${TMP}/os.yaml")"; finish
fi

both="$(python3 - "${TMP}/boot.yaml" "${TMP}/os.yaml" <<'PY'
import sys, yaml
def ids(path):
    out = set()
    for d in yaml.safe_load_all(open(path)):
        if d and "kind" in d:
            m = d.get("metadata", {})
            out.add(f'{d["kind"]} {m.get("namespace", "-")}/{m.get("name")}')
    return out
print("\n".join(sorted(ids(sys.argv[1]) & ids(sys.argv[2]))))
PY
)"
if [[ -z "${both}" ]]; then
    ok "no object is rendered by both the bootstrap chart and the operator's chart"
else
    bad "no object is rendered by both the bootstrap chart and the operator's chart" "${both}"
fi

finish
