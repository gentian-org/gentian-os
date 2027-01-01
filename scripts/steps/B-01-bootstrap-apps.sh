#!/usr/bin/env bash
# step: B-01-bootstrap-apps
# phase: secrets
# credentials: none
# requires: A-06-argocd
# provides: the gentian AppProject and the kernel Applications of kernel/bootstrap/chart (reloader, cnpg, kyverno, headlamp, node-apparmor Synced and Healthy; openbao and openbao-transit Synced, awaiting their init; kernel-postgres created, awaited by C-02; crossplane created, taking over the chart A-04 installed), each in its layout namespace; on a cluster whose operator, ApplicationSets and Headlamp sign-in are on, the root Application gentian-bootstrap, which Argo CD renders that chart for, Synced
# mutates: the ValidatingAdmissionPolicy gentian-namespace-tier and its binding (who may set a namespace's tier, function and mac-waiver labels); a placeholder Secret openbao-transit-unseal in the seal namespace; the vault's TLS in the secrets namespace (a self-signed Issuer, the CA openbao-ca, its Issuer, the serving Certificate openbao-tls); the copy openbao-ca-bundle of that CA's certificate in the cert-manager, control and provisioning namespaces; the vault pods' tls-crt-sha256 annotation, after signaling them to load their certificate; a restart of the custodian when the CA it trusts changed; Application and AppProject objects in the gitops namespace; what they sync lands in the seal, secrets, data, admission, observability and edge namespaces
# pins: headlamp openbao reloader cnpg kyverno external-dns crossplane

# The chart reads the namespace layout (kernel/namespaces.yaml, the file A-01
# created the namespaces from) and resolves every destination from it; it
# refuses to render an Application whose function the layout does not have.

# Synced says git and cluster agree; Healthy says the workload came up. Most
# Applications here must be both. The vault and its seal cannot be Healthy
# until they are initialised, which is the next steps' work, so for them B-01
# asks only Synced and their init steps ask Healthy. external-dns is declared
# here but not waited on: it needs a DNS credential that arrives with the
# secrets steps, and Argo CD brings it up once that lands. Rendering it with
# dnsProvider=none instead left the cluster with no DNS writer at all, so a
# kernel hostname the operator later published never resolved.
_v5_app_state() {
    local ns="$1" app="$2"
    kubectl get application "${app}" -n "${ns}" -o jsonpath='{.status.sync.status} {.status.health.status}' 2>/dev/null
}

_v5_delivered() {
    local ns="$1" app="$2" want="${3:-healthy}" state
    state="$(_v5_app_state "${ns}" "${app}")"
    case "${want}" in
        synced)  [[ "${state%% *}" == "Synced" ]] ;;
        *)       [[ "${state}" == "Synced Healthy" ]] ;;
    esac
}

# _v5_reached <stage> -- whether the cluster already has what a later step
# turned on, as "true" or "false".
#
# B-01 renders the bootstrap Applications with the operator, the
# ApplicationSets and Headlamp's OIDC off, because on a fresh cluster none of
# them can work yet; D-01, C-02 and D-03 render the same set again with what
# each has made possible. A step run on its own -- `--only B-01`, or C-02 --
# rendered with the flags it sets and the rest at false, and the apply put
# the earlier state back: Headlamp lost its OIDC and asked for a pasted token,
# and the operator's Application kept its old spec. Each flag a render does not
# set now defaults to the state already reached, so a re-run never goes back.
_v5_reached() {
    local gitops; gitops="$(ns_kernel gitops)"
    # The root Application exists from the moment all three are on, and
    # renders them on.
    if _v5_root_exists; then echo true; return 0; fi
    case "$1" in
        appsets)
            kubectl get application gentian-appsets -n "${gitops}" >/dev/null 2>&1 && echo true || echo false ;;
        operator)
            kubectl get application gentian-os -n "${gitops}" >/dev/null 2>&1 && echo true || echo false ;;
        headlamp-oidc)
            # D-03 writes the real kubeconfig in place of the chart's
            # placeholder once the realm and the headlamp client exist.
            local kc
            kc="$(kubectl get secret headlamp-kubeconfig -n "$(ns_kernel observability)" \
                -o jsonpath='{.data.config}' 2>/dev/null | base64 -d 2>/dev/null || true)"
            if [[ -n "${kc}" && "${kc}" != *"${HEADLAMP_KUBECONFIG_PLACEHOLDER:-PLACEHOLDER_REPLACED_BY_THE_INSTALLER}"* ]]; then
                echo true
            else
                echo false
            fi ;;
        *) echo false ;;
    esac
}

_v5_apps_healthy() { echo "reloader cnpg kyverno headlamp node-apparmor"; }
_v5_apps_synced()  { echo "openbao openbao-transit"; }
# Created here, waited for later. kernel-postgres's role passwords are
# ExternalSecrets on the ClusterSecretStore the Cluster claim composes (C-01),
# reading a vault B-03 initialises -- so on a fresh cluster neither exists yet,
# Argo CD stops the sync at that wave, and the database itself is never
# applied. Waiting for it to be Healthy here could only time out. Nothing in
# this phase needs Postgres (OpenBao keeps its own storage); its first readers
# are Keycloak and OpenFGA, and C-02 waits for it before them. Earlier
# installs never saw this because they ran where a previous install's store
# was still standing.
_v5_apps_deferred() { echo "kernel-postgres"; }
_v5_apps()         { echo "$(_v5_apps_healthy) $(_v5_apps_synced) $(_v5_apps_deferred)"; }


# _v5_keep_chart_version <profile> [version] -- the chart version a render
# names for one of the platform's own components.
#
# D-03 reads the version from the registry or the release index and passes
# it in. Every other caller passes nothing, and nothing means "what this
# cluster installed": a render that named no version would take the
# component back to whatever the operator chart works out by itself, which
# on a cluster that follows a branch is no chart at all until the operator's
# release reconciler has named the build again. An empty cluster has nothing
# to keep, and the render leaves the version out.
_v5_keep_chart_version() {
    local profile="$1" have="${2:-}"
    if [[ -n "${have}" ]]; then
        printf '%s' "${have}"
        return 0
    fi
    have="$(kubectl get componentprofiles.gentianos.io "${profile}" \
        -o jsonpath='{.spec.package.chart.version}' 2>/dev/null || true)"
    # What the operator chart renders while nobody has named a version.
    [[ "${have}" != "0.0.0-unresolved" ]] || have=""
    printf '%s' "${have}"
}

# _v5_keep_build_version <profile> [version] -- the same for a component
# published with the operator's image (home sync, porter, liaison), whose
# version the operator chart reads off image.tag on a release: only a build
# of a branch is kept, so that a release's is never held at the last one.
_v5_keep_build_version() {
    local have
    have="$(_v5_keep_chart_version "$@")"
    [[ "${have}" == *-dev.* ]] || have=""
    printf '%s' "${have}"
}

# _v5_installer_username -- the user name the API server knows this
# installer by, or nothing when it cannot say.
_v5_installer_username() {
    kubectl auth whoami -o jsonpath='{.status.userInfo.username}' 2>/dev/null || true
}

# _v5_tier_guard_ok -- whether the namespace tier guard is in place and names
# this installer. A run under another user has to render it again, or that
# user could not repair a namespace's tier label.
_v5_tier_guard_ok() {
    local named
    kubectl get validatingadmissionpolicybinding gentian-namespace-tier >/dev/null 2>&1 || return 1
    named="$(kubectl get validatingadmissionpolicy gentian-namespace-tier \
        -o jsonpath='{.metadata.annotations.gentianos\.io/installer-username}' 2>/dev/null)" || return 1
    [[ "${named}" == "$(_v5_installer_username)" ]]
}

# _v5_render [helm arguments] -- the bootstrap chart as this run renders it:
# from this checkout, the claim in the deployments checkout, this run's
# environment and what it reads from the cluster. More arguments go to helm
# after the installer's own, so they win.
_v5_render() {
    # The namespace layout, the component pins and the size table are not
    # passed: the chart reads kernel/namespaces.yaml, versions.yaml and
    # kernel/sizes.yaml itself (its files/ directory links to them).
    # platforms.yaml is a values file as it is (its top-level dnsProviders
    # table is what the chart reads).
    # Helm says so for each link on every render, which is taken out of
    # what it writes to stderr below.

    # Each instance's backend, read before anything is rendered: a failure to
    # read what the vault's volume holds stops the render, where a command
    # substitution among helm's arguments would pass an empty value on.
    local vault_storage transit_storage
    vault_storage="$(openbao_storage_for_render openbao)" || return 1
    transit_storage="$(openbao_storage_for_render openbao-transit)" || return 1

    local tmp
    tmp="$(mktemp -d)"

    # The cluster's size and what the claim asks for single components, as
    # the claim's fields: the chart picks the row of the table and lays the
    # requests over it. The size is checked here first, so a word that is
    # none stops the render with the installer's own message.
    local size size_args=() _request
    size="$(gentian_cluster_size)" || { rm -rf "${tmp}"; return 1; }
    gentian_size_overrides_valid || { rm -rf "${tmp}"; return 1; }
    size_args=(--set-string "spec.size=${size}")
    while IFS= read -r _request; do
        [[ -n "${_request}" ]] || continue
        size_args+=(--set-string "spec.requests.${_request%%=*}=${_request#*=}")
    done < <(printf '%s\n' "${CLUSTER_REQUESTS:-}" | tr ',' '\n')

    # The keys the AppProject will accept commits from (AD-2), read out of the
    # deployments checkout rather than this host's keyring: the repository is
    # what the cluster has to agree with. Absent, the chart renders no
    # sourceIntegrity policy -- an unarmed cluster rather than one that
    # refuses every sync.
    local signing_values="${tmp}/signing.yaml" signing_id
    { echo "signing:"; echo "  keys:"; } > "${signing_values}"
    for signing_id in $(gentian_signing_keys_from_deployment \
        "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel"); do
        [[ -n "${signing_id}" ]] && printf '  - "%s"\n' "${signing_id}" >> "${signing_values}"
    done

    # Who this installer is to the API server: the one user beside the
    # platform's own that may set a namespace's tier label
    # (templates/namespace-tier-guard.yaml). A values file, not --set-string,
    # which would split a name with a comma in it; a JSON string is YAML.
    local installer_values="${tmp}/installer.yaml"
    printf 'installer:\n  username: %s\n' \
        "$(jq -Rn --arg u "$(_v5_installer_username)" '$u')" > "${installer_values}"

    # The zones external-dns may write besides the kernel domain's: the
    # claim's certificates.dnsZones, read as one comma-joined value
    # (claim_list_setting). A values file for the same reason as above --
    # --set-string would split the list at its commas and read the second
    # zone as a second key.
    local dns_zones_values="${tmp}/dns-zones.yaml" _zone
    # A key only where there is something under it: a key with nothing is
    # null to Helm, which takes the claim's own value away.
    local dns_zones="${DNS_ZONES:-}"
    dns_zones="${dns_zones// /}"
    if [[ -z "${dns_zones}" && -z "${DNS_RECORDS:-}" ]]; then
        echo "{}" > "${dns_zones_values}"
    else
        {
            echo "spec:"
            echo "  certificates:"
            if [[ -n "${dns_zones}" ]]; then
                echo "    dnsZones:"
                printf '%s\n' "${dns_zones}" | tr ',' '\n' | while IFS= read -r _zone; do
                    # An if, not [[ ]] &&: a false test as the loop's last
                    # command fails the pipeline -- and with it the install.
                    if [[ -n "${_zone}" ]]; then printf '    - "%s"\n' "${_zone}"; fi
                done
            fi
            # The records external-dns publishes with nothing on the cluster
            # behind them (certificates.dnsRecords), the same way. Each holds
            # spaces, which the chart splits; only the empty line is dropped.
            if [[ -n "${DNS_RECORDS:-}" ]]; then
                echo "    dnsRecords:"
                printf '%s\n' "${DNS_RECORDS}" | tr ',' '\n' | while IFS= read -r _zone; do
                    if [[ -n "${_zone}" ]]; then printf '    - "%s"\n' "${_zone}"; fi
                done
            fi
        } > "${dns_zones_values}"
    fi

    # What the zone's host needs beyond its credential (the claim's
    # certificates.dnsParams), the same pairs the cert-manager chart is
    # rendered with: the solver and external-dns have to name one server.
    local dns_args=() _dns_arg
    while IFS= read -r _dns_arg; do dns_args+=("${_dns_arg}"); done \
        < <(gentian_set_args_from_pairs spec.certificates.dnsParams "${DNS_PARAMS:-}")

    # The Cluster claim, as the file it is: the chart reads the cluster's
    # settings from its spec (the "claim" helper of the chart). The settings
    # are named again below, as spec.<field>, from the variables the claim
    # was read into (load_deployments_cluster_settings): they say the same
    # unless this run's environment says otherwise, and they are all there is
    # on a run that has no claim file yet.
    local claim_args=()
    local claim_file="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/cluster.yaml"
    [[ -r "${claim_file}" ]] && claim_args=(-f "${claim_file}")

    helm template gentian-bootstrap "${SCRIPT_DIR}/kernel/bootstrap/chart" \
        "${claim_args[@]+"${claim_args[@]}"}" \
        -f "${SCRIPT_DIR}/kernel/platforms.yaml" \
        "${size_args[@]}" \
        -f "${signing_values}" -f "${installer_values}" -f "${dns_zones_values}" \
        --set-string "spec.certificates.dnsProvider=$(gentian_dns_provider)" \
        --set-string "spec.kernelDomain=${KERNEL_DOMAIN:-}" \
        --set-string "waysIn.edge=$(gentian_way_in_address edge)" \
        --set-string "waysIn.submission=$(gentian_way_in_address submission)" \
        --set-string "platform=$(gentian_platform)" \
        --set-string "cluster=${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}" \
        --set-string "spec.networkMode=${NETWORK_MODE:-tunnel}" \
        --set-string "osRepo=${GENTIAN_OS_REPO:-https://github.com/gentian-org/gentian-os}" \
        --set-string "gentianOsBranch=$(gentian_os_ref)" \
        --set-string "gentianOsRevision=$(gentian_os_revision)" \
        --set-string "spec.storageClass=${STORAGE_CLASS:-}" \
        --set-string "openbao.storage=${vault_storage}" \
        --set-string "openbao.transitStorage=${transit_storage}" \
        --set-string "stage=${GENTIAN_DEPLOYMENTS_STAGE:-dev}" \
        --set-string "deployments.repo=${GENTIAN_DEPLOYMENTS_REPO:-}" \
        --set-string "deployments.revision=${GENTIAN_DEPLOYMENTS_BRANCH:-main}" \
        --set-string "deployments.cluster=${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}" \
        --set-string "appsets.enabled=${V5_APPSETS:-$(_v5_reached appsets)}" \
        --set-string "operator.enabled=${V5_OPERATOR:-$(_v5_reached operator)}" \
        --set-string "operator.tag=${GENTIAN_OS_IMAGE_TAG:-}" \
        --set-string "headlamp.oidc.enabled=${V5_HEADLAMP_OIDC:-$(_v5_reached headlamp-oidc)}" \
        --set-string "spec.identity.kernelRealm=${KERNEL_REALM:-kernel}" \
        --set-string "spec.monitoring.chart.repository=${MONITORING_CHART_REPOSITORY:-}" \
        --set-string "desktop.chartVersion=$(_v5_keep_chart_version desktop "${DESKTOP_CHART_VERSION:-}")" \
        --set-string "adminConsole.chartVersion=$(_v5_keep_chart_version admin-console "${ADMIN_CONSOLE_CHART_VERSION:-}")" \
        --set-string "concierge.chartVersion=$(_v5_keep_chart_version concierge "${CONCIERGE_CHART_VERSION:-}")" \
        --set-string "homesync.chartVersion=$(_v5_keep_build_version homesync "${HOMESYNC_CHART_VERSION:-}")" \
        --set-string "porter.chartVersion=$(_v5_keep_build_version porter "${PORTER_CHART_VERSION:-}")" \
        --set-string "liaison.chartVersion=$(_v5_keep_build_version liaison "${LIAISON_CHART_VERSION:-}")" \
        --set-string "spec.llm.enabled=${LLM_SUPPORT:-false}" \
        --set-string "spec.tenancyMode=${TENANCY_MODE:-multi}" \
        --set-string "spec.certificates.acmeEnv=${ACME_ENV:-production}" \
        --set-string "spec.mail.host=${EXTERNAL_SMTP_HOST:-}" \
        --set-string "spec.mail.serviceMode=$(gentian_mail_service_mode)" \
        --set-string "spec.mail.mailboxes=${MAIL_MAILBOXES:-}" \
        --set-string "spec.mail.egressHost=${MAIL_EGRESS_HOST:-}" \
        --set-string "spec.mail.listeners.submission=${MAIL_SUBMISSION:-}" \
        --set-string "spec.mail.listeners.imaps=${MAIL_IMAPS:-}" \
        --set-string "spec.networkPolicies.stores=${STORE_NETWORK_POLICIES:-true}" \
        --set-string "spec.networkPolicies.kernel=${KERNEL_NETWORK_POLICIES:-true}" \
        --set-string "spec.usageStatistics.enabled=$(gentian_usage_statistics_enabled)" \
        --set-string "spec.usageStatistics.url=${GENTIAN_USAGE_STATISTICS_URL:-}" \
        "${dns_args[@]+"${dns_args[@]}"}" \
        "$@" \
        2> >(grep -v 'found symbolic link in path' >&2)
    local rc=$?
    rm -rf "${tmp}"
    return ${rc}
}

# =============================================================================
# The root Application
# =============================================================================
# While a cluster is being installed, the installer applies what the chart
# renders itself: the operator, the ApplicationSets and Headlamp's OIDC each
# come on in a later step, once what they need exists. From the moment all
# three are on, the chart is Argo CD's: the installer applies one Application
# on the chart (gentian-bootstrap, templates/bootstrap-root.yaml), Argo CD
# renders the chart from the repository and the Cluster claim, and a release
# that changes the chart reaches the cluster when the release reconciler
# moves that Application's revision.
#
# Two objects of the chart stay the installer's (installer.applies): the
# namespace tier guard, which names the installer's own user, and Headlamp's
# kubeconfig, whose client secret the installer derives.

_V5_ROOT=gentian-bootstrap

_v5_claim_file() {
    printf '%s' "${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/cluster.yaml"
}

_v5_root_exists() {
    kubectl get application "${_V5_ROOT}" -n "$(ns_kernel gitops)" >/dev/null 2>&1
}

# _v5_by_root -- whether this run's render is Argo CD's to apply: the root
# Application exists, or the operator, the ApplicationSets and Headlamp's
# OIDC are all on (reached, or turned on by the step that is running). Never
# without a deployments repository or a claim in it: they are what Argo CD
# renders from.
_v5_by_root() {
    [[ -n "${GENTIAN_DEPLOYMENTS_REPO:-}" && -r "$(_v5_claim_file)" ]] || return 1
    _v5_root_exists && return 0
    [[ "${V5_APPSETS:-$(_v5_reached appsets)}" == "true" \
        && "${V5_OPERATOR:-$(_v5_reached operator)}" == "true" \
        && "${V5_HEADLAMP_OIDC:-$(_v5_reached headlamp-oidc)}" == "true" ]]
}

# _v5_render_on [helm arguments] -- _v5_render with the three switches on,
# as the root Application renders them.
_v5_render_on() {
    V5_APPSETS=true V5_OPERATOR=true V5_HEADLAMP_OIDC=true _v5_render "$@"
}

# _v5_root_manifest -- the root Application, as this run would write it.
#
# The claim's storageClass is the one setting the cluster answers where the
# claim is silent (resolve_storage_class: the cluster's default class). Argo
# CD cannot ask the cluster, so the answer goes into the Application.
_v5_root_manifest() {
    local args=(--set-string root.render=true --show-only templates/bootstrap-root.yaml)
    if [[ -n "${STORAGE_CLASS:-}" ]] && ! yq_get '.spec.storageClass' "$(_v5_claim_file)" >/dev/null 2>&1; then
        args+=(--set-string "root.storageClass=${STORAGE_CLASS}")
    fi
    _v5_render_on "${args[@]}"
}

# _v5_render_as_root <root manifest> -- the chart as Argo CD renders it for
# that root Application: this checkout's chart and table of DNS providers,
# the claim as a values file, and the Application's own values. Nothing of
# this run's environment and nothing read from the cluster.
_v5_render_as_root() {
    local manifest="${1:?_v5_render_as_root <root manifest>}" values rc
    values="$(mktemp)"
    if ! yq_json "${manifest}" | jq -e '.spec.sources[0].helm.valuesObject' > "${values}"; then
        rm -f "${values}"
        return 1
    fi
    helm template "${_V5_ROOT}" "${SCRIPT_DIR}/kernel/bootstrap/chart" \
        -f "${SCRIPT_DIR}/kernel/platforms.yaml" \
        -f "$(_v5_claim_file)" \
        -f "${values}" \
        2> >(grep -v 'found symbolic link in path' >&2)
    rc=$?
    rm -f "${values}"
    return ${rc}
}

# _v5_root_agrees <root manifest> -- whether Argo CD, rendering the chart for
# that root Application, renders what this run renders.
#
# They differ when this run's environment names a setting of the claim's
# differently from the claim (install.env, or an exported variable). While
# the installer applied the chart, the environment won for that run. Argo CD
# renders the claim and nothing else, so such a run would be undone the
# moment it ended; it is refused, and the lines that differ say which
# setting. Compared without the two objects the installer applies itself.
_v5_root_agrees() {
    local manifest="${1:?_v5_root_agrees <root manifest>}" tmp rc=0
    tmp="$(mktemp -d)"
    if ! _v5_render_on --set-string installer.applies=false > "${tmp}/installer.yaml" \
        || ! _v5_render_as_root "${manifest}" > "${tmp}/root.yaml"; then
        rm -rf "${tmp}"
        error "The bootstrap chart could not be rendered, so it is not handed to Argo CD." >&2
        return 1
    fi
    if ! diff "${tmp}/root.yaml" "${tmp}/installer.yaml" > "${tmp}/diff" 2>&1; then
        rc=1
        {
            error "This run renders the kernel Applications differently from what Argo CD renders from the Cluster claim."
            error "  A setting in this run's environment (install.env, or an exported variable) disagrees with"
            error "  $(_v5_claim_file)."
            error "  Argo CD renders the claim, so the claim is where the setting is changed: edit it there,"
            error "  commit it signed, and take the variable out of the environment."
            error "  Lines with < are the claim's, lines with > this run's:"
            grep -E '^[<>]' "${tmp}/diff" | head -n 20 | sed 's/^/    /'
        } >&2
    fi
    rm -rf "${tmp}"
    return ${rc}
}

# _v5_root_synced -- Argo CD has compared the root Application since it was
# last asked to, and what it renders is on the cluster. The refresh
# annotation is Argo CD's own: it takes it off once it has compared.
_v5_root_synced() {
    local ns; ns="$(ns_kernel gitops)"
    [[ -z "$(kubectl get application "${_V5_ROOT}" -n "${ns}" \
        -o jsonpath='{.metadata.annotations.argocd\.argoproj\.io/refresh}' 2>/dev/null)" ]] || return 1
    [[ "$(kubectl get application "${_V5_ROOT}" -n "${ns}" \
        -o jsonpath='{.status.sync.status}' 2>/dev/null)" == "Synced" ]]
}

# _v5_root_current -- the root Application is on the cluster as this run
# would write it, Argo CD renders for it what this run renders, and it is
# synced. The same subset test as for the Applications themselves
# (scripts/lib/bootstrap-app-drift.py).
_v5_root_current() {
    local ns tmp rc=0
    ns="$(ns_kernel gitops)"
    tmp="$(mktemp -d)"
    if ! _v5_root_manifest > "${tmp}/root.yaml" 2>/dev/null; then rm -rf "${tmp}"; return 1; fi
    if ! _v5_root_agrees "${tmp}/root.yaml" 2>/dev/null; then rm -rf "${tmp}"; return 1; fi
    if ! kubectl get application "${_V5_ROOT}" -n "${ns}" -o json > "${tmp}/live.json" 2>/dev/null \
        || ! yq_json "${tmp}/root.yaml" > "${tmp}/root.jsonl" 2>/dev/null \
        || ! python3 "${SCRIPT_DIR}/scripts/lib/bootstrap-app-drift.py" "${tmp}/root.jsonl" "${tmp}/live.json" "${_V5_ROOT}" >/dev/null 2>&1; then
        rc=1
    fi
    rm -rf "${tmp}"
    [[ ${rc} -eq 0 ]] || return 1
    _v5_root_synced
}

# _v5_deliver -- put what this run renders on the cluster: applied by the
# installer while the cluster is being installed, and through the root
# Application from the moment the operator, the ApplicationSets and
# Headlamp's OIDC are all on. Every step that renders the chart calls this.
#
# Headlamp's kubeconfig is applied only for the step that fills it in
# (V5_HEADLAMP_OIDC=true, D-03): the object carries a placeholder, and a
# step that applied it without filling it would sign every administrator out
# of Headlamp.
_v5_deliver() {
    if ! _v5_by_root; then
        _v5_render | kubectl apply -f -
        return
    fi
    local ns tmp own=(--show-only templates/namespace-tier-guard.yaml) t
    ns="$(ns_kernel gitops)"
    tmp="$(mktemp -d)"
    if ! _v5_root_manifest > "${tmp}/root.yaml" || ! _v5_root_agrees "${tmp}/root.yaml"; then
        rm -rf "${tmp}"
        return 1
    fi
    [[ "${V5_HEADLAMP_OIDC:-}" != "true" ]] || own+=(--show-only templates/headlamp-kubeconfig.yaml)
    if ! _v5_render_on "${own[@]}" | kubectl apply -f - \
        || ! kubectl apply -f "${tmp}/root.yaml"; then
        rm -rf "${tmp}"
        return 1
    fi
    rm -rf "${tmp}"
    kubectl annotate application "${_V5_ROOT}" -n "${ns}" argocd.argoproj.io/refresh=normal --overwrite >/dev/null
    info "waiting for Argo CD to render the bootstrap chart (${_V5_ROOT})" >&2
    t=$((SECONDS + 300))
    until _v5_root_synced; do
        request_argo_sync_if_stalled "${ns}" "${_V5_ROOT}"
        if (( SECONDS > t )); then
            {
                error "${_V5_ROOT} is not Synced after 5m:"
                kubectl get application "${_V5_ROOT}" -n "${ns}" \
                    -o jsonpath='{"  sync: "}{.status.sync.status}{"\n"}{range .status.conditions[*]}{"  "}{.type}{": "}{.message}{"\n"}{end}{"  "}{.status.operationState.message}{"\n"}{range .status.resources[?(@.status=="OutOfSync")]}{"  differs: "}{.kind}{" "}{.namespace}{"/"}{.name}{"\n"}{end}' 2>/dev/null
            } >&2
            return 1
        fi
        sleep 3
    done
}

# _v5_root_remove -- take the root Application away, leaving its children:
# the first thing a step's destroy does before it removes one of them, or
# Argo CD would put the child back.
_v5_root_remove() {
    kubectl delete application "${_V5_ROOT}" -n "$(ns_kernel gitops)" --ignore-not-found --wait=false >/dev/null 2>&1 || true
}

# _v5_os_build_pinned — does the gentian-os Application name the build this
# run renders?
#
# The installer pins the platform's image to the build of the commit it is run
# from (resolve_gentian_os_image_tag), and this step is what writes the pin.
# Nothing here asked whether the pin was still that build. So a run from a
# newer checkout found everything else in place and skipped, `--only B-01` --
# the command the documentation gives for taking a newer build -- skipped
# with it, and the cluster went on with the old binary. The Applications
# follow the checkout's commit (gentian_os_revision), so the manifests move
# with the build; the bootstrap Applications' comparison below sees that.
#
# True where there is nothing to compare: a run that resolved no build
# (--status collects none), and a cluster whose Application D-01 has not
# written yet.
_v5_os_build_pinned() {
    local want="${GENTIAN_OS_IMAGE_TAG:-}" ns told
    [[ -n "${want}" ]] || return 0
    ns="$(ns_kernel gitops)"
    kubectl get application gentian-os -n "${ns}" >/dev/null 2>&1 || return 0
    told="$(kubectl get application gentian-os -n "${ns}" \
        -o jsonpath='{.spec.sources[?(@.path=="charts/gentian-os")].helm.valuesObject.image.tag}' 2>/dev/null)"
    [[ "${told}" == "${want}" ]]
}

# _v5_bootstrap_apps_current -- every Application the bootstrap chart renders
# is on the cluster as rendered. Returns 1 on drift; where the comparison
# cannot be made (no python3, or a render yq cannot read) it says so once and
# answers current, because "cannot tell" must not re-apply forever. yq turns
# the render into JSON, so python3 needs nothing beyond its standard library.
_v5_bootstrap_apps_current() {
    local ns tmp names name live rc drift=0
    ns="$(ns_kernel gitops)"
    # Argo CD's to keep as rendered once the root Application is there; what
    # is asked then is whether the root Application itself is current.
    if _v5_by_root; then
        _v5_root_current
        return
    fi
    command -v python3 >/dev/null 2>&1 || { warn "python3 is not on this host: bootstrap Applications are not compared with their templates."; return 0; }
    tmp="$(mktemp -d)"
    if ! _v5_render > "${tmp}/rendered.yaml" 2>/dev/null; then rm -rf "${tmp}"; return 0; fi
    if ! yq_json "${tmp}/rendered.yaml" > "${tmp}/rendered.jsonl" 2>/dev/null; then
        if [[ -z "${_V5_DRIFT_WARNED:-}" ]]; then
            _V5_DRIFT_WARNED=1
            warn "bootstrap Applications could not be compared with their templates (yq could not read the render); run with --force to re-apply them."
        fi
        rm -rf "${tmp}"
        return 0
    fi
    # The rendered file itself, never `kubectl apply --dry-run=client -o json`
    # of it: for an Application that exists, that output carries the live
    # values, and a value changed in the template (a dnsRecords entry in
    # dns-records) compared as unchanged, so the step skipped.
    if ! names="$(python3 "${SCRIPT_DIR}/scripts/lib/bootstrap-app-drift.py" --names "${tmp}/rendered.jsonl" 2>/dev/null)"; then
        if [[ -z "${_V5_DRIFT_WARNED:-}" ]]; then
            _V5_DRIFT_WARNED=1
            warn "bootstrap Applications could not be compared with their templates; run with --force to re-apply them."
        fi
        rm -rf "${tmp}"
        return 0
    fi
    for name in ${names}; do
        live="${tmp}/${name}.json"
        kubectl get application "${name}" -n "${ns}" -o json > "${live}" 2>/dev/null || { drift=1; break; }
        python3 "${SCRIPT_DIR}/scripts/lib/bootstrap-app-drift.py" "${tmp}/rendered.jsonl" "${live}" "${name}" >/dev/null 2>&1
        rc=$?
        if [[ ${rc} -eq 1 ]]; then drift=1; break; fi
        if [[ ${rc} -eq 2 && -z "${_V5_DRIFT_WARNED:-}" ]]; then
            _V5_DRIFT_WARNED=1
            warn "bootstrap Applications could not be compared with their templates; run with --force to re-apply them."
        fi
    done
    rm -rf "${tmp}"
    [[ ${drift} -eq 0 ]]
}

check() {
    local ns app
    ns="$(ns_kernel gitops)"
    kubectl get appproject gentian -n "${ns}" >/dev/null 2>&1 || return 1
    kubectl get certificate openbao-tls -n "$(ns_kernel secrets)" >/dev/null 2>&1 || return 1
    # Signed by the vault's CA, that CA handed to cert-manager, and the vault
    # and the custodian on the current certificates (scripts/lib/openbao.sh).
    openbao_tls_settled || return 1
    _v5_tier_guard_ok || return 1
    # The claim's ACME environment as rendered. App pods choose their trust
    # mount from it, and a claim moved off staging otherwise kept "true" here
    # for good: everything else this checks was still in place.
    local want_staging=false
    [[ "${ACME_ENV:-production}" == "staging" ]] && want_staging=true
    [[ "$(kubectl get configmap gentian-kernel-services -n "$(ns_kernel control)" \
        -o jsonpath='{.data.ACME_STAGING}' 2>/dev/null)" == "${want_staging}" ]] || return 1
    # The switch for the kernel's network rules, as the operator is told it
    # (once there is an operator to tell). Everything else this checks stays
    # in place when the switch moves, so without this a run that turned the
    # rules on or off would leave the operator on the other side of it.
    if kubectl get application gentian-os -n "${ns}" >/dev/null 2>&1; then
        local want_rules=false told_rules
        ns_kernel_policies_wanted && want_rules=true
        told_rules="$(kubectl get application gentian-os -n "${ns}" \
            -o jsonpath='{.spec.sources[?(@.path=="charts/gentian-os")].helm.valuesObject.kernelNetworkPolicies}' 2>/dev/null)"
        [[ "${told_rules:-false}" == "${want_rules}" ]] || return 1
    fi
    # The repository of the monitoring chart the claim names, admitted by the
    # project: a chart named after this step last ran is otherwise never
    # admitted, and its Application cannot sync.
    if [[ -n "${MONITORING_CHART_REPOSITORY:-}" ]]; then
        kubectl get appproject gentian -n "${ns}" -o jsonpath='{.spec.sourceRepos}' 2>/dev/null \
            | grep -qF "\"${MONITORING_CHART_REPOSITORY}\"" || return 1
    fi
    # And the build: a run from a newer checkout is how a cluster takes it.
    _v5_os_build_pinned || return 1
    # And the Applications themselves, against what the checkout renders for
    # them today: a template changed without the build changing -- a new
    # parameter, a corrected sync wave, a bumped chart pin -- otherwise
    # reached a fresh install and never an already-bootstrapped one
    # A subset test, by scripts/lib/bootstrap-app-drift.py.
    _v5_bootstrap_apps_current || return 1
    for app in $(_v5_apps_healthy); do _v5_delivered "${ns}" "${app}" || return 1; done
    for app in $(_v5_apps_synced);  do _v5_delivered "${ns}" "${app}" synced || return 1; done
    return 0
}

apply() {
    banner "Kernel bootstrap Applications"
    # The seal's pod injects its unseal key from this Secret and cannot start
    # without it; the key does not exist until B-02 initialises the seal. A
    # placeholder lets the pod start, and B-02 replaces it.
    if ! kubectl get secret openbao-transit-unseal -n "$(ns_kernel seal)" >/dev/null 2>&1; then
        kubectl create secret generic openbao-transit-unseal -n "$(ns_kernel seal)" \
            --from-literal=unseal-key=placeholder >/dev/null
        info "placeholder openbao-transit-unseal created in $(ns_kernel seal); B-02 replaces it."
    fi
    _v5_deliver || return 1
    local ns app want
    ns="$(ns_kernel gitops)"
    for app in $(_v5_apps_healthy) $(_v5_apps_synced); do
        want=healthy
        case " $(_v5_apps_synced) " in *" ${app} "*) want=synced ;; esac
        info "waiting for ${app} to be Synced$([[ ${want} == healthy ]] && echo ' and Healthy')"
        local t=$((SECONDS + 600))
        until _v5_delivered "${ns}" "${app}" "${want}"; do
            # An Application whose operation is parked on a hook Job that
            # cannot start never syncs again on its own, and no amount of
            # waiting changes that.
            unstick_argo_hook_job "${ns}" "${app}"
            # And an Application whose retries are spent does not try again on
            # its own, however long anything waits for it.
            request_argo_sync_if_stalled "${ns}" "${app}"
            if (( SECONDS > t )); then
                error "${app} is not as required after 10m:"
                kubectl get application "${app}" -n "${ns}" -o jsonpath='{"  sync: "}{.status.sync.status}{"  health: "}{.status.health.status}{" "}{.status.health.message}{"\n"}' 2>/dev/null
                return 1
            fi
            sleep 5
        done
        success "${app} delivered"
    done
    openbao_tls_settle
}

destroy() {
    local ns app
    ns="$(ns_kernel gitops)"
    _v5_root_remove
    # crossplane is the Application alone: it has no finalizer, and Crossplane
    # itself is A-04's to remove.
    for app in $(_v5_apps) crossplane; do
        kubectl delete application "${app}" -n "${ns}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    done
    kubectl delete appproject gentian -n "${ns}" --ignore-not-found >/dev/null 2>&1 || true
    # Cluster-scoped, so no namespace takes it with it. Left behind, it would
    # name this install's user to the next install's first step.
    kubectl delete validatingadmissionpolicybinding gentian-namespace-tier --ignore-not-found >/dev/null 2>&1 || true
    kubectl delete validatingadmissionpolicy gentian-namespace-tier --ignore-not-found >/dev/null 2>&1 || true
}
