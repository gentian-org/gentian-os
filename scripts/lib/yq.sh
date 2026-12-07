#!/usr/bin/env bash
# =============================================================================
# scripts/lib/yq.sh — read YAML with whichever yq is installed
# =============================================================================
# Two programs are installed as `yq`: mikefarah's (Go, an `eval` subcommand)
# and kislyuk's (Python, a jq filter). Every script reads YAML through
# yq_get, so a call that only one of them understands cannot fail quietly
# on a machine that has the other. yq_json hands whole documents to jq.
#
#   # shellcheck source=scripts/lib/yq.sh
#   source "<repo>/scripts/lib/yq.sh"
#
# No dependencies, so the smallest script can source it.
# =============================================================================

[[ -n "${GENTIAN_YQ_LOADED:-}" ]] && return 0
GENTIAN_YQ_LOADED=1

# yq_get <filter> <file> — echo the value and return 0, or return 1 with
# nothing echoed when the file is missing or the value is absent or null.
# -N: mikefarah's prints a `---` between the results of different documents,
# which a caller would read as a value. kislyuk's does not know the option
# and, having failed on it, waits for standard input: hence </dev/null.
yq_get() {
    local filter="$1" file="$2" out
    [[ -f "${file}" ]] || return 1
    if out=$(yq eval -N "${filter}" "${file}" 2>/dev/null </dev/null) && [[ -n "${out}" && "${out}" != "null" ]]; then
        echo "${out}"
        return 0
    fi
    if out=$(yq -r "${filter}" "${file}" 2>/dev/null) && [[ -n "${out}" && "${out}" != "null" ]]; then
        echo "${out}"
        return 0
    fi
    return 1
}

# yq_json <file> — every YAML document of the file as one line of JSON, for
# jq to read. Returns 1 with nothing echoed when neither yq can read it.
yq_json() {
    local out
    if out="$(yq eval -o=json -I=0 '.' "$1" 2>/dev/null </dev/null)" && [[ -n "${out}" ]]; then
        printf '%s\n' "${out}"; return 0
    fi
    if out="$(yq -c '.' "$1" 2>/dev/null)" && [[ -n "${out}" ]]; then
        printf '%s\n' "${out}"; return 0
    fi
    return 1
}
