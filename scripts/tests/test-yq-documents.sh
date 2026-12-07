#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-yq-documents.sh
# =============================================================================
# The installer reads names out of files of several documents: the functions
# B-05 waits for, the definitions and compositions B-06 applies. Two programs
# are installed as `yq`. mikefarah/yq prints a `---` between the results of
# different documents unless told not to, kislyuk/yq prints none; a `---`
# read as a name stops the install at "functions.pkg.crossplane.io "---" not
# found".
#
#   - yq_get answers the names and nothing else, with the yq that is
#     installed here;
#   - the functions B-05 waits for are names, every one;
#   - a tenant's requireMFA: false is read as false, with the yq that is
#     installed here (a direct `yq eval` read it as true under kislyuk's);
#   - no script calls yq except through scripts/lib/yq.sh.
#
# No cluster, no network.
# =============================================================================
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"
# shellcheck source=scripts/lib/versions.sh
source scripts/lib/versions.sh
# tenant_admin_requires_mfa alone, without the rest of the installer's library.
eval "$(sed -n '/^tenant_admin_requires_mfa() {$/,/^}$/p' scripts/lib/portal-login-bootstrap.sh)"

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT
cat > "${SANDBOX}/several.yaml" <<'YAML'
kind: Function
metadata: {name: first}
---
kind: Provider
metadata: {name: other}
---
kind: Function
metadata: {name: second}
YAML

echo "yq: $(yq --version 2>&1 | head -1)"
filter='select(.kind == "Function") | .metadata.name'
want="first second"

# names <what> <the helper>: it answers the two names and nothing else.
names() {
    local got
    got="$("$2" "${filter}" "${SANDBOX}/several.yaml" | tr '\n' ' ')"
    if [[ "${got% }" == "${want}" ]]; then ok "$1"; else bad "$1" "    got: ${got}"; fi
}
names "yq_get answers the names of several documents and no separator" yq_get

declared="$(yq_get "${filter}" crossplane/providers/providers.yaml)"
if [[ -n "${declared}" ]]; then ok "the providers file declares functions"; else bad "the providers file declares functions"; fi
odd="$(grep -vE '^[a-z0-9]([-a-z0-9]*[a-z0-9])?$' <<<"${declared}" || true)"
if [[ -z "${odd}" ]]; then ok "every function B-05 waits for is a name"; else bad "every function B-05 waits for is a name" "    not a name: ${odd}"; fi

# The administrator's second factor, as each tenant's manifest asks for it.
export GENTIAN_DEPLOYMENTS_PATH="${SANDBOX}" GENTIAN_DEPLOYMENTS_CLUSTER_ID=c
mkdir -p "${SANDBOX}/clusters/c/tenants/"{off,on,unsaid}
printf 'kind: Tenant\nspec:\n  admin:\n    requireMFA: false\n' > "${SANDBOX}/clusters/c/tenants/off/tenant.yaml"
printf 'kind: Tenant\nspec:\n  admin:\n    requireMFA: true\n' > "${SANDBOX}/clusters/c/tenants/on/tenant.yaml"
printf 'kind: Tenant\nspec: {}\n' > "${SANDBOX}/clusters/c/tenants/unsaid/tenant.yaml"
for tenant_want in "off false requireMFA: false" "on true requireMFA: true" \
    "unsaid true no requireMFA" "missing true no manifest"; do
    read -r tenant want what <<<"${tenant_want}"
    got="$(tenant_admin_requires_mfa "${tenant}")"
    if [[ "${got}" == "${want}" ]]; then ok "${what} is read as ${want}"; else bad "${what} is read as ${want}" "    got: ${got}"; fi
done

# Every read goes through yq_get. A call only one yq understands fails on a
# machine with the other, and its caller hears nothing.
direct="$(grep -rnE '(^|[^_[:alnum:]-])yq +(eval|eval-all|e|-r|-c|-i|-o)( |$)' install.sh scripts --include='*.sh' \
    | grep -vE '^scripts/lib/yq\.sh:|^scripts/tests/|^[^:]+:[0-9]+:[[:space:]]*#' || true)"
if [[ -z "${direct}" ]]; then
    ok "no script calls yq except through scripts/lib/yq.sh"
else
    bad "no script calls yq except through scripts/lib/yq.sh" "${direct}"
fi

finish
