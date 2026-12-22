#!/usr/bin/env bash
# step: B-05-crossplane-providers
# phase: secrets
# credentials: none
# requires: B-04-vault-auth
# provides: the activation policy naming the provider resource types the platform uses, from this checkout, and those types as established CRDs; Crossplane providers kubernetes, helm and vault with their ProviderConfigs, in the provisioning namespace, from this checkout, until the gentian-providers Application delivers them, and each provider's requests at the cluster's size, which that Application then renders too; provider-helm's second ProviderConfig tenant-apps, acting as the narrow account tenant apps are installed as
# mutates: the ManagedResourceActivationPolicy gentian-platform, Provider packages, cluster-scoped RBAC for the providers, the ServiceAccount provider-helm-tenant-apps and the Secret provider-helm-tenant-apps (a kubeconfig holding no credential) in the provisioning namespace, ProviderConfigs, and a Release whose install a provider-helm restart cut off (its pending-install Helm record and its create-pending mark)

# The CRDs the three providers install, which their ProviderConfigs are
# instances of. Named rather than discovered: a list that is written down is
# one a reader can check against provider-configs.yaml.
_V5_PROVIDER_CRDS=(
    "providerconfigs.kubernetes.crossplane.io"
    "providerconfigs.helm.crossplane.io"
    "providerconfigs.vault.upbound.io"
)

# Which provider resource types exist: crossplane/providers/activation.yaml.
#
# A-04 installs Crossplane without the policy that activates every type, so a
# provider that declares safe-start (vault, keycloak) gets only the types this
# policy names. It is applied before the providers, so that a provider's types
# are activated as its package installs them rather than a reconcile later.
_B05_ACTIVATION_FILE="${SCRIPT_DIR}/crossplane/providers/activation.yaml"
_B05_ACTIVATION_KIND="managedresourceactivationpolicies.apiextensions.crossplane.io"

_b05_activation_names() {
    yq_get 'select(.kind == "ManagedResourceActivationPolicy") | .metadata.name' "${_B05_ACTIVATION_FILE}"
}

# The types the policy names that have to turn up as CRDs. A wildcard entry
# names no single CRD and is not waited for.
_b05_activated_types() {
    yq_get 'select(.kind == "ManagedResourceActivationPolicy") | .spec.activate[]' "${_B05_ACTIVATION_FILE}" \
        | grep -v '[*?[]' || true
}

_b05_activation_sha() { sha256_of "${_B05_ACTIVATION_FILE}" | cut -c1-16; }

# Existence is not enough, for the reason B-06 gives for Compositions: a list
# that grew in the checkout and was not re-applied leaves the new type off
# while the step reports satisfied. The applied file's checksum is recorded on
# the policy and compared.
_b05_activation_current() {
    local name
    for name in $(_b05_activation_names); do
        [[ "$(kubectl get "${_B05_ACTIVATION_KIND}" "${name}" -o jsonpath='{.metadata.annotations.gentianos\.io/source-sha}' 2>/dev/null)" == "$(_b05_activation_sha)" ]] || return 1
    done
    return 0
}

# The provider roles, compared the same way. A kind added to the roles in the
# checkout (provider-kubernetes-kinds.yaml) was otherwise never applied: the
# step found the providers healthy and skipped, and the API server went on
# refusing every object of that kind. The checksum is recorded on the role
# provider-kubernetes is bound to.
_B05_RBAC_FILE="${SCRIPT_DIR}/crossplane/providers/provider-rbac.yaml"
_B05_RBAC_ROLE="gentian-provider-kubernetes"
_b05_rbac_sha() { sha256_of "${_B05_RBAC_FILE}" | cut -c1-16; }

_b05_rbac_current() {
    [[ "$(kubectl get clusterrole "${_B05_RBAC_ROLE}" -o jsonpath='{.metadata.annotations.gentianos\.io/source-sha}' 2>/dev/null)" == "$(_b05_rbac_sha)" ]]
}

# The providers with their runtime configs and functions, and their
# ProviderConfigs, compared the same way. A runtime config changed in the
# checkout (an environment variable, an argument) was otherwise never applied:
# the packages and the sizes were current and the providers healthy, so the
# step skipped. The checksum of both files is recorded on provider-kubernetes.
_B05_PROVIDER_FILES=(
    "${SCRIPT_DIR}/crossplane/providers/providers.yaml"
    "${SCRIPT_DIR}/crossplane/providers/provider-configs.yaml"
)
_B05_PROVIDERS_MARK="provider.pkg.crossplane.io/provider-kubernetes"
_b05_providers_sha() { sha256_of <(cat "${_B05_PROVIDER_FILES[@]}") | cut -c1-16; }

_b05_providers_current() {
    [[ "$(kubectl get "${_B05_PROVIDERS_MARK}" -o jsonpath='{.metadata.annotations.gentianos\.io/source-sha}' 2>/dev/null)" == "$(_b05_providers_sha)" ]]
}

_b05_crd_established() {
    [[ "$(kubectl get crd "$1" -o jsonpath='{.status.conditions[?(@.type=="Established")].status}' 2>/dev/null)" == "True" ]]
}

# _b05_wait_activated_types -- every type the policy names, as an established
# CRD, or a failure that says which is missing and what to do.
#
# Polled rather than `kubectl wait`: the CRD does not exist until Crossplane
# has installed the provider's package and acted on the policy, and `kubectl
# wait` on a name that does not exist yet fails at once. Without this wait a
# missing type shows up much later and somewhere else -- as a composite that
# never becomes Ready.
_b05_wait_activated_types() {
    local deadline missing crd
    deadline=$((SECONDS + ${GENTIAN_ACTIVATION_TIMEOUT:-600}))
    info "waiting for the activated provider resource types to be Established"
    while :; do
        missing=""
        for crd in $(_b05_activated_types); do
            _b05_crd_established "${crd}" || missing+="${crd} "
        done
        [[ -z "${missing}" ]] && return 0
        (( SECONDS < deadline )) || break
        sleep 5
    done
    error "These provider resource types are in crossplane/providers/activation.yaml but did not appear as CRDs:"
    for crd in ${missing}; do error "    ${crd}"; done
    error "  See what Crossplane holds:  kubectl get mrd | grep -v Active ; kubectl get mrap ; kubectl get providers"
    error "  A provider that is not Healthy has not installed its types yet -- run the installer again."
    error "  To install every type of every provider instead, as before: CROSSPLANE_ACTIVATE_ALL=true in install.env,"
    error "  then run the installer again."
    return 1
}

# The functions declared in crossplane/providers/providers.yaml, read from the
# file so the wait cannot fall behind what is installed.
_v5_function_names() {
    yq_get 'select(.kind == "Function") | .metadata.name' \
        "${SCRIPT_DIR}/crossplane/providers/providers.yaml"
}

# The provider manifests name the provisioning namespace and the vault's
# address as kernel/namespaces.yaml has them.
_v5_providers_apply() {
    _b05_sized "${SCRIPT_DIR}/crossplane/providers/${1:?file}" | _kubectl_retry apply -f -
}

# _b05_runtime_configs <file> -- the providers a file's runtime configs size:
# <name> for every DeploymentRuntimeConfig <name>-config.
_b05_runtime_configs() {
    sed -n '/^kind: DeploymentRuntimeConfig$/,/^spec:/s/^  name: \(.*\)-config$/\1/p' "$1"
}

# _b05_sized <file> -- the file with each provider's requests at the cluster's
# size. providers.yaml carries the requests of size small, so a reader of the
# file sees real figures; here the cpu and memory under every runtime config's
# requests are replaced with the row of kernel/sizes.yaml that the claim's
# spec.size names. A runtime config <name>-config sizes provider-<name>. A
# file without runtime configs passes through unchanged.
_b05_sized() {
    local file="$1" name cpu memory sizes=""
    while IFS= read -r name; do
        cpu="$(gentian_size "provider-${name}" cpu)" || return 1
        memory="$(gentian_size "provider-${name}" memory)" || return 1
        sizes+="${name} ${cpu} ${memory}"$'\n'
    done < <(_b05_runtime_configs "${file}")
    # Through the environment: macOS awk refuses a -v value with a newline.
    B05_SIZES="${sizes}" awk '
        BEGIN { sizes = ENVIRON["B05_SIZES"]; n = split(sizes, row, "\n"); for (i = 1; i <= n; i++) { split(row[i], f, " "); if (f[1] != "") { cpu[f[1]] = f[2]; mem[f[1]] = f[3] } } }
        /^---/ { config = ""; kind = ""; in_requests = 0 }
        /^kind: / { kind = $2 }
        kind == "DeploymentRuntimeConfig" && config == "" && /^  name: .*-config$/ { config = $2; sub(/-config$/, "", config) }
        /^ *requests:$/ { in_requests = (config in cpu) }
        in_requests && /^ *cpu: / { sub(/cpu: .*/, "cpu: " cpu[config]) }
        in_requests && /^ *memory: / { sub(/memory: .*/, "memory: " mem[config]); in_requests = 0 }
        { print }
    ' "${file}"
}

# The kubeconfig of provider-helm's ProviderConfig tenant-apps
# (provider-configs.yaml): the provider pod's own token, and the API server
# asked to act as provider-helm-tenant-apps, which holds rights only inside
# tenant namespaces (provider-rbac.yaml). It holds no credential: the token
# file is the pod's own and the cluster's CA is public. The CA is given as
# data because the provider reads no file a kubeconfig names but the token.
_B05_TENANT_APPS="provider-helm-tenant-apps"

_b05_tenant_apps_kubeconfig() {
    local ns ca
    ns="$(ns_kernel provisioning)"
    ca="$(kubectl get configmap kube-root-ca.crt -n "${ns}" -o jsonpath='{.data.ca\.crt}' 2>/dev/null)" || return 1
    [[ -n "${ca}" ]] || return 1
    printf '%s\n' \
        "apiVersion: v1" \
        "kind: Config" \
        "clusters:" \
        "- name: in-cluster" \
        "  cluster:" \
        "    server: https://kubernetes.default.svc" \
        "    certificate-authority-data: $(printf '%s\n' "${ca}" | base64 | tr -d '\n')" \
        "users:" \
        "- name: tenant-apps" \
        "  user:" \
        "    tokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token" \
        "    as: system:serviceaccount:${ns}:${_B05_TENANT_APPS}" \
        "contexts:" \
        "- name: tenant-apps" \
        "  context:" \
        "    cluster: in-cluster" \
        "    user: tenant-apps" \
        "current-context: tenant-apps"
}

# Whether the Secret holds the kubeconfig as this cluster's CA has it now.
_b05_tenant_apps_current() {
    local want have
    want="$(_b05_tenant_apps_kubeconfig)" || return 1
    have="$(kubectl get secret "${_B05_TENANT_APPS}" -n "$(ns_kernel provisioning)" \
        -o jsonpath='{.data.kubeconfig}' 2>/dev/null | base64 -d 2>/dev/null)" || return 1
    [[ "${have}" == "${want}" ]]
}

_b05_tenant_apps_apply() {
    local kubeconfig
    if ! kubeconfig="$(_b05_tenant_apps_kubeconfig)"; then
        error "No kube-root-ca.crt in $(ns_kernel provisioning): the tenant-apps kubeconfig cannot be written."
        return 1
    fi
    printf '%s\n' "${kubeconfig}" |
        kubectl create secret generic "${_B05_TENANT_APPS}" -n "$(ns_kernel provisioning)" \
            --from-file=kubeconfig=/dev/stdin --dry-run=client -o yaml |
        _kubectl_retry apply --server-side --force-conflicts -f - >/dev/null
}

# _b05_packages_current -- every provider and function the checkout declares
# runs the package it declares. The health checks below say the packages
# are up, not which they are: a pin bumped in providers.yaml was otherwise
# never applied to a cluster that already had healthy providers, and the
# cluster stayed on the old package for good (docs/concepts/versioning.md).
# Read off the file itself (_b05_declared_packages), so no YAML tool is
# needed: the file is this repository's and has one shape.
_b05_declared_packages() {
    awk '
        /^kind:/ { kind = $2 }
        /^  name:/ && kind != "" && name == "" { name = $2 }
        /^  package:/ { if (kind == "Provider" || kind == "Function") print kind "\t" name "\t" $2; name = "" }
        /^---/ { kind = ""; name = "" }
    ' "${SCRIPT_DIR}/crossplane/providers/providers.yaml"
}
_b05_packages_current() {
    local kind name want have
    while IFS=$'\t' read -r kind name want; do
        [[ -n "${name}" ]] || continue
        have="$(kubectl get "$(to_lower "${kind}").pkg.crossplane.io" "${name}" -o jsonpath='{.spec.package}' 2>/dev/null)" || return 1
        [[ "${have}" == "${want}" ]] || return 1
    done < <(_b05_declared_packages)
    return 0
}

# The vault provider signs in as its own account (B-04) and holds no token.
# A cluster installed before that has a ProviderConfig reading a token from a
# Secret, a provider running as the account Crossplane named, and the Secret;
# all three are here so that such a cluster is not reported satisfied.
_B05_VAULT_TOKEN_SECRET="openbao-crossplane-token"

_b05_vault_signin_current() {
    local ns
    ns="$(ns_kernel provisioning)"
    [[ "$(kubectl get providerconfig.vault.upbound.io/openbao -o jsonpath='{.spec.credentials.source}' 2>/dev/null)" == "Kubernetes" ]] || return 1
    # The pod, not the Deployment: Crossplane labels the pods it runs for a
    # provider and leaves the Deployment itself without a label to find it by.
    [[ "$(kubectl get pods -n "${ns}" -l pkg.crossplane.io/provider=provider-vault \
        -o jsonpath='{.items[0].spec.serviceAccountName}' 2>/dev/null)" == "${VAULT_PROVIDER_SA}" ]] || return 1
    ! kubectl get secret "${_B05_VAULT_TOKEN_SECRET}" -n "${ns}" >/dev/null 2>&1
}

# The token an earlier install left for the provider. Nothing reads it once
# the ProviderConfig is applied. It is revoked with itself where the vault
# still accepts it, then the Secret goes.
_b05_drop_vault_token() {
    local ns token addr
    ns="$(ns_kernel provisioning)"
    kubectl get secret "${_B05_VAULT_TOKEN_SECRET}" -n "${ns}" >/dev/null 2>&1 || return 0
    token="$(kubectl get secret "${_B05_VAULT_TOKEN_SECRET}" -n "${ns}" -o jsonpath='{.data.credentials}' 2>/dev/null \
        | base64 -d 2>/dev/null | jq -r '.token // empty' 2>/dev/null || true)"
    if [[ -n "${token}" ]] && addr="$(gentian_service_addr openbao "$(ns_kernel secrets)" 8200 https 2>/dev/null)"; then
        bao_curl -s -o /dev/null --max-time 10 -X POST -H @<(printf 'X-Vault-Token: %s\n' "${token}") \
            "${addr}/v1/auth/token/revoke-self" || true
    fi
    kubectl delete secret "${_B05_VAULT_TOKEN_SECRET}" -n "${ns}" --ignore-not-found >/dev/null
    success "The provider's earlier vault token Secret is removed."
}

# _b05_sizes_current -- every provider's runtime config carries the requests
# of the cluster's size, so a claim whose size changed re-runs the step.
#
# Not asked once the gentian-providers Application exists: it renders the
# requests from the size table of the release the cluster follows, which
# need not be this checkout's, and a step that compared would write this
# checkout's figures for Argo CD to write its own back.
_b05_sizes_current() {
    local name want
    kubectl get application "gentian-providers-${GENTIAN_DEPLOYMENTS_STAGE:-dev}" -n "$(ns_kernel gitops)" >/dev/null 2>&1 && return 0
    while IFS= read -r name; do
        want="$(gentian_size "provider-${name}" cpu) $(gentian_size "provider-${name}" memory)" || return 1
        [[ "$(kubectl get deploymentruntimeconfig.pkg.crossplane.io "${name}-config" \
            -o jsonpath='{.spec.deploymentTemplate.spec.template.spec.containers[0].resources.requests.cpu} {.spec.deploymentTemplate.spec.template.spec.containers[0].resources.requests.memory}' 2>/dev/null </dev/null)" == "${want}" ]] || return 1
    done < <(_b05_runtime_configs "${SCRIPT_DIR}/crossplane/providers/providers.yaml")
}

# _b05_wait_helm_rolled -- provider-helm's pod runs with its runtime config.
#
# A Provider stays Healthy through the restart a changed runtime config causes,
# so waiting for Healthy can return before Crossplane has even rolled the pod.
# This waits until the provider's Deployment carries the runtime config's
# requests, the rollout is done and the pod it replaced is gone, so what comes
# after sees only the pod that stays.
_b05_wait_helm_rolled() {
    local ns rev want have i
    local c='.spec.template.spec.containers[0].resources.requests'
    ns="$(ns_kernel provisioning)"
    want="$(kubectl get deploymentruntimeconfig.pkg.crossplane.io helm-config \
        -o jsonpath="{.spec.deploymentTemplate${c}.cpu} {.spec.deploymentTemplate${c}.memory}" 2>/dev/null </dev/null)"
    for ((i = 0; i < 60; i++)); do
        rev="$(kubectl get provider.pkg.crossplane.io provider-helm -o jsonpath='{.status.currentRevision}' 2>/dev/null </dev/null)"
        if [[ -n "${rev}" ]]; then
            have="$(kubectl get deployment "${rev}" -n "${ns}" -o jsonpath="{${c}.cpu} {${c}.memory}" 2>/dev/null </dev/null)"
            if [[ "${have}" == "${want}" ]]; then
                kubectl rollout status deployment "${rev}" -n "${ns}" --timeout=300s >/dev/null || return 1
                _b05_wait_helm_old_pods_gone "${ns}"
                return
            fi
        fi
        sleep 5
    done
    warn "  provider-helm's Deployment did not take its runtime config within 5 minutes."
    return 1
}

# _b05_wait_helm_old_pods_gone <namespace> -- a rollout is done once the new
# pod is available; the one it replaces may still be shutting down, and may
# still finish what it was doing.
_b05_wait_helm_old_pods_gone() {
    local i
    for ((i = 0; i < 36; i++)); do
        [[ -z "$(kubectl get pods -n "$1" -l pkg.crossplane.io/provider=provider-helm \
            -o jsonpath='{.items[?(@.metadata.deletionTimestamp)].metadata.name}' 2>/dev/null </dev/null)" ]] && return 0
        sleep 5
    done
    warn "  An old provider-helm pod was still shutting down after 3 minutes."
    return 1
}

check() {
    local p pc fn crd
    _b05_activation_current || return 1
    _b05_packages_current || return 1
    _b05_sizes_current || return 1
    for p in provider-kubernetes provider-helm provider-vault; do
        [[ "$(kubectl get provider.pkg.crossplane.io "${p}" -o jsonpath='{.status.conditions[?(@.type=="Healthy")].status}' 2>/dev/null)" == "True" ]] || return 1
    done
    # The functions every Composition calls. A Composition applied while one
    # of them is still installing renders nothing, and B-06 records a
    # source-sha for it anyway -- so a step that never waited would report
    # satisfied over a cluster composing from nothing.
    for fn in $(_v5_function_names); do
        [[ "$(kubectl get function.pkg.crossplane.io "${fn}" -o jsonpath='{.status.conditions[?(@.type=="Healthy")].status}' 2>/dev/null)" == "True" ]] || return 1
    done
    for crd in "${_V5_PROVIDER_CRDS[@]}"; do
        [[ "$(kubectl get crd "${crd}" -o jsonpath='{.status.conditions[?(@.type=="Established")].status}' 2>/dev/null)" == "True" ]] || return 1
    done
    for crd in $(_b05_activated_types); do
        _b05_crd_established "${crd}" || return 1
    done
    for pc in providerconfig.kubernetes.crossplane.io/kubernetes providerconfig.helm.crossplane.io/kubernetes providerconfig.helm.crossplane.io/tenant-apps providerconfig.vault.upbound.io/openbao; do
        kubectl get "${pc}" >/dev/null 2>&1 || return 1
    done
    # The narrow account tenant apps are installed as, and the kubeconfig
    # that makes provider-helm act as it.
    kubectl get serviceaccount "${_B05_TENANT_APPS}" -n "$(ns_kernel provisioning)" >/dev/null 2>&1 || return 1
    _b05_tenant_apps_current || return 1
    _b05_rbac_current || return 1
    _b05_providers_current || return 1
    _b05_vault_signin_current || return 1
    return 0
}

apply() {
    banner "Crossplane providers"
    export CROSSPLANE_NAMESPACE
    CROSSPLANE_NAMESPACE="$(ns_kernel provisioning)"
    # A provider CRD a previous teardown left Terminating is owned by a
    # revision that no longer exists, and the revision this install creates
    # cannot take control of it -- the provider then never becomes healthy.
    _b05_release_terminating_provider_crds
    local p fn crd name
    _kubectl_retry apply -f "${_B05_ACTIVATION_FILE}"
    for name in $(_b05_activation_names); do
        kubectl annotate "${_B05_ACTIVATION_KIND}" "${name}" --overwrite "gentianos.io/source-sha=$(_b05_activation_sha)" >/dev/null
    done
    _v5_providers_apply providers.yaml
    for p in provider-kubernetes provider-helm provider-vault; do
        info "waiting for ${p} to be Healthy"
        kubectl wait provider.pkg.crossplane.io/"${p}" --for=condition=Healthy --timeout=600s >/dev/null
    done
    # Healthy is not Established.
    #
    # A Provider reports Healthy when its pod runs; it creates its own CRDs
    # shortly afterwards. Applying a ProviderConfig in that window fails with
    # "no matches for kind ProviderConfig", and _kubectl_retry does not retry
    # that -- it retries connection errors only, and the cost is a Keycloak
    # Release stuck on a ProviderConfig that was never created.
    for crd in "${_V5_PROVIDER_CRDS[@]}"; do
        info "waiting for ${crd} to be Established"
        wait_crds_established 300 "${crd}" || return 1
    done
    _b05_wait_activated_types || return 1
    _v5_providers_apply provider-rbac.yaml
    kubectl annotate clusterrole "${_B05_RBAC_ROLE}" --overwrite "gentianos.io/source-sha=$(_b05_rbac_sha)" >/dev/null
    _b05_tenant_apps_apply || return 1
    _v5_providers_apply provider-configs.yaml
    _b05_drop_vault_token
    # A Release provider-helm was installing when this step rolled it is left
    # pending for good; it is installed again once the new pod runs.
    info "waiting for provider-helm's rollout"
    _b05_wait_helm_rolled || return 1
    clear_interrupted_helm_installs
    # The functions the Compositions call, before B-06 applies any of them.
    # A Composition whose function is not installed yet renders nothing, and
    # nothing downstream says so.
    for fn in $(_v5_function_names); do
        info "waiting for ${fn} to be Healthy"
        kubectl wait function.pkg.crossplane.io/"${fn}" --for=condition=Healthy --timeout=600s >/dev/null
    done
    # Recorded last, once everything the files declare is applied and up.
    kubectl annotate "${_B05_PROVIDERS_MARK}" --overwrite "gentianos.io/source-sha=$(_b05_providers_sha)" >/dev/null
}

# The managed resources a provider still holds, swept before its ProviderConfig.
#
# A ProviderConfig in use carries the in-use finalizer and refuses deletion
# while any managed resource names it, so `kubectl delete` of the configs hung
# for ever on the first purge that found one. They outlive the steps that made
# them: the operator creates a Release per Component, and by the time this
# step runs the Gentian kinds that owned them are gone, so nothing upstream
# deletes them. Worse, provider-helm reinstalls a Release whose namespace the
# purge already removed, recreating that namespace.
#
# So: ask each provider to delete what it manages while it still runs, give
# it a bounded wait, and strip the finalizers of whatever is left -- this is a
# purge, and the namespaces those releases installed into go with it anyway.
_b05_sweep_managed() {
    local obj ns
    # Every managed resource of every provider -- `managed` is the category
    # Crossplane gives them all. Naming kinds missed the Keycloak provider's.
    kubectl get managed -o name 2>/dev/null | xargs_r kubectl delete --wait=false >/dev/null 2>&1 || true
    wait_until_empty 90 5 kubectl get managed -o name && return 0
    while IFS= read -r obj; do
        [[ -n "${obj}" ]] || continue
        warn "  ${obj} was not released by its provider; removing its finalizer."
        # A Release's target namespace, so one the provider recreated
        # does not outlive the purge.
        ns="$(kubectl get "${obj}" -o jsonpath='{.spec.forProvider.namespace}' 2>/dev/null || true)"
        strip_finalizers "${obj}" >/dev/null
        [[ -z "${ns}" ]] || kubectl delete namespace "${ns}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    done < <(kubectl get managed -o name 2>/dev/null || true)
}

# _b05_provider_configs <kind...> -- every object of the ProviderConfig kinds
# named, in every namespace.
_b05_provider_configs() {
    local crd
    for crd in "$@"; do
        kubectl get "${crd}" -A -o name 2>/dev/null || true
    done
}

# _b05_release_provider_configs -- every ProviderConfig of every provider,
# whoever applied it.
#
# A ProviderConfig carries in-use.crossplane.io while usages name it, and only
# its provider clears that. The Keycloak one is applied by the platform's
# compositions, not by provider-configs.yaml, so it was never deleted here:
# it outlived its provider, held its CRD in Terminating, and the next install's
# provider-keycloak could not take control of that CRD and never became
# healthy -- the Cluster composite then waited 15 minutes on a kind nothing
# served. So: delete them all while the providers still run, wait, strip what
# is left.
_b05_release_provider_configs() {
    local crds crd obj
    crds="$(kubectl get crd -o name 2>/dev/null | sed -n 's|^customresourcedefinition.apiextensions.k8s.io/\(providerconfigs\..*\)$|\1|p' || true)"
    [[ -n "${crds}" ]] || return 0
    for crd in ${crds}; do
        kubectl get "${crd}" -A -o name 2>/dev/null | xargs_r kubectl delete --wait=false >/dev/null 2>&1 || true
    done
    # shellcheck disable=SC2086 # one kind per word, by construction
    wait_until_empty 60 5 _b05_provider_configs ${crds} && return 0
    for crd in ${crds}; do
        while IFS= read -r obj; do
            [[ -n "${obj}" ]] || continue
            warn "  ${obj} kept its in-use finalizer; removing it."
            strip_finalizers "${obj}" >/dev/null
        done < <(kubectl get "${crd}" -o name 2>/dev/null || true)
    done
}

# _b05_release_terminating_provider_crds -- after the providers are gone, a
# provider CRD still Terminating is held by an object whose finalizer nobody
# will clear any more. Clearing it lets the CRD go, so the next install's
# ProviderRevision can create and own it instead of meeting one owned by a
# revision that no longer exists.
_b05_release_terminating_provider_crds() {
    local crd obj
    while IFS= read -r crd; do
        [[ -n "${crd}" ]] || continue
        while IFS= read -r obj; do
            [[ -n "${obj}" ]] || continue
            strip_finalizers "${obj}" >/dev/null
        done < <(kubectl get "${crd}" -A -o name 2>/dev/null || true)
        warn "  ${crd} was left Terminating; released what held it."
    done < <(kubectl get crd -o json 2>/dev/null | jq -r '.items[]
        | select(.metadata.deletionTimestamp != null)
        | select(any(.metadata.ownerReferences[]?; .kind == "ProviderRevision"))
        | .metadata.name' 2>/dev/null || true)
}

destroy() {
    _b05_sweep_managed
    _b05_release_provider_configs
    # Bounded, so a usage nobody can clear is a warning and not a hung purge.
    kubectl delete -f "${SCRIPT_DIR}/crossplane/providers/provider-configs.yaml" --ignore-not-found --timeout=120s >/dev/null 2>&1 \
        || warn "  Some ProviderConfigs did not delete within 2 minutes; the purge continues."
    kubectl delete -f "${SCRIPT_DIR}/crossplane/providers/providers.yaml" --ignore-not-found --timeout=180s >/dev/null 2>&1 || true
    kubectl delete secret "${_B05_TENANT_APPS}" -n "$(ns_kernel provisioning)" --ignore-not-found >/dev/null 2>&1 || true
    _b05_release_terminating_provider_crds
    # Last: the policy goes after the providers whose types it activated.
    kubectl delete -f "${_B05_ACTIVATION_FILE}" --ignore-not-found --timeout=60s >/dev/null 2>&1 || true
}
