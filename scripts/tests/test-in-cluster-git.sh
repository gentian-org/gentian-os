#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-in-cluster-git.sh
# =============================================================================
# The deployments repository kept inside the cluster (scripts/lib/in-cluster-git.sh),
# with the real server (cmd/gitserver) on this machine standing in for the
# forward to the cluster:
#
#   - git, told by GIT_CONFIG_* for the run, reaches the in-cluster address
#     through the forward with the login, so the checkout's origin is the
#     address the claim and Argo CD name;
#   - the installer's token check reaches it the same way;
#   - the recovery kit's bundle holds the repository, and an empty server is
#     given it back, from the checkout or from that bundle;
#   - --status resolves an in-cluster setting, read-only, before it compares
#     the checkout with it, and leaves a repository elsewhere alone.
#
# No cluster: ensure_in_cluster_deployments_repo's kubectl half is not run.
# =============================================================================
# The scripts below run in a fresh shell, so their expansions are single-quoted
# on purpose; cleanup runs from the EXIT trap.
# shellcheck disable=SC2016,SC2329
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "The deployments repository inside the cluster"
echo ""

if ! command -v go >/dev/null 2>&1; then
    echo "  go is not installed: skipped."
    exit 0
fi

SANDBOX="$(mktemp -d)"
PIDS=()
cleanup() {
    local p
    for p in ${PIDS[@]+"${PIDS[@]}"}; do kill "${p}" 2>/dev/null || true; done
    rm -rf "${SANDBOX}"
}
trap cleanup EXIT
mkdir -p "${SANDBOX}/home" "${SANDBOX}/login"
printf 'x-access-token' > "${SANDBOX}/login/username"
printf 's3cret' > "${SANDBOX}/login/token"
( cd "${REPO}" && go build -o "${SANDBOX}/gitserver" ./cmd/gitserver ) || { bad "build cmd/gitserver"; finish; }

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])'; }

# serve <name> — a fresh server; prints its base address.
serve() {
    local port
    port="$(free_port)"
    mkdir -p "${SANDBOX}/$1"
    GIT_ROOT="${SANDBOX}/$1" LOGIN_DIR="${SANDBOX}/login" LISTEN="127.0.0.1:${port}" \
        "${SANDBOX}/gitserver" >"${SANDBOX}/$1.log" 2>&1 &
    PIDS+=("$!")
    for _ in $(seq 1 50); do
        curl -s -o /dev/null "http://127.0.0.1:${port}/healthz" && break
        sleep 0.1
    done
    echo "http://127.0.0.1:${port}"
}

run() {
    env -i HOME="${SANDBOX}/home" PATH="${PATH}" SCRIPT_DIR="${REPO}" \
        GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com \
        GIT_CONFIG_NOSYSTEM=1 GENTIAN_DEPLOYMENTS_PATH="${SANDBOX}/checkout" "$@" \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; '"${SCRIPT}" 2>&1
}

# point <host> — the run's git told what ensure_in_cluster_deployments_repo
# tells it, for a forward at <host>.
point='export GENTIAN_DEPLOYMENTS_REPO_HOST_URL="${HOST}/gentian-deployments.git"; _in_cluster_git_config "${GENTIAN_DEPLOYMENTS_REPO_HOST_URL}" s3cret; URL="$(in_cluster_git_url)";'

A="$(serve a)"

SCRIPT='echo "url=$(in_cluster_git_url)"; GENTIAN_DEPLOYMENTS_REPO=in-cluster deployments_repo_in_cluster && echo named; GENTIAN_DEPLOYMENTS_REPO="$(in_cluster_git_url)" deployments_repo_in_cluster && echo resolved; GENTIAN_DEPLOYMENTS_REPO=https://github.com/x/y deployments_repo_in_cluster || echo elsewhere'
out="$(run)"
check "the in-cluster address is the Service in the gitops namespace" \
    '[[ "${out}" == *"url=http://gentian-git.kernel-gitops.svc.cluster.local:8080/gentian-deployments.git"* ]]' "${out}"
check "in-cluster by name and by its resolved address; any other repository is not" \
    '[[ "${out}" == *named*resolved*elsewhere* ]]' "${out}"

SCRIPT="HOST=${A}; ${point}"'
git clone -q "${URL}" "${GENTIAN_DEPLOYMENTS_PATH}" 2>&1 && cd "${GENTIAN_DEPLOYMENTS_PATH}" &&
git switch -q -c main 2>/dev/null; echo hello > f && git add f && git commit -qm one && git push -q origin HEAD:main && echo pushed
echo "origin=$(git config --get remote.origin.url)"'
out="$(run)"
check "the in-cluster address is cloned and pushed to through the forward, with the login" \
    '[[ "${out}" == *pushed* ]]' "${out}"
check "and the checkout's origin stays the in-cluster address" \
    '[[ "${out}" == *"origin=http://gentian-git.kernel-gitops.svc.cluster.local:8080/gentian-deployments.git"* ]]' "${out}"

SCRIPT="HOST=${A}; ${point}"' validate_git_https "${URL}" x-access-token s3cret basic >/dev/null 2>&1; echo "good=$?"; validate_git_https "${URL}" x-access-token wrong basic >/dev/null 2>&1; echo "bad=$?"'
out="$(run)"
check "the token check reaches the in-cluster repository through the forward" '[[ "${out}" == *"good=0"* ]]' "${out}"
check "and refuses a wrong token there" '[[ "${out}" == *"bad=1"* ]]' "${out}"

SCRIPT="HOST=${A}; ${point}"' in_cluster_git_bundle > "${HOME}/bundle.b64"; [[ -s "${HOME}/bundle.b64" ]] && echo bundled'
out="$(run)"
check "the recovery kit's bundle is made from the checkout" '[[ "${out}" == *bundled* ]]' "${out}"
BUNDLE="$(cat "${SANDBOX}/home/bundle.b64" 2>/dev/null || true)"

B="$(serve b)"
SCRIPT="HOST=${B}; ${point}"' _in_cluster_git_restore apply >/dev/null 2>&1; echo "rc=$?"; git ls-remote "${URL}" | grep -c refs/heads/main'
out="$(run)"
check "an empty server is given the checkout back" '[[ "${out}" == *"rc=0"*1* ]]' "${out}"

C="$(serve c)"
SCRIPT="HOST=${C}; ${point}"' _in_cluster_git_restore apply >/dev/null 2>&1; echo "rc=$?"; git clone -q "${URL}" "${HOME}/again" && cat "${HOME}/again/f"'
out="$(run GENTIAN_DEPLOYMENTS_PATH="${SANDBOX}/nowhere" GENTIAN_DEPLOYMENTS_BUNDLE="${BUNDLE}")"
check "with no checkout, an empty server is given the recovery kit's bundle" '[[ "${out}" == *"rc=0"*hello* ]]' "${out}"

D="$(serve d)"
SCRIPT="HOST=${D}; ${point}"' _in_cluster_git_restore check; echo "rc=$?"; git ls-remote "${URL}" | grep -c refs/heads/main'
out="$(run)"
check "a dry run says what it would push and pushes nothing" \
    '[[ "${out}" == *"rc=0"* && "${out}" == *"0" ]]' "${out}"

# --status: the server's kubectl half replaced by what it leaves behind, the
# settings pointed at the in-cluster address; the checkout comparison is the
# real one. The run stops right after it, at the cluster-identity check.
status='source scripts/lib/driver.sh; load_status_context() { :; }
ensure_in_cluster_deployments_repo() { echo "ensure:$1"; GENTIAN_DEPLOYMENTS_REPO="$(in_cluster_git_url)"; }
gentian_check_one_cluster() { echo compared; exit 0; }
( drive_status ); echo "rc=$?"'
SCRIPT="${status}"
out="$(run GENTIAN_DEPLOYMENTS_REPO=in-cluster GENTIAN_DEPLOYMENTS_BRANCH=main)"
check "--status resolves in-cluster read-only, and the checkout then matches its settings" \
    '[[ "${out}" == *"ensure:check"*compared*"rc=0"* && "${out}" != *"different repository"* ]]' "${out}"
SCRIPT="${status}"
out="$(run GENTIAN_DEPLOYMENTS_REPO=https://git.example.test/d GENTIAN_DEPLOYMENTS_BRANCH=main)"
check "--status leaves a repository elsewhere alone" \
    '[[ "${out}" != *ensure:* && "${out}" == *"different repository"* ]]' "${out}"

finish
