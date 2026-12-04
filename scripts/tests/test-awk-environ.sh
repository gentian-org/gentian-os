#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-awk-environ.sh
# =============================================================================
# macOS awk refuses a -v value that holds a newline ("newline in string"). The
# installer hands multi-line values to awk through the environment instead.
# Held here, with whatever awk is first on PATH -- the CI's macOS job runs it
# with the stock one:
#
#   B-05  _b05_sized replaces the runtime configs' requests with a size's row.
#   C-04  _cc_select keeps the requirements a multi-line list names.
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
# Only the functions: the step files themselves need the install library.
# eval, not source <(...): bash 3.2 sources nothing from a process
# substitution.
eval "$(sed -n '/^_b05_runtime_configs()/,/^}/p; /^_b05_sized()/,/^}/p' "${REPO}/scripts/steps/B-05-crossplane-providers.sh")"
eval "$(sed -n '/^_cc_select()/,/^}/p' "${REPO}/scripts/steps/C-04-credential-catalogue.sh")"

PROVIDERS="${REPO}/crossplane/providers/providers.yaml"

out="$(CLUSTER_SIZE=large _b05_sized "${PROVIDERS}" 2>&1)"
check "B-05: the providers are rendered with a size's requests" \
    '[[ "$(printf "%s\n" "${out}" | grep -c "^kind: Provider$")" -ge 1 ]] && [[ "${out}" != "$(cat "${PROVIDERS}")" ]]' "${out}"

catalog='---
kind: CredentialRequirement
metadata:
  name: one
---
kind: CredentialRequirement
metadata:
  name: two
---
kind: CredentialRequirement
metadata:
  name: three
'
out="$(printf '%s' "${catalog}" | _cc_select "$(printf 'one\nthree\n')" 2>&1)"
check "C-04: a multi-line list of requirements selects them" \
    '[[ "$(printf "%s\n" "${out}" | grep -c "^  name: ")" == "2" ]] && [[ "${out}" != *"name: two"* ]]' "${out}"

finish
