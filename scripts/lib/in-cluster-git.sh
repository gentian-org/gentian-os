#!/usr/bin/env bash
# =============================================================================
# scripts/lib/in-cluster-git.sh — the deployments repository inside the cluster
# =============================================================================
# GENTIAN_DEPLOYMENTS_REPO=in-cluster (the default of --lite) keeps the
# cluster's deployments repository on a Git server the installer runs in the
# cluster itself, so no account at a Git host is needed.
#
# The server is git's own http-backend behind one login (cmd/gitserver),
# from the gentian-os image, in the gitops namespace beside Argo CD. It runs
# before step 0, because step 0 commits the cluster's definition to it.
#
# Inside the cluster everything names the Service's address. The installer on
# this machine reaches it through a port-forward, and git is told so for this
# run only (GIT_CONFIG_*): the in-cluster address is rewritten to the forward,
# with the login as a header. The checkout's origin therefore stays the
# in-cluster address, which is what the claim and Argo CD name.
#
# Plain HTTP: the token crosses the pod network in the clear. For a cluster on
# one machine; in production the repository belongs on a proper Git host.
#
# What survives the cluster: the checkout on this machine, and a bundle of
# the repository in the recovery kit (scripts/lib/recovery.sh). Either is
# pushed back into an empty server.
# =============================================================================

[[ -n "${GENTIAN_IN_CLUSTER_GIT_LOADED:-}" ]] && return 0
GENTIAN_IN_CLUSTER_GIT_LOADED=1

GENTIAN_IN_CLUSTER_GIT_SERVICE="gentian-git"
GENTIAN_IN_CLUSTER_GIT_PORT="8080"
GENTIAN_IN_CLUSTER_GIT_REPOSITORY="gentian-deployments.git"
GENTIAN_IN_CLUSTER_GIT_USERNAME="x-access-token"
GENTIAN_IN_CLUSTER_GIT_SECRET="gentian-git-login"

# in_cluster_git_url — the repository's address inside the cluster.
in_cluster_git_url() {
    echo "http://${GENTIAN_IN_CLUSTER_GIT_SERVICE}.$(ns_kernel gitops).svc.cluster.local:${GENTIAN_IN_CLUSTER_GIT_PORT}/${GENTIAN_IN_CLUSTER_GIT_REPOSITORY}"
}

# deployments_repo_in_cluster — whether this run's deployments repository is
# the one inside the cluster: asked for by name, or already resolved to its
# address (a re-run, or a recovery kit that carries the address).
deployments_repo_in_cluster() {
    [[ "${GENTIAN_DEPLOYMENTS_REPO:-}" == "in-cluster" ]] && return 0
    [[ "${GENTIAN_DEPLOYMENTS_IN_CLUSTER:-}" == "1" ]] && return 0
    [[ -n "${GENTIAN_DEPLOYMENTS_REPO:-}" && "${GENTIAN_DEPLOYMENTS_REPO}" == "$(in_cluster_git_url 2>/dev/null)" ]]
}

# in_cluster_git_host_url <url> — the address this machine uses for <url>:
# the forward when <url> is the in-cluster repository, <url> otherwise.
in_cluster_git_host_url() {
    local url="$1"
    if [[ -n "${GENTIAN_DEPLOYMENTS_REPO_HOST_URL:-}" && "${url%.git}" == "$(in_cluster_git_url | sed 's/\.git$//')" ]]; then
        echo "${GENTIAN_DEPLOYMENTS_REPO_HOST_URL}"
        return 0
    fi
    echo "${url}"
}

# _in_cluster_git_login — the server's login, made once. Prints the token.
_in_cluster_git_login() {
    local ns="$1" mode="$2" token
    token="$(kubectl get secret "${GENTIAN_IN_CLUSTER_GIT_SECRET}" -n "${ns}" \
        -o jsonpath='{.data.token}' 2>/dev/null | openssl base64 -d -A 2>/dev/null || true)"
    if [[ -n "${token}" ]]; then
        printf '%s' "${token}"
        return 0
    fi
    [[ "${mode}" == "apply" ]] || return 1
    token="$(openssl rand -hex 32)"
    kubectl create secret generic "${GENTIAN_IN_CLUSTER_GIT_SECRET}" -n "${ns}" \
        --from-literal=username="${GENTIAN_IN_CLUSTER_GIT_USERNAME}" \
        --from-literal=token="${token}" >/dev/null || return 1
    kubectl label secret "${GENTIAN_IN_CLUSTER_GIT_SECRET}" -n "${ns}" \
        app.kubernetes.io/name=gentian-git app.kubernetes.io/part-of=gentian-os >/dev/null || true
    printf '%s' "${token}"
}

# _in_cluster_git_config <host url> <token> — point this run's git at the
# forward. One pair of GIT_CONFIG_* slots, reused when the forward moves.
_in_cluster_git_config() {
    local host_url="$1" token="$2" n header
    header="Authorization: Basic $(printf '%s:%s' "${GENTIAN_IN_CLUSTER_GIT_USERNAME}" "${token}" | openssl base64 -A)"
    if [[ -z "${GENTIAN_IN_CLUSTER_GIT_SLOT:-}" ]]; then
        GENTIAN_IN_CLUSTER_GIT_SLOT="${GIT_CONFIG_COUNT:-0}"
        export GENTIAN_IN_CLUSTER_GIT_SLOT
        export GIT_CONFIG_COUNT=$((GENTIAN_IN_CLUSTER_GIT_SLOT + 2))
    fi
    n="${GENTIAN_IN_CLUSTER_GIT_SLOT}"
    export "GIT_CONFIG_KEY_${n}=url.${host_url}.insteadOf"
    export "GIT_CONFIG_VALUE_${n}=$(in_cluster_git_url)"
    n=$((n + 1))
    export "GIT_CONFIG_KEY_${n}=http.${host_url}.extraHeader"
    export "GIT_CONFIG_VALUE_${n}=${header}"
}

# _in_cluster_git_restore <mode> — an empty server gets the repository back:
# from the checkout on this machine when its origin is this repository, else
# from the bundle a recovery kit carried.
_in_cluster_git_restore() {
    local mode="$1" url branch path refs tmp
    url="$(in_cluster_git_url)"
    branch="${GENTIAN_DEPLOYMENTS_BRANCH:-main}"
    refs="$(GIT_TERMINAL_PROMPT=0 git ls-remote "${url}" 2>/dev/null || true)"
    [[ -z "${refs}" ]] || return 0

    resolve_deployments_path
    path="${GENTIAN_DEPLOYMENTS_PATH:-}"
    if [[ -d "${path}/.git" ]] \
        && [[ "$(git -C "${path}" config --get remote.origin.url 2>/dev/null || true)" == "${url}" ]] \
        && git -C "${path}" rev-parse --verify -q "refs/heads/${branch}" >/dev/null; then
        if [[ "${mode}" != "apply" ]]; then
            gentian_would "push branch ${branch} of ${path} into the empty repository in the cluster"
            return 0
        fi
        info "The repository in the cluster is empty; restoring it from ${path}."
        GIT_TERMINAL_PROMPT=0 git -C "${path}" push -q origin "refs/heads/${branch}:refs/heads/${branch}" || {
            error "Could not push ${path} into the repository in the cluster."
            return 1
        }
        success "Restored the deployments repository from ${path}."
        return 0
    fi

    if [[ -n "${GENTIAN_DEPLOYMENTS_BUNDLE:-}" ]]; then
        if [[ "${mode}" != "apply" ]]; then
            gentian_would "push the recovery kit's bundle into the empty repository in the cluster"
            return 0
        fi
        tmp="$(mktemp -d)"
        info "The repository in the cluster is empty; restoring it from the recovery kit's bundle."
        if printf '%s' "${GENTIAN_DEPLOYMENTS_BUNDLE}" | openssl base64 -d -A > "${tmp}/repo.bundle" \
            && git clone -q --mirror "${tmp}/repo.bundle" "${tmp}/repo.git" \
            && GIT_TERMINAL_PROMPT=0 git -C "${tmp}/repo.git" push -q "${url}" "refs/heads/*:refs/heads/*"; then
            rm -rf "${tmp}"
            success "Restored the deployments repository from the recovery kit."
            return 0
        fi
        rm -rf "${tmp}"
        error "Could not restore the repository in the cluster from the recovery kit's bundle."
        return 1
    fi
    return 0
}

# in_cluster_git_bundle — the repository as a base64 git bundle, for the
# recovery kit: fetched from the cluster first, so the director's commits are
# in it too. Prints nothing when there is no checkout to bundle.
in_cluster_git_bundle() {
    local path tmp
    resolve_deployments_path
    path="${GENTIAN_DEPLOYMENTS_PATH:-}"
    [[ -d "${path}/.git" ]] || return 0
    GIT_TERMINAL_PROMPT=0 git -C "${path}" fetch -q origin 2>/dev/null \
        || warn "  Could not fetch the repository in the cluster; the bundle is the checkout as it is."
    tmp="$(mktemp)"
    if git -C "${path}" bundle create -q "${tmp}" --all 2>/dev/null; then
        openssl base64 -A < "${tmp}"
    fi
    rm -f "${tmp}"
}

# resolve_in_cluster_deployments_repo [check] — what every run does before it
# compares the deployments checkout with its settings: under --lite an unset
# GENTIAN_DEPLOYMENTS_REPO is in-cluster, and a repository kept in the cluster
# has its server made (or, with check, found) and the settings pointed at its
# address. A repository elsewhere is left as it is.
resolve_in_cluster_deployments_repo() {
    if [[ "${GENTIAN_LITE:-}" == "1" && -z "${GENTIAN_DEPLOYMENTS_REPO:-}" ]]; then
        GENTIAN_DEPLOYMENTS_REPO="in-cluster"
    fi
    deployments_repo_in_cluster || return 0
    ensure_in_cluster_deployments_repo "${1:-apply}"
}

# ensure_in_cluster_deployments_repo [check] — the server running, reachable
# from this machine, and this run's settings pointing at it.
#
# check: change nothing; refuse when there is no server yet (a dry run, a
# validation, a teardown).
ensure_in_cluster_deployments_repo() {
    local mode="${1:-apply}" ns image token addr url
    ns="$(ns_kernel gitops)" || return 1
    url="$(in_cluster_git_url)"

    warn "The deployments repository is kept inside the cluster, served over plain HTTP."
    warn "  Not for production: there it belongs on a proper Git host, named by"
    warn "  GENTIAN_DEPLOYMENTS_REPO. Keep the recovery kit: it carries a copy."

    if ! kubectl get namespace default >/dev/null 2>&1; then
        error "The repository is to be kept in the cluster, and kubectl reaches no cluster."
        error "  Check the kubeconfig (kubectl get nodes) and run again."
        return 1
    fi

    if [[ "${mode}" != "apply" ]]; then
        if ! kubectl get deployment "${GENTIAN_IN_CLUSTER_GIT_SERVICE}" -n "${ns}" >/dev/null 2>&1; then
            error "There is no repository in the cluster yet (${ns}/${GENTIAN_IN_CLUSTER_GIT_SERVICE})."
            error "  A run without --dry-run or --validate makes it."
            return 1
        fi
        token="$(_in_cluster_git_login "${ns}" check)" || {
            error "The repository in the cluster has no login Secret (${ns}/${GENTIAN_IN_CLUSTER_GIT_SECRET})."
            return 1
        }
    else
        ns_ensure "${ns}" || return 1
        token="$(_in_cluster_git_login "${ns}" apply)" || {
            error "Could not make the login of the repository in the cluster."
            return 1
        }
        resolve_gentian_os_image_tag
        image="ghcr.io/gentian-org/gentian-os:${GENTIAN_OS_IMAGE_TAG}"
        sed -e "s|__NAMESPACE__|${ns}|g" \
            -e "s|__IMAGE__|${image}|g" \
            -e "s|__BRANCH__|${GENTIAN_DEPLOYMENTS_BRANCH:-main}|g" \
            "${SCRIPT_DIR}/kernel/services/gitserver/gitserver.yaml" | kubectl apply -f - >/dev/null || {
            error "Could not apply the repository server into ${ns}."
            return 1
        }
        info "Waiting for the repository in the cluster (${image})..."
        if ! kubectl rollout status "deployment/${GENTIAN_IN_CLUSTER_GIT_SERVICE}" -n "${ns}" --timeout=300s >/dev/null 2>&1; then
            error "The repository server in ${ns} did not become ready within 5 minutes."
            kubectl get pods -n "${ns}" -l app.kubernetes.io/name=gentian-git 2>/dev/null | sed 's/^/    /' >&2 || true
            error "  An image that cannot be pulled shows as ImagePullBackOff: ${image}"
            error "  must exist (CI builds it from this checkout's commit). A claim that"
            error "  stays Pending needs a default StorageClass."
            return 1
        fi
    fi

    addr="$(gentian_service_addr "${GENTIAN_IN_CLUSTER_GIT_SERVICE}" "${ns}" "${GENTIAN_IN_CLUSTER_GIT_PORT}")" || {
        error "Could not reach the repository in the cluster from this machine (port-forward to ${ns}/${GENTIAN_IN_CLUSTER_GIT_SERVICE})."
        return 1
    }

    GENTIAN_DEPLOYMENTS_IN_CLUSTER=1
    GENTIAN_DEPLOYMENTS_REPO="${url}"
    GENTIAN_DEPLOYMENTS_REPO_HOST_URL="${addr}/${GENTIAN_IN_CLUSTER_GIT_REPOSITORY}"
    GENTIAN_DEPLOYMENTS_AUTH="basic"
    GENTIAN_DEPLOYMENTS_GIT_USERNAME="${GENTIAN_IN_CLUSTER_GIT_USERNAME}"
    GENTIAN_DEPLOYMENTS_GIT_TOKEN="${token}"
    export GENTIAN_DEPLOYMENTS_IN_CLUSTER GENTIAN_DEPLOYMENTS_REPO GENTIAN_DEPLOYMENTS_REPO_HOST_URL \
        GENTIAN_DEPLOYMENTS_AUTH GENTIAN_DEPLOYMENTS_GIT_USERNAME GENTIAN_DEPLOYMENTS_GIT_TOKEN
    _in_cluster_git_config "${GENTIAN_DEPLOYMENTS_REPO_HOST_URL}" "${token}"

    _in_cluster_git_restore "${mode}" || return 1
    success "The deployments repository is ${url}"
}
