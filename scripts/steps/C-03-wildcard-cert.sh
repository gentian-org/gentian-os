#!/usr/bin/env bash
# step: C-03-wildcard-cert
# phase: platform
# credentials: none
# requires: C-02-appsets
# provides: the cluster issuers and the wildcard certificate for *.<kernelDomain>, copied into the namespaces that terminate TLS for a kernel host
# mutates: ClusterIssuers, the Certificate in cert-manager (a cert.gardener.cloud Certificate where the DNS provider's shoot issues them), and wildcard-tls Secrets in the edge and gitops namespaces and, where the cluster runs its own mail, the mail namespace; on this host, the kept copy of the wildcard under ~/.gentian/certs

# The Gateway's listener reads wildcard-tls from its own namespace: without it
# the listener is invalid and the Gateway is never programmed, whatever else
# is right.

# Postfix and Dovecot present it too, for smtp.<kernelDomain> and
# imap.<kernelDomain>, and read it from their own namespace. That namespace
# exists only where mail.serviceMode is internal; the copy skips a namespace the
# cluster does not have, and apply() refuses to go on without one it should.
#
# This step makes the first copies. Once the operator runs, it keeps them equal
# to the certificate as it is renewed (internal/controller/
# kernel_wildcard_copies.go, the same three namespaces); check() still reports
# a copy that differs.
_v5_wildcard_targets() { echo "$(ns_kernel edge) $(ns_kernel gitops) $(ns_system mail)"; }

check() {
    # The claim says which provider hosts the zone, not the environment: a
    # --status pass carries no DNS_PROVIDER and would otherwise report a
    # cluster that is serving the certificate as undefined.
    if gentian_kernel_wildcard_issued_by_gardener; then
        kernel_wildcard_current || return "${CHECK_MISSING}"
        GENTIAN_WILDCARD_TARGETS="$(_v5_wildcard_targets)" kernel_wildcard_propagated
        return
    fi
    gentian_dns_provider_solves || return "${CHECK_UNDEFINED}"
    # Issued by the issuer the claim names now. A switch from staging to
    # production otherwise left the staging certificate in place for good:
    # it was still there and still propagated, which was all this asked.
    [[ "$(kubectl get certificate wildcard-kernel -n "$(gentian_cert_manager_namespace)" \
        -o jsonpath='{.spec.issuerRef.name}' 2>/dev/null)" == "$(gentian_dns01_cluster_issuer_name)" ]] \
        || return "${CHECK_MISSING}"
    # And issued by it: during a reissue the old certificate is still in the
    # Secret and already copied everywhere, which the comparison below
    # cannot tell from done.
    kernel_wildcard_current || return "${CHECK_MISSING}"
    GENTIAN_WILDCARD_TARGETS="$(_v5_wildcard_targets)" kernel_wildcard_propagated
}

apply() {
    export SERVICES_NAMESPACE GENTIAN_WILDCARD_TARGETS OPENBAO_NAMESPACE
    SERVICES_NAMESPACE="$(ns_kernel edge)"
    GENTIAN_WILDCARD_TARGETS="$(_v5_wildcard_targets)"
    OPENBAO_NAMESPACE="$(ns_kernel secrets)"
    # Composed from the Cluster claim, and delivered by C-02 before this runs.
    # Missing here, the copy would be skipped and check() satisfied, with
    # Postfix (and Dovecot, where mailboxes are hosted) held on a Secret
    # nothing is going to write. Postfix runs on every cluster.
    if ! kubectl get namespace "$(ns_system mail)" >/dev/null 2>&1; then
        error "The namespace $(ns_system mail) does not exist; Postfix runs there on every cluster."
        error "  The Cluster claim composes it; C-02 waits for it. Re-run once it is there."
        return 1
    fi
    install_kernel_wildcard
}

destroy() {
    local ns
    # Before the namespace that holds it goes: the next install reuses it.
    save_kernel_wildcard
    for ns in $(_v5_wildcard_targets); do
        kubectl delete secret wildcard-tls -n "${ns}" --ignore-not-found >/dev/null 2>&1 || true
    done
}
