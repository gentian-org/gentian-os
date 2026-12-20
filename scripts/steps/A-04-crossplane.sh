#!/usr/bin/env bash
# step: A-04-crossplane
# phase: control-plane
# credentials: none
# requires: A-01-namespaces
# provides: Crossplane core and its CRDs in the provisioning namespace, without the default policy that activates every provider resource type
# mutates: the provisioning namespace, Crossplane CRDs, cluster-scoped RBAC
# pins: crossplane

# Which provider resource types exist.
#
# The chart's default (provider.defaultActivations: ["*"]) has Crossplane's
# init container create a ManagedResourceActivationPolicy named "default" that
# activates every type of every provider: several hundred CRDs, of which the
# platform uses a few dozen, each costing API-server memory. With an empty
# list the init container creates no such policy, and the types that exist are
# the ones crossplane/providers/activation.yaml names (applied by B-05).
#
# --set-json, not --set: `--set provider.defaultActivations={}` reaches the
# chart as a list holding one empty string, which renders `--activation ""`
# and creates the default policy after all, with an entry that matches nothing.
#
# CROSSPLANE_ACTIVATE_ALL=true in install.env is the way back: the chart's own
# default, every type activated. It is there for a fresh install that waits on
# a type missing from activation.yaml.
#
# One direction only. Crossplane never deactivates a type, and the init
# container leaves an existing "default" policy alone -- so a cluster that was
# installed with every type keeps every type, whatever is passed here.
_a04_activate_all() {
    [[ "${CROSSPLANE_ACTIVATE_ALL:-false}" == "true" ]]
}

# The value itself, one place for apply() and the tests to read.
_a04_default_activations() {
    if _a04_activate_all; then printf '%s' '["*"]'; else printf '%s' '[]'; fi
}

# What Crossplane and its RBAC manager ask the scheduler to set aside, and
# how much Crossplane may hold, at the cluster's size (kernel/sizes.yaml): the
# chart's own figures are one size for every cluster, a request of 256Mi for
# a process that holds over 600Mi at rest and a limit it meets as the number
# of composed objects grows. One helm argument per line.
_a04_size_args() {
    local cpu memory limit
    cpu="$(gentian_size crossplane cpu)" && memory="$(gentian_size crossplane memory)" &&
        limit="$(gentian_size crossplane memoryLimit)" || return 1
    printf '%s\n' --set-string "resourcesCrossplane.requests.cpu=${cpu}" \
        --set-string "resourcesCrossplane.requests.memory=${memory}" \
        --set-string "resourcesCrossplane.limits.memory=${limit}"
    cpu="$(gentian_size crossplane-rbac-manager cpu)" && memory="$(gentian_size crossplane-rbac-manager memory)" || return 1
    printf '%s\n' --set-string "resourcesRBACManager.requests.cpu=${cpu}" \
        --set-string "resourcesRBACManager.requests.memory=${memory}"
}

# _a04_sizes_current -- both Deployments carry the requests of the cluster's
# size, so a claim whose size changed re-runs the step.
_a04_sizes_current() {
    local ns want; ns="$(ns_kernel provisioning)"
    want="$(gentian_size crossplane memory) $(gentian_size crossplane memoryLimit)" || return 1
    [[ "$(kubectl get deployment crossplane -n "${ns}" -o jsonpath='{.spec.template.spec.containers[0].resources.requests.memory} {.spec.template.spec.containers[0].resources.limits.memory}' 2>/dev/null)" == "${want}" ]] || return 1
    want="$(gentian_size crossplane-rbac-manager memory)" || return 1
    [[ "$(kubectl get deployment crossplane-rbac-manager -n "${ns}" -o jsonpath='{.spec.template.spec.containers[0].resources.requests.memory}' 2>/dev/null)" == "${want}" ]]
}

check() {
    _a04_sizes_current &&
    helm_pinned_ok crossplane crossplane provisioning &&
        kubectl get crd compositeresourcedefinitions.apiextensions.crossplane.io >/dev/null 2>&1 &&
        helm_deployments_available provisioning crossplane crossplane-rbac-manager || return 1
    # The way back has to reach a cluster that was installed without it: the
    # release is at the pinned version either way, so ask for the policy the
    # init container creates when every type is wanted.
    if _a04_activate_all; then
        kubectl get managedresourceactivationpolicies.apiextensions.crossplane.io default >/dev/null 2>&1 || return 1
    fi
    return 0
}

apply() {
    banner "Crossplane"
    if _a04_activate_all; then
        warn "CROSSPLANE_ACTIVATE_ALL=true: every resource type of every provider is installed (several hundred CRDs)."
    fi
    local sizes=() arg
    while IFS= read -r arg; do sizes+=("${arg}"); done < <(_a04_size_args) || true
    ((${#sizes[@]} == 10)) || { error "Crossplane: no requests for it at this cluster's size."; return 1; }
    helm_pinned crossplane crossplane provisioning \
        --set-json "provider.defaultActivations=$(_a04_default_activations)" \
        "${sizes[@]}"
}

destroy() {
    helm uninstall crossplane -n "$(ns_kernel provisioning)" >/dev/null 2>&1 || true
}
