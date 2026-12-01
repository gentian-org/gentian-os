#!/usr/bin/env bash
# =============================================================================
# scripts/lib/sizes.sh — read a component's request from kernel/sizes.yaml
# =============================================================================
#   source scripts/lib/sizes.sh
#   gentian_size argocd-application-controller memory   # 768Mi
#   gentian_size_requests argocd-repo-server            # cpu=50m,memory=256Mi
#
# The size is the cluster's: CLUSTER_SIZE, which the installer reads from the
# claim's spec.size. Needs _gentian_yq (scripts/lib/versions.sh).
# =============================================================================

[[ -n "${GENTIAN_SIZES_LOADED:-}" ]] && return 0 2>/dev/null
GENTIAN_SIZES_LOADED=1

GENTIAN_SIZES_FILE="${GENTIAN_SIZES_FILE:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)/kernel/sizes.yaml}"

# The sizes a cluster may name. The Cluster XRD's enum for spec.size says the
# same; scripts/tests/test-sizes.sh holds the two together.
GENTIAN_SIZES="small medium large"

# gentian_cluster_size — the cluster's size, or fail on a word that is none.
# Unset, it is the default the Cluster XRD states for spec.size: the XRD is
# the one place that decides it.
gentian_cluster_size() {
    local size="${CLUSTER_SIZE:-}"
    [[ -n "${size}" ]] || size="$(_gentian_yq '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.size.default' \
        "$(dirname "${GENTIAN_SIZES_FILE}")/../crossplane/xrds/cluster.yaml")" || true
    case " ${GENTIAN_SIZES} " in
        *" ${size} "*) printf '%s' "${size}" ;;
        *) echo "sizes: CLUSTER_SIZE is '${size}'; it is one of: ${GENTIAN_SIZES}" >&2; return 1 ;;
    esac
}

# gentian_size <component> <cpu|memory> — the request, or fail loudly: a
# component the table does not know must not be installed with no request.
gentian_size() {
    local component="${1:?component}" key="${2:?cpu or memory}" size value
    size="$(gentian_cluster_size)" || return 1
    if ! value="$(_gentian_yq ".cluster.${size}.\"${component}\".${key}" "${GENTIAN_SIZES_FILE}")"; then
        echo "sizes: ${GENTIAN_SIZES_FILE} has no ${key} for ${component} at size ${size}" >&2
        return 1
    fi
    printf '%s' "${value}"
}

# gentian_size_requests <component> — both, as kubectl set resources takes them.
gentian_size_requests() {
    local cpu memory
    cpu="$(gentian_size "$1" cpu)" || return 1
    memory="$(gentian_size "$1" memory)" || return 1
    printf 'cpu=%s,memory=%s' "${cpu}" "${memory}"
}
