#!/usr/bin/env bash
# step: C-01-cluster-claim
# phase: platform
# credentials: none
# requires: B-06-crossplane-definitions
# provides: the Cluster claim of clusters/<cluster>/kernel/claims/cluster.yaml applied and its composite structurally Ready — the vault's Kubernetes auth and roles, the ESO ClusterSecretStore, the kernel config; the Keycloak-dependent parts follow Keycloak (C-02); the platform's Service of the submission way in (in-submission) in the mail namespace the claim composes, made where it is missing
# mutates: the Cluster claim in the provisioning namespace and everything its composition creates; the Service in-submission in the mail namespace where it is missing

# The claim comes from the deployments checkout, written by the installer's
# own scaffold (step 0 of install.sh) so every cluster's claim has one shape.

check() {
    local claim xr
    claim="$(gentian_cluster_claim_name 2>/dev/null)" || return 1
    xr="$(kubectl get cluster.gentianos.io "${claim}" -n "$(ns_kernel provisioning)" -o jsonpath='{.spec.resourceRef.name}' 2>/dev/null)"
    [[ -n "${xr}" ]] || return 1
    # Fully Ready once Keycloak answers (the identity ApplicationSet, C-02); until then,
    # everything that does not depend on Keycloak — the same criterion the
    # apply waits for.
    { kubectl get "xcluster.gentianos.io/${xr}" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null | grep -q True ||
        xcluster_structural_ready "${xr}"; } &&
        gentian_ways_in_present
}

apply() {
    export CROSSPLANE_NAMESPACE OPENBAO_NAMESPACE
    CROSSPLANE_NAMESPACE="$(ns_kernel provisioning)"
    OPENBAO_NAMESPACE="$(ns_kernel secrets)"
    apply_cluster_xr
    _c01_submission_way_in
    _c01_resync_after_store
}

# The address mail is submitted at inside the cluster, before Keycloak is
# installed (C-02): its pods are given the submission name there. The mail
# namespace is this claim's, so the Service A-01 makes for the other ways in
# is made here for this one.
_c01_submission_way_in() {
    gentian_way_in_ensure submission || { error "the Service of the submission way in could not be created in $(ns_system mail)"; return 1; }
}

# The ExternalSecrets B-08 re-synced could not come good then: they read
# through the openbao ClusterSecretStore, which this step composes. Nothing
# nudged them again once it existed, so the DNS-01 credential -- and with it
# the wildcard's issuer -- waited out External Secrets' own backoff. Now the
# store is waited for and the same re-sync runs once more.
_c01_resync_after_store() {
    local deadline=$(( SECONDS + 180 ))
    until [[ "$(kubectl get clustersecretstore openbao \
        -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)" == "True" ]]; do
        if (( SECONDS > deadline )); then
            warn "The openbao ClusterSecretStore is not Ready after 3 minutes; ExternalSecrets"
            warn "  that failed before it existed sync on their own backoff."
            return 0
        fi
        sleep 5
    done
    resync_credential_consumers
}

destroy() {
    local claim
    claim="$(gentian_cluster_claim_name 2>/dev/null)" || return 0
    kubectl delete cluster.gentianos.io "${claim}" -n "$(ns_kernel provisioning)" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}
