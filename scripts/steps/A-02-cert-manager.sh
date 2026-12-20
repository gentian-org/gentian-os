#!/usr/bin/env bash
# step: A-02-cert-manager
# phase: control-plane
# credentials: none
# requires: A-01-namespaces
# provides: cert-manager controller and its CRDs in the edge namespace
# mutates: the edge namespace, cert-manager CRDs, cluster-scoped RBAC
# pins: cert-manager

check() {
    helm_pinned_ok cert-manager cert-manager edge &&
        kubectl get crd certificates.cert-manager.io >/dev/null 2>&1 &&
        helm_deployments_available edge cert-manager cert-manager-cainjector cert-manager-webhook
}

apply() {
    banner "cert-manager"
    # DNS-01 challenges are checked through the cluster's DNS unless the
    # claim names resolvers (certificates.dns01RecursiveNameservers), which
    # A-05 passes to this release.
    helm_pinned cert-manager cert-manager edge \
        --set crds.enabled=true
}

destroy() {
    # Shared cluster infrastructure: removing it discards every certificate,
    # and Let's Encrypt allows five per identifier set per week.
    if [[ "${GENTIAN_PURGE_CLUSTER_INFRA:-0}" != "1" ]]; then
        info "Keeping cert-manager (shared cluster infrastructure; --cluster-infra removes it)."
        return 0
    fi
    helm uninstall cert-manager -n "$(ns_kernel edge)" >/dev/null 2>&1 || true
}
