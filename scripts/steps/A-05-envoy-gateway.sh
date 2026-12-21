#!/usr/bin/env bash
# step: A-05-envoy-gateway
# phase: control-plane
# credentials: none
# requires: A-01-namespaces
# provides: Envoy Gateway controller answering for the kernel's GatewayClass name, and the Gateway API CRDs, in the edge namespace; the GatewayClasses gentian-envoy-out (outgoing connections, EnvoyProxy gentian-outgoing) and gentian-envoy-inside (inside entries, EnvoyProxy gentian-inside, a ClusterIP Service only)
# mutates: the edge namespace, Gateway API CRDs, cluster-scoped RBAC
# pins: envoy-gateway

# The controller, and the EnvoyProxy its GatewayClass points at. The Gateway
# objects themselves (authenticated and perimeter) are kernel resources the
# operator reconciles from the Cluster claim; the installer does not create
# what it would then have to keep in step with the claim.
#
# The EnvoyProxy belongs here because it shapes the data plane a Gateway gets,
# and it has to exist before the operator creates one: a Service's address is
# honored at creation only.

# _a05_sizes_current -- each fleet's EnvoyProxy carries the requests of the
# cluster's size (kernel/sizes.yaml), so a claim whose size changed re-runs
# the step.
_a05_sizes_current() {
    local fleet want
    for fleet in edge inside outgoing; do
        want="$(gentian_size "gateway-${fleet}" cpu) $(gentian_size "gateway-${fleet}" memory)" || return 1
        [[ "$(kubectl get envoyproxy "gentian-${fleet}" -n "$(ns_kernel edge)" \
            -o jsonpath='{.spec.provider.kubernetes.envoyDeployment.container.resources.requests.cpu} {.spec.provider.kubernetes.envoyDeployment.container.resources.requests.memory}' 2>/dev/null)" == "${want}" ]] || return 1
    done
}

check() {
    helm_pinned_ok envoy-gateway envoy-gateway edge &&
        kubectl get crd gateways.gateway.networking.k8s.io >/dev/null 2>&1 &&
        helm_deployments_available edge envoy-gateway &&
        # The definitions are this release's, not ones an earlier install left.
        envoy_gateway_crds_current &&
        # The name it answers for, not merely that it is installed.
        [[ "$(kubectl get configmap envoy-gateway-config -n "$(ns_kernel edge)" -o jsonpath='{.data.envoy-gateway\.yaml}' 2>/dev/null | grep -c "${GENTIAN_GATEWAY_CONTROLLER_NAME}")" != "0" ]] &&
        kubectl get envoyproxy gentian-edge -n "$(ns_kernel edge)" >/dev/null 2>&1 &&
        # The class for outgoing connections and the EnvoyProxy it points at.
        kubectl get envoyproxy gentian-outgoing -n "$(ns_kernel edge)" >/dev/null 2>&1 &&
        [[ "$(kubectl get gatewayclass gentian-envoy-out -o jsonpath='{.spec.parametersRef.name}' 2>/dev/null)" == "gentian-outgoing" ]] &&
        # The class for inside entries and the EnvoyProxy it points at.
        kubectl get envoyproxy gentian-inside -n "$(ns_kernel edge)" >/dev/null 2>&1 &&
        [[ "$(kubectl get gatewayclass gentian-envoy-inside -o jsonpath='{.spec.parametersRef.name}' 2>/dev/null)" == "gentian-inside" ]] &&
        # The session filter ahead of the bouncer, which is what the operator's
        # policies and the bouncer assume.
        edge_filter_order_ok &&
        # The access log has the fields of this release's format.
        edge_access_log_current &&
        # The edge's two proxies never share a node.
        edge_spread_current &&
        # The edge's Service carries its platform's annotations and the
        # claim's, as this release renders them.
        edge_annotations_current &&
        # The proxies' requests are those of the cluster's size.
        _a05_sizes_current &&
        [[ -n "$(kubectl get gatewayclass "${GENTIAN_GATEWAY_CLASS_NAME:-gentian-envoy}" -o jsonpath='{.spec.parametersRef.name}' 2>/dev/null)" ]]
}

apply() {
    banner "Envoy Gateway"
    # The controller answers for one GatewayClass name, and the kernel's class
    # names this one (kernel/manifests/gateway/gatewayclass.yaml). Installed
    # with the default name, the controller ignores the kernel's Gateway and
    # the Gateway waits for a controller that is running but not listening.
    #
    # The CRDs first: Helm installs a chart's CRDs once and never upgrades
    # them, so on a cluster that has an earlier release this is the only thing
    # that brings the definitions forward.
    #
    # How the data plane is reached is not a value of this chart. It is the
    # EnvoyProxy's, applied below; the chart's own Service is the controller's.
    #
    # No topology injector. The chart would otherwise register a mutating
    # webhook on every pod binding in this namespace, to tell a proxy which
    # zone its node is in. Nothing here routes by zone, the edge namespace
    # holds more than proxies, and the webhook is a Helm hook: an uninstall
    # leaves it behind, pointing at a Service that is gone.
    apply_envoy_gateway_crds || return 1
    helm_pinned envoy-gateway envoy-gateway edge \
        --set "config.envoyGateway.gateway.controllerName=${GENTIAN_GATEWAY_CONTROLLER_NAME}" \
        --set deployment.replicas=1 \
        --set topologyInjector.enabled=false || return 1

    ENVOY_GATEWAY_NAMESPACE="$(ns_kernel edge)" apply_edge_envoyproxy
}

destroy() {
    helm uninstall envoy-gateway -n "$(ns_kernel edge)" >/dev/null 2>&1 || true
}
