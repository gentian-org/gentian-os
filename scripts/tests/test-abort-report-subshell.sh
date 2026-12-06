#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-abort-report-subshell.sh
# =============================================================================
# gentian_report_abort speaks only for a failure nothing handles, and once.
# macOS's /bin/bash 3.2 fires an inherited ERR trap inside a $(...) that is
# part of a condition, where bash 5 does not; the report stays silent in a
# subshell, so neither prints one there (#1727). The CI's macOS job runs this
# with the stock bash.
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

# run <body> -- the body under the installer's shell options and ERR trap,
# with the bash running this test. Prints stderr and stdout, then rc=<n>.
run() {
    local out rc
    out="$(BODY="$1" REPO="${REPO}" "${BASH}" -c '
        set -Eeuo pipefail
        eval "$(sed -n "/^gentian_report_abort()/,/^}/p" "${REPO}/scripts/lib/common.sh")"
        trap gentian_report_abort ERR
        eval "${BODY}"
    ' 2>&1)"
    rc=$?
    printf '%s\nrc=%s\n' "${out}" "${rc}"
}

echo "bash ${BASH_VERSION}"

out="$(run '
    f() { [[ "$(false 2>/dev/null)" == "x" ]] || return 1; }
    f || echo "parent continues"
')"
check "a failing substitution inside a condition prints no report" \
    '[[ "${out}" != *"[ABORT]"* && "${out}" == *"parent continues"* && "${out}" == *"rc=0"* ]]' "${out}"

out="$(run '
    g() { [[ -n "$(h)" ]]; }
    h() { false; return 1; }
    if g; then echo yes; else echo "handled"; fi
')"
check "nor does a function returning non-zero inside one" \
    '[[ "${out}" != *"[ABORT]"* && "${out}" != *"[ERROR]"* && "${out}" == *"handled"* ]]' "${out}"

out="$(run '
    f() { local x; x="$(false)"; echo "not reached"; }
    f
')"
check "an unhandled failure is still reported, once, and stops the run" \
    '[[ "$(grep -c "\[ABORT\]" <<<"${out}")" == "1" && "${out}" != *"not reached"* && "${out}" != *"rc=0"* ]]' "${out}"

out="$(run 'kubectl_missing_command_for_test')"
check "and so is one outside any substitution" \
    '[[ "$(grep -c "\[ABORT\]" <<<"${out}")" == "1" && "${out}" != *"rc=0"* ]]' "${out}"

finish
