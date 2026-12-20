#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-step-credentials.sh
# =============================================================================
# Which runs ask for the bootstrap credentials (#1986):
#
#   - a run whose selected steps all say `# credentials: none` asks for none:
#     --only A-01,B-01, which switches the kernel's NetworkPolicies;
#   - a run with one step that reads a credential asks, and so does a full run;
#   - lint-step-credentials.py refuses `credentials: none` on a step that
#     reads a credential, in its own body, through a library function or
#     through a script it runs, and asks for the line on a step that reads none.
#
# No cluster, no network.
# =============================================================================
# The step bodies below are written literally on purpose.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "Which runs ask for credentials"
echo ""

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT

asks() { # <selection env...> : "asks" or "none", as a forward run decides
    env -i HOME="${SANDBOX}" PATH="${PATH}" SCRIPT_DIR="${REPO}" "$@" bash -c '
        source scripts/lib/load.sh >/dev/null 2>&1; source scripts/lib/driver.sh >/dev/null 2>&1
        trap - ERR; set +e
        if selected_steps_read_credentials; then echo asks; else echo none; fi' 2>&1
}

check "--only A-01,B-01 asks for none" '[[ "$(asks GENTIAN_ONLY=A-01,B-01)" == none ]]' "$(asks GENTIAN_ONLY=A-01,B-01)"
check "--only A-01,B-07 asks: B-07 derives from the master password" '[[ "$(asks GENTIAN_ONLY=A-01,B-07)" == asks ]]'
check "a full run asks" '[[ "$(asks)" == asks ]]'
check "--phase control-plane asks: A-06 reads the repositories' tokens" '[[ "$(asks GENTIAN_PHASE=control-plane)" == asks ]]'

lint() { # <dir> : the lint's verdict on the steps in <dir>, without color
    python3 scripts/lint/lint-step-credentials.py --steps "$1" 2>&1 | sed 's/\x1b\[[0-9;]*m//g'
}
step() { # <dir> <id> <header line or empty> <apply body>
    mkdir -p "$1"
    printf '#!/usr/bin/env bash\n# step: %s\n# phase: test\n%s\n# provides: x\napply() {\n    %s\n}\n' \
        "$2" "${3:+$3}" "$4" > "$1/$2.sh"
}

d="${SANDBOX}/ok"
step "${d}" A-01-reads-nothing "# credentials: none" 'kubectl get ns'
step "${d}" A-02-reads-the-password "" 'echo "${MASTER_PASSWORD}"'
out="$(lint "${d}")"
check "headers that say what the steps read pass" '[[ "${out}" == *"OK"* ]]' "${out}"

d="${SANDBOX}/own"
step "${d}" A-01-reads-the-password "# credentials: none" 'echo "${MASTER_PASSWORD}"'
out="$(lint "${d}")"
check "none, and the step reads MASTER_PASSWORD itself: refused" '[[ "${out}" == *"MASTER_PASSWORD in the step"* ]]' "${out}"

d="${SANDBOX}/lib"
step "${d}" A-01-derives "# credentials: none" 'create_crossplane_secrets'
out="$(lint "${d}")"
check "none, and a library function it calls reads one: refused" '[[ "${out}" == *"in create_crossplane_secrets"* ]]' "${out}"

d="${SANDBOX}/script"
step "${d}" A-01-seeds "# credentials: none" '"${SCRIPT_DIR}/scripts/bootstrap/seed-openbao.sh"'
out="$(lint "${d}")"
check "none, and a script it runs reads one: refused" '[[ "${out}" == *"scripts/bootstrap/seed-openbao.sh, run by the step"* ]]' "${out}"

d="${SANDBOX}/missing"
step "${d}" A-01-reads-nothing "" 'kubectl get ns'
out="$(lint "${d}")"
check "no line, and the step reads none: the line is asked for" '[[ "${out}" == *"reads no credential. Add"* ]]' "${out}"

out="$(lint "${REPO}/scripts/steps")"
check "the steps of this checkout pass" '[[ "${out}" == *"OK"* ]]' "${out}"

finish
