#!/usr/bin/env bash
# =============================================================================
# scripts/lib/sizes.sh — read a component's request from kernel/sizes.yaml
# =============================================================================
#   source scripts/lib/sizes.sh
#   gentian_size argocd-application-controller memory   # 1280Mi
#   gentian_size_requests argocd-repo-server            # cpu=50m,memory=512Mi
#
# or execute it for the row as a values document, which is what a test that
# renders a chart does:
#
#   CLUSTER_SIZE=large bash scripts/lib/sizes.sh row
#
# The size is the cluster's: CLUSTER_SIZE, which the installer reads from the
# claim's spec.size. Needs yq_get (scripts/lib/yq.sh, which versions.sh loads).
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
    [[ -n "${size}" ]] || size="$(yq_get '.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.size.default' \
        "$(dirname "${GENTIAN_SIZES_FILE}")/../crossplane/xrds/cluster.yaml")" || true
    case " ${GENTIAN_SIZES} " in
        *" ${size} "*) printf '%s' "${size}" ;;
        *) echo "sizes: CLUSTER_SIZE is '${size}'; it is one of: ${GENTIAN_SIZES}" >&2; return 1 ;;
    esac
}

# _gentian_size_override <component> <cpu|memory> — what the claim's
# spec.requests says for it, if anything: CLUSTER_REQUESTS, flattened by the
# installer to <component>.<cpu|memory>=<value>,...
_gentian_size_override() {
    local pair
    while IFS= read -r pair; do
        [[ "${pair%%=*}" == "$1.$2" ]] && { printf '%s' "${pair#*=}"; return 0; }
    done < <(printf '%s\n' "${CLUSTER_REQUESTS:-}" | tr ',' '\n')
    return 1
}

# gentian_size_overrides_valid — every override names a component of the
# table and its cpu or memory. A misspelled one would otherwise be read by
# nothing, and the component would keep the request it was meant to lose.
gentian_size_overrides_valid() {
    local pair name size
    size="$(gentian_cluster_size)" || return 1
    while IFS= read -r pair; do
        [[ -n "${pair}" ]] || continue
        name="${pair%%=*}"
        if [[ "${name##*.}" != "cpu" && "${name##*.}" != "memory" && "${name##*.}" != "memoryLimit" ]] ||
            ! yq_get ".cluster.${size}.\"${name%.*}\".${name##*.}" "${GENTIAN_SIZES_FILE}" >/dev/null; then
            echo "sizes: spec.requests names '${name}', which is no cpu, memory or memoryLimit of a component in ${GENTIAN_SIZES_FILE}" >&2
            return 1
        fi
    done < <(printf '%s\n' "${CLUSTER_REQUESTS:-}" | tr ',' '\n')
}

# gentian_size <component> <cpu|memory|memoryLimit> — the request, or fail
# loudly: a component the table does not know must not be installed with no
# request. memoryLimit is there only for the components the table gives one.
# What the claim's spec.requests says for the component wins over its row.
gentian_size() {
    local component="${1:?component}" key="${2:?cpu, memory or memoryLimit}" size value
    size="$(gentian_cluster_size)" || return 1
    gentian_size_overrides_valid || return 1
    if value="$(_gentian_size_override "${component}" "${key}")"; then
        printf '%s' "${value}"; return 0
    fi
    if ! value="$(yq_get ".cluster.${size}.\"${component}\".${key}" "${GENTIAN_SIZES_FILE}")"; then
        echo "sizes: ${GENTIAN_SIZES_FILE} has no ${key} for ${component} at size ${size}" >&2
        return 1
    fi
    printf '%s' "${value}"
}

# gentian_size_row — the row of the cluster's size as a Helm values document:
# `sizes:` and under it every component with its cpu and memory. The shape
# the bootstrap chart hands the ApplicationSets' chart, for a test that
# renders that chart on its own; the bootstrap chart reads the table itself.
# The component names are read with awk and not yq: the two programs called
# yq print a map differently.
gentian_size_row() {
    local size component limit
    size="$(gentian_cluster_size)" || return 1
    gentian_size_overrides_valid || return 1
    echo "sizes:"
    # One line per component, from gentian_size, so an override is in it.
    while IFS= read -r component; do
        printf '  %s: {cpu: "%s", memory: "%s"' "${component}" \
            "$(gentian_size "${component}" cpu)" "$(gentian_size "${component}" memory)"
        # Only for a component the table gives a limit.
        if limit="$(gentian_size "${component}" memoryLimit 2>/dev/null)"; then
            printf ', memoryLimit: "%s"' "${limit}"
        fi
        printf '}\n'
    done < <(awk -v size="${size}" '
        /^[a-z]/ { in_cluster = ($0 == "cluster:"); in_row = 0; next }
        in_cluster && /^  [a-z]+:$/ { in_row = ($1 == size ":"); next }
        in_row && /^    [a-z]/ { sub(/:.*/, "", $1); print $1 }
    ' "${GENTIAN_SIZES_FILE}")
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
