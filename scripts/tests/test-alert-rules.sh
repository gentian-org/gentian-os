#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-alert-rules.sh
# =============================================================================
# The alert rules the platform ships with its monitoring (docs/guides/alerts.md).
# They are the Cluster Composition's; this reads them from the render fixture
# of a cluster with monitoring on, which make test-unit-render holds to the
# Composition:
#
#   - every rule says how severe it is and what it means;
#   - every rule of the groups in docs/guides/alerts.md names its section
#     there as its runbook, and every section there is a rule's;
#   - with Docker, promtool accepts the rules and they pass its tests
#     (scripts/tests/alert-rules/): a failed export alerts until an export of
#     the tenant completes again, and names the export, the app and the reason.
#
# Without Docker the last is skipped and said to be; in CI the image is pulled.
# =============================================================================
# shellcheck disable=SC2016,SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "alert rules: each says what it means and where to read on, and promtool holds them to their tests"
echo ""
command -v python3 >/dev/null 2>&1 || { echo "  ${YELLOW}skipped${NC}: python3 is not installed."; exit 0; }
SB="$(mktemp -d "${TMPDIR:-/tmp}/gar.XXXXXX")"
trap 'rm -rf "${SB}"' EXIT
RUNBOOK=docs/guides/alerts.md
RUNBOOK_URL=https://docs.gentian.org/guides/alerts

# The rules of every group, as one rule file, and what is wrong with them.
faults="$(python3 - "${SB}" "${RUNBOOK}" "${RUNBOOK_URL}" <<'PY'
import re, sys, yaml
sb, runbook, url = sys.argv[1:4]
groups = []
for d in yaml.safe_load_all(open("crossplane/tests/unit/render/cluster-monitoring/expected.yaml")):
    m = (d or {}).get("spec", {}).get("forProvider", {}).get("manifest", {})
    if m.get("kind") == "Application" and m["metadata"]["name"] == "monitoring":
        for part in m["spec"]["source"]["helm"]["valuesObject"].get("additionalPrometheusRulesMap", {}).values():
            groups += part["groups"]
yaml.safe_dump({"groups": groups}, open(f"{sb}/rules.yaml", "w"))
sections = set(re.findall(r"^### `(\w+)`$", open(runbook).read(), re.M))
documented = set()
if not groups:
    print("the fixture carries no rules")
for g in groups:
    for r in g["rules"]:
        name, notes = r["alert"], r.get("annotations", {})
        if r.get("labels", {}).get("severity") not in ("critical", "warning", "info"):
            print(f"{name}: no severity of critical, warning or info")
        if not notes.get("summary"):
            print(f"{name}: no summary")
        if "runbook_url" in notes:
            documented.add(name)
            if notes["runbook_url"] != f"{url}#{name.lower()}":
                print(f"{name}: its runbook is not {url}#{name.lower()}")
            if name not in sections:
                print(f"{name}: no section in {runbook}")
        elif g["name"] != "gentian-audit":
            print(f"{name}: no runbook_url")
for name in sorted(sections - documented):
    print(f"{runbook} describes {name}, which no rule names as its runbook")
PY
)"
check "every rule has a severity and a summary, and the runbook and the rules name each other" '[[ -z "${faults}" ]]' "${faults}"

docker_image() {
    local image="$1"
    command -v docker >/dev/null 2>&1 || return 1
    docker image inspect "${image}" >/dev/null 2>&1 && return 0
    [[ -n "${CI:-}" ]] && docker pull -q "${image}" >/dev/null 2>&1
}
image=prom/prometheus:v3.5.0
if [[ -s "${SB}/rules.yaml" ]] && docker_image "${image}"; then
    out="$(docker run --rm --entrypoint promtool -v "${SB}/rules.yaml:/rules.yaml:ro" "${image}" check rules /rules.yaml 2>&1)"
    check "promtool accepts the rules" '[[ "${out}" == *SUCCESS* ]]' "${out}"
    for tests in scripts/tests/alert-rules/*.test.yaml; do
        group="$(basename "${tests}" .test.yaml)"
        out="$(docker run --rm --entrypoint promtool -v "${SB}/rules.yaml:/rules.yaml:ro" \
            -v "${PWD}/scripts/tests/alert-rules:/tests:ro" "${image}" test rules "/tests/${group}.test.yaml" 2>&1)"
        check "the ${group} rules pass their tests" '[[ "${out}" == *SUCCESS* && "${out}" != *FAILED* ]]' "${out}"
    done
else
    echo "  ${YELLOW}skipped${NC}: promtool's image is not here (docker pull ${image})."
fi

finish
