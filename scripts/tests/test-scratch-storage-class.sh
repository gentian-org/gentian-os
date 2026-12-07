#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-scratch-storage-class.sh
# =============================================================================
# A-10 gives every cluster the StorageClass gentian-scratch: the default
# class with reclaimPolicy Delete, never the default itself. It is replaced
# when the default class changes, only while no volume uses it, and nothing is
# created on a cluster without a default class.
#
# kubectl is a shell function over JSON files in a throwaway directory. No
# cluster is touched.
# =============================================================================
# Every check is a condition string evaluated after the run it inspects:
# shellcheck disable=SC2016,SC2329 # and scratch is called from inside them
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

command -v jq >/dev/null || { echo "jq required"; exit 1; }
SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT

# A cluster is a directory: sc/<name>.json and pv/<name>.json, and calls.log
# records every mutating call.
new_state() {
    STATE="$(mktemp -d "${SANDBOX}/state.XXXXXX")"
    mkdir -p "${STATE}/sc" "${STATE}/pv"
    : > "${STATE}/calls.log"
}

# storage_class <name> <default true|false> <reclaim> <parameters JSON>
storage_class() {
    jq -n --arg name "$1" --arg default "$2" --arg reclaim "$3" --argjson params "$4" '
        {apiVersion: "storage.k8s.io/v1", kind: "StorageClass",
         metadata: ({name: $name} + (if $default == "true"
            then {annotations: {"storageclass.kubernetes.io/is-default-class": "true"}} else {} end)),
         provisioner: "cinder.csi.openstack.org", parameters: $params,
         reclaimPolicy: $reclaim, volumeBindingMode: "WaitForFirstConsumer",
         allowVolumeExpansion: true}' > "${STATE}/sc/$1.json"
}

# volume <name> <class>
volume() {
    jq -n --arg name "$1" --arg class "$2" \
        '{kind: "PersistentVolume", metadata: {name: $name}, spec: {storageClassName: $class}}' \
        > "${STATE}/pv/$1.json"
}

# run <script> [VAR=value ...]
run() {
    local script="$1"; shift
    env -i HOME="${SANDBOX}/home" PATH="${PATH}" SCRIPT_DIR="${REPO}" STATE="${STATE}" \
        SCRIPT="${script}" "$@" \
        bash -c '
            source "${SCRIPT_DIR}/scripts/lib/load.sh" >/dev/null 2>&1
            source "${SCRIPT_DIR}/scripts/lib/driver.sh"
            trap - ERR; set -e
            _all() { cat "${STATE}/$1"/*.json 2>/dev/null | jq -s .; }
            kubectl() {
                local verb="$1" kind="$2" name="" out="" a
                shift 2
                while (( $# )); do
                    case "$1" in
                        -o) out="$2"; shift 2 ;;
                        -f) shift 2 ;;
                        -*) shift ;;
                        *) name="$1"; shift ;;
                    esac
                done
                case "${verb} ${kind}" in
                    "get storageclass")
                        if [[ -n "${name}" ]]; then
                            [[ -f "${STATE}/sc/${name}.json" ]] || return 1
                            cat "${STATE}/sc/${name}.json"; return 0
                        fi
                        [[ "${out}" == *is-default-class* ]] || return 1
                        _all sc | jq -r ".[] | select(.metadata.annotations[\"storageclass.kubernetes.io/is-default-class\"] == \"true\") | .metadata.name" ;;
                    "get pv")
                        _all pv | jq -r ".[] | select(.spec.storageClassName == \"gentian-scratch\") | .metadata.name" ;;
                    "apply -f")
                        local doc; doc="$(cat)"
                        name="$(jq -r .metadata.name <<<"${doc}")"
                        [[ -f "${STATE}/sc/${name}.json" ]] &&
                            ! jq -e --argjson new "${doc}" "del(.metadata) == (\$new | del(.metadata))" \
                                "${STATE}/sc/${name}.json" >/dev/null &&
                            { echo "apply refused: ${name} is immutable" >> "${STATE}/calls.log"; return 1; }
                        printf "%s" "${doc}" > "${STATE}/sc/${name}.json"
                        echo "apply ${name}" >> "${STATE}/calls.log" ;;
                    "delete storageclass")
                        rm -f "${STATE}/sc/${name}.json"
                        echo "delete ${name}" >> "${STATE}/calls.log" ;;
                    *) return 1 ;;
                esac
            }
            source "${SCRIPT_DIR}/scripts/steps/A-10-scratch-storage-class.sh"
            eval "${SCRIPT}"
        ' 2>&1
}

calls() { cat "${STATE}/calls.log"; }
scratch() { jq -c "$1" "${STATE}/sc/gentian-scratch.json" 2>/dev/null; }

echo ""
echo "The scratch StorageClass (A-10)"

new_state
storage_class standard true Retain '{"type":"ssd","availability":"nova"}'
storage_class other false Delete '{}'
out="$(run 'rc=0; check || rc=$?; echo "rc=${rc}"')"
check "missing until it exists" '[[ "${out}" == *"rc=1"* ]]' "${out}"
out="$(run 'apply')"
check "a copy of the default class's provisioner, parameters, binding mode and expansion" \
    '[[ "$(scratch "[.provisioner, .parameters, .volumeBindingMode, .allowVolumeExpansion]")" == "[\"cinder.csi.openstack.org\",{\"type\":\"ssd\",\"availability\":\"nova\"},\"WaitForFirstConsumer\",true]" ]]' "${out}"
check "deletes its volume with the claim" '[[ "$(scratch .reclaimPolicy)" == "\"Delete\"" ]]' "${out}"
check "is never the default, and carries the platform label" \
    '[[ "$(scratch ".metadata.annotations[\"storageclass.kubernetes.io/is-default-class\"]")" == null &&
        "$(scratch ".metadata.labels[\"app.kubernetes.io/managed-by\"]")" == "\"gentian-install\"" ]]' "${out}"
check "the default class is left alone" \
    '[[ "$(jq -r .reclaimPolicy "${STATE}/sc/standard.json")" == Retain && "$(calls)" == "apply gentian-scratch" ]]' "$(calls)"
out="$(run 'rc=0; check || rc=$?; echo "rc=${rc}"')"
check "satisfied once it exists" '[[ "${out}" == *"rc=0"* ]]' "${out}"
: > "${STATE}/calls.log"
run 'apply' >/dev/null
check "a second run deletes nothing" '[[ "$(calls)" != *delete* ]]' "$(calls)"

storage_class standard true Retain '{"type":"nvme"}'
out="$(run 'rc=0; check || rc=$?; echo "rc=${rc}"')"
check "a changed default class makes it missing" '[[ "${out}" == *"rc=1"* ]]' "${out}"
: > "${STATE}/calls.log"
volume pvc-1 gentian-scratch
volume pvc-2 standard
out="$(run 'rc=0; apply || rc=$?; echo "rc=${rc}"')"
check "while a volume uses it, it is kept and the run names the volume" \
    '[[ "$(calls)" == "" && "${out}" == *"pvc-1"* && "${out}" != *"pvc-2"* && "${out}" == *"rc=0"* &&
        "$(scratch .parameters)" == "{\"type\":\"ssd\",\"availability\":\"nova\"}" ]]' "${out}"
rm -f "${STATE}/pv/pvc-1.json"
out="$(run 'apply')"
check "with no volume left, it is deleted and created from the new default" \
    '[[ "$(calls)" == "delete gentian-scratch"*"apply gentian-scratch" && "$(scratch .parameters)" == "{\"type\":\"nvme\"}" ]]' "$(calls)
${out}"

new_state
storage_class other false Retain '{}'
out="$(run 'rc=0; check || rc=$?; echo "rc=${rc}"')"
check "no default class: missing, not undefined, so the run says why" '[[ "${out}" == *"rc=1"* ]]' "${out}"
out="$(run 'rc=0; apply || rc=$?; echo "rc=${rc}"')"
check "no default class: nothing is created, the run warns and goes on" \
    '[[ "$(calls)" == "" && "${out}" == *"no default StorageClass"* && "${out}" == *"rc=0"* ]]' "${out}"

new_state
storage_class standard true Retain '{}'
run 'apply' >/dev/null
: > "${STATE}/calls.log"
run 'destroy' >/dev/null
check "destroy deletes the class and nothing else" \
    '[[ "$(calls)" == "delete gentian-scratch" && -f "${STATE}/sc/standard.json" ]]' "$(calls)"

finish
