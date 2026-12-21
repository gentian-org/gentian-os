#!/usr/bin/env bash
# step: A-01-namespaces
# phase: control-plane
# credentials: none
# requires:
# provides: every kernel namespace of kernel/namespaces.yaml, labeled with gentianos.io/tier and gentianos.io/function; the platform's own namespaces labeled; in each kernel namespace the NetworkPolicies of kernel/security/network-policies when KERNEL_NETWORK_POLICIES=true, and none of them otherwise; the kernel-egress rules of the namespaces whose inventory says egress: cluster carry the API server's addresses and ports read from the kubernetes EndpointSlice in default, and the step fails when none can be read; on a cluster running Cilium, beside each of those policies that admits the API server by address, the CiliumNetworkPolicy <policy>-apiserver admitting it by Cilium's kube-apiserver identity, as the operator writes it; the platform's Service of each way in whose namespace exists (in-edge and in-inside in the edge namespace, in-submission in the mail namespace), made where it is missing with one port and no selector, so that its address can be given before the operator runs
# mutates: namespaces, the NetworkPolicies labeled gentianos.io/kernel-network-policy in the kernel namespaces and their CiliumNetworkPolicy twins, and the Services labeled gentianos.io/way-in where one is missing

# The list is kernel/namespaces.yaml and nothing else: the operator reads the
# same file's Go twin, and a lint keeps the two equal. Every later step asks for
# a namespace by function (ns_kernel edge), never by name.

check() {
    local ns
    for ns in $(ns_kernel_all); do
        ns_labelled_ok "${ns}" || return 1
    done
    ns_kernel_policies_ok && gentian_ways_in_present
}

apply() {
    banner "Kernel namespaces"
    ns_ensure_kernel
    local ns
    for ns in $(ns_kernel_all); do
        success "${ns}  $(ns_labels "${ns}" | tr ' ' '  ')"
    done
    # Objects older than the namespace that holds them are an earlier
    # namespace's, left in the datastore when it was removed over them.
    # Named, with the command that removes them, and never removed here.
    for ns in $(ns_kernel_all); do
        ns_warn_stale_objects "${ns}" || true
    done

    # Who may reach a pod of each of them, with the namespace itself: the
    # rules are there before the first pod is. Every later step runs under
    # them, so a caller they do not list shows as a timeout in that step.
    if ns_kernel_policies_wanted; then
        local enforced=0
        ns_cni_enforces_policy || enforced=$?
        if (( enforced == 1 )); then
            error "this cluster's CNI does not enforce NetworkPolicy: install one that does, or set spec.networkPolicies.kernel: false on the Cluster claim"
            return 1
        elif (( enforced != 0 )); then
            warn "could not test whether this cluster's CNI enforces NetworkPolicy; continuing"
        else
            success "the CNI enforces NetworkPolicy"
        fi
    fi
    ns_kernel_policies_sync || { error "the kernel namespaces' NetworkPolicies could not be applied"; return 1; }
    if ns_kernel_policies_wanted; then
        success "kernel NetworkPolicies applied (ingress refused unless listed, no internet where none is needed; spec.networkPolicies.kernel: false on the Cluster claim removes them)"
    else
        info "kernel NetworkPolicies are off (spec.networkPolicies.kernel on the Cluster claim; docs/reference/install.md)"
    fi

    # The address each way in is given at, before anything is installed that
    # has to be given it: the vault's pod is not restarted for an address
    # that arrives later. The mail namespace is the Cluster claim's, so on a
    # fresh cluster its way in follows the claim (C-01).
    gentian_ways_in_ensure || { error "the platform's Services of the ways in could not be created"; return 1; }
    local way address
    for way in ${GENTIAN_WAYS_IN}; do
        address="$(gentian_way_in_address "${way}")"
        [[ -z "${address}" ]] || success "way in ${way}  ${address}"
    done
}

destroy() {
    # Last in reverse order, so most of what was inside has already gone.
    # _delete_namespace deletes the rest, strips the finalizers of what will
    # not go, and finalizes the namespace only once it is empty. Called for a
    # namespace that no longer exists as well: objects stored under a removed
    # namespace are exactly what it finds and deletes there.
    local ns rc=0
    for ns in $(ns_kernel_all); do
        _delete_namespace "${ns}" || rc=1
    done
    _a01_remove_orphaned_webhooks
    return "${rc}"
}

# Admission webhooks whose service lived in a namespace this purge removed.
#
# The configurations are cluster-scoped, so deleting the namespace of the
# controller that answers them -- Kyverno in kernel-admission, cert-manager in
# kernel-edge, CNPG in kernel-data, Crossplane in kernel-provisioning -- left
# them pointing at nothing, most with failurePolicy Fail. Kyverno's then
# refused every pod outside the kernel tier: the purge left a cluster that
# could not start a pod in default. Only configurations whose service
# namespace is one of the platform's and is gone are removed; another
# product's webhook is not this installer's to touch.
_a01_remove_orphaned_webhooks() {
    local kind name svc_ns
    for kind in validatingwebhookconfiguration mutatingwebhookconfiguration; do
        while IFS=$'\t' read -r name svc_ns; do
            [[ -n "${name}" && -n "${svc_ns}" ]] || continue
            kubectl get namespace "${svc_ns}" >/dev/null 2>&1 && continue
            kubectl delete "${kind}" "${name}" --ignore-not-found >/dev/null 2>&1 &&
                info "  removed ${kind} ${name} (its service namespace ${svc_ns} is gone)"
        done < <(kubectl get "${kind}" -o json 2>/dev/null | jq -r '
            .items[] | .metadata.name as $n
            | [.webhooks[]? | .clientConfig.service.namespace // empty
               | select(test("^(kernel|system|tenant)-"))] | unique | .[]
            | [$n, .] | @tsv' 2>/dev/null || true)
    done
}
