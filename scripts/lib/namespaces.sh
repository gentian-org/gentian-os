#!/usr/bin/env bash
# The cluster's namespace layout, read from kernel/namespaces.yaml. Nothing
# else in the installer names a kernel namespace: a step asks for one by
# function, so the name lives in one file and the labels come with it.
#
#   ns_kernel <function>        → the namespace name
#   ns_kernel_all               → every kernel namespace name, in order
#   ns_system_all               → every system namespace name, in order
#   ns_labels <name>            → "gentianos.io/tier=… gentianos.io/function=…"
#   ns_ensure <name>            → create if absent, then apply the labels
#   ns_ensure_kernel            → all kernel namespaces, plus labels on the platform's own
#   ns_kernel_policies_sync     → the kernel namespaces' NetworkPolicies, or none (KERNEL_NETWORK_POLICIES)
#   ns_kernel_policies_ok       → whether the cluster carries exactly those
#   gentian_ways_in_ensure      → the platform's Service of each way in, where its namespace exists
#   gentian_way_in_address <w>  → that Service's address, or nothing

NAMESPACES_FILE="${NAMESPACES_FILE:-${SCRIPT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}/kernel/namespaces.yaml}"

# _ns_table prints "<name> <tier> <function>" per line for the kernel and the
# labeled sections. A flat awk pass: the file is regular by construction and
# the installer must not depend on a YAML parser being present.
# The awk program uses awk's own field variables; it is kept in a shell
# variable so that no positional-looking reference appears inside a function
# body, which the arity lint would otherwise read as a shell parameter.
# shellcheck disable=SC2016 # awk's $NF, deliberately not expanded by the shell
_NS_TABLE_AWK='
    /^kernel:/   { section = "kernel";   next }
    /^labelled:/ { section = "labelled"; next }
    /^[a-z]/     { section = "";         next }
    section == "" { next }
    /^  - name:/     { name = $NF; tier = (section == "kernel") ? "kernel" : ""; fn = ""; next }
    /^    tier:/     { tier = $NF; next }
    /^    function:/ { fn = $NF; print name, tier, fn; next }
'

_ns_table() {
    awk "${_NS_TABLE_AWK}" "${NAMESPACES_FILE}"
}

ns_kernel() {
    local fn="${1:?ns_kernel <function>}" name
    name="$(_ns_table | awk -v fn="${fn}" '$2 == "kernel" && $NF == fn { print $1 }')"
    [[ -n "${name}" ]] || { echo "no kernel namespace has function '${fn}' in ${NAMESPACES_FILE}" >&2; return 1; }
    echo "${name}"
}

# ns_system <function> — the system namespace with that function, from the
# same table. System namespaces are composed from the Cluster claim, so the
# name existing here does not mean the namespace exists on the cluster.
ns_system() {
    local fn="${1:?ns_system <function>}" name
    # Its own pass over the system section rather than a third section in
    # _ns_table, whose other readers (ns_ensure_kernel among them) would then
    # start labeling namespaces Crossplane owns.
    name="$(awk -v fn="${fn}" '
        /^system:/  { in_sys = 1; next }
        /^[a-z]/    { in_sys = 0; next }
        in_sys && /^  - name:/     { name = $NF; next }
        in_sys && /^    function:/ { if ($NF == fn) print name }
    ' "${NAMESPACES_FILE}")"
    [[ -n "${name}" ]] || { echo "no system namespace has function '${fn}' in ${NAMESPACES_FILE}" >&2; return 1; }
    echo "${name}"
}

ns_kernel_all() {
    _ns_table | awk '$2 == "kernel" && $1 ~ /^kernel-/ { print $1 }'
}

# The system namespaces the layout names, whether or not this cluster's claim
# composes them.
ns_system_all() {
    awk '
        /^system:/  { in_sys = 1; next }
        /^[a-z]/    { in_sys = 0; next }
        in_sys && /^  - name:/ { print $NF }
    ' "${NAMESPACES_FILE}"
}

ns_labels() {
    local name="${1:?ns_labels <name>}"
    _ns_table | awk -v n="${name}" '$1 == n { printf "gentianos.io/tier=%s gentianos.io/function=%s\n", $2, $NF }'
}

# On a Gardener shoot a webhook points every pod at the API server's public
# name instead of the kubernetes Service, an address the kernel's egress rules
# do not admit. This label, Gardener's own opt-out, keeps the pods of a
# namespace on the Service. Elsewhere nothing reads it. Kernel namespaces
# only: the platform's own are the platform's.
NS_API_SERVICE_HOST_OPT_OUT="apiserver-proxy.networking.gardener.cloud/inject=disable"

# _ns_own_labels <name> -- the labels beyond tier and function that a
# namespace gentian-os creates carries.
_ns_own_labels() {
    [[ "${1:?}" == kernel-* ]] && echo "${NS_API_SERVICE_HOST_OPT_OUT}"
    return 0
}

ns_ensure() {
    local name="${1:?ns_ensure <name>}" labels
    labels="$(ns_labels "${name}")"
    [[ -n "${labels}" ]] || { echo "namespace '${name}' is not in ${NAMESPACES_FILE}" >&2; return 1; }
    labels="${labels} $(_ns_own_labels "${name}")"
    if ! kubectl get namespace "${name}" >/dev/null 2>&1; then
        kubectl create namespace "${name}" >/dev/null
    fi
    # shellcheck disable=SC2086 # key=value words, by construction
    kubectl label --overwrite namespace "${name}" ${labels} >/dev/null
}

ns_labelled_ok() {
    local name="${1:?}" tier fn own
    read -r tier fn < <(_ns_table | awk -v n="${name}" '$1 == n { print $2, $NF }')
    [[ -n "${tier}" ]] || return 1
    [[ "$(kubectl get namespace "${name}" -o jsonpath='{.metadata.labels.gentianos\.io/tier}' 2>/dev/null)" == "${tier}" ]] &&
    [[ "$(kubectl get namespace "${name}" -o jsonpath='{.metadata.labels.gentianos\.io/function}' 2>/dev/null)" == "${fn}" ]] || return 1
    own="$(_ns_own_labels "${name}")"
    [[ -z "${own}" ]] ||
        [[ "$(kubectl get namespace "${name}" -o jsonpath='{.metadata.labels.apiserver-proxy\.networking\.gardener\.cloud/inject}' 2>/dev/null)" == "${own#*=}" ]]
}

ns_ensure_kernel() {
    local name
    for name in $(ns_kernel_all); do
        ns_ensure "${name}"
    done
    # The platform's own namespaces are labeled where they exist and left alone
    # where they do not: gentian-os does not create kube-system.
    for name in $(_ns_table | awk '$1 !~ /^kernel-/ { print $1 }'); do
        kubectl get namespace "${name}" >/dev/null 2>&1 || continue
        if ns_declined "${name}"; then
            # Declined after having been labelled: the labels come off, or the
            # claim would say one thing and the cluster go on doing the other.
            kubectl label namespace "${name}" gentianos.io/tier- gentianos.io/function- >/dev/null
            continue
        fi
        ns_ensure "${name}"
    done
    return 0
}

# ns_declined <name> -- whether the claim declines to label one of the
# platform's own namespaces.
#
# The kernel tier is what the baseline policies leave alone, so labeling a
# namespace into it is an exemption. The load balancer's is the one a cluster
# may refuse: MetalLB needs the host's network and capabilities the baseline
# forbids, and it is allowed them unless the claim sets platformParams.metallb
# to "false". The namespace is found by its function, never by its name.
ns_declined() {
    local name="${1:?ns_declined <name>}" fn
    fn="$(_ns_table | awk -v n="${name}" '$1 == n { print $NF }')"
    [[ "${fn}" == "load-balancer" && "${METALLB_ALLOWED:-true}" == "false" ]]
}

# -----------------------------------------------------------------------------
# Who may reach a pod of a kernel namespace.
#
# One file of NetworkPolicies, generated from the inventory of who calls what
# (internal/kernel/kernelnet/inventory.yaml). It is applied with the
# namespaces, before a pod exists in any of them, so no rule ever arrives
# under a running workload on a fresh install and nothing has to be running
# to deliver it: not Argo CD, not the operator.
#
# KERNEL_NETWORK_POLICIES, which the installer reads from the Cluster
# claim's spec.networkPolicies.kernel: true applies them, and unset means
# true. Anything else removes every one of them and applies none.
# (docs/reference/install.md), and off again the same way if a component
# then times out reaching another.
#
# Each policy carries the digest of the file it came from as a label, which
# is how a policy a later file no longer has is found and removed, and how
# check() tells that the cluster has this file's rules and not an earlier
# one's.
#
# A namespace that needs no internet has a policy, kernel-egress, that keeps
# its pods inside the cluster and admits the API server. The API server's
# address is the cluster's (on a managed cluster often a public one), so the
# file says API-SERVER and api-server where it goes, and these are replaced
# with the endpoints of the Service kubernetes as the file is applied. The
# endpoints are part of the digest: an API server that moved is a change.
# -----------------------------------------------------------------------------
KERNEL_NETWORK_POLICIES_FILE="${KERNEL_NETWORK_POLICIES_FILE:-${SCRIPT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}/kernel/security/network-policies/kernel-network-policies.yaml}"
KERNEL_NETWORK_POLICY_LABEL="gentianos.io/kernel-network-policy"

ns_kernel_policies_wanted() {
    [[ "${KERNEL_NETWORK_POLICIES:-true}" == "true" ]]
}

# ns_cni_enforces_policy -- whether a NetworkPolicy refuses anything on this
# cluster. A CNI without enforcement accepts the objects and ignores them, so
# only a connection that should be refused can tell. A throwaway namespace
# with a default-deny rule and a listening pod; a client that gets through
# means the rules are decoration. The pods meet the platform's baseline
# admission policies, which an installed cluster applies to this namespace.
ns_cni_enforces_policy() {
    local ns="gentian-cni-probe" ip rc=0
    kubectl create namespace "${ns}" >/dev/null 2>&1 || true
    kubectl apply -n "${ns}" -f - >/dev/null <<EOF || rc=2
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: deny-ingress
spec:
  podSelector: {}
  policyTypes: [Ingress]
---
apiVersion: v1
kind: Pod
metadata:
  name: server
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: server
      image: busybox:1.36
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "while true; do nc -l -p 8080; done"]
      securityContext:
        runAsNonRoot: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
---
apiVersion: v1
kind: Pod
metadata:
  name: client
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  securityContext:
    runAsNonRoot: true
    runAsUser: 65534
    seccompProfile:
      type: RuntimeDefault
  containers:
    - name: client
      image: busybox:1.36
      imagePullPolicy: IfNotPresent
      command: ["sh", "-c", "sleep 300"]
      securityContext:
        runAsNonRoot: true
        allowPrivilegeEscalation: false
        capabilities:
          drop: [ALL]
EOF
    if (( rc == 0 )) && kubectl wait -n "${ns}" --for=condition=Ready pod/server pod/client --timeout=90s >/dev/null 2>&1; then
        ip="$(kubectl get pod server -n "${ns}" -o jsonpath='{.status.podIP}')"
        # Give the CNI a moment to program the rule it was handed.
        sleep 3
        kubectl exec -n "${ns}" client -- nc -z -w 3 "${ip}" 8080 >/dev/null 2>&1 && rc=1
    else
        rc=2
    fi
    kubectl delete namespace "${ns}" --wait=false >/dev/null 2>&1 || true
    return "${rc}"
}

# _ns_kernel_policies_api_server -- "<address block> ...<TAB><port> ..." of
# the API server, as the file's egress rules admit it; nothing when the file
# has no such rule. Fails when the file has one and the cluster names no
# endpoint: a rule that admitted nothing would cut the namespace's pods off
# the API server.
_ns_kernel_policies_api_server() {
    grep -q '^ *cidr: API-SERVER$' "${KERNEL_NETWORK_POLICIES_FILE}" || return 0
    local addrs ports a blocks=""
    addrs="$(kubectl get endpointslice -n default -l kubernetes.io/service-name=kubernetes \
        -o jsonpath='{range .items[*].endpoints[*]}{.addresses[*]}{" "}{end}' 2>/dev/null)" || return 1
    ports="$(kubectl get endpointslice -n default -l kubernetes.io/service-name=kubernetes \
        -o jsonpath='{.items[*].ports[*].port}' 2>/dev/null)" || return 1
    for a in ${addrs}; do
        case "${a}" in
            *:*) blocks="${blocks}${a}/128"$'\n' ;;
            *)   blocks="${blocks}${a}/32"$'\n' ;;
        esac
    done
    blocks="$(printf '%s' "${blocks}" | sort -u | tr '\n' ' ')"
    # shellcheck disable=SC2086 # one port per word
    ports="$(printf '%s\n' ${ports} | sort -un | tr '\n' ' ')"
    [[ -n "${blocks// /}" && -n "${ports// /}" ]] || return 1
    printf '%s\t%s\n' "${blocks% }" "${ports% }"
}

# _ns_kernel_policies_digest <api server> -- the file's digest, and the API
# server's endpoints its egress rules are written with.
_ns_kernel_policies_digest() {
    { cat "${KERNEL_NETWORK_POLICIES_FILE}"; printf '%s\n' "${1:-}"; } |
        openssl dgst -sha256 | awk '{ print substr($NF, 1, 16) }'
}

# _ns_kernel_policies_stamped <digest> <api server> -- the file, with the
# digest as a label beside the one every policy carries, and the API
# server's address blocks and ports in place of API-SERVER and api-server:
# the first in the line that holds the placeholder, every further one as a
# list item of its own above it. awk rather than sed: a newline in a
# replacement is not something every sed writes.
# shellcheck disable=SC2016 # awk's own variables, not the shell's
_NS_POLICY_STAMP_AWK='
    BEGIN {
        split(api, parts, "\t")
        nblocks = split(parts[1], blocks, " ")
        nports = split(parts[2], ports, " ")
    }
    $1 == "cidr:" && $2 == "API-SERVER" {
        match($0, /^ */)
        for (i = 1; i <= nblocks; i++) {
            if (i > 1) printf "%*s- ipBlock:\n", RLENGTH - 4, ""
            printf "%*scidr: %s\n", RLENGTH, "", blocks[i]
        }
        next
    }
    $1 == "-" && $2 == "port:" && $3 == "api-server" {
        match($0, /^ */)
        for (i = 1; i < nports; i++) {
            printf "%*s- port: %s\n", RLENGTH, "", ports[i]
            printf "%*s  protocol: TCP\n", RLENGTH, ""
        }
        printf "%*s- port: %s\n", RLENGTH, "", ports[nports]
        next
    }
    { print }
    $1 == label ":" && $2 == "\"true\"" {
        match($0, /^ */)
        printf "%*s%s-digest: \"%s\"\n", RLENGTH, "", label, digest
    }
'

_ns_kernel_policies_stamped() {
    awk -v label="${KERNEL_NETWORK_POLICY_LABEL}" -v digest="${1:?digest}" -v api="${2:-}" \
        "${_NS_POLICY_STAMP_AWK}" "${KERNEL_NETWORK_POLICIES_FILE}"
}

# _ns_kernel_policies_live [selector] -- "<namespace>/<name>" per policy these
# rules own, optionally narrowed by a further label selector.
_ns_kernel_policies_live() {
    local selector="${KERNEL_NETWORK_POLICY_LABEL}=true${1:+,${1}}"
    kubectl get networkpolicy --all-namespaces -l "${selector}" \
        -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' 2>/dev/null
}

# _ns_kernel_policies_twins <api server> -- the CiliumNetworkPolicy beside
# every kernel policy that admits the API server by address, on a cluster
# that runs Cilium. Cilium never lets an ipBlock select the address it
# knows as the kube-apiserver identity, so where the API server's endpoint
# is one (Kubermatic's Tunneling puts it on every node) those rules admit
# nothing. The operator writes these twins for every policy it sees, but it
# arrives at D-01, and every pod A-01 closes in before then would time out
# on the API server. Written here with the operator's own name, labels,
# owner and spec (scripts/lib/apiserver-twins.py), so it takes them over
# unchanged; owned by their policies, they go with them.
_ns_kernel_policies_has_cilium() {
    kubectl get crd ciliumnetworkpolicies.cilium.io >/dev/null 2>&1
}

_ns_kernel_policies_twins_wanted() {
    kubectl get networkpolicy --all-namespaces -l "${KERNEL_NETWORK_POLICY_LABEL}=true" -o json 2>/dev/null |
        python3 -I "${SCRIPT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}/scripts/lib/apiserver-twins.py" "${1:-}"
}

_ns_kernel_policies_twins() {
    [[ -n "${1:-}" ]] || return 0
    _ns_kernel_policies_has_cilium || return 0
    local twins
    twins="$(_ns_kernel_policies_twins_wanted "$1")" || return 1
    [[ "${twins}" == *'"items": []'* ]] && return 0
    printf '%s\n' "${twins}" | kubectl apply -f - >/dev/null
}

# _ns_kernel_policies_twins_ok <api server> -- every twin the policies on the
# cluster call for is there. Nothing is asked of a cluster without Cilium.
_ns_kernel_policies_twins_ok() {
    [[ -n "${1:-}" ]] || return 0
    _ns_kernel_policies_has_cilium || return 0
    local want have
    want="$(_ns_kernel_policies_twins_wanted "$1" |
        python3 -I -c 'import json,sys; [print(i["metadata"]["namespace"]+"/"+i["metadata"]["name"]) for i in json.load(sys.stdin)["items"]]' |
        sort)" || return 1
    have="$(kubectl get ciliumnetworkpolicy --all-namespaces -l gentianos.io/apiserver-twin-of \
        -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}' 2>/dev/null | sort)"
    ! comm -23 <(printf '%s\n' "${want}") <(printf '%s\n' "${have}") | grep -q .
}

ns_kernel_policies_ok() {
    if ! ns_kernel_policies_wanted; then
        [[ -z "$(_ns_kernel_policies_live)" ]]
        return
    fi
    local api digest want have
    api="$(_ns_kernel_policies_api_server)" || return 1
    digest="$(_ns_kernel_policies_digest "${api}")" || return 1
    want="$(grep -c '^kind: NetworkPolicy$' "${KERNEL_NETWORK_POLICIES_FILE}")"
    have="$(_ns_kernel_policies_live "${KERNEL_NETWORK_POLICY_LABEL}-digest=${digest}" | grep -c .)"
    [[ "${have}" == "${want}" ]] &&
        [[ -z "$(_ns_kernel_policies_live "${KERNEL_NETWORK_POLICY_LABEL}-digest!=${digest}")" ]] &&
        _ns_kernel_policies_twins_ok "${api}"
}

# _ns_kernel_policies_remove [selector] -- delete the policies these rules own.
_ns_kernel_policies_remove() {
    local entry
    while IFS= read -r entry; do
        [[ -n "${entry}" ]] || continue
        kubectl delete networkpolicy "${entry#*/}" -n "${entry%%/*}" --ignore-not-found >/dev/null
    done < <(_ns_kernel_policies_live "${1:-}")
}

ns_kernel_policies_sync() {
    if ! ns_kernel_policies_wanted; then
        _ns_kernel_policies_remove
        return 0
    fi
    local api digest
    api="$(_ns_kernel_policies_api_server)" || {
        error "the Service kubernetes in default names no endpoint, and the kernel's egress rules admit the API server by its address"
        return 1
    }
    digest="$(_ns_kernel_policies_digest "${api}")" || return 1
    # The digest goes in beside the label every policy carries. One apply of
    # one file: a namespace's rules arrive together.
    _ns_kernel_policies_stamped "${digest}" "${api}" | kubectl apply -f - >/dev/null || return 1
    # What an earlier file had and this one has not.
    _ns_kernel_policies_remove "${KERNEL_NETWORK_POLICY_LABEL}-digest!=${digest}"
    _ns_kernel_policies_twins "${api}" || {
        error "the Cilium twins of the kernel's NetworkPolicies could not be applied; pods behind them cannot reach the API server"
        return 1
    }
}

# =============================================================================
# What a namespace holds — every namespaced kind, not a list kept by hand
# =============================================================================
#
# A namespace object and its contents are separate keys in the datastore.
# Removing the namespace (its finalizer forced through /finalize) while objects
# are still stored leaves those objects in place, invisible until a namespace of
# the same name is created again and they reappear in it: a purge on MicroK8s
# left forty of kernel-edge's objects — cert-manager's Deployments, its Helm
# release record, letsencrypt keys — inside the namespace A-01 recreated the
# next morning. So whatever removes a namespace, or vouches for one, asks this.

# Every kind that is namespaced and can be listed and deleted. Discovery that
# fails for one group (an aggregated API whose service is gone) still prints
# the rest and exits non-zero, so the output is taken whatever the exit code:
# an aggregated API stores nothing in the datastore, so nothing of it can be
# left behind. events.events.k8s.io is the same objects as core events.
ns_namespaced_kinds() {
    { kubectl api-resources --verbs=list,delete --namespaced -o name --request-timeout=30s 2>/dev/null || true; } \
        | { grep -vx 'events.events.k8s.io' || true; }
}

# One line per object: "<kind>[.<group>]/<name><TAB><creationTimestamp>" — the
# reference is one kubectl get/patch/delete takes as it is. Asked for all kinds
# in one call, and kind by kind when that call fails (a CRD removed between
# discovery and the list makes the whole call fail). Works for a namespace that
# no longer exists, which is exactly where objects left behind are found.
# Returns 2 when discovery returned no kinds at all: nothing can be vouched for.
# shellcheck disable=SC2016 # jq's own variables
_NS_OBJECTS_JQ='.items[]? |
    ((.kind | ascii_downcase)
     + (if (.apiVersion | contains("/")) then "." + (.apiVersion | split("/")[0]) else "" end)
     + "/" + .metadata.name) + "\t" + (.metadata.creationTimestamp // "")'

ns_objects() {
    local ns="${1:?ns_objects <namespace>}" kinds kind out
    kinds="$(ns_namespaced_kinds)"
    [[ -n "${kinds}" ]] || return 2
    if out="$(kubectl get "$(printf '%s\n' "${kinds}" | paste -sd, -)" -n "${ns}" \
            --ignore-not-found -o json --request-timeout=60s 2>/dev/null)"; then
        printf '%s' "${out}" | jq -r "${_NS_OBJECTS_JQ}" 2>/dev/null || true
        return 0
    fi
    for kind in ${kinds}; do
        kubectl get "${kind}" -n "${ns}" --ignore-not-found -o json --request-timeout=30s 2>/dev/null \
            | jq -r "${_NS_OBJECTS_JQ}" 2>/dev/null || true
    done
    return 0
}

# ns_warn_stale_objects <namespace> — objects older than the namespace that
# holds them. A namespace cannot contain anything created before it was, so
# each one is a leftover of an earlier namespace of the same name whose
# contents were never deleted. Reported with the command that removes them,
# never removed here: they may be the only copy of something (a Helm release
# record, a certificate's key) somebody wants to look at first.
ns_warn_stale_objects() {
    local ns="${1:?}" created stale count
    created="$(kubectl get namespace "${ns}" -o jsonpath='{.metadata.creationTimestamp}' 2>/dev/null || true)"
    [[ -n "${created}" ]] || return 0
    # RFC 3339 in UTC, so the strings order as the times do.
    stale="$(ns_objects "${ns}" | awk -F'\t' -v c="${created}" '$2 != "" && $2 < c { print $1 }' || true)"
    [[ -n "${stale}" ]] || return 0
    count="$(printf '%s\n' "${stale}" | wc -l | tr -d ' ')"
    warn "${ns} (created ${created}) holds ${count} object(s) older than itself:"
    printf '%s\n' "${stale}" | sed 's/^/      /'
    warn "  They are left over from an earlier ${ns} whose contents were never deleted,"
    warn "  and the steps that follow will find them as if they were their own."
    warn "  Remove them, then run ./install.sh again:"
    warn "    kubectl delete -n ${ns} --wait=false $(printf '%s\n' "${stale}" | paste -sd' ' -)"
    return 1
}

# ── The ways in ──────────────────────────────────────────────────────────────
#
# A pod that has to dial one of the cluster's public names -- the realm's
# issuer, the name mail is submitted at -- is given the name in its host
# table, at the address of a Service the platform keeps for that way in
# (internal/controller/ways_in.go): in-edge and in-inside in the edge
# namespace, in-submission where Postfix runs. A host table holds an address,
# and a Service keeps its address for as long as the object exists.
#
# The operator gives each of them the selector and the ports of the Service
# it stands beside. The vault, Headlamp and Argo CD are installed before the
# operator runs and need the address then, so the installer makes each
# Service where it is missing: one port, no selector, and the address that
# stays. It is created and never applied: applying over one that exists would
# put back the single port and take away the selector the operator wrote.

GENTIAN_WAYS_IN="edge inside submission"

# _way_in_namespace <way> -- where the way in's Service is: the edge
# namespace, or the mail namespace, which the Cluster claim composes.
_way_in_namespace() {
    case "${1:?_way_in_namespace <edge|inside|submission>}" in
        edge|inside) ns_kernel edge ;;
        submission)  ns_system mail ;;
        *) echo "no way in is called '${1}'" >&2; return 1 ;;
    esac
}

# _way_in_port <way> -- the port the way in is dialed at.
_way_in_port() {
    case "${1:?_way_in_port <edge|inside|submission>}" in
        submission) echo 587 ;;
        *)          echo 443 ;;
    esac
}

# gentian_way_in_address <edge|inside|submission> -- the address of the
# platform's Service of that way in, or nothing while there is none.
gentian_way_in_address() {
    local way="${1:?gentian_way_in_address <edge|inside|submission>}" ns ip
    ns="$(_way_in_namespace "${way}" 2>/dev/null)" || return 0
    ip="$(kubectl get service "in-${way}" -n "${ns}" -o jsonpath='{.spec.clusterIP}' 2>/dev/null || true)"
    [[ -n "${ip}" && "${ip}" != "None" ]] || return 0
    echo "${ip}"
}

# gentian_way_in_ensure <way> -- the Service, made where it is missing. A way
# in whose namespace does not exist yet is left for the step that follows the
# namespace: the mail namespace is composed from the Cluster claim.
gentian_way_in_ensure() {
    local way="${1:?gentian_way_in_ensure <edge|inside|submission>}" ns port
    ns="$(_way_in_namespace "${way}")" || return 1
    port="$(_way_in_port "${way}")"
    kubectl get namespace "${ns}" >/dev/null 2>&1 || return 0
    kubectl get service "in-${way}" -n "${ns}" >/dev/null 2>&1 && return 0
    kubectl create -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata:
  name: in-${way}
  namespace: ${ns}
  labels:
    app.kubernetes.io/managed-by: gentian-os
    gentianos.io/way-in: ${way}
spec:
  type: ClusterIP
  ports:
  - name: tcp-${port}
    port: ${port}
    targetPort: ${port}
    protocol: TCP
EOF
}

# gentian_ways_in_ensure -- every way in whose namespace exists.
gentian_ways_in_ensure() {
    local way
    for way in ${GENTIAN_WAYS_IN}; do
        gentian_way_in_ensure "${way}" || return 1
    done
}

# gentian_ways_in_present -- whether every way in whose namespace exists has
# its Service.
gentian_ways_in_present() {
    local way ns
    for way in ${GENTIAN_WAYS_IN}; do
        ns="$(_way_in_namespace "${way}")" || return 1
        kubectl get namespace "${ns}" >/dev/null 2>&1 || continue
        kubectl get service "in-${way}" -n "${ns}" >/dev/null 2>&1 || return 1
    done
}
