#!/usr/bin/env bash
# =============================================================================
# scripts/lib/sizes.sh — read a component's request from kernel/sizes.yaml
# =============================================================================
#   source scripts/lib/sizes.sh
#   gentian_size argocd-application-controller memory   # 768Mi
#   gentian_size_requests argocd-repo-server            # cpu=50m,memory=256Mi
#
# or execute it for the row as a values document, which is what a test that
# renders a chart does:
#
#   CLUSTER_SIZE=large bash scripts/lib/sizes.sh row
#
# The size is the cluster's: CLUSTER_SIZE, which the installer reads from the
# claim's spec.size. Needs _gentian_yq (scripts/lib/versions.sh).
# =============================================================================

[[ -n "${GENTIAN_SIZES_LOADED:-}" ]] && return 0 2>/dev/null
GENTIAN_SIZES_LOADED=1

# Executed, it needs the one helper it borrows from versions.sh.
if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
    # shellcheck source=scripts/lib/versions.sh
    source "$(dirname "${BASH_SOURCE[0]}")/versions.sh"
fi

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

# gentian_size_row — the row of the cluster's size as a Helm values document:
# `sizes:` and under it every component with its cpu and memory. What the
# bootstrap chart is rendered with (step B-01). Read with awk and not yq: the
# two programs called yq print a map differently, and the table's lines are
# already what a values file holds.
gentian_size_row() {
    local size
    size="$(gentian_cluster_size)" || return 1
    awk -v size="${size}" '
        BEGIN { print "sizes:" }
        /^[a-z]/ { in_cluster = ($0 == "cluster:"); in_row = 0; next }
        in_cluster && /^  [a-z]+:$/ { in_row = ($1 == size ":"); next }
        in_row && /^    [a-z]/ { print substr($0, 3); found = 1 }
        END { if (!found) exit 1 }
    ' "${GENTIAN_SIZES_FILE}"
}

# gentian_size_requests <component> — both, as kubectl set resources takes them.
gentian_size_requests() {
    local cpu memory
    cpu="$(gentian_size "$1" cpu)" || return 1
    memory="$(gentian_size "$1" memory)" || return 1
    printf 'cpu=%s,memory=%s' "${cpu}" "${memory}"
}

if [[ "${BASH_SOURCE[0]}" == "${0}" ]]; then
    case "${1:-}" in
        row) gentian_size_row ;;
        *) echo "usage: [CLUSTER_SIZE=<size>] bash scripts/lib/sizes.sh row" >&2; exit 2 ;;
    esac
fi
