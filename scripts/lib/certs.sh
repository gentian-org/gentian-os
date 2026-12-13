#!/usr/bin/env bash
# =============================================================================
# scripts/lib/certs.sh — TLS issuers and wildcard certificates.
# =============================================================================
# Sourced by scripts/lib/load.sh. Do not execute directly.
# =============================================================================

# =============================================================================
# cert-manager's DNS-01 propagation check
#
# Before it asks Let's Encrypt to validate, cert-manager checks the challenge
# TXT record itself: it finds the zone by SOA, the zone's nameservers by NS, and
# asks those. By default it resolves both through the cluster's DNS — which here
# cannot answer for the zone. The CoreDNS hairpin serves the kernel domain from
# a hosts block, and a hosts entry answers EVERY query type for its name, so the
# apex's SOA and NS come back NOERROR and empty. cert-manager finds no
# nameservers, and the challenge reports "not yet propagated" while the record
# sits in the zone — for a new tenant's wildcard and for every renewal alike.
#
# So the release is told to resolve through public resolvers instead. Which ones
# is certificates.dns01RecursiveNameservers on the claim; "cluster" leaves
# cert-manager on the cluster's DNS, for a zone only an internal server knows.
# =============================================================================

# cert_manager_dns01_args — the controller flags the claim asks for, one per
# line; nothing for "cluster".
cert_manager_dns01_args() {
    local ns="${DNS01_RECURSIVE_NAMESERVERS:-$(xrd_default certificates.dns01RecursiveNameservers)}"
    if [[ -z "${ns}" || "${ns}" == "cluster" ]]; then
        return 0
    fi
    printf '%s\n' "--dns01-recursive-nameservers-only" \
        "--dns01-recursive-nameservers=${ns}"
}

# _cert_manager_extra_args_json <current-json-array> — the release's extraArgs
# with this installer's DNS-01 flags replaced by the ones the claim asks for.
# Every other flag is kept: an operator who added one meant it.
_cert_manager_extra_args_json() {
    local current="${1:-[]}"
    cert_manager_dns01_args | jq -R . | jq -cs --argjson current "${current}" \
        '[$current[] | select(startswith("--dns01-recursive-nameservers") | not)] + .'
}

# _cert_manager_release_extra_args — extraArgs as the release holds them.
_cert_manager_release_extra_args() {
    helm get values cert-manager -n "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}" -o json 2>/dev/null |
        jq -c '.extraArgs // []' 2>/dev/null || echo '[]'
}

# cert_manager_dns01_converged — whether the Helm-managed release already runs
# with exactly the DNS-01 flags the claim asks for. Read from the release, not
# the Deployment, because the release is what an upgrade would change.
cert_manager_dns01_converged() {
    helm status cert-manager -n "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}" >/dev/null 2>&1 || return 0
    local current desired
    current="$(_cert_manager_release_extra_args)"
    desired="$(_cert_manager_extra_args_json "${current}")"
    [[ "$(jq -cS . <<< "${current}")" == "$(jq -cS . <<< "${desired}")" ]]
}

# gentian_issuer_mode — certificates.issuerMode of this cluster. The claim is
# authoritative once it exists; the env var is how the installer carries the
# answer before C-01 has created it.
gentian_issuer_mode() {
    local mode
    mode="$(kubectl get cluster.gentianos.io -n "$(ns_kernel provisioning)" \
        -o jsonpath='{.items[0].spec.certificates.issuerMode}' 2>/dev/null || true)"
    echo "${mode:-${CERT_ISSUER_MODE:-acme-dns01}}"
}

# The zone's host. Cloudflare stays the default so a cluster that never named
# one installs exactly as it did before; every other value is an entry in
# kernel/platforms.yaml.
gentian_dns_provider() { echo "${DNS_PROVIDER:-cloudflare}"; }

# gentian_dns_provider_solves — whether this cluster's DNS provider answers
# DNS-01: its entry in kernel/platforms.yaml carries a solver. none and
# gardener do not; their certificates come by HTTP-01, one per host, and
# nothing writes an _acme-challenge record. Read from the entry, so a provider
# is never recognized by its name.
gentian_dns_provider_solves() {
    local n
    n="$(yq_get ".dnsProviders.\"$(gentian_dns_provider)\".solver | length" \
        "$(gentian_platforms_values)" 2>/dev/null || true)"
    [[ -n "${n}" && "${n}" != "0" ]]
}

# gentian_dns_provider_certificates — who issues the edge's certificates when
# it is not cert-manager: the provider entry's `certificates` (gardener: the
# shoot's certificate service), or nothing.
gentian_dns_provider_certificates() {
    local v
    v="$(yq_get ".dnsProviders.\"$(gentian_dns_provider)\".certificates // \"\"" \
        "$(gentian_platforms_values)" 2>/dev/null || true)"
    [[ "${v}" == "null" ]] && v=""
    printf '%s\n' "${v}"
}

# gentian_kernel_wildcard_issued_by_gardener — the kernel wildcard is a
# cert.gardener.cloud Certificate rather than cert-manager's.
gentian_kernel_wildcard_issued_by_gardener() {
    [[ "$(gentian_dns_provider_certificates)" == "gardener" ]]
}

# ACME_ENV: production (default) or staging (Let's Encrypt staging API).
# Staging avoids production rate limits; certs are not browser-trusted.
#
# The provider is part of the name because the issuers are per-provider: a
# cluster that switches from Cloudflare to Route 53 gets a new issuer rather
# than one whose solver changed underneath the Certificates pointing at it.
gentian_dns01_cluster_issuer_name() {
    local provider; provider="$(gentian_dns_provider)"
    if [[ "${ACME_ENV:-production}" == "staging" ]]; then
        echo "letsencrypt-staging-dns01-${provider}"
    else
        echo "letsencrypt-dns01-${provider}"
    fi
}

# The DNS provider's Secret name and OpenBao path, read from the same table the
# charts render from. yq rather than a shell copy of the mapping: a second copy
# is how the issuer and the credential come to disagree about a Secret name.
gentian_dns_credential_secret_name() {
    yq_get ".dnsProviders.$(gentian_dns_provider).credential.secretName" \
        "$(gentian_platforms_values)" 2>/dev/null || true
}

# gentian_cert_manager_namespace — where cert-manager runs on THIS cluster.
#
# Not a constant: the layout runs it at the edge beside the Gateway, and a
# distro addon puts it wherever it likes. The webhook Deployment is the one object every
# installation has exactly one of, so it is what the question is asked of, and
# the answer is cached in CERT_MANAGER_NAMESPACE for the rest of the run.
gentian_cert_manager_namespace() {
    # CERT_MANAGER_NAMESPACE carries a default from load time, so an unset
    # variable is not what "unknown" looks like here — a value that no
    # cert-manager answers to is. Check it before trusting it.
    if [[ -n "${CERT_MANAGER_NAMESPACE:-}" ]] \
        && kubectl get deploy cert-manager-webhook -n "${CERT_MANAGER_NAMESPACE}" >/dev/null 2>&1; then
        echo "${CERT_MANAGER_NAMESPACE}"
        return 0
    fi
    local detected
    detected="$(kubectl get deploy -A -o json 2>/dev/null \
        | jq -r '.items[] | select(.metadata.name=="cert-manager-webhook") | .metadata.namespace' \
        | head -1 || true)"
    if [[ -n "${detected}" ]]; then
        CERT_MANAGER_NAMESPACE="${detected}"
        export CERT_MANAGER_NAMESPACE
    fi
    echo "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}"
}

gentian_dns_credential_vault_path() {
    yq_get ".dnsProviders.$(gentian_dns_provider).credential.vaultPath" \
        "$(gentian_platforms_values)" 2>/dev/null || true
}

# Whether this cluster has been given the credential its DNS provider needs.
#
# OpenBao is the record, because that is where every other consumer reads it
# from — the ESO ClusterSecretStore, the custodian, external-dns.
# Asking the installer's own environment instead is what tied the wildcard to
# CF_API_TOKEN being exported in the shell that happened to run the install.
#
# Two ways to read that record, cheapest first:
#
#   - The ExternalSecret that copies it into cert-manager's namespace. Ready
#     with the same vault path means ESO read the record there, with the
#     cluster's own vault access. This needs no token on the installer's side,
#     so an unattended run (no init file, no terminal for the OIDC sign-in)
#     gets the right answer too. Without it, such a run was told the
#     credential was missing and skipped issuance on a cluster that had it.
#   - OpenBao itself, with whatever token the installer can get.
#
# Returns 0 when the credential is there, 1 when it is not, and 2 when neither
# way could answer: "could not check" is not "missing", and the caller says
# which one it was.
gentian_dns_credential_present() {
    local path; path="$(gentian_dns_credential_vault_path)"
    [[ -n "${path}" && "${path}" != "null" ]] || return 1
    local secret_name ready key
    secret_name="$(gentian_dns_credential_secret_name)"
    if [[ -n "${secret_name}" && "${secret_name}" != "null" ]]; then
        read -r ready key < <(kubectl get externalsecret "${secret_name}" \
            -n "$(gentian_cert_manager_namespace)" -o json 2>/dev/null \
            | jq -r '[(.status.conditions // [] | map(select(.type == "Ready")) | .[0].status // ""),
                      (.spec.data // [] | .[0].remoteRef.key // "")] | @tsv' 2>/dev/null) || true
        [[ "${ready}" == "True" && "${key}" == "${path}" ]] && return 0
    fi
    # BAO_TOKEN is a by-product of initializing the vault, so a run that skips
    # that step because it is already satisfied arrives here with nothing to
    # read OpenBao with. Reaching for the token here makes the answer about the
    # cluster again; failing to get one makes it "could not check".
    if [[ -z "${BAO_TOKEN:-}" ]]; then
        OPENBAO_NAMESPACE="${OPENBAO_NAMESPACE:-$(ns_kernel secrets)}" \
            resolve_openbao_access >/dev/null 2>&1 || return 2
    fi
    [[ -n "${BAO_TOKEN:-}" ]] || return 2
    bao kv get -mount=secret "${path}" >/dev/null 2>&1
}

# gentian_platforms_values — the table both charts are rendered against.
gentian_platforms_values() { echo "${SCRIPT_DIR}/kernel/platforms.yaml"; }

# gentian_gateway_size_args — what each fleet of proxies requests at the
# cluster's size (kernel/sizes.yaml), as helm arguments for the gateway
# chart, one per line.
gentian_gateway_size_args() {
    local fleet cpu memory
    for fleet in edge inside outgoing; do
        cpu="$(gentian_size "gateway-${fleet}" cpu)" && memory="$(gentian_size "gateway-${fleet}" memory)" || return 1
        printf '%s\n' --set-string "envoy.resources.${fleet}.requests.cpu=${cpu}" \
            --set-string "envoy.resources.${fleet}.requests.memory=${memory}"
    done
}

# gentian_set_args_from_pairs <prefix> <k=v,k=v> — helm --set-string arguments
# from the flattened maps the claim reader produces.
#
# One parser, three callers: platformParams, dnsParams and the free-form
# lbAnnotations all arrive in the same shape, and each having its own loop is
# how the third one came to skip the malformed-entry warning.
#
# A piece without "=" continues the value before it, so a value may hold a
# comma (dns.gardener.cloud/dnsnames=a.example,*.a.example). Helm reads a dot
# in a --set key as nesting and a comma in a value as the next assignment, so
# both are escaped: an annotation key (loadbalancer.openstack.org/...) reaches
# the map as one key.
gentian_set_args_from_pairs() {
    local prefix="$1" pairs="${2:-}" piece key="" value=""
    local -a keys=() values=()
    while IFS= read -r piece; do
        [[ -z "${piece}" ]] && continue
        if [[ "${piece}" == *=* ]]; then
            keys+=("${piece%%=*}")
            values+=("${piece#*=}")
        elif ((${#keys[@]} > 0)); then
            values[${#values[@]}-1]+=",${piece}"
        else
            warn "Ignoring malformed ${prefix} entry: ${piece}"
        fi
    done < <(printf '%s\n' "${pairs}" | tr ',' '\n')
    local i
    for i in "${!keys[@]}"; do
        key="${keys[i]//./\\.}"
        value="${values[i]//\\/\\\\}"
        value="${value//,/\\,}"
        printf -- '--set-string\n%s.%s=%s\n' "${prefix}" "${key}" "${value}"
    done
}

gentian_cluster_issuers_manifest() {
    # One template per line. ACME_ENV=both installs the staging issuer beside
    # the production one, so a tenant can be pointed at staging while the
    # kernel keeps certificates browsers trust.
    local acme="${ACME_ENV:-production}"
    if [[ "${acme}" != "staging" ]]; then
        echo "cluster-issuers.yaml"
    fi
    if [[ "${acme}" == "staging" || "${acme}" == "both" ]]; then
        echo "cluster-issuers-staging.yaml"
    fi
}

# Apply (or refresh) kernel ClusterIssuers. Safe to re-run
# (./install.sh --step A-06-cluster-issuers).
apply_gentian_cluster_issuers() {
    if [[ -z "${KERNEL_DOMAIN:-}" ]]; then
        warn "KERNEL_DOMAIN unset: skipping ClusterIssuers."
        return
    fi

    : "${LETSENCRYPT_EMAIL:=admin@${KERNEL_DOMAIN}}"
    : "${KERNEL_PUBLIC_GATEWAY_NAMESPACE:=$(gentian_services_namespace)}"
    : "${KERNEL_PUBLIC_GATEWAY_NAME:=perimeter}"
    export LETSENCRYPT_EMAIL KERNEL_DOMAIN KERNEL_PUBLIC_GATEWAY_NAMESPACE KERNEL_PUBLIC_GATEWAY_NAME

    if ! command -v helm &>/dev/null; then
        error "helm not found. Aborting."
        exit 1
    fi

    if ! kubectl get deploy cert-manager-webhook -n "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}" &>/dev/null; then
        local detected_ns=""
        detected_ns=$(kubectl get deploy -A -o json 2>/dev/null \
            | jq -r '.items[] | select(.metadata.name=="cert-manager-webhook") | .metadata.namespace' \
            | head -1 || true)
        if [[ -n "${detected_ns}" ]]; then
            CERT_MANAGER_NAMESPACE="${detected_ns}"
            export CERT_MANAGER_NAMESPACE
        fi
    fi

    if ! kubectl get deploy cert-manager-webhook -n "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}" &>/dev/null; then
        error "cert-manager webhook not found; cannot apply ClusterIssuers."
        exit 1
    fi

    if [[ "${ACME_ENV:-production}" == "staging" ]]; then
        info "ACME_ENV=staging: using Let's Encrypt staging (untrusted certs, separate rate limits)."
    fi

    local dns_args=()
    while IFS= read -r arg; do dns_args+=("${arg}"); done \
        < <(gentian_set_args_from_pairs dnsParams "${DNS_PARAMS:-}")

    # helm renders one template per --show-only, and there may be two.
    local only=() template
    for template in $(gentian_cluster_issuers_manifest); do
        only+=(--show-only "templates/${template}")
    done

    helm template gentian-cert-manager "${SCRIPT_DIR}/kernel/manifests/cert-manager/chart" \
        -f "$(gentian_platforms_values)" \
        "${only[@]}" \
        --set-string letsencryptEmail="${LETSENCRYPT_EMAIL}" \
        --set-string kernelDomain="${KERNEL_DOMAIN}" \
        --set-string gatewayNamespace="${KERNEL_PUBLIC_GATEWAY_NAMESPACE}" \
        --set-string gatewayName="${KERNEL_PUBLIC_GATEWAY_NAME}" \
        --set-string dnsProvider="$(gentian_dns_provider)" \
        "${dns_args[@]+"${dns_args[@]}"}" \
        | kubectl apply -f -
}

# Force cert-manager to re-evaluate the DNS-01-Cloudflare ClusterIssuer's
# readiness. A plain `kubectl apply` (apply_gentian_cluster_issuers above)
# is a no-op whenever the manifest content hasn't changed — no
# resourceVersion bump, no reconcile, nothing — and cert-manager does not
# automatically re-check a ClusterIssuer just because a Secret it depends
# on (cloudflare-api-token) appears later. Confirmed live: repeatedly
# re-applying an unchanged ClusterIssuer left its Ready condition's
# lastTransitionTime exactly where it was, hours later. An annotation
# update, unlike an unchanged apply, does genuinely change the object and
# does trigger the controller's watch-based reconcile.
#
# Call this only once cloudflare-api-token is known to exist (right after
# install_kernel_wildcard creates it, or any time as a day-2 fix via
# ./install.sh --step A-06-cluster-issuers) — calling it before the Secret exists just
# re-confirms NotReady and wastes the wait.
force_reconcile_dns01_cluster_issuer() {
    local issuer
    issuer="$(gentian_dns01_cluster_issuer_name)"
    info "Forcing ${issuer} to re-reconcile..."
    kubectl annotate clusterissuer "${issuer}" \
        "gentian.io/force-reconcile=$(date +%s)" --overwrite >/dev/null
    local i
    for i in {1..30}; do
        if kubectl get clusterissuer "${issuer}" \
                -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null | grep -q True; then
            success "${issuer} is Ready."
            return 0
        fi
        sleep 2
    done
    warn "${issuer} still not Ready after 60s:"
    warn "  kubectl describe clusterissuer ${issuer}"
    return 1
}

# =============================================================================
# Edge address, per provider
#
# Claiming a specific address for a LoadBalancer Service is not portable: every
# provider spells it differently, and AWS NLBs refuse the portable field
# outright. The presets live in kernel/manifests/gateway/chart, keyed on
# lbProvider, with lbAnnotations as the free-form escape hatch — so a new
# provider is a values entry rather than a code change.
#
# Only the detection is here, because it reads the cluster and a template
# cannot. NETWORK_MODE=tunnel never reaches this: the Service stays ClusterIP.
# =============================================================================

# The platform this cluster runs on, when the operator has not said.
#
# PLATFORM decides which entry of kernel/platforms.yaml is applied, and it is
# absent from most claims — so the common case is unset, no preset is emitted,
# and an OpenStack cluster gets a LoadBalancer with no health monitor. That
# failure is silent and intermittent (see the openstack entry), which is the
# worst combination to leave behind a setting somebody has to know to write.
#
# Nodes carry the answer already: spec.providerID is "<cloud>://...". Detection
# only fills a value the operator did not give, so an explicit PLATFORM always
# wins — including PLATFORM="" to opt out deliberately.
#
# Infomaniak is not detectable: its Public Cloud is OpenStack and its nodes say
# so, which is the right answer for the load balancer either way. A cluster that
# wants the name on its claim writes it there.
_detect_platform() {
    local pid
    pid="$(kubectl get nodes -o jsonpath='{.items[0].spec.providerID}' 2>/dev/null || true)"
    case "${pid}" in
        openstack://*) echo openstack ;;
        aws://*)       echo aws ;;
        gce://*)       echo gcp ;;
        azure://*)     echo azure ;;
        hcloud://*)    echo hetzner ;;
        kubevirt://*)  echo kubevirt ;;
        *)             echo "" ;;
    esac
}


# apply_envoy_gateway_crds — the pinned chart's CRDs, applied before the chart.
#
# Helm installs a chart's CRDs once and never again: an upgrade leaves the ones
# in the cluster as they are. A newer Envoy Gateway then runs against the older
# release's definitions, and the API server drops every field of a policy those
# definitions do not know -- silently, so the policy is accepted and does
# something else. Envoy Gateway's own upgrade procedure is the same thing:
# definitions first, then the controller.
#
# Both sets come out of the one pinned chart, Envoy Gateway's own and the
# Gateway API's, so there is no second version to keep in step. Server-side,
# because several of them are too large for the annotation a client-side apply
# keeps; forcing conflicts, because on an upgrade Helm is the recorded owner of
# every field and would otherwise win.
apply_envoy_gateway_crds() {
    local version repo crds rc=0
    version="$(gentian_pin envoy-gateway chart)"
    repo="$(gentian_pin envoy-gateway repo)"
    crds="$(mktemp)"
    if ! _helm_retry show crds "${repo}" --version "${version}" >"${crds}"; then
        rm -f "${crds}"
        error "Could not read the CRDs of Envoy Gateway ${version} from ${repo}."
        return 1
    fi
    if ! grep -q '^kind: CustomResourceDefinition' "${crds}"; then
        rm -f "${crds}"
        error "Envoy Gateway ${version} (${repo}) printed no CRDs; refusing to install the controller over whatever the cluster has."
        return 1
    fi
    info "Envoy Gateway ${version}: applying its CRDs and the Gateway API's before the chart."
    kubectl apply --server-side --force-conflicts -f "${crds}" >/dev/null || rc=$?
    rm -f "${crds}"
    if [[ "${rc}" != "0" ]]; then
        error "Applying the CRDs of Envoy Gateway ${version} failed."
        return "${rc}"
    fi
    wait_crds_established 120 \
        securitypolicies.gateway.envoyproxy.io \
        envoyproxies.gateway.envoyproxy.io \
        gateways.gateway.networking.k8s.io \
        httproutes.gateway.networking.k8s.io
}

# envoy_gateway_crds_current — check() half: the cluster's SecurityPolicy
# definition has the fields the operator writes.
#
# Asked of the definition and not of a version label, because this is the thing
# that goes wrong: a stale definition accepts the operator's policies with the
# fields it does not know removed. The two named here arrived in different
# releases and are the newest the operator depends on.
envoy_gateway_crds_current() {
    kubectl get crd securitypolicies.gateway.envoyproxy.io -o json 2>/dev/null | jq -e '
        [.spec.versions[] | select(.served)
         | .schema.openAPIV3Schema.properties.spec.properties.oidc.properties
         | (has("forwardIDToken") and has("cookieConfig"))] | length > 0 and all' >/dev/null 2>&1
}

# edge_filter_order_ok — check() half: the edge's EnvoyProxy runs the session
# filter ahead of the bouncer. See the EnvoyProxy template for why the edge is
# not installed without it.
edge_filter_order_ok() {
    local order
    order="$(kubectl get envoyproxy gentian-edge -n "$(ns_kernel edge)" \
        -o jsonpath='{range .spec.filterOrder[*]}{.name}{">"}{.before}{" "}{end}' 2>/dev/null)"
    [[ " ${order}" == *" envoy.filters.http.oauth2>envoy.filters.http.ext_authz "* ]]
}

# edge_access_log_current — check() half: the EnvoyProxies that terminate TLS
# write the fields of the chart's access log. The TLS version is the one asked
# for: it is the last field of the format, so a proxy that has it has the rest.
edge_access_log_current() {
    local proxy
    for proxy in gentian-edge gentian-inside; do
        [[ "$(kubectl get envoyproxy "${proxy}" -n "$(ns_kernel edge)" \
            -o jsonpath='{.spec.telemetry.accessLog.settings[0].format.json.tls_version}' 2>/dev/null)" == "%DOWNSTREAM_TLS_VERSION%" ]] || return 1
    done
}

# edge_spread_current — check() half: the edge's proxies are kept on different
# nodes by rule, among the nodes they may run on. The edge's EnvoyProxy alone
# is asked: the chart gives the inside and outgoing fleets a preference only.
edge_spread_current() {
    [[ "$(kubectl get envoyproxy gentian-edge -n "$(ns_kernel edge)" \
        -o jsonpath='{range .spec.provider.kubernetes.envoyDeployment.pod.topologySpreadConstraints[*]}{.whenUnsatisfiable}{">"}{.nodeTaintsPolicy}{" "}{end}' 2>/dev/null)" == "DoNotSchedule>Honor " ]]
}

# apply_edge_envoyproxy — the EnvoyProxy the kernel's GatewayClass points at,
# and the GatewayClass itself.
#
# Two shapes, one per network mode.
#
# static-ip: the data plane is a LoadBalancer. Without this the cloud
# controller allocates an arbitrary public address, so NODE_IP — which is what
# DNS and gentian-cluster-config point at — never matches the address traffic
# actually arrives on. See kernel/manifests/gateway/chart for the full
# rationale. It must run before the operator creates the edge Gateways:
# loadBalancerIP is honored at Service creation only, never on update.
#
# tunnel: nothing outside the cluster connects to the data plane at all — the
# tunnel daemon runs beside it and dials out. A LoadBalancer there asks for an
# address from a cloud that is not there: on a cluster with no load-balancer
# controller the Service sits Pending forever, and a Gateway with no address is
# never Programmed, so every route it carries stays unserved. ClusterIP is both
# what the tunnel needs and something every cluster can give.
apply_edge_envoyproxy() {
    local ns="${ENVOY_GATEWAY_NAMESPACE}"
    local gw_name="${KERNEL_PUBLIC_GATEWAY_NAME:-perimeter}"
    local gw_class="${GENTIAN_GATEWAY_CLASS_NAME:-gentian-envoy}"
    local svc_type=ClusterIP
    [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]] && svc_type=LoadBalancer

    local sizes=() size_arg
    while IFS= read -r size_arg; do sizes+=("${size_arg}"); done < <(gentian_gateway_size_args) || true
    ((${#sizes[@]} == 12)) || { error "Gateway: no requests for the proxies at this cluster's size."; return 1; }

    if [[ "${svc_type}" == "ClusterIP" ]]; then
        info "Edge data plane: ClusterIP (NETWORK_MODE=${NETWORK_MODE:-tunnel}; the tunnel dials out)."
        helm template gentian-edge "${SCRIPT_DIR}/kernel/manifests/gateway/chart" \
            -f "$(gentian_platforms_values)" \
            --set "namespace=${ns}" \
            --set-string "controllerName=${GENTIAN_GATEWAY_CONTROLLER_NAME}" \
            --set-string "envoy.serviceType=ClusterIP" \
            "${sizes[@]}" \
            | kubectl apply -f -
        kubectl apply -f "${SCRIPT_DIR}/kernel/manifests/gateway/gatewayclass.yaml"
        kubectl patch gatewayclass "${gw_class}" --type=merge -p \
            "{\"spec\":{\"parametersRef\":{\"group\":\"gateway.envoyproxy.io\",\"kind\":\"EnvoyProxy\",\"name\":\"gentian-edge\",\"namespace\":\"${ns}\"}}}"
        success "EnvoyProxy gentian-edge applied; GatewayClass ${gw_class} points at it."
        return 0
    fi

    # Detection first, and unconditionally.
    #
    # This used to return early when NODE_IP was empty, which read as "no
    # address to pin, nothing to do" — but the EnvoyProxy it renders carries the
    # whole platform profile, not only an address. Hetzner's load balancer has
    # to be placed and stays Pending without its location annotation, and AWS
    # needs its target-type and scheme whether or not an Elastic IP is attached.
    # So a cluster that let its cloud allocate the address got no preset at all,
    # and the failure surfaced as a Service that never gets one.
    #
    # Detection stays here — it reads the cluster, which a template cannot — and
    # the answer is passed in. The presets themselves are in the chart, where
    # the indentation is the template's problem rather than a shell function's
    # guess about a context it cannot see.
    if [[ -z "${PLATFORM+x}" ]]; then
        PLATFORM="$(_detect_platform)"
        [[ -n "${PLATFORM}" ]] &&
            info "  Detected PLATFORM=${PLATFORM} from node providerID."
    fi

    if [[ -n "${NODE_IP:-}" || -n "${EDGE_ADDRESS_REF:-}" ]]; then
        # loadBalancerIP is create-time only, so pinning an already-provisioned
        # data plane silently does nothing. Say so rather than reporting success
        # — the profile below is still applied, because annotations, unlike the
        # address, are honored on update.
        if kubectl get svc -n "${ns}" \
            -l "gateway.envoyproxy.io/owning-gateway-name=${gw_name}" \
            -o name 2>/dev/null | grep -q .; then
            warn "Envoy data-plane Service already exists; its address applies at creation only."
            warn "  Its current address stands. To re-pin, delete Gateway ${gw_name}"
            warn "  (and its Service) and re-run install.sh."
        else
            local _addr="${NODE_IP}"
            [[ -n "${_addr}" ]] || _addr="${EDGE_ADDRESS_REF}"
            info "Pinning Envoy data-plane LoadBalancer to ${_addr}..."
        fi
    else
        info "No NODE_IP or addressRef; the platform will allocate an edge address."
    fi

    local extra=()
    while IFS= read -r arg; do extra+=("${arg}"); done < <(
        gentian_set_args_from_pairs extraAnnotations "${LB_ANNOTATIONS:-}"
        gentian_set_args_from_pairs platformParams   "${PLATFORM_PARAMS:-}"
    )

    helm template gentian-edge "${SCRIPT_DIR}/kernel/manifests/gateway/chart" \
        -f "$(gentian_platforms_values)" \
        --set "namespace=${ns}" \
        --set-string "controllerName=${GENTIAN_GATEWAY_CONTROLLER_NAME}" \
        --set-string "nodeIp=${NODE_IP:-}" \
        --set-string "platform=${PLATFORM:-}" \
        --set-string "dnsProvider=$(gentian_dns_provider)" \
        --set-string "kernelDomain=${KERNEL_DOMAIN:-}" \
        --set-string "addressRef=${EDGE_ADDRESS_REF:-}" \
        --set-string "envoy.serviceType=LoadBalancer" \
        "${sizes[@]}" \
        "${extra[@]+"${extra[@]}"}" \
        | kubectl apply -f -

    # Create the GatewayClass here rather than waiting for the operator, so the
    # parametersRef is in place before any Gateway exists. ensureGatewayClass
    # reconciles controllerName only, so it leaves this untouched.
    kubectl apply -f "${SCRIPT_DIR}/kernel/manifests/gateway/gatewayclass.yaml"
    kubectl patch gatewayclass "${gw_class}" --type=merge -p \
        "{\"spec\":{\"parametersRef\":{\"group\":\"gateway.envoyproxy.io\",\"kind\":\"EnvoyProxy\",\"name\":\"gentian-edge\",\"namespace\":\"${ns}\"}}}"

    success "Envoy data plane pinned to ${NODE_IP} (EnvoyProxy gentian-edge)."
    info "  The floating IP must already exist and be UNASSOCIATED for the"
    info "  cloud controller to adopt it."
}

wait_for_gateway_platform() {
    if [[ -z "${KERNEL_DOMAIN:-}" ]]; then
        warn "KERNEL_DOMAIN unset; skipping gateway platform wait."
        return 0
    fi

    banner "Waiting for kernel Gateway API platform"
    local ns
    ns="$(_gentian_os_services_namespace)"
    local deadline=$(( SECONDS + 300 ))

    info "Waiting for GatewayClass gentian-envoy (up to 300s)..."
    while (( SECONDS < deadline )); do
        if kubectl get gatewayclass gentian-envoy >/dev/null 2>&1; then
            break
        fi
        sleep 5
    done
    if ! kubectl get gatewayclass gentian-envoy >/dev/null 2>&1; then
        warn "GatewayClass gentian-envoy not found after 300s."
        warn "  Check operator logs: kubectl logs -n $(ns_kernel control) deploy/gentian-os | grep gateway-platform"
        return 1
    fi
    success "GatewayClass gentian-envoy present."

    info "Waiting for Gateway authenticated in ${ns} (up to 300s)..."
    while (( SECONDS < deadline )); do
        if kubectl get gateway -n "${ns}" authenticated >/dev/null 2>&1; then
            break
        fi
        sleep 5
    done
    if ! kubectl get gateway -n "${ns}" authenticated >/dev/null 2>&1; then
        warn "Gateway authenticated not found after 300s."
        return 1
    fi
    success "Gateway authenticated present."

    info "Waiting for kernel HTTPRoutes (up to 300s)..."
    while (( SECONDS < deadline )); do
        local count
        count=$(kubectl get httproute -n "${ns}" -l 'gentianos.io/gateway-component=kernel-route' --no-headers 2>/dev/null | wc -l)
        if [[ "${count}" -ge 4 ]]; then
            success "Kernel HTTPRoutes reconciled (${count} routes)."
            _reconcile_kernel_https_coredns_hairpin
            print_gateway_tunnel_hints
            return 0
        fi
        sleep 5
    done
    warn "Expected kernel HTTPRoutes not ready after 300s."
    warn "  kubectl get gateway,httproute -n ${ns}"
    return 1
}

# The key exchange group the edge and the mail server prefer
# (internal/controller/edge_tls.go, kernel/services/postfix).
GENTIAN_EDGE_HYBRID_GROUP="X25519MLKEM768"

# gentian_hybrid_group_offered — this machine's OpenSSL can ask for the hybrid
# group. One that cannot says nothing about the server it would have asked.
gentian_hybrid_group_offered() {
    openssl list -tls-groups 2>/dev/null | tr ':' '\n' | grep -qix "${GENTIAN_EDGE_HYBRID_GROUP}"
}

# gentian_hybrid_handshake <host:port> <server name> [s_client arguments] — one
# handshake that offers the hybrid group and nothing else, so it succeeds only
# where the server agrees to it.
gentian_hybrid_handshake() {
    local addr="$1" name="$2"; shift 2
    openssl s_client -connect "${addr}" -servername "${name}" -groups "${GENTIAN_EDGE_HYBRID_GROUP}" "$@" </dev/null 2>&1 |
        grep -q "Negotiated TLS1.3 group: ${GENTIAN_EDGE_HYBRID_GROUP}"
}

# verify_edge_key_exchange — one such handshake per edge Gateway. It goes to
# the data plane's Service, the way the installer reaches every Service: what
# answers a public name may be a tunnel or a load balancer with a handshake of
# its own.
#
# A machine whose OpenSSL does not know the group cannot ask, and says so.
verify_edge_key_exchange() {
    [[ -n "${KERNEL_DOMAIN:-}" ]] || return 0
    local group="${GENTIAN_EDGE_HYBRID_GROUP}"
    if ! gentian_hybrid_group_offered; then
        info "Edge key exchange not checked: this machine's OpenSSL does not offer ${group} (OpenSSL 3.5 and later do)."
        return 0
    fi

    local ns="${ENVOY_GATEWAY_NAMESPACE:-$(ns_kernel edge)}"
    local class="${GENTIAN_GATEWAY_CLASS_NAME:-gentian-envoy}"
    local svc addr
    svc="$(kubectl get svc -n "${ns}" -l "gateway.envoyproxy.io/owning-gatewayclass=${class}" \
        -o jsonpath='{.items[0].metadata.name}' 2>/dev/null || true)"
    if [[ -z "${svc}" ]]; then
        warn "Edge key exchange not checked: no data plane Service of class ${class} in ${ns}."
        return 1
    fi
    addr="$(gentian_service_addr "${svc}" "${ns}" 443 https || true)"
    if [[ -z "${addr}" ]]; then
        warn "Edge key exchange not checked: ${ns}/${svc} is not reachable from this machine."
        return 1
    fi
    addr="${addr#https://}"

    # One name per Gateway: sign-in is on the perimeter, the platform tenant's
    # desktop on the authenticated Gateway.
    local host rc=0
    for host in "id.${KERNEL_DOMAIN}" "platform.${KERNEL_DOMAIN}"; do
        if gentian_hybrid_handshake "${addr}" "${host}"; then
            success "Edge key exchange: ${host} agrees to ${group}."
        else
            warn "Edge key exchange: ${host} did not agree to ${group}."
            warn "  kubectl get clienttrafficpolicy -n ${ns} -o yaml | grep -A4 ecdhCurves"
            rc=1
        fi
    done
    return "${rc}"
}

print_gateway_tunnel_hints() {
    local ns; ns="$(gentian_services_namespace)"
    local envoy_ns="${ENVOY_GATEWAY_NAMESPACE:-$(ns_kernel edge)}"
    info "Gateway API tunnel wiring (${NETWORK_MODE:-tunnel}):"
    info "  Point Cloudflare Tunnel (or your edge proxy) at the Envoy Gateway data plane Service"
    info "  in namespace ${envoy_ns}, not a legacy Ingress controller."
    info "  Discover the Service after the edge Gateways are Programmed:"
    info "    kubectl get svc -n ${envoy_ns} -l gateway.envoyproxy.io/owning-gatewayclass=gentian-envoy"
    info "  Typical origin: https://<envoy-svc>.${envoy_ns}.svc.cluster.local:443"
    info "  Verify: kubectl get gateway -n ${ns} authenticated -o yaml | grep -A5 conditions"
}

# Point CoreDNS kernel HTTPS hairpin entries at the Envoy Gateway ClusterIP.
# mail.<kernelDomain> is left unchanged (Dovecot). The operator reconciles this
# continuously; install/update runs it once so clusters recover before sync.
_reconcile_kernel_https_coredns_hairpin() {
    [[ -n "${KERNEL_DOMAIN:-}" ]] || return 0

    local envoy_ns="${ENVOY_GATEWAY_NAMESPACE:-$(ns_kernel edge)}"
    local mail_domain="mail.${KERNEL_DOMAIN}"
    local edge_ip
    edge_ip=$(kubectl get svc -n "${envoy_ns}" \
        -l "gateway.envoyproxy.io/owning-gatewayclass=gentian-envoy" \
        -o jsonpath='{.items[0].spec.clusterIP}' 2>/dev/null || true)
    if [[ -z "${edge_ip}" ]]; then
        warn "Envoy kernel Gateway Service not found; skipping CoreDNS hairpin update."
        return 0
    fi

    local corefile patched
    corefile=$(kubectl get configmap coredns -n kube-system \
        -o jsonpath='{.data.Corefile}' 2>/dev/null || true)
    if [[ -z "${corefile}" ]]; then
        warn "CoreDNS ConfigMap not found; skipping kernel hairpin update."
        return 0
    fi
    if ! echo "${corefile}" | grep -q "# BEGIN gentian-hairpin"; then
        warn "CoreDNS Corefile has no gentian-hairpin block; operator will create it on sync."
        return 0
    fi

    # Replace legacy Ingress edge IPs for kernel HTTPS hosts; preserve mail entry.
    patched=$(echo "${corefile}" | python3 -c '
import re, sys
corefile = sys.stdin.read()
mail = sys.argv[1]
edge = sys.argv[2]
begin, end = "# BEGIN gentian-hairpin", "# END gentian-hairpin"
i, j = corefile.find(begin), corefile.find(end)
if i < 0 or j < i:
    sys.stdout.write(corefile)
    sys.exit(0)
block = corefile[i:j + len(end)]
lines = []
for line in block.splitlines():
    stripped = line.strip()
    if stripped in (begin, end) or not stripped:
        lines.append(line)
        continue
    parts = stripped.split()
    if len(parts) >= 2 and parts[1] == mail:
        lines.append(line)
        continue
    if len(parts) >= 2 and re.match(r"^\d+\.\d+\.\d+\.\d+$", parts[0]):
        indent = line[: len(line) - len(line.lstrip())]
        lines.append(f"{indent}{edge} {parts[1]}")
        continue
    lines.append(line)
new_block = "\n".join(lines)
sys.stdout.write(corefile[:i] + new_block + corefile[j + len(end):])
' "${mail_domain}" "${edge_ip}")

    if [[ "${corefile}" == "${patched}" ]]; then
        info "CoreDNS kernel hairpin already points at Envoy (${edge_ip})."
        return 0
    fi

    info "Reconciling CoreDNS kernel hairpin → Envoy ${edge_ip}"
    local patch_json
    patch_json=$(printf '%s' "${patched}" | python3 -c \
        'import sys,json; print(json.dumps({"data":{"Corefile":sys.stdin.read()}}))')
    kubectl patch configmap coredns -n kube-system --type=merge -p "${patch_json}" >/dev/null
    kubectl rollout restart deployment coredns -n kube-system >/dev/null 2>&1 || true
    kubectl rollout status deployment coredns -n kube-system --timeout=60s >/dev/null 2>&1 || true
    success "CoreDNS kernel hairpin updated → ${edge_ip}"
}

# =============================================================================
# 12b. Apply the kernel wildcard Certificate + ExternalSecret backing the
# Cloudflare API token. Runs after seed_secrets so the OpenBao path
# `secret/gentian-os/kernel/dns/cloudflare` is populated. Skipped silently
# when CF_API_TOKEN was not provided.
# =============================================================================
# =============================================================================
# The kernel wildcard, after it is issued: who holds a copy, whether they hold
# the RIGHT one, and putting it there.
#
# Separated from install_kernel_wildcard because issuing and distributing need
# different things and fail for different reasons. Issuing needs a DNS
# credential out of OpenBao; copying a Secret that already exists needs
# nothing. Behind one credential gate, a cluster whose certificate had been
# re-issued but whose copies were stale could not be repaired by the step that
# owns those copies: C-01 reported "No credential for DNS provider cloudflare",
# returned 0, printed a tick, and left the Gateway serving the old chain.
# =============================================================================

# _kernel_wildcard_targets — the namespaces that hold a copy, one per line.
#
# One list, read by both the check and the copy. Two lists is how a check comes
# to pass over the namespace the copy writes to.
#
# platform-kernel is the important one: the kernel Gateway lives there (the
# operator creates it in servicesNamespace, whose chart default is
# "platform-kernel" — see charts/gentian-os/values.yaml) and its HTTPS
# listeners reference the wildcard-tls Secret by name. Without the copy both
# listeners sit at ResolvedRefs=False/InvalidCertificateRef, the Gateway never
# reaches Programmed, no address is assigned, Envoy never creates the
# data-plane LoadBalancer, and the cluster answers nothing at all.
#
# app_ns ("gentian-<env>") is kept because the shell half of the installer
# defaults SERVICES_NAMESPACE there — the two halves disagree about which
# namespace is "services", so copy to both rather than pick a side here.
# Namespaces that do not exist are skipped: they are not a gap, they are a
# shape this cluster does not have.
_kernel_wildcard_targets() {
    # Which namespaces hold a copy is a property of the layout: the Gateway
    # reads one, and so does whatever else terminates TLS for a kernel host.
    # C-03 states it in GENTIAN_WILDCARD_TARGETS. Without it there is nothing
    # to guess at -- the list this used to fall back to belonged to the layout
    # that no longer exists, and copying a wildcard into namespaces a cluster
    # does not have is how a step reports satisfied for nothing.
    local target
    for target in ${GENTIAN_WILDCARD_TARGETS:-}; do
        kubectl get namespace "${target}" >/dev/null 2>&1 || continue
        printf '%s\n' "${target}"
    done
}

# kernel_wildcard_propagated — does every copy carry the certificate
# cert-manager actually holds?
#
# The certificate, not the Secret's name. Existence was what this used to be
# asked, and existence is true of a copy made months ago for a domain the
# cluster has since left: C-01 reported satisfied while every kernel hostname
# was served a certificate for the PREVIOUS kernel domain, and the failure
# surfaced three steps later as OpenBao refusing an OIDC discovery document
# whose TLS it could not verify.
#
# Compares the base64 as the API server returns it — same bytes, same
# certificate — so it costs one GET per namespace and needs no openssl.
kernel_wildcard_propagated() {
    local want ns have
    want="$(kubectl get secret wildcard-kernel-tls -n "$(gentian_cert_manager_namespace)" \
        -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)"
    # Nothing issued yet is not "propagated"; the caller decides what that means.
    [[ -n "${want}" ]] || return 1
    while IFS= read -r ns; do
        [[ -n "${ns}" ]] || continue
        have="$(kubectl get secret wildcard-tls -n "${ns}" \
            -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)"
        [[ "${have}" == "${want}" ]] || return 1
    done < <(_kernel_wildcard_targets)
    return 0
}

# propagate_kernel_wildcard — copy cert-manager's wildcard into every target.
#
# Idempotent, and safe to call when there is nothing to copy: a cluster whose
# Certificate has not been issued yet returns without complaint, because the
# caller that is about to issue one will call this again afterwards.
propagate_kernel_wildcard() {
    kubectl get secret wildcard-kernel-tls -n "$(gentian_cert_manager_namespace)" >/dev/null 2>&1 || return 0
    local ns
    while IFS= read -r ns; do
        [[ -n "${ns}" ]] || continue
        info "Propagating wildcard-tls into namespace ${ns}..."
        kubectl get secret wildcard-kernel-tls -n "$(gentian_cert_manager_namespace)" -o json \
            | python3 -c "
import sys, json
s = json.load(sys.stdin)
for k in ('resourceVersion','uid','creationTimestamp'):
    s['metadata'].pop(k, None)
s['metadata'].pop('annotations', None)
s['metadata']['namespace'] = sys.argv[1]
s['metadata']['name'] = 'wildcard-tls'
print(json.dumps(s))
" "${ns}" | kubectl apply --server-side --force-conflicts -f -
        success "wildcard-tls propagated to ${ns}."
    done < <(_kernel_wildcard_targets)
}

install_kernel_wildcard() {
    if [[ "$INSTALL_CLUSTER_INFRA" != "1" ]]; then
        return
    fi
    if [[ -z "${KERNEL_DOMAIN:-}" ]]; then
        return
    fi
    local dns_provider; dns_provider="$(gentian_dns_provider)"
    if gentian_kernel_wildcard_issued_by_gardener; then
        install_kernel_wildcard_gardener
        return
    fi
    if ! gentian_dns_provider_solves; then
        info "dnsProvider ${dns_provider} has no DNS-01; skipping the kernel wildcard Certificate."
        info "  Wildcards need DNS-01. Kernel hostnames are served by per-host"
        info "  certificates from the HTTP-01 issuer instead."
        return
    fi
    local credential=0
    gentian_dns_credential_present || credential=$?
    if [[ "${credential}" -ne 0 ]]; then
        if [[ "${credential}" -eq 2 ]]; then
            warn "Could not check the credential for DNS provider ${dns_provider}: no OpenBao token,"
            warn "  and no synced ExternalSecret to read instead. Skipping wildcard ISSUANCE."
            warn "  Re-run from an interactive shell (it offers the OIDC sign-in), or export BAO_TOKEN."
        else
            info "No credential for DNS provider ${dns_provider}; skipping wildcard ISSUANCE."
            info "  Supply it to the custodian and re-run: ./install.sh --only C-01"
        fi
        # Distribution is not issuance and does not need the credential. A
        # certificate cert-manager has already renewed still has to reach the
        # namespaces that serve it, and this is the step that owns that copy --
        # returning here left the only repair path shut on exactly the cluster
        # that needed it. Costs nothing when there is nothing to copy.
        propagate_kernel_wildcard
        return
    fi

    banner "Installing kernel wildcard Certificate"

    : "${LETSENCRYPT_EMAIL:=admin@${KERNEL_DOMAIN}}"
    DNS01_CLUSTER_ISSUER="$(gentian_dns01_cluster_issuer_name)"
    export LETSENCRYPT_EMAIL KERNEL_DOMAIN DNS01_CLUSTER_ISSUER

    # 1) ExternalSecret in cert-manager → materializes cloudflare-api-token
    #    Secret from OpenBao. Requires the ClusterSecretStore "openbao" to
    #    exist; install via Argo's globals app or apply directly here as a
    #    fallback (idempotent).
    if ! kubectl get clustersecretstore openbao &>/dev/null; then
        info "ClusterSecretStore/openbao missing — applying directly."
        kubectl apply -f "${SCRIPT_DIR}/kernel/services/_globals/eso-cluster-secret-store.yaml"
    fi
    local dns_args=() secret_name
    while IFS= read -r arg; do dns_args+=("${arg}"); done \
        < <(gentian_set_args_from_pairs dnsParams "${DNS_PARAMS:-}")
    secret_name="$(gentian_dns_credential_secret_name)"

    helm template gentian-cert-manager "${SCRIPT_DIR}/kernel/manifests/cert-manager/chart" \
        -f "$(gentian_platforms_values)" \
        -s templates/dns-credentials-externalsecret.yaml \
        --set-string certManagerNamespace="$(gentian_cert_manager_namespace)" \
        --set-string kernelDomain="${KERNEL_DOMAIN}" \
        --set-string dnsProvider="${dns_provider}" \
        "${dns_args[@]+"${dns_args[@]}"}" \
        | kubectl apply -f -

    # 2) Wait for the underlying Secret to materialize (ESO refresh).
    info "Waiting for Secret $(gentian_cert_manager_namespace)/${secret_name} (max 120s)..."
    local i
    for i in {1..60}; do
        if kubectl get secret "${secret_name}" -n "$(gentian_cert_manager_namespace)" &>/dev/null; then
            success "${secret_name} materialized after ${i}x2s."
            break
        fi
        sleep 2
    done
    if ! kubectl get secret "${secret_name}" -n "$(gentian_cert_manager_namespace)" &>/dev/null; then
        warn "${secret_name} did not materialize within 120s; check ExternalSecret status:"
        warn "  kubectl describe externalsecret ${secret_name} -n $(gentian_cert_manager_namespace)"
        warn "Continuing — wildcard Certificate will issue once the Secret appears."
    fi

    # install_kernel_cert_resources (Step 2b) applies the DNS-01-Cloudflare
    # ClusterIssuer long before this Secret exists (it's only created just
    # above), which leaves it permanently stuck NotReady — see
    # force_reconcile_dns01_cluster_issuer for why and how this fixes it.
    apply_gentian_cluster_issuers
    force_reconcile_dns01_cluster_issuer \
        || warn "Continuing — wildcard Certificate will issue once the issuer recovers."

    # 3) Apply the wildcard Certificate (with domain name templating).
    # The same platform values and DNS arguments every other render of this
    # chart passes, even though this one only wants the wildcard Certificate.
    #
    # -s selects what is PRINTED, not what is evaluated: helm renders every
    # template in the chart and then filters. So dns-credentials-externalsecret
    # .yaml was evaluated here too, its gentian.dns01.profile guard found no
    # dnsProviders table — the chart defaults dnsProvider to cloudflare, which
    # is not "none", so the guard applies — and the render died on
    # "dnsProviders table is empty: render this chart with -f
    # kernel/platforms.yaml". Which is exactly what this call was not doing.
    #
    # That failure was total and silent: `helm template ... | kubectl apply -f -`
    # printed its error, applied nothing, and the step went on to announce the
    # Certificate as applied. So the kernel wildcard Certificate was never
    # created by this path at all.
    #
    # A wildcard kept from an earlier install goes back first, so cert-manager
    # adopts it instead of ordering a new one (see save_kernel_wildcard).
    restore_kernel_wildcard "${DNS01_CLUSTER_ISSUER}"
    helm template gentian-cert-manager "${SCRIPT_DIR}/kernel/manifests/cert-manager/chart" \
        -f "$(gentian_platforms_values)" \
        -s templates/wildcard-kernel-cert.yaml \
        --set-string certManagerNamespace="$(gentian_cert_manager_namespace)" \
        --set-string kernelDomain="${KERNEL_DOMAIN}" \
        --set-string dns01ClusterIssuer="${DNS01_CLUSTER_ISSUER}" \
        --set-string dnsProvider="${dns_provider}" \
        "${dns_args[@]+"${dns_args[@]}"}" \
        | kubectl apply -f -
    success "Kernel wildcard Certificate wildcard-kernel applied in $(gentian_cert_manager_namespace)."
    info "Issuance status:  kubectl get certificate wildcard-kernel -n $(gentian_cert_manager_namespace)"

    # 4) Propagate wildcard-kernel-tls → wildcard-tls in kernel app namespaces.
    #    The Tenant operator issues per-tenant wildcard certs (tenant-*-wildcard-tls),
    #    but the kernel service namespaces are not managed by the operator.
    #    Wait up to 180 s for the cert to be issued first.
    # Current, not merely present. A Secret from the previous issuer exists
    # throughout a reissue -- after a switch from staging to production it
    # stayed for the eight minutes DNS-01 took -- and waiting only for
    # existence copied that old certificate to the Gateway and moved on, so
    # the cluster served staging until somebody re-ran C-03. DNS-01 needs the
    # TXT records to propagate, which takes minutes, not the 180s this was.
    local timeout="${GENTIAN_WILDCARD_WAIT_SECS:-900}"
    local deadline=$(( SECONDS + timeout )) reported=0
    info "Waiting for wildcard-kernel-tls to be issued by ${DNS01_CLUSTER_ISSUER} (max $(( timeout / 60 ))m)..."
    until kernel_wildcard_current; do
        if (( SECONDS > deadline )); then break; fi
        if (( SECONDS - reported >= 60 )); then
            reported=${SECONDS}
            info "  $(kubectl get certificate wildcard-kernel -n "$(gentian_cert_manager_namespace)" \
                -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}' 2>/dev/null)"
        fi
        sleep 5
    done
    if ! kernel_wildcard_current; then
        warn "wildcard-kernel-tls not yet issued (LE rate-limited or still pending)."
        warn "Re-run install.sh or manually copy the secret once the Certificate is Ready."
        return
    fi
    save_kernel_wildcard
    propagate_kernel_wildcard
}

# install_kernel_wildcard_gardener — the kernel wildcard from a Gardener
# shoot's certificate service, which solves DNS-01 with the shoot's own DNS
# credential: the same names in the same Secret as cert-manager's, so the
# copies and everything that reads them are unchanged. Not kept on this host:
# the service has its own issuer and renews in the cluster.
install_kernel_wildcard_gardener() {
    local ns; ns="$(gentian_cert_manager_namespace)"
    banner "Installing kernel wildcard Certificate (Gardener certificate service)"
    kubectl apply -f - <<EOF_CERT
apiVersion: cert.gardener.cloud/v1alpha1
kind: Certificate
metadata:
  name: wildcard-kernel
  namespace: ${ns}
  labels:
    app.kubernetes.io/managed-by: gentian-os
spec:
  commonName: ${KERNEL_DOMAIN}
  dnsNames:
    - "*.${KERNEL_DOMAIN}"
  secretRef:
    name: wildcard-kernel-tls
    namespace: ${ns}
EOF_CERT
    local timeout="${GENTIAN_WILDCARD_WAIT_SECS:-900}"
    local deadline=$(( SECONDS + timeout ))
    info "Waiting for wildcard-kernel-tls to be issued by the shoot (max $(( timeout / 60 ))m)..."
    until kernel_wildcard_current; do
        (( SECONDS > deadline )) && break
        sleep 5
    done
    if ! kernel_wildcard_current; then
        warn "wildcard-kernel-tls not yet issued: $(kubectl get certificates.cert.gardener.cloud wildcard-kernel \
            -n "${ns}" -o jsonpath='{.status.state}: {.status.message}' 2>/dev/null)"
        warn "Re-run ./install.sh --only C-03 once it is Ready."
        return
    fi
    success "Kernel wildcard issued by the shoot's certificate service."
    propagate_kernel_wildcard
}

# =============================================================================
# The kernel wildcard, kept on this host across purges
# =============================================================================
#
# Let's Encrypt allows five certificates per week for the same set of names,
# and a purge throws the wildcard away with its namespace -- so a debugging
# week of reinstalls ran out of production certificates, and dev clusters used
# staging instead, whose chain nothing in the cluster trusts. Keeping the
# issued certificate here and handing it back to cert-manager before it orders
# a new one makes a reinstall cost nothing: cert-manager adopts a Secret whose
# certificate matches the Certificate's names and issuer, and renews it only
# when it is due, which is once in some sixty days however often the cluster
# is rebuilt.
#
# One file per kernel domain, mode 0600, beside the break-glass key that is
# already on this host. It is overwritten rather than accumulated, removed
# the moment it can no longer be used (expired, other names, other ACME
# environment), and removed by --purge --cluster-infra -- the same flag that
# removes the published DNS records, for the same reason.

# kernel_wildcard_current — the wildcard Secret holds what the Certificate
# asks for now: Ready, and issued by the issuer it names. cert-manager records
# the issuer on the Secret, so a certificate left from a previous issuer --
# present, valid, and wrong -- does not pass.
kernel_wildcard_current() {
    local ns want ready have
    ns="$(gentian_cert_manager_namespace)"
    # Gardener's: Ready for the names asked now, and the Secret written.
    if gentian_kernel_wildcard_issued_by_gardener; then
        read -r want ready < <(kubectl get certificates.cert.gardener.cloud wildcard-kernel -n "${ns}" \
            -o jsonpath='{.spec.commonName} {.status.state}' 2>/dev/null || true)
        [[ "${want}" == "${KERNEL_DOMAIN:-}" && "${ready}" == "Ready" ]] || return 1
        [[ -n "$(kubectl get secret wildcard-kernel-tls -n "${ns}" \
            -o jsonpath='{.data.tls\.crt}' 2>/dev/null || true)" ]]
        return
    fi
    # `|| true` inside: the substitution runs in a subshell that inherits the
    # ERR trap, so a Certificate that is gone -- every purge after the edge
    # namespace went -- printed the installer's abort banner from in there,
    # though the answer is the ordinary "nothing to keep".
    read -r want ready < <(kubectl get certificate wildcard-kernel -n "${ns}" \
        -o jsonpath='{.spec.issuerRef.name} {.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    [[ -n "${want}" && "${ready}" == "True" ]] || return 1
    have="$(kubectl get secret wildcard-kernel-tls -n "${ns}" \
        -o jsonpath='{.metadata.annotations.cert-manager\.io/issuer-name}' 2>/dev/null)"
    [[ "${have}" == "${want}" ]]
}

gentian_wildcard_cache_file() {
    printf '%s/%s.json' "${GENTIAN_CERT_CACHE:-${HOME}/.gentian/certs}" "${KERNEL_DOMAIN:?}"
}

# save_kernel_wildcard — keep the issued wildcard for the next install.
#
# The Secret as cert-manager wrote it, annotations included: they name the
# issuer and the Certificate, and cert-manager compares them before deciding
# whether a Secret it finds is its own.
save_kernel_wildcard() {
    [[ -n "${KERNEL_DOMAIN:-}" ]] || return 0
    # The shoot keeps and renews its own; the copy here is cert-manager's.
    gentian_kernel_wildcard_issued_by_gardener && return 0
    command -v jq >/dev/null 2>&1 || return 0
    # Only what the claim asks for: mid-reissue the Secret still holds the
    # previous issuer's certificate, and keeping that would keep the wrong one.
    kernel_wildcard_current || return 0
    local file json tmp
    file="$(gentian_wildcard_cache_file)"
    json="$(kubectl get secret wildcard-kernel-tls -n "$(gentian_cert_manager_namespace)" -o json 2>/dev/null \
        | jq -c 'select((.data["tls.crt"] // "") != "" and (.data["tls.key"] // "") != "")
                 | {apiVersion, kind, type, data,
                    metadata: {name: .metadata.name,
                               labels: (.metadata.labels // {}),
                               annotations: ((.metadata.annotations // {})
                                 | with_entries(select(.key | startswith("cert-manager.io/"))))}}' \
        2>/dev/null)" || return 0
    [[ -n "${json}" ]] || return 0
    [[ -f "${file}" && "$(cat "${file}")" == "${json}" ]] && return 0
    mkdir -p "$(dirname "${file}")" && chmod 700 "$(dirname "${file}")" || return 0
    tmp="$(mktemp "${file}.XXXXXX")" || return 0
    chmod 600 "${tmp}"
    if ! { printf '%s\n' "${json}" > "${tmp}" && mv -f "${tmp}" "${file}"; }; then
        rm -f "${tmp}"
        return 0
    fi
    info "Kept the kernel wildcard in ${file} for the next install (rate limits)."
}

# _cached_wildcard_unusable <file> <issuer> — why the copy cannot be reused,
# or nothing when it can.
_cached_wildcard_unusable() {
    local file="$1" issuer="$2" crt key want have ca
    command -v openssl >/dev/null 2>&1 || { echo "openssl is not installed"; return 0; }
    crt="$(jq -r '.data["tls.crt"] // empty' "${file}" 2>/dev/null | base64 -d 2>/dev/null)"
    key="$(jq -r '.data["tls.key"] // empty' "${file}" 2>/dev/null | base64 -d 2>/dev/null)"
    [[ -n "${crt}" && -n "${key}" ]] || { echo "it is not a readable TLS Secret"; return 0; }

    # A day's margin: a certificate that expires mid-install is no saving.
    openssl x509 -noout -checkend 86400 <<< "${crt}" >/dev/null 2>&1 \
        || { echo "it has expired or expires within a day"; return 0; }
    [[ "$(openssl x509 -noout -pubkey <<< "${crt}" 2>/dev/null)" == \
       "$(openssl pkey -pubout <<< "${key}" 2>/dev/null)" ]] \
        || { echo "its key does not match its certificate"; return 0; }

    # Exactly the names the Certificate asks for; anything else and
    # cert-manager would reissue anyway.
    want="$(printf '%s\n' "${KERNEL_DOMAIN}" "*.${KERNEL_DOMAIN}" | sort)"
    have="$(openssl x509 -noout -ext subjectAltName <<< "${crt}" 2>/dev/null \
        | tr ',' '\n' | sed -n 's/^[[:space:]]*DNS://p' | sort)"
    [[ "${have}" == "${want}" ]] || { echo "it covers other names ($(echo "${have}" | tr '\n' ' '))"; return 0; }

    # The ACME environment the claim names now: a staging certificate kept
    # from before a switch to production is exactly the one not to restore.
    ca="$(openssl x509 -noout -issuer <<< "${crt}" 2>/dev/null)"
    if [[ "${issuer}" == *staging* ]]; then
        [[ "${ca}" == *STAGING* ]] || echo "it is a production certificate and the claim asks for staging"
    else
        [[ "${ca}" != *STAGING* ]] || echo "it is a staging certificate and the claim asks for production"
    fi
    return 0
}

# restore_kernel_wildcard <cluster-issuer> — hand a kept wildcard back to
# cert-manager before the Certificate is applied, so it is adopted rather than
# ordered again. Never fatal: without a usable copy, cert-manager issues as it
# always did.
restore_kernel_wildcard() {
    local issuer="$1" ns file why
    [[ -n "${KERNEL_DOMAIN:-}" ]] || return 0
    command -v jq >/dev/null 2>&1 || return 0
    file="$(gentian_wildcard_cache_file)"
    [[ -f "${file}" ]] || return 0
    ns="$(gentian_cert_manager_namespace)"
    # A live Secret is cert-manager's own and newer than any copy.
    kubectl get secret wildcard-kernel-tls -n "${ns}" >/dev/null 2>&1 && return 0

    why="$(_cached_wildcard_unusable "${file}" "${issuer}")"
    if [[ -n "${why}" ]]; then
        info "Not reusing the kept kernel wildcard: ${why}. Removing ${file}."
        rm -f "${file}"
        return 0
    fi
    # The issuer annotations follow the claim: the copy was checked against
    # its ACME environment above, and a matching name is what lets
    # cert-manager adopt it.
    if jq --arg ns "${ns}" --arg issuer "${issuer}" \
        '.metadata.namespace = $ns
         | .metadata.annotations["cert-manager.io/issuer-name"] = $issuer
         | .metadata.annotations["cert-manager.io/issuer-kind"] = "ClusterIssuer"
         | .metadata.annotations["cert-manager.io/issuer-group"] = "cert-manager.io"
         | .metadata.annotations["cert-manager.io/certificate-name"] = "wildcard-kernel"' \
        "${file}" | kubectl apply -f - >/dev/null; then
        success "Reused the kept kernel wildcard (valid until $(jq -r '.data["tls.crt"]' "${file}" \
            | base64 -d | openssl x509 -noout -enddate 2>/dev/null | cut -d= -f2)); cert-manager adopts it instead of ordering."
    else
        warn "Could not restore the kept kernel wildcard; cert-manager will issue a new one."
    fi
}

# purge_kernel_wildcard_cache — under --purge --cluster-infra only.
purge_kernel_wildcard_cache() {
    [[ -n "${KERNEL_DOMAIN:-}" ]] || return 0
    local file; file="$(gentian_wildcard_cache_file)"
    [[ -f "${file}" ]] || return 0
    rm -f "${file}" && success "Removed ${file}."
    rmdir "$(dirname "${file}")" 2>/dev/null || true
}
