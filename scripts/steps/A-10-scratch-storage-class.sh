#!/usr/bin/env bash
# step: A-10-scratch-storage-class
# phase: control-plane
# credentials: none
# requires:
# provides: the StorageClass gentian-scratch, the cluster's default StorageClass with reclaimPolicy Delete
# mutates: the cluster-scoped StorageClass gentian-scratch

# Scratch space an app cannot keep in an emptyDir -- a /tmp that needs the
# sticky bit, kubernetes/kubernetes#110835 -- is a generic ephemeral volume: a
# claim the pod owns, deleted with the pod. Its volume follows the class's
# reclaim policy, and a default class that reclaims with Retain keeps every
# one of them as a Released PersistentVolume, disk and all, until the cloud's
# volume quota refuses the next claim. A profile names gentian-scratch for
# such a volume instead.
#
# The class is the default class with reclaimPolicy Delete: the same
# provisioner, parameters, binding mode, expansion, mount options and
# topology, so a scratch volume lands where any other volume would. It is
# never the default itself.
#
# A StorageClass's parameters cannot change. When the default class no longer
# matches, the class is deleted and created again -- but only while no
# PersistentVolume names it; a volume provisioned from the old class keeps it,
# and the step says so on every run until the volumes are gone. Without a
# default class there is nothing to copy: the step says so and creates
# nothing, and a claim that names gentian-scratch stays Pending.

SCRATCH_STORAGE_CLASS="gentian-scratch"

# The default class, the way resolve_storage_class reads it.
_scratch_default_class() {
    kubectl get storageclass \
        -o jsonpath='{range .items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")]}{.metadata.name}{"\n"}{end}' \
        2>/dev/null | grep -vx "${SCRATCH_STORAGE_CLASS}" | head -1 || true
}

# _scratch_spec — the fields that make a StorageClass what it is, from its
# JSON on stdin, absent ones as null so two classes compare as text.
_scratch_spec() {
    jq -cS '{provisioner, parameters, reclaimPolicy, volumeBindingMode,
             allowVolumeExpansion, mountOptions, allowedTopologies}'
}

# _scratch_desired <default-class> — the scratch class, as JSON.
_scratch_desired() {
    kubectl get storageclass "$1" -o json 2>/dev/null | jq -c --arg name "${SCRATCH_STORAGE_CLASS}" '
        {apiVersion: "storage.k8s.io/v1", kind: "StorageClass",
         metadata: {name: $name,
                    labels: {"app.kubernetes.io/managed-by": "gentian-install",
                             "app.kubernetes.io/part-of": "gentian-os"},
                    annotations: {"gentianos.io/copied-from": .metadata.name}},
         provisioner: .provisioner, reclaimPolicy: "Delete"}
        + (if .parameters then {parameters} else {} end)
        + (if .volumeBindingMode then {volumeBindingMode} else {} end)
        + (if .allowVolumeExpansion != null then {allowVolumeExpansion} else {} end)
        + (if .mountOptions then {mountOptions} else {} end)
        + (if .allowedTopologies then {allowedTopologies} else {} end)' || true
}

# The class as it is now, as JSON; empty when there is none.
_scratch_current() {
    kubectl get storageclass "${SCRATCH_STORAGE_CLASS}" -o json 2>/dev/null || true
}

# The PersistentVolumes provisioned from the scratch class.
_scratch_volumes() {
    kubectl get pv \
        -o jsonpath="{range .items[?(@.spec.storageClassName==\"${SCRATCH_STORAGE_CLASS}\")]}{.metadata.name}{\"\\n\"}{end}" \
        2>/dev/null || true
}

# Without a default class the class is missing, not undefined: apply() is
# where the run says why there is none.
check() {
    local default desired current
    default="$(_scratch_default_class)"
    [[ -n "${default}" ]] || return "${CHECK_MISSING}"
    desired="$(_scratch_desired "${default}")"
    [[ -n "${desired}" ]] || return "${CHECK_MISSING}"
    current="$(_scratch_current)"
    [[ -n "${current}" ]] || return "${CHECK_MISSING}"
    [[ "$(_scratch_spec <<<"${current}")" == "$(_scratch_spec <<<"${desired}")" ]] ||
        return "${CHECK_MISSING}"
    [[ "$(jq -r '.metadata.labels["app.kubernetes.io/managed-by"] // ""' <<<"${current}")" == "gentian-install" ]] ||
        return "${CHECK_MISSING}"
    return "${CHECK_SATISFIED}"
}

apply() {
    local default desired current volumes
    default="$(_scratch_default_class)"
    if [[ -z "${default}" ]]; then
        warn "This cluster has no default StorageClass, so there is nothing to copy for"
        warn "  ${SCRATCH_STORAGE_CLASS}: it is not created, and an app volume that names it stays"
        warn "  Pending. Annotate one class with storageclass.kubernetes.io/is-default-class=true"
        warn "  and run ./install.sh --only A-10-scratch-storage-class."
        return 0
    fi
    desired="$(_scratch_desired "${default}")"
    if [[ -z "${desired}" ]]; then
        error "Could not read the default StorageClass ${default}."
        return 1
    fi

    current="$(_scratch_current)"
    if [[ -n "${current}" && "$(_scratch_spec <<<"${current}")" != "$(_scratch_spec <<<"${desired}")" ]]; then
        volumes="$(_scratch_volumes)"
        if [[ -n "${volumes}" ]]; then
            warn "StorageClass ${SCRATCH_STORAGE_CLASS} no longer matches the default class ${default},"
            warn "  and its fields cannot change in place. It is replaced once no volume uses it;"
            warn "  these still do: $(tr '\n' ' ' <<<"${volumes}")"
            warn "  New scratch volumes are made from the class as it is until then."
            return 0
        fi
        info "StorageClass ${SCRATCH_STORAGE_CLASS} no longer matches the default class ${default}; replacing it."
        gentian_run kubectl delete storageclass "${SCRATCH_STORAGE_CLASS}" --ignore-not-found
    fi

    echo "     + kubectl apply -f - (StorageClass ${SCRATCH_STORAGE_CLASS}, copied from ${default})"
    [[ "${GENTIAN_DRY_RUN:-0}" == "1" ]] && return 0
    kubectl apply -f - <<<"${desired}" >/dev/null
    success "StorageClass ${SCRATCH_STORAGE_CLASS}: ${default} with reclaimPolicy Delete."
}

destroy() {
    # A volume made from the class keeps its own reclaim policy, so deleting
    # the class leaves every scratch volume to be deleted with its claim.
    gentian_run kubectl delete storageclass "${SCRATCH_STORAGE_CLASS}" --ignore-not-found
}
