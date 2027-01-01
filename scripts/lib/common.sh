#!/usr/bin/env bash
# =============================================================================
# scripts/lib/common.sh — Shared install helpers: logging, config, cluster prep, verification.
# =============================================================================
# Sourced by scripts/lib/load.sh. Do not execute directly.
# =============================================================================

# ─── check() verdicts ────────────────────────────────────────────────────────
# The three answers a step's check() can give. Named because `return 2` at the
# bottom of a step file says nothing about what it means.
#
#   SATISFIED  the step's `provides:` already holds — skip it.
#   MISSING    it does not hold — apply() has work to do.
#   UNDEFINED  the question does not apply, or cannot be answered yet: the
#              feature is switched off, the step has no install-time artifact,
#              or the config that would decide it was never loaded.
#   ALWAYS     the step runs on every pass by design, so there is no state to
#              report. Its work is idempotent and cheap, and answering the
#              question properly would mean duplicating the work — B-10 would
#              have to probe every path kv_put_once already guards, E-02 would
#              have to do the reconcile it exists to perform, and B-04 exports a
#              per-run token that a skip would leave unset for every later step.
#              Applies like MISSING; reads as "always" rather than as a fault.
#
# UNDEFINED exists because a check that returns SATISFIED for "there was nothing
# to do" is indistinguishable from one that returns it for "I verified this is
# done", and only the second is a claim about the cluster. On the forward pass
# both skip; in --status only the second is green.
CHECK_SATISFIED=0
CHECK_MISSING=1
CHECK_UNDEFINED=2
CHECK_ALWAYS=3
# Exported because the readers are the step files in scripts/steps/, which are
# sourced rather than sourced-from-here — same reason install.sh exports the
# Crossplane settings the step bodies read.
export CHECK_SATISFIED CHECK_MISSING CHECK_UNDEFINED CHECK_ALWAYS

# ─── Color helpers ──────────────────────────────────────────────────────────
# The colors and info/success/warn/error live in log.sh, which standalone
# scripts source on their own.
# shellcheck source=scripts/lib/log.sh
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/log.sh"
BLUE='\033[0;34m'; BOLD='\033[1m'
# Exported for the same reason as the CHECK_ constants above: the reader is
# another file. BLUE and BOLD are used only by the step heading in
# scripts/lib/driver.sh, so within this file they look unused and shellcheck
# says so (SC2034). Exporting states the actual contract rather than silencing
# the warning.
export BLUE BOLD
# banner — a heading for a unit of work inside a step.
#
# One line, in the same rule-and-title language the driver uses for a phase, and
# indented under it. It used to be a three-line box of ═, which made the deepest
# thing on the screen the loudest: a phase announced itself with a light rule, a
# step with a bracketed id, and then the work inside that step drew a full-width
# double box. Two visual languages, and the hierarchy upside down.
# banner — a section heading, and only where a section actually begins.
#
# Silent inside a step. The driver already prints the phase rule and then the
# step's own title, so a third heading between them said what the line above it
# had just said, and put a rule across the middle of the step's output. There is
# one structure on screen now: phase, then step, then what the step does.
#
# Still printed outside a step, in the phase's own form, because Credentials and
# Pre-flight checks run before any phase begins and would otherwise have no
# heading at all. GENTIAN_CURRENT_STEP is what tells the two apart — the driver
# sets it around each step and unsets it after.
# gentian_read_only — whether this run promised to change nothing.
#
# --dry-run and --validate both promise it, and each used to be tested for by
# name at the places somebody had thought of. The places nobody had thought of
# are the fault this exists for: a dry run committed and pushed the cluster's
# definition, generated a signing key to do it with, and rewrote
# ~/.gentian/config -- all before the first step's check() ran. One question,
# asked by everything that writes, so a new writer has one thing to ask.
#
# What it covers: the cluster, the deployments checkout and its remote, the
# keyring, and every file this host keeps (~/.gentian, ~/.local/bin, the
# installer's state file). Reading is not covered -- a dry run still asks the
# cluster and the remote what is there.
gentian_read_only() {
    [[ "${GENTIAN_DRY_RUN:-0}" == "1" || "${INSTALL_VALIDATE_ONLY:-0}" == "1" ]]
}

# gentian_would <what an install would do> — say it, where a read-only run
# stops short of doing it. One wording, so the plan a dry run prints can be
# read off its output: every line an install would act on begins the same way.
gentian_would() {
    info "Would $* — not done: this run changes nothing."
}

banner() {
    [[ -n "${GENTIAN_CURRENT_STEP:-}" ]] && return 0
    echo -e "\n${CYAN}── $* ───────────────────────────────────────────${NC}\n"
}

# Retry kubectl when the API server is temporarily unreachable (common on remote
# clusters or flaky client networks). Only connection-level failures are retried;
# resource errors (NotFound, wait timeouts, etc.) fail immediately.
# Override attempts/delay via KUBECTL_RETRY_ATTEMPTS / KUBECTL_RETRY_DELAY_SECS.
# gentian_dns_resolves <host> [zone] — is the name PUBLISHED, not "has my
# machine noticed".
#
# Asks the zone's own nameservers, because the local resolver answers a
# different question. A resolver that queried while the record was still absent
# caches that NXDOMAIN for the zone's negative TTL — the last SOA field, 1800s
# on Cloudflare — so it keeps saying "does not exist" for half an hour after the
# record is live.
#
# That is not hypothetical and not rare: the installer is the thing most likely
# to have asked too early, since it asks in a loop while waiting for the record
# to appear. Observed exactly so — external-dns had created id and portal, both
# authoritative nameservers answered, and getent kept returning nothing while
# D-03 timed out.
#
# The cluster's workloads and Let's Encrypt both resolve from the public DNS
# rather than from this machine, so "published" is the condition worth testing.
#
# Falls back to the local resolver when neither dig nor nslookup is present —
# pre-flight guarantees neither — and a stale negative answer there is worth a
# late wait rather than a wrong verdict, since the fallback can only be
# pessimistic.
# _gentian_zone_nameserver <name> — an authoritative nameserver for the zone
# that CONTAINS name, walking up until one answers.
#
# Callers pass the kernel domain, and a kernel domain is a HOSTNAME: asking for
# NS at test.gentian-os.org returns nothing, because the zone is
# gentian-os.org. The caller then fell through to the local resolver — the one
# path gentian_dns_resolves exists to avoid, since a resolver that asked while
# the name did not exist holds that "no" for the zone's negative TTL, 30
# minutes here, which outlasts the wait.
#
# So the symptom was a step waiting out its full timeout on DNS that had been
# live for ten minutes, while dig against the zone's own nameservers answered
# immediately. Same hostname-versus-zone confusion the cert-manager solver walk
# and the external-dns domain filter each had to fix.
#
# Stops at two labels: the next strip is a public suffix, whose NS records
# would answer for the registry rather than for this zone.
_gentian_zone_nameserver() {
    local candidate="$1" ns=""
    while [[ -n "${candidate}" ]]; do
        ns="$(dig +short NS "${candidate}" 2>/dev/null | head -1)"
        [[ -n "${ns}" ]] && { printf '%s' "${ns}"; return 0; }
        [[ "${candidate}" == *.*.* ]] || break
        candidate="${candidate#*.}"
    done
    return 1
}

# gentian_dns_address <host> [zone] — one IPv4 address for host, from the zone's
# own nameservers.
#
# For probes that must CONNECT rather than merely confirm publication. Two
# things make the local resolver the wrong source for that:
#
#   - It caches negatives for the zone's SOA minimum, 1800s on the zones this
#     installs into, which outlives every wait here. A resolver that asked
#     while a record was being republished holds "no A record" long after the
#     record is back.
#   - A Cloudflare-proxied name always publishes AAAA as well, so a host with
#     no IPv6 route connects to an address it cannot reach and reports a
#     failure that has nothing to do with the service.
#
# Both were observed together: curl chose the AAAA and failed to connect in one
# millisecond, while curl -4 could not resolve at all because the A record was
# negatively cached. The certificates were valid the whole time, and the step
# reported that none was served.
#
# Callers pass the result to curl --resolve, which bypasses name resolution for
# that request entirely.
gentian_dns_address() {
    local host="$1" zone="${2:-}" ns=""
    [[ -n "${host}" ]] || return 1
    command -v dig >/dev/null 2>&1 || return 1
    if [[ -z "${zone}" ]]; then
        zone="$(printf '%s' "${host}" | awk -F. '{ if (NF>=2) print $(NF-1)"."$NF; else print $0 }')"
    fi
    ns="$(_gentian_zone_nameserver "${zone}" || true)"
    if [[ -n "${ns}" ]]; then
        dig +short A "${host}" "@${ns}" 2>/dev/null | grep -E '^[0-9.]+$' | head -1
        return 0
    fi
    dig +short A "${host}" 2>/dev/null | grep -E '^[0-9.]+$' | head -1
}

gentian_dns_resolves() {
    local host="$1"
    local zone="${2:-}"
    local ns=""

    [[ -n "${host}" ]] || return 1
    # The zone defaults to the last two labels, which is right for the domains
    # this installer publishes and wrong only for multi-label public suffixes —
    # where the NS lookup simply returns nothing and this falls through.
    if [[ -z "${zone}" ]]; then
        zone="$(printf '%s' "${host}" | awk -F. '{ if (NF>=2) print $(NF-1)"."$NF; else print $0 }')"
    fi

    if command -v dig >/dev/null 2>&1; then
        ns="$(_gentian_zone_nameserver "${zone}")"
        if [[ -n "${ns}" ]]; then
            [[ -n "$(dig +short A "${host}" "@${ns}" 2>/dev/null | head -1)" ]] && return 0
            [[ -n "$(dig +short AAAA "${host}" "@${ns}" 2>/dev/null | head -1)" ]] && return 0
            return 1
        fi
        [[ -n "$(dig +short A "${host}" 2>/dev/null | head -1)" ]] && return 0
        return 1
    fi

    if command -v nslookup >/dev/null 2>&1; then
        # Same walk as the dig branch, for the same reason: the caller's zone
        # is a hostname, and only its enclosing zone has NS records.
        local candidate="${zone}"
        while [[ -n "${candidate}" ]]; do
            ns="$(nslookup -type=NS "${candidate}" 2>/dev/null | awk '/nameserver =/{print $NF; exit}')"
            [[ -n "${ns}" ]] && break
            [[ "${candidate}" == *.*.* ]] || break
            candidate="${candidate#*.}"
        done
        if [[ -n "${ns}" ]]; then
            nslookup "${host}" "${ns%.}" >/dev/null 2>&1 && return 0
            return 1
        fi
        nslookup "${host}" >/dev/null 2>&1 && return 0
        return 1
    fi

    # Local resolver, negative cache and all. Only ever too pessimistic.
    getent hosts "${host}" >/dev/null 2>&1
}

# gentian_dns_wait_for <hosts, one per line> — wait for public names to resolve.
# D-02 waits for id before D-03; D-05 for the console D-03 creates. Never
# fatal: the steps that need a name wait for it in their own right.
gentian_dns_wait_for() {
    local timeout="${GENTIAN_DNS_WAIT_SECS:-900}"
    local deadline=$(( SECONDS + timeout ))
    local host hosts="$1" pending reported=0

    if [[ -z "${hosts}" ]]; then
        info "No kernel domain resolved from the claim; nothing to wait for."
        return 0
    fi

    # external-dns first: until it runs, nothing is publishing anything, and
    # saying so is more useful than a name that will not resolve for reasons the
    # operator cannot see.
    if ! kubectl get deploy -n "$(ns_kernel edge)" -l app.kubernetes.io/name=external-dns \
        -o name 2>/dev/null | grep -q .; then
        info "Waiting for external-dns to be deployed (Argo CD delivers it)..."
    fi

    while (( SECONDS < deadline )); do
        pending=""
        while IFS= read -r host; do
            [[ -n "${host}" ]] || continue
            # The zone's own nameservers, not this machine's resolver: see
            # gentian_dns_resolves. A resolver that asked before the record
            # existed caches "no" for the zone's negative TTL, which is longer
            # than this wait and would time out on DNS that is already live.
            gentian_dns_resolves "${host}" "${KERNEL_DOMAIN:-}" \
                || pending="${pending}${host} "
        done <<< "${hosts}"

        if [[ -z "${pending}" ]]; then
            success "Kernel hostnames resolve: $(printf '%s' "${hosts}" | tr '\n' ' ')"
            return 0
        fi

        if (( reported == 0 )) || (( SECONDS % 60 < 10 )); then
            info "  waiting for DNS: ${pending%% }"
            reported=1
        fi
        sleep 10
    done

    # Not an error. The steps after this one wait for what they need in their own
    # right, and a cluster whose DNS an operator publishes by hand is a supported
    # arrangement rather than a fault.
    warn "Kernel hostnames did not resolve within $(( timeout / 60 ))m: ${pending%% }"
    warn "  external-dns publishes them from the Gateway's hostnames once it is"
    warn "  running, and its Cloudflare credential must cover this zone."
    warn "  Continuing — the steps that need a public name wait for it themselves."
    return 0
}

# _retry_transient <tool> <attempts> <delay> <transient> <what> <args...> --
# runs <tool> <args...> until it succeeds, fails with an error that does not
# match the extended regex <transient>, or has run <attempts> times, <delay>
# seconds apart, and returns its last status. A failed attempt's stderr is
# printed after it ends; each retry is warned of as "<tool> failed (attempt
# n/m): <what>".
#
# Only a transport failure is retried. A command that is genuinely wrong -- a
# bad value, an immutable field, a failed hook -- fails on its first attempt:
# retrying it would only delay the diagnosis by the length of the backoff.
#
# The status is read in the else branch, not after the fi: after
# `if cmd; then ...; fi` with no branch taken, $? is the status of the if
# construct, 0, and every failure would read as success. And the command runs
# as an if's condition, where set -e does not end the shell at a failed
# attempt that is about to be retried.
#
# Two settings, which _bao_retry uses:
#   _RETRY_STDIN, when set, is every attempt's stdin. A heredoc at the call
#     site reaches this function's stdin once, so a retry after the first
#     attempt consumed it would send an empty body instead of failing loudly.
#   _RETRY_LOUD=1 prints a successful attempt's stderr too, and writes the
#     warnings to stderr. warn() writes to stdout, and in a caller like
#     cp_token=$(_bao_retry token create ... | jq ...) its lines fed jq bogus
#     input, jq closed the pipe, and the next write died of SIGPIPE after one
#     or two of the attempts.
_retry_transient() {
    local tool="$1" attempts="$2" delay="$3" transient="$4" what="$5"
    shift 5
    local n=1 rc=0 err="" err_file
    err_file="$(mktemp)"
    # shellcheck disable=SC2064
    trap "rm -f '${err_file}'; trap - RETURN" RETURN

    while (( n <= attempts )); do
        if [[ -n "${_RETRY_STDIN+set}" ]]; then
            if "${tool}" "$@" 2>"${err_file}" <<<"${_RETRY_STDIN}"; then rc=0; else rc=$?; fi
        else
            if "${tool}" "$@" 2>"${err_file}"; then rc=0; else rc=$?; fi
        fi
        if (( rc == 0 )); then
            if [[ "${_RETRY_LOUD:-}" == 1 && -s "${err_file}" ]]; then cat "${err_file}" >&2; fi
            return 0
        fi
        err="$(<"${err_file}")"
        [[ -n "${err}" ]] && printf '%s\n' "${err}" >&2
        if ! [[ "${err}" =~ ${transient} ]]; then
            return "${rc}"
        fi
        if (( n >= attempts )); then
            return "${rc}"
        fi
        if [[ "${_RETRY_LOUD:-}" == 1 ]]; then
            warn "${tool} failed (attempt ${n}/${attempts}): ${what}" >&2
            warn "  Retrying in ${delay}s..." >&2
        else
            warn "${tool} failed (attempt ${n}/${attempts}): ${what}"
            warn "  Retrying in ${delay}s..."
        fi
        sleep "${delay}"
        n=$((n + 1))
    done
}

# _helm_retry <helm args...> -- helm, retried over a transient network error.
#
# Every chart this installer applies is fetched over the network, from a chart
# repository or an OCI registry, and those have bad seconds. A single one aborts
# the whole run:
#
#   Error: failed to perform "Fetch" on source: Get "https://production.
#   cloudfront.docker.com/.../data?Expires=...": EOF
#
# That killed an install at A-07 with everything before it already applied. The
# steps are idempotent so a re-run resumes, but an operator watching a
# multi-hour install should not have to babysit a CDN.
#
# Override with HELM_RETRY_ATTEMPTS / HELM_RETRY_DELAY_SECS.
_helm_retry() {
    _retry_transient helm "${HELM_RETRY_ATTEMPTS:-4}" "${HELM_RETRY_DELAY_SECS:-10}" \
        '(EOF|connection[[:space:]]refused|connection[[:space:]]reset|TLS[[:space:]]handshake[[:space:]]timeout|i/o[[:space:]]timeout|dial[[:space:]]tcp|no[[:space:]]route[[:space:]]to[[:space:]]host|context[[:space:]]deadline[[:space:]]exceeded|failed[[:space:]]to[[:space:]]perform|temporary[[:space:]]failure[[:space:]]in[[:space:]]name[[:space:]]resolution|502[[:space:]]Bad[[:space:]]Gateway|503[[:space:]]Service[[:space:]]Unavailable|504[[:space:]]Gateway[[:space:]]Time)' \
        "transient network error" "$@"
}

# _kubectl_retry <kubectl args...> -- kubectl, retried over a transient API
# error. Override with KUBECTL_RETRY_ATTEMPTS / KUBECTL_RETRY_DELAY_SECS.
_kubectl_retry() {
    _retry_transient kubectl "${KUBECTL_RETRY_ATTEMPTS:-12}" "${KUBECTL_RETRY_DELAY_SECS:-5}" \
        '(connection[[:space:]]refused|connection[[:space:]]reset|TLS[[:space:]]handshake[[:space:]]timeout|timeout[[:space:]]awaiting[[:space:]]response[[:space:]]headers|Unable[[:space:]]to[[:space:]]connect[[:space:]]to[[:space:]]the[[:space:]]server|no[[:space:]]route[[:space:]]to[[:space:]]host|i/o[[:space:]]timeout|dial[[:space:]]tcp)' \
        "transient API error" "$@"
}

# wait_crds_established <timeout-seconds> <crd-name...> -- every named CRD
# Established, polled rather than left to `kubectl wait`.
#
# `kubectl wait --for=condition=Established` right after an apply fails at
# once when it reads a CRD the API server has not yet given a status:
#
#   error: .status.conditions accessor error: <nil> is of the type <nil>,
#   expected []interface{}
#
# That stopped a fresh install in A-05. Here a CRD that is missing or has no
# status yet is simply not Established yet.
wait_crds_established() {
    local timeout="$1" crd deadline
    shift
    deadline=$((SECONDS + timeout))
    for crd in "$@"; do
        crd="${crd#crd/}"
        until [[ "$(kubectl get crd "${crd}" -o jsonpath='{.status.conditions[?(@.type=="Established")].status}' 2>/dev/null)" == "True" ]]; do
            if (( SECONDS > deadline )); then
                error "CRD ${crd} is not Established after ${timeout}s."
                return 1
            fi
            sleep 2
        done
    done
}

# _bao_retry <bao args...> -- bao, retried over a transient connection error.
# The OpenBao Service resolved by gentian_service_addr answers a one-off
# reachability probe and then, on this host at least, is not reliably
# reachable call to call -- seen live as a bootstrap that minted two of three
# tokens/policies fine (bao's own client retried under the timeout and
# recovered) and then hard-failed on the third with nothing to retry it.
# Override attempts/delay via BAO_RETRY_ATTEMPTS / BAO_RETRY_DELAY_SECS.
#
# Set _BAO_RETRY_STDIN before calling for a command that reads a body from
# stdin (bao policy write NAME -): every attempt is fed the same content.
# bao's stderr is printed after a success too, and its warnings go to stderr
# (_retry_transient, _RETRY_LOUD).
_bao_retry() {
    local _RETRY_LOUD=1
    if [[ -n "${_BAO_RETRY_STDIN+set}" ]]; then
        local _RETRY_STDIN="${_BAO_RETRY_STDIN}"
    fi
    _retry_transient bao "${BAO_RETRY_ATTEMPTS:-6}" "${BAO_RETRY_DELAY_SECS:-5}" \
        '(connection[[:space:]]refused|connection[[:space:]]reset|TLS[[:space:]]handshake[[:space:]]timeout|timeout[[:space:]]awaiting[[:space:]]response[[:space:]]headers|i/o[[:space:]]timeout|dial[[:space:]]tcp)' \
        "transient connection error" "$@"
}

# cri_cleanup() and kubelite_restart() are defined in scripts/lib/lib-runtime.sh
# (sourced near the top of this file) so step destroy() paths can reuse them.

# ─── Paths ────────────────────────────────────────────────────────────────────
# SCRIPT_DIR is already set by the outer install.sh to the repo root before
# this file is sourced. Do not overwrite it. The ":-" default only applies
# when SCRIPT_DIR is unset or empty.
SCRIPT_DIR="${SCRIPT_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"

# ─── Runtime defaults ─────────────────────────────────────────────────────────
# Under ~/.gentian, not /tmp.
#
# This file holds the primary OpenBao's recovery key, and holds it alone: the
# key is issued once, at init, and exists nowhere else until a recovery kit is
# exported. In /tmp that meant the only copy of the one credential that opens
# OpenBao when Keycloak is broken lived somewhere a reboot empties — and the
# window between installing and exporting a kit is however long the operator
# takes to get to it. The documentation's answer was to warn them not to
# reboot, which is not an answer.
#
# ~/.gentian already holds the other things an install must not lose between
# runs (config, the bootstrap credential cache), is mode 700, and is removed by
# purge_local_state — which reads this variable, so the purge follows the file
# without needing to know where it went.
OPENBAO_INIT_FILE="${OPENBAO_INIT_FILE:-${HOME}/.gentian/openbao-init.json}"
# 0 (--no-cluster-infra) leaves the kernel wildcard certificate unissued
# (install_kernel_wildcard) and nothing else.
INSTALL_CLUSTER_INFRA="${INSTALL_CLUSTER_INFRA:-1}"
# A vanilla installation comes with the store's extensions -- the
# Operations Console and the API-extension grant its service needs. 1 leaves
# them out of the scaffold; the OS installs and runs the same either way.
GENTIAN_DISABLE_API_EXTENSIONS="${GENTIAN_DISABLE_API_EXTENSIONS:-0}"
# A vanilla installation reports what it runs to the usage statistics report address,
# once a day (docs/concepts/operations.md). 1 turns that off: nothing is sent,
# and the App Store is not offered. The address itself is the bootstrap
# chart's default (kernel/bootstrap/chart/values.yaml) unless
# GENTIAN_USAGE_STATISTICS_URL names another.
# Unset says nothing either way, and a cluster that already has the report
# turned off then keeps it off (gentian_usage_statistics_enabled); 0 turns it on.
GENTIAN_NO_USAGE_STATISTICS="${GENTIAN_NO_USAGE_STATISTICS:-}"
GENTIAN_USAGE_STATISTICS_URL="${GENTIAN_USAGE_STATISTICS_URL:-}"
# The profiles a vanilla installation materializes for every tenant: https
# addresses of profiles in a catalog (<catalogue>/profiles/<name>.yaml),
# comma separated, each optionally pinned with @sha256:<digest>. Unset means
# the store's extra services from its catalog -- the Operations Console,
# the App Store app and the Aluvian Center -- at the digests that
# catalog's index lists; empty means none.
#
# They are placed unless asked not to: --no-extra-services
# (GENTIAN_NO_EXTRA_SERVICES=1) takes them all away and --extra-services (0)
# brings them back, and the Cluster claim records either
# (spec.catalogue.extraServices), so a later run without a flag keeps what was
# said (gentian_extra_services_enabled).
GENTIAN_NO_EXTRA_SERVICES="${GENTIAN_NO_EXTRA_SERVICES:-}"
# The enterprise services among them: the Operations Console with what comes
# with it, and the monitoring chart. --no-enterprise-services
# (GENTIAN_NO_ENTERPRISE_SERVICES=1) leaves those out and keeps the App Store
# app and the Aluvian Center; --enterprise-services (0) brings them back. The
# claim records it (spec.catalogue.enterpriseServices;
# gentian_enterprise_services_enabled).
GENTIAN_NO_ENTERPRISE_SERVICES="${GENTIAN_NO_ENTERPRISE_SERVICES:-}"
# The monitoring chart that comes with the enterprise services: the store's,
# at its current version on the released branch, which the installer asks the
# registry for (gentian_monitoring_chart_version). A version set here is
# named instead, always. A cluster names the chart on its claim
# (spec.monitoring.chart), where another chart can be named instead.
GENTIAN_MONITORING_CHART_REPOSITORY="${GENTIAN_MONITORING_CHART_REPOSITORY:-ghcr.io/aluvian-hq/charts}"
GENTIAN_MONITORING_CHART_NAME="${GENTIAN_MONITORING_CHART_NAME:-monitoring}"
GENTIAN_MONITORING_CHART_VERSION="${GENTIAN_MONITORING_CHART_VERSION:-}"
# Operator-managed env files (config + secrets). These are optional, but when
# present they are sourced automatically before prompting so installs can be
# fully declarative and non-interactive.
INSTALL_CONFIG_FILE="${INSTALL_CONFIG_FILE:-${SCRIPT_DIR}/install.env}"
INSTALL_AUTO_LOAD_CONFIG="${INSTALL_AUTO_LOAD_CONFIG:-1}"
INSTALL_VALIDATE_ONLY="${INSTALL_VALIDATE_ONLY:-0}"
INSTALL_VERIFY_ONLY="${INSTALL_VERIFY_ONLY:-0}"

# Local on-disk cache of non-secret installer state (kernel domain, etc.) so
# re-runs do not re-prompt. Gitignored. Set INSTALL_STATE_FILE=/dev/null to
# disable persistence.
INSTALL_STATE_FILE="${INSTALL_STATE_FILE:-${SCRIPT_DIR}/.install-state.env}"
CERT_MANAGER_NAMESPACE="${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}"

# Input precedence (highest -> lowest):
#   1) CLI flags / the exported environment install.sh was started with (and
#      what --recover loaded from a kit)
#   2) the installer config file (install.env)
#   3) the Cluster claim in the deployments repository
#      (clusters/<cluster>/kernel/claims/cluster.yaml), for the settings of the
#      cluster
#   4) OpenBao backfill for missing values
#   5) interactive prompts for missing required values
#
# 1 over 2 is load_env_file's doing, for every variable and not for a list of
# them: a value exported for one run beats the file. 2 over 3 is reported on
# every run (load_deployments_cluster_settings), because the claim is where a
# cluster setting belongs.

# ─── Versions ────────────────────────────────────────────────────────────────
# Pinned in versions.yaml, read here. See scripts/lib/versions.sh for why the
# inventory lives in one file rather than beside each helm invocation.
ESO_CHART_VERSION="$(gentian_pin external-secrets chart)"
export ESO_CHART_VERSION
ENVOY_GATEWAY_CHART_VERSION="${ENVOY_GATEWAY_CHART_VERSION:-$(gentian_pin envoy-gateway chart)}"
ENVOY_GATEWAY_NAMESPACE="${ENVOY_GATEWAY_NAMESPACE:-$(ns_kernel edge)}"
GENTIAN_GATEWAY_CONTROLLER_NAME="${GENTIAN_GATEWAY_CONTROLLER_NAME:-gateway.envoyproxy.io/gentian-gatewayclass-controller}"
# The oldest Kubernetes minor this release installs on. It is the pinned Envoy
# Gateway's: 1.9 is tested on 1.33 to 1.36, and nothing else the installer pulls
# asks for more. Raise it with the pin that raises it.
GENTIAN_MIN_KUBERNETES_MINOR=33

load_env_file() {
    local file="$1"
    local label="$2"
    local var
    # Parallel arrays rather than an associative one: stock macOS bash is 3.2,
    # which has no `declare -A`. The two arrays are only ever appended together,
    # so index i of one always matches index i of the other.
    local before_keys=() before_vals=()

    [[ "${file}" == "/dev/null" ]] && return 0
    [[ -r "${file}" ]] || return 0

    # The exported environment beats the file: every variable that is exported
    # with a value now has that value afterwards, whatever the file says.
    #
    # Every variable, not a list of them. This kept a list, and a setting that
    # was not on it went the other way round -- GENTIAN_OS_BRANCH, the stage,
    # the issuer mode -- so an export for one run was silently undone by the
    # file. Exported and non-empty, not merely set: the installer's own
    # defaults (GENTIAN_DISABLE_API_EXTENSIONS, GENTIAN_NO_USAGE_STATISTICS, ...)
    # are assigned before this runs and are not exported, and a default that
    # counted as "already set" was a setting the file could never change.
    while IFS= read -r var; do
        # $_ is the shell's own and changes with every command.
        [[ "${var}" != "_" && -n "${!var:-}" ]] || continue
        before_keys+=("${var}")
        before_vals+=("${!var}")
    done < <(compgen -e)

    set -a
    # shellcheck disable=SC1090
    if ! source "${file}"; then
        set +a
        error "Failed to load ${label} from ${file}. Fix shell syntax in this file and retry."
        return 1
    fi
    set +a

    local i
    for i in "${!before_keys[@]}"; do
        var="${before_keys[$i]}"
        [[ "${!var:-}" == "${before_vals[$i]}" ]] && continue
        export "${var}=${before_vals[$i]}"
        # The name only: an exported value may be a credential.
        info "${var} is set in the environment; that value is used, not the one in ${file}."
    done

    info "Loaded ${label} from ${file}."
}

# validate_config reports which settings and credentials this configuration
# has and whether key values pass basic format validation. Returns 0 when the
# configuration is ready and 1 when it is not; the caller decides what follows
# (--validate goes on to the pre-flight). It used to exit either way, so the
# pre-flight that --validate is documented to run was never reached.
#
# A value an install asks for is not an error here. MASTER_PASSWORD and
# KERNEL_DOMAIN do not exist before a first install, and reporting them as
# missing made the command fail exactly when it is first run.
validate_config() {
    local errors=0 warnings=0
    local deployments_root cluster
    local cluster_claim_file

    deployments_root="${GENTIAN_DEPLOYMENTS_PATH:-${HOME}/.gentian/gentian-deployments}"
    cluster="${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-default-cluster}"
    # The Cluster claim, not cluster-settings.env. That file was retired when
    # its declarative half moved onto the claim, and these messages went on
    # naming it — telling an operator to fix a value in a file that no longer
    # exists, on the one screen whose whole purpose is saying what to fix.
    cluster_claim_file="${deployments_root}/clusters/${cluster}/kernel/claims/cluster.yaml"

    _file_header() {
        local file="$1" role="$2"
        echo ""
        echo "━━━ ${role} ━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━━"
        if [[ -r "${file}" ]]; then
            echo "  [FILE]     ${file}"
        else
            echo "  [ABSENT]   ${file}"
        fi
    }

    _req_from() {
        local var="$1" hint="$2" source_file="$3"
        if [[ -z "${!var:-}" ]]; then
            echo "  [MISSING]  ${var}  — ${hint} (set in ${source_file})"
            (( errors++ )) || true
        else
            echo "  [OK]       ${var}"
        fi
    }

    _opt_from() {
        local var="$1" hint="$2" source_file="$3"
        if [[ -z "${!var:-}" ]]; then
            echo "  [WARN]     ${var}  — not set (${hint}; set in ${source_file})"
            (( warnings++ )) || true
        else
            echo "  [OK]       ${var}"
        fi
    }

    _file_header "the environment" "Secrets checks (environment, ~/.gentian cache, or OpenBao)"
    if [[ -n "${MASTER_PASSWORD:-}" ]]; then
        echo "  [OK]       MASTER_PASSWORD"
    else
        echo "  [PENDING]  MASTER_PASSWORD  — not in the environment, the ~/.gentian cache or this cluster's OpenBao. An install asks for it; an unattended one needs it exported."
    fi
    _opt_from CF_API_TOKEN       "Cloudflare token — needed for DNS-01 wildcard certificates" "the environment"
    if [[ -z "${CF_ZONE_NAME:-}" ]]; then
        echo "  [OK]       CF_ZONE_NAME  (optional; derived from KERNEL_DOMAIN when unset)"
    else
        echo "  [OK]       CF_ZONE_NAME"
    fi

    _file_header "${cluster_claim_file}" "Cluster checks (the Cluster claim)"

    MAIL_SERVICE_MODE="$(gentian_mail_service_mode)"
    if ! mail_mode_valid "${MAIL_SERVICE_MODE}"; then
        echo "  [INVALID]  MAIL_SERVICE_MODE=${MAIL_SERVICE_MODE}  — must be 'relay', 'external' or 'internal' (set in ${cluster_claim_file})"
        local _renamed
        _renamed="$(mail_mode_renamed_message "${MAIL_SERVICE_MODE}")"
        [[ -z "${_renamed}" ]] || echo "             ${_renamed}"
        (( errors++ )) || true
    else
        echo "  [OK]       MAIL_SERVICE_MODE=${MAIL_SERVICE_MODE}  (mailboxes $(gentian_mail_mailboxes), last hop $(gentian_mail_last_hop); every app and realm sends through the cluster's Postfix)"
    fi
    if mail_last_hop_is_provider; then
        _opt_from EXTERNAL_SMTP_HOST "where mail is submitted — mail.host on the Cluster claim" "claims/cluster.yaml"
        _opt_from EXTERNAL_SMTP_PORT "its port, default 587 — mail.port on the claim" "claims/cluster.yaml"
        echo "  [OK]       SMTP relay credentials  (runtime: supplied to the custodian after install)"
    else
        echo "  [OK]       SMTP relay  (not used: Postfix delivers directly)"
    fi
    if [[ "$(gentian_mail_mailboxes)" == "outside" ]]; then
        if [[ -z "${MAIL_IMAP_HOST:-}" ]]; then
            echo "  [INVALID]  mailboxes outside the cluster need mail.imap.host on the Cluster claim"
            echo "             Where the mail server outside the cluster is read."
            echo "             A cluster that only sends through a provider is 'relay', which is what 'external' used to mean."
            (( errors++ )) || true
        else
            echo "  [OK]       MAIL_IMAP_HOST=${MAIL_IMAP_HOST}  (mail.imap.host: where apps read mail)"
        fi
    fi

    NETWORK_MODE="${NETWORK_MODE:-tunnel}"
    if ! mail_network_mode_compatible "${MAIL_SERVICE_MODE}" "${NETWORK_MODE}"; then
        echo "  [INVALID]  hosted mailboxes with NETWORK_MODE=tunnel"
        echo "             Hosting mailboxes needs a reachable SMTP ingress; use MAIL_SERVICE_MODE=relay with an SMTP relay on tunnel clusters."
        (( errors++ )) || true
    elif [[ "$(gentian_mail_mailboxes)" == "hosted" ]]; then
        echo "  [OK]       hosted mailboxes with NETWORK_MODE=${NETWORK_MODE}"
    fi

    # KERNEL_DOMAIN has exactly one authored copy — the cluster's Crossplane
    # Claim (claims/cluster.yaml) — not cluster-settings.env. Resolve it the
    # same way the real install/update flow does before judging it missing.
    resolve_kernel_domain_from_claim
    if [[ -z "${KERNEL_DOMAIN:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
            echo "  [MISSING]  KERNEL_DOMAIN  — platform-wide DNS suffix; not resolvable from claims/cluster.yaml (cluster not bootstrapped yet) and GENTIAN_NONINTERACTIVE=1 (export KERNEL_DOMAIN or set it in ${INSTALL_CONFIG_FILE})"
            (( errors++ )) || true
        else
            echo "  [PENDING]  KERNEL_DOMAIN  — not yet bootstrapped; no claims/cluster.yaml for this cluster yet. Will be prompted for interactively during install (see gentian-os/docs/guides/deployment.md §1)."
        fi
    elif [[ ! "${KERNEL_DOMAIN}" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]; then
        echo "  [INVALID]  KERNEL_DOMAIN=${KERNEL_DOMAIN}  — must match ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?\$"
        (( errors++ )) || true
    else
        echo "  [OK]       KERNEL_DOMAIN=${KERNEL_DOMAIN}"
    fi
    TENANCY_MODE="${TENANCY_MODE:-multi}"
    if [[ "${TENANCY_MODE}" != "multi" && "${TENANCY_MODE}" != "single" ]]; then
        echo "  [INVALID]  TENANCY_MODE=${TENANCY_MODE}  — must be 'multi' or 'single' (set in ${cluster_claim_file})"
        (( errors++ )) || true
    else
        echo "  [OK]       TENANCY_MODE=${TENANCY_MODE}"
    fi

    _opt_from NETWORK_MODE  "networking mode: tunnel (default) or static-ip" "${cluster_claim_file}"
    if [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]]; then
        _req_from NODE_IP   "required in static-ip mode" "${cluster_claim_file}"
    else
        echo "  [OK]       NODE_IP  (not required for NETWORK_MODE=${NETWORK_MODE:-tunnel})"
    fi

    _file_header "${INSTALL_CONFIG_FILE}" "Installer config checks (install.env)"
    _opt_from LETSENCRYPT_EMAIL  "the ACME account address — certManager.letsencryptEmail on the claim; defaults to admin@\${KERNEL_DOMAIN}" "${cluster_claim_file}"
    _req_from GENTIAN_DEPLOYMENTS_REPO    "the address of this cluster's deployments repository; no default" "${INSTALL_CONFIG_FILE}"
    _opt_from GENTIAN_DEPLOYMENTS_BRANCH  "defaults to 'main'" "${INSTALL_CONFIG_FILE}"
    _opt_from GENTIAN_DEPLOYMENTS_GIT_TOKEN "GitHub PAT for operator in-cluster git push" "the environment"
    _opt_from GENTIAN_DEPLOYMENTS_GIT_USERNAME "defaults to x-access-token for GitHub PATs" "the environment"

    LLM_SUPPORT="${LLM_SUPPORT:-false}"
    if [[ "${LLM_SUPPORT}" != "true" && "${LLM_SUPPORT}" != "false" ]]; then
        echo "  [INVALID]  LLM_SUPPORT=${LLM_SUPPORT}  — must be 'true' or 'false' (set in ${INSTALL_CONFIG_FILE} or ${cluster_claim_file})"
        (( errors++ )) || true
    else
        echo "  [OK]       LLM_SUPPORT=${LLM_SUPPORT}"
    fi

    GPU_ACCELERATION="${GPU_ACCELERATION:-false}"
    if [[ "${GPU_ACCELERATION}" != "true" && "${GPU_ACCELERATION}" != "false" ]]; then
        echo "  [INVALID]  GPU_ACCELERATION=${GPU_ACCELERATION}  — must be 'true' or 'false' (set in ${INSTALL_CONFIG_FILE} or ${cluster_claim_file})"
        (( errors++ )) || true
    else
        echo "  [OK]       GPU_ACCELERATION=${GPU_ACCELERATION}"
    fi

    if [[ "${GPU_ACCELERATION}" == "true" ]]; then
        if [[ "${LLM_SUPPORT}" != "true" ]]; then
            echo "  [INVALID]  GPU_ACCELERATION=true requires LLM_SUPPORT=true (set in ${INSTALL_CONFIG_FILE} or ${cluster_claim_file})"
            (( errors++ )) || true
        fi

        # Verify that the cluster actually has GPU resources available
        if kubectl cluster-info --request-timeout=5s >/dev/null 2>&1; then
            local gpus
            gpus=$(kubectl get nodes -o jsonpath='{.items[*].status.allocatable.nvidia\.com/gpu}' 2>/dev/null || true)
            local total_gpus=0
            for gpu in ${gpus}; do
                if [[ "${gpu}" =~ ^[0-9]+$ ]]; then
                    total_gpus=$((total_gpus + gpu))
                fi
            done
            if (( total_gpus > 0 )); then
                echo "  [OK]       GPU_ACCELERATION checks: cluster has ${total_gpus} allocatable GPU(s)"
            else
                echo "  [INVALID]  GPU_ACCELERATION=true but no nodes in the cluster report allocatable 'nvidia.com/gpu' resources."
                (( errors++ )) || true
            fi
        else
            echo "  [WARN]     GPU_ACCELERATION=true: cluster is unreachable, skipping cluster GPU resource check"
            (( warnings++ )) || true
        fi
    fi

    echo ""
    if (( errors > 0 )); then
        echo -e "${RED}Result: ${errors} error(s), ${warnings} warning(s) — config is NOT ready.${NC}"
        return 1
    elif (( warnings > 0 )); then
        echo -e "${YELLOW}Result: 0 errors, ${warnings} warning(s) — config is ready (with caveats).${NC}"
    else
        echo -e "${GREEN}Result: all checks passed — config is ready.${NC}"
    fi
    return 0
}

# load_operator_config sources declarative operator-provided env files before
# cache loading and interactive prompts. This enables non-interactive installs
# driven by pre-filled templates.
load_operator_config() {
    if [[ "${INSTALL_AUTO_LOAD_CONFIG}" != "1" ]]; then
        return 0
    fi
    load_env_file "${INSTALL_CONFIG_FILE}" "installer config"
    # install.secrets.env is NOT loaded. Credentials come from the environment,
    # the 0600 cache under ~/.gentian, or OpenBao — collect_bootstrap_credentials
    # tries all three and prompts for what is left. A plaintext file of secrets
    # beside the installer was a fourth source that nothing rotated and nothing
    # audited, and the one on this machine held a live Cloudflare token.
}


# =============================================================================
# Prompt for the gentian-deployments repo URL/branch, cluster id and stage.
# The repository's address has no default: it is this cluster's own, and an
# invented one is an install that runs until the first thing reads it.
# --lite takes the defaults of the other three unasked.
# The answers reach ~/.gentian/config, where the kubectl-gentian plugin finds
# the deployments repository, through save_kubectl_gentian_config -- once the
# run has confirmed they describe the cluster it reaches.
# =============================================================================
prompt_app_repos() {
    local default_deploy_branch="main"
    local default_deploy_cluster="default-cluster"
    local default_deploy_stage="${ENV:-dev}"
    local v

    if [[ -z "${GENTIAN_DEPLOYMENTS_REPO:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
            error "GENTIAN_DEPLOYMENTS_REPO is not set and GENTIAN_NONINTERACTIVE=1; aborting."
            error "  It is the address of the deployments repository this cluster is defined in"
            error "  and Argo CD reads; there is no default. Set it in ${INSTALL_CONFIG_FILE:-install.env}"
            error "  or export it, and run again."
            exit 1
        fi
        echo ""
        info "Deployment repository (missing values only):"
        v=""
        while [[ -z "${v}" ]]; do
            read -rp "  gentian-deployments repo URL: " v
        done
        GENTIAN_DEPLOYMENTS_REPO="${v}"
    fi

    # A repository the installer keeps inside the cluster is new and belongs
    # to this cluster alone, so its branch has no other answer than the default.
    if [[ -z "${GENTIAN_DEPLOYMENTS_BRANCH:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" || "${GENTIAN_LITE:-}" == "1" ]] \
            || deployments_repo_in_cluster; then
            GENTIAN_DEPLOYMENTS_BRANCH="${default_deploy_branch}"
        else
            read -rp "  gentian-deployments branch [${default_deploy_branch}]: " v
            GENTIAN_DEPLOYMENTS_BRANCH="${v:-${default_deploy_branch}}"
        fi
    fi

    if [[ -z "${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" || "${GENTIAN_LITE:-}" == "1" ]]; then
            GENTIAN_DEPLOYMENTS_CLUSTER_ID="${default_deploy_cluster}"
        else
            read -rp "  deployment cluster ID [${default_deploy_cluster}]: " v
            GENTIAN_DEPLOYMENTS_CLUSTER_ID="${v:-${default_deploy_cluster}}"
        fi
    fi

    if [[ -z "${GENTIAN_DEPLOYMENTS_STAGE:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" || "${GENTIAN_LITE:-}" == "1" ]]; then
            GENTIAN_DEPLOYMENTS_STAGE="${default_deploy_stage}"
        else
            read -rp "  gentian-deployments stage [${default_deploy_stage}]: " v
            GENTIAN_DEPLOYMENTS_STAGE="${v:-${default_deploy_stage}}"
        fi
    fi

    : "${GENTIAN_DEPLOYMENTS_BRANCH:=${default_deploy_branch}}"
        : "${GENTIAN_DEPLOYMENTS_CLUSTER_ID:=${default_deploy_cluster}}"
        : "${GENTIAN_DEPLOYMENTS_STAGE:=${default_deploy_stage}}"
    : "${GENTIAN_DEPLOYMENTS_PATH:=${HOME}/.gentian/gentian-deployments}"
    export GENTIAN_DEPLOYMENTS_REPO GENTIAN_DEPLOYMENTS_BRANCH \
            GENTIAN_DEPLOYMENTS_CLUSTER_ID GENTIAN_DEPLOYMENTS_STAGE \
            GENTIAN_DEPLOYMENTS_PATH

    # ENV is the environment suffix behind namespaces, service hostnames and
    # per-stage manifest paths: gentian-${ENV}, gentian-infra-${ENV},
    # kernel/services/*/manifests/${ENV}, postfix-${ENV}, and ~30 more sites.
    #
    # It was never assigned anywhere on the install path, so every one of those
    # `${ENV:-dev}` expansions silently resolved to "dev". On a prod cluster that
    # meant SERVICES_NAMESPACE=gentian-dev and
    # MINIO_ENDPOINT=http://minio-dev.gentian-infra-dev... while the
    # ApplicationSets — which key off GENTIAN_DEPLOYMENTS_STAGE — deployed
    # *-prod Applications into gentian-infra-prod. The shell half and the GitOps
    # half disagreed about which environment the cluster was, and neither
    # complained.
    #
    # Derive it from the stage so there is a single source of truth. An
    # explicitly exported ENV still wins, for anyone who genuinely needs the two
    # to differ.
    ENV="${ENV:-${GENTIAN_DEPLOYMENTS_STAGE}}"
    export ENV
    info "Environment: ENV=${ENV} (from GENTIAN_DEPLOYMENTS_STAGE)"

    # GENTIAN_DEPLOYMENTS_GIT_USERNAME is deliberately given no default here.
    # This runs before the credentials are collected, and both the local cache
    # and the recovery from OpenBao leave alone any variable that already has
    # a value: a default set this early would be kept in place of the username
    # the cluster really uses. Where the username is used, x-access-token is
    # the fallback, and by then recovery has had its turn.
}

# save_kubectl_gentian_config — persist the deployments settings to
# ~/.gentian/config (bash-sourceable) so kubectl-gentian can read it.
#
# Its own function, called once the run has established that the checkout,
# the settings and the cluster are one cluster (cluster-identity.sh). It used
# to be written by prompt_app_repos, before anything had been compared: a
# shell exporting a second cluster's deployments path repointed the plugin at
# that cluster's repository on the way to a run that should never have
# started. The file is shared by every cluster this machine runs.
save_kubectl_gentian_config() {
    # The plugin sources this file directly; keep variable names aligned with the
    # plugin's expectations (GENTIAN_DEPLOYMENTS_PATH / GENTIAN_DEPLOYMENTS_REPO).
    local cfg_dir="${HOME}/.gentian"
    local cfg_file="${cfg_dir}/config"
    # Not under --dry-run or --validate: the file carries a timestamp, so
    # even an unchanged configuration rewrote it, and a preview of another
    # cluster's install repointed kubectl-gentian at that cluster.
    if gentian_read_only; then
        gentian_would "save the deployments repository's address to ${cfg_file}, for kubectl gentian"
        return 0
    fi
    if ! gentian_one_cluster_confirmed; then
        warn "${cfg_file} not written: this run has not confirmed which cluster it is for."
        return 0
    fi
    mkdir -p "$cfg_dir"
    cat >"$cfg_file" <<EOF
# Auto-generated by gentian-os/install.sh on $(date -u +%Y-%m-%dT%H:%M:%SZ).
# Sourced by the kubectl-gentian plugin (~/.gentian/config).
GENTIAN_DEPLOYMENTS_REPO="${GENTIAN_DEPLOYMENTS_REPO}"
GENTIAN_DEPLOYMENTS_BRANCH="${GENTIAN_DEPLOYMENTS_BRANCH}"
GENTIAN_DEPLOYMENTS_CLUSTER_ID="${GENTIAN_DEPLOYMENTS_CLUSTER_ID}"
GENTIAN_DEPLOYMENTS_STAGE="${GENTIAN_DEPLOYMENTS_STAGE}"
GENTIAN_DEPLOYMENTS_PATH="${GENTIAN_DEPLOYMENTS_PATH}"
EOF
    chmod 0600 "$cfg_file"
    success "App repo configuration saved to ${cfg_file}"
}


# =============================================================================
# Load cluster-scoped non-secret settings from gentian-deployments checkout.
# File path convention:
#   ${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel/cluster-settings.env
# =============================================================================
# The XRD's default for a spec field, read from the schema rather than restated.
#
# The Composition and the installer must resolve an omitted field to the same
# value. Writing `${NETWORK_MODE:-tunnel}` in shell creates a second default set
# that agrees until one of them moves — which is exactly how the mail namespace
# and the derived admin email came to differ from what the cluster actually used.
# There is one place a default may live, and this reads it.
xrd_default() {
    local field="$1"
    # A nested field needs a properties. between every segment, because that is
    # how OpenAPI nests: mail.serviceMode lives at
    # properties.mail.properties.serviceMode, not properties.mail.serviceMode.
    #
    # Without the translation every dotted field answered empty — all eight of
    # them, mail.*, llm.* and certificates.* — so the XRD default was silently
    # unreachable for exactly the settings that have one, and the ${VAR:-literal}
    # in shell became the real default. That is the second default set this
    # function exists to prevent, reappearing where the lint cannot see it.
    local path="${field//./.properties.}"
    yq_get ".spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.${path}.default" \
        "${SCRIPT_DIR}/crossplane/xrds/cluster.yaml" 2>/dev/null || true
}

# One cluster setting, resolved: the claim if it says, else the XRD's default.
#
# Absence with no XRD default is deliberately empty rather than guessed. Where
# empty is not a legal answer — nodeIp under networkMode=static-ip — the caller
# that knows that says so, because this function cannot.
claim_setting() {
    local var="$1" field="$2" claim_file="$3" value
    # An operator's environment still wins: an explicit export is an instruction.
    [[ -n "${!var:-}" ]] && return 0
    value="$(yq_get ".spec.${field}" "${claim_file}" 2>/dev/null || true)"
    [[ -z "${value}" ]] && value="$(xrd_default "${field}")"
    [[ -z "${value}" ]] && return 0
    printf -v "${var}" '%s' "${value}"
    export "${var?}"
}

# claim_map_setting VAR field claim_file — a map-valued claim field, flattened.
#
# claim_setting reads scalars. platformParams and certificates.dnsParams are
# maps whose keys differ per provider — Hetzner's location, a self-hosted
# zone's nameserver — so there is nothing to enumerate here and nothing that should be.
#
# Flattened to the k=v,k=v shape LB_ANNOTATIONS already uses, because both end
# up as --set-string arguments and a second encoding would need a second parser.
claim_map_setting() {
    local var="$1" field="$2" claim_file="$3" value
    [[ -n "${!var:-}" ]] && return 0
    value="$(yq_get ".spec.${field} | to_entries | map(.key + \"=\" + (.value | tostring)) | join(\",\")" \
        "${claim_file}" 2>/dev/null || true)"
    [[ -z "${value}" || "${value}" == "null" ]] && return 0
    printf -v "${var}" '%s' "${value}"
    export "${var?}"
}

# claim_requests_setting VAR claim_file — the claim's spec.requests, flattened.
#
# A map of maps: a component, and the cpu, the memory or both it requests
# instead of what the cluster's size gives it. Flattened to
# <component>.<cpu|memory>=<value>,... which scripts/lib/sizes.sh reads. The
# filter is one both programs called yq take.
claim_requests_setting() {
    local var="$1" claim_file="$2" value
    [[ -n "${!var:-}" ]] && return 0
    # shellcheck disable=SC2016 # $k is the filter's own variable
    value="$(yq_get '[.spec.requests | to_entries[] | .key as $k | .value | to_entries[] | $k + "." + .key + "=" + (.value | tostring)] | join(",")' \
        "${claim_file}" 2>/dev/null || true)"
    [[ -z "${value}" || "${value}" == "null" ]] && return 0
    printf -v "${var}" '%s' "${value}"
    export "${var?}"
}

# claim_list_setting VAR field claim_file — a list-valued claim field, joined.
#
# certificates.dnsZones is a list of names. Joined with commas, the shape the
# map settings above already travel in, so B-01 passes it with one
# --set-string and the chart splits it; a list through --set would need
# Helm's own brace syntax and a second encoding.
claim_list_setting() {
    local var="$1" field="$2" claim_file="$3" value
    [[ -n "${!var:-}" ]] && return 0
    value="$(yq_get ".spec.${field} | join(\",\")" "${claim_file}" 2>/dev/null || true)"
    [[ -z "${value}" || "${value}" == "null" ]] && return 0
    printf -v "${var}" '%s' "${value}"
    export "${var?}"
}

# resolve_deployments_path — where the deployments checkout is, settled once.
#
# Its own function because two callers need it in a fixed order: step 0
# brings the checkout up to date with its remote BEFORE the claim in it is
# read, and reading the claim is what load_deployments_cluster_settings does.
# The sync used to read the variable raw and ran first, so on a host whose
# install.env does not name a path it stopped the installer on its first line
# with "unbound variable". Idempotent: a second call finds the path set.
resolve_deployments_path() {
    # Whether the operator named a path, recorded before the default fills it
    # in. A configured path that does not exist is a mistake to report, not an
    # invitation to pick a different repository: the installer writes claims
    # into this directory and reads the cluster's identity back out of it, so
    # substituting another checkout silently configures the wrong cluster.
    local _configured_path="${GENTIAN_DEPLOYMENTS_PATH:-}"
    : "${GENTIAN_DEPLOYMENTS_PATH:=${HOME}/.gentian/gentian-deployments}"
    export GENTIAN_DEPLOYMENTS_PATH

    # Local developer layout often checks out sibling repos under the same
    # parent directory (../gentian-deployments). Prefer that path when the
    # default cache location does not exist.
    if [[ -z "${_configured_path}" && ! -d "${GENTIAN_DEPLOYMENTS_PATH}" ]]; then
        local sibling_repo
        sibling_repo="$(cd "${SCRIPT_DIR}/.." && pwd)/gentian-deployments"
        if [[ -d "${sibling_repo}" ]]; then
            GENTIAN_DEPLOYMENTS_PATH="${sibling_repo}"
            export GENTIAN_DEPLOYMENTS_PATH
            info "Using sibling deployments repo at ${GENTIAN_DEPLOYMENTS_PATH}."
        fi
    fi
    return 0
}

load_deployments_cluster_settings() {
    resolve_deployments_path

    local cluster="${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-default-cluster}"

    # The claim, for everything the Cluster XRD already models.
    #
    # These are read from the FILE, not the cluster: the installer needs
    # networkMode and nodeIp at A-05 and A-07, and the Cluster XR is not created
    # until B-08. The claim is authored before either, so one document serves
    # both readers — yq here, Crossplane later — and there is no second surface
    # to keep in step. Each claim_setting is a no-op when the variable is
    # already set.
    local claim_file="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/kernel/claims/cluster.yaml"

    # A cluster property in install.env beats the claim, silently.
    #
    # install.env is loaded first and claim_setting is a no-op for a variable
    # that already has a value, so setting one of these there means editing
    # claims/cluster.yaml has no effect and nothing says why. install.env is the
    # pointer file (§2); what the cluster IS belongs on the claim.
    #
    # Reported, not overridden: an operator who wrote it there meant something,
    # and silently reversing the precedence would be the same fault in the other
    # direction.
    #
    # LETSENCRYPT_EMAIL and KV_MOUNT were missing from this list while having
    # certManager.letsencryptEmail and openbao.kvMount on the claim, which the
    # Cluster Composition reads. So those two had the fault this loop exists to
    # report and no report: the claim field was authored, the Composition read
    # it, and the install.env value won anyway with nothing said.
    local v
    for v in TENANCY_MODE CLUSTER_SIZE CLUSTER_REQUESTS NETWORK_MODE NODE_IP SECRET_MODE \
             STORAGE_CLASS MAIL_SERVICE_MODE MAIL_MAILBOXES MAIL_LAST_HOP LB_PROVIDER LB_ANNOTATIONS \
             PLATFORM PLATFORM_PARAMS EDGE_ADDRESS_REF DNS_PROVIDER DNS_PARAMS DNS_ZONES DNS_RECORDS \
             LLM_SUPPORT LLM_CONSOLE GPU_ACCELERATION \
             LETSENCRYPT_EMAIL KV_MOUNT OPENBAO_STORAGE ACME_ENV CERT_ISSUER_MODE \
             DNS01_RECURSIVE_NAMESERVERS METRICS_SERVER_KUBELET_INSECURE_TLS \
             MAIL_EGRESS_HOST MAIL_SUBMISSION MAIL_IMAPS MAIL_IMAP_HOST MAIL_IMAP_PORT \
             KERNEL_REALM KERNEL_NETWORK_POLICIES STORE_NETWORK_POLICIES GENTIAN_USAGE_STATISTICS_URL; do
        [[ -n "${!v:-}" ]] || continue
        [[ -r "${INSTALL_CONFIG_FILE:-}" ]] || continue
        grep -qE "^[[:space:]]*(export[[:space:]]+)?${v}=" "${INSTALL_CONFIG_FILE}" || continue
        warn "${v} is set in ${INSTALL_CONFIG_FILE} — it overrides claims/cluster.yaml."
        warn "  Move it to the claim: install.env is the pointer file, the claim is the cluster."
    done

    if [[ -r "${claim_file}" ]]; then
        claim_setting TENANCY_MODE      tenancyMode      "${claim_file}"
        # The kernel realm's name, the two switches for the platform's own
        # NetworkPolicies (A-01 applies the kernel's, the charts the
        # stores') and another address for the usage statistics report:
        # what the bootstrap chart reads from the claim, read here for the
        # steps that act on the same settings. Whether the report is sent is
        # gentian_usage_statistics_enabled's, which a flag can answer.
        claim_setting KERNEL_REALM            identity.kernelRealm   "${claim_file}"
        claim_setting KERNEL_NETWORK_POLICIES networkPolicies.kernel "${claim_file}"
        claim_setting STORE_NETWORK_POLICIES  networkPolicies.stores "${claim_file}"
        claim_setting GENTIAN_USAGE_STATISTICS_URL usageStatistics.url "${claim_file}"
        claim_setting CLUSTER_SIZE      size             "${claim_file}"
        claim_requests_setting CLUSTER_REQUESTS          "${claim_file}"
        claim_setting NETWORK_MODE      networkMode      "${claim_file}"
        claim_setting SECRET_MODE       secretMode       "${claim_file}"
        claim_setting NODE_IP           nodeIp           "${claim_file}"
        claim_setting STORAGE_CLASS     storageClass     "${claim_file}"
        claim_setting MAIL_SERVICE_MODE mail.serviceMode "${claim_file}"
        claim_setting MAIL_MAILBOXES    mail.mailboxes   "${claim_file}"
        claim_setting MAIL_LAST_HOP     mail.lastHop     "${claim_file}"
        claim_setting MAIL_SUBMISSION   mail.listeners.submission "${claim_file}"
        claim_setting MAIL_IMAPS        mail.listeners.imaps "${claim_file}"
        claim_setting SECRETS_AT_REST   controlPlane.secretsAtRest "${claim_file}"
        claim_setting MONITORING_ENABLED monitoring.enabled "${claim_file}"
        claim_setting MONITORING_ALERTS_WEBHOOK monitoring.alerts.webhook "${claim_file}"
        claim_setting MONITORING_CHART_REPOSITORY monitoring.chart.repository "${claim_file}"
        claim_setting MONITORING_CHART_NAME monitoring.chart.name "${claim_file}"
        claim_setting MONITORING_CHART_VERSION monitoring.chart.version "${claim_file}"
        claim_setting LOG_FORWARDING_ENDPOINT logForwarding.destination.endpoint "${claim_file}"
        claim_list_setting LOG_FORWARDING_STREAMS logForwarding.destination.streams "${claim_file}"
        claim_setting SECRETS_AT_REST_EVIDENCE controlPlane.evidence "${claim_file}"
        # Two the shell read only from install.env while the Cluster Composition
        # read them from the claim — certManager.letsencryptEmail at
        # cluster-default.yaml:33, openbao.kvMount at :27. Not an override, which
        # is what the loop above reports, but two independent readers of the same
        # setting, free to disagree with no precedence between them to appeal to.
        claim_setting LETSENCRYPT_EMAIL certManager.letsencryptEmail "${claim_file}"
        claim_setting KV_MOUNT          openbao.kvMount              "${claim_file}"
        # The vault's storage backend, raft or file (B-01). The XRD's default
        # is file, so a claim written before the field keeps the backend its
        # vault's data is in; openbao_storage_for_render refuses a switch the
        # volume was not migrated for.
        claim_setting OPENBAO_STORAGE   openbao.storage              "${claim_file}"
        # Which Let's Encrypt endpoint. Read here rather than from the stage
        # profile that deployment.md points at, because the issuers are applied
        # at A-09 and a stage profile is Helm values Argo CD renders later —
        # unreadable at the moment the answer is needed. The claim is a file
        # before it is an object, which is exactly why it can serve both.
        claim_setting ACME_ENV          certificates.acmeEnv         "${claim_file}"
        # Who issues the certificates. Step 0 asks once and writes the answer
        # here; every later run reads it back, so a self-signed or HTTP-01
        # cluster is not asked for a DNS credential and A-09 has the mode
        # before the Cluster object exists to be asked.
        claim_setting CERT_ISSUER_MODE  certificates.issuerMode      "${claim_file}"
        # Where cert-manager checks DNS-01 propagation. Read at A-02, which is
        # before the Cluster XR exists, for the same reason as ACME_ENV.
        claim_setting DNS01_RECURSIVE_NAMESERVERS certificates.dns01RecursiveNameservers "${claim_file}"
        # Whether metrics-server verifies the kubelets' certificates. Read at
        # A-07, before the Cluster XR exists.
        claim_setting METRICS_SERVER_KUBELET_INSECURE_TLS metricsServer.kubeletInsecureTLS "${claim_file}"
        # Where mail is submitted, when mail.serviceMode is relay or external:
        # the relay or the mail server outside the cluster. Same object, same
        # claim; EXTERNAL_SMTP_* were only ever the shell's names for them.
        # MAIL_IMAP_* is where mail is read, in external mode alone.
        claim_setting MAIL_IMAP_HOST         mail.imap.host "${claim_file}"
        claim_setting MAIL_IMAP_PORT         mail.imap.port "${claim_file}"
        claim_setting MAIL_EGRESS_HOST       mail.egressHost "${claim_file}"
        claim_setting EXTERNAL_SMTP_HOST     mail.host     "${claim_file}"
        claim_setting EXTERNAL_SMTP_PORT     mail.port     "${claim_file}"
        claim_setting EXTERNAL_SMTP_SSL      mail.ssl      "${claim_file}"
        claim_setting EXTERNAL_SMTP_STARTTLS mail.starttls "${claim_file}"
        # LLM serving. Hardware-dependent, and the XRD has said so all along.
        #
        # enabled and gpuAcceleration are the switches, read from the claim so
        # that llm.enabled: true there is what turns serving on.
        claim_setting LLM_SUPPORT             llm.enabled              "${claim_file}"
        claim_setting GPU_ACCELERATION        llm.gpuAcceleration      "${claim_file}"
        # The model gateway's console, llm.<kernelDomain>. Off unless the
        # claim switches it on, and a claim written before the setting existed
        # does not state it: a cluster that had the console loses its route
        # on the next run. Said once per run, because nothing else would
        # tell the administrator where the console went.
        claim_setting LLM_CONSOLE             llm.console.enabled      "${claim_file}"
        if [[ "${LLM_SUPPORT:-}" == "true" && "${LLM_CONSOLE:-}" != "true" && -z "${_LLM_CONSOLE_NOTED:-}" ]]; then
            _LLM_CONSOLE_NOTED=1
            info "The model gateway's console (llm.<kernelDomain>) is off: no route, and the edge is not admitted to the gateway. spec.llm.console.enabled: true on the Cluster claim switches it on, for platform administrators."
        fi
        # Where this cluster runs, and who hosts its zone. Two dimensions, kept
        # apart on purpose: a Hetzner cluster on a Cloudflare zone is ordinary,
        # and one field could not describe it. Both name an entry in
        # kernel/platforms.yaml, which is where a new provider is added.
        #
        # PLATFORM is detected from the nodes' providerID when neither the claim
        # nor the environment says, so the claim is an override rather than a
        # requirement.
        claim_setting     PLATFORM        platform        "${claim_file}"
        claim_map_setting PLATFORM_PARAMS platformParams  "${claim_file}"
        claim_setting     EDGE_ADDRESS_REF addressRef     "${claim_file}"
        # platformParams.metallb on its own, because it is a switch and not a
        # value to pass on: "false" keeps MetalLB's namespace under the
        # baseline policies. See ns_ensure_kernel.
        claim_setting     METALLB_ALLOWED platformParams.metallb "${claim_file}"
        claim_setting     DNS_PROVIDER    certificates.dnsProvider "${claim_file}"
        claim_map_setting DNS_PARAMS      certificates.dnsParams   "${claim_file}"
        claim_list_setting DNS_ZONES      certificates.dnsZones    "${claim_file}"
        claim_list_setting DNS_RECORDS    certificates.dnsRecords  "${claim_file}"

        # lbProvider was PLATFORM's name while the edge load balancer was the
        # only thing it selected. Kept readable so a claim written before the
        # rename still installs; the claim is the thing to update.
        claim_setting LB_PROVIDER    lbProvider    "${claim_file}"
        claim_setting LB_ANNOTATIONS lbAnnotations "${claim_file}"
        if [[ -n "${LB_PROVIDER:-}" && -z "${PLATFORM:-}" ]]; then
            PLATFORM="${LB_PROVIDER}"
            export PLATFORM
            warn "claims/cluster.yaml sets lbProvider; it is now spec.platform."
            warn "  Reading it as platform=${PLATFORM}. Rename the field when convenient."
        fi
    fi
}

# =============================================================================
# Prompt for the cluster's kernel domain (the single platform-wide domain on
# which all kernel UIs — Keycloak, Gentian portal, and Argo CD — are served, and
# which tenant app zones are derived from
# (shape depends on TENANCY_MODE — see docs/concepts/multi-tenancy.md §3).
#
# Persisted via cluster-settings.env in gentian-deployments when set there;
# prompts only run when the value is still missing after load_deployments_cluster_settings.
prompt_kernel_domain() {
    if [[ -n "${KERNEL_DOMAIN:-}" ]]; then
        info "Using KERNEL_DOMAIN=${KERNEL_DOMAIN}"
        export KERNEL_DOMAIN
        return
    fi

    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
        error "KERNEL_DOMAIN is not set and GENTIAN_NONINTERACTIVE=1; aborting."
        error "Export KERNEL_DOMAIN=<your-domain> and re-run."
        exit 1
    fi

    echo ""
    info "Kernel domain (single platform-wide DNS suffix used for all kernel UIs"
    info "and as the base every tenant's apps are served under):"
    info "  examples: platform.example.com, apps.example.org"

    local v=""
    while [[ -z "$v" ]]; do
        read -rp "  KERNEL_DOMAIN: " v
        if [[ ! "$v" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ ]]; then
            warn "Invalid domain: must match ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$"
            v=""
        fi
    done
    export KERNEL_DOMAIN="$v"
    save_install_state
}

# =============================================================================
# Prompt for the cluster networking mode.
#
#   tunnel    — cluster sits behind a reverse-proxy/tunnel (e.g. Cloudflare
#               Tunnel). DNS *.${KERNEL_DOMAIN} resolves to the tunnel
#               endpoint. NODE_IP is optional. DNS-01 ACME is preferred for
#               wildcard certificates.
#   static-ip — node has a public/reachable static IP. DNS *.${KERNEL_DOMAIN}
#               points directly to NODE_IP, which must be set and valid.
#               MetalLB (or equivalent) must be pre-configured. HTTP-01 ACME
#               challenges work without Cloudflare.
#
# Persisted to ${INSTALL_STATE_FILE} so re-runs do not re-prompt.
# =============================================================================
# =============================================================================
# prompt_issuer_mode — who issues this cluster's certificates.
#
# Asked rather than defaulted because getting it wrong is not a preference, it
# is a failed install: on a domain Let's Encrypt cannot resolve, every Gateway
# waits for a certificate that will never be issued, and the symptom names a
# missing Secret rather than an unreachable ACME endpoint.
# =============================================================================
# _decided <text> — a setting step 0 settled from an earlier answer.
#
# Said out loud, because a question that is never asked is otherwise a
# decision nobody saw being made: a tunnel cluster is never asked about mail,
# and without a line saying why, that reads as the installer forgetting.
_decided() {
    info "  → $*"
}

# explain_network_mode — what the exposure answer settles. Interview only.
explain_network_mode() {
    if [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]]; then
        if [[ -n "${NODE_IP:-}" ]]; then
            _decided "nodeIp ${NODE_IP}: DNS points straight at this address."
        else
            _decided "nodeIp: detected from the node at install; DNS points straight at it."
        fi
    else
        _decided "nodeIp: not asked — traffic arrives through the tunnel, not at a node address."
    fi
    return 0
}

prompt_issuer_mode() {
    local valid="acme-dns01 acme-http01 private-ca self-signed"
    if [[ -n "${CERT_ISSUER_MODE:-}" ]]; then
        case " ${valid} " in
            *" ${CERT_ISSUER_MODE} "*) ;;
            *) error "CERT_ISSUER_MODE=${CERT_ISSUER_MODE} is invalid. One of: ${valid}."; exit 1 ;;
        esac
        info "Using CERT_ISSUER_MODE=${CERT_ISSUER_MODE}"
        export CERT_ISSUER_MODE
        return
    fi

    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
        CERT_ISSUER_MODE="acme-dns01"
        info "CERT_ISSUER_MODE not set; defaulting to acme-dns01 (non-interactive)."
        export CERT_ISSUER_MODE
        return
    fi

    echo ""
    info "Certificate issuer — how this cluster gets TLS certificates:"
    info "  acme-dns01  : Let's Encrypt over DNS-01. Needs the Cloudflare API token."
    info "  acme-http01 : Let's Encrypt over HTTP-01. Needs port 80 reachable from the internet."
    info "  private-ca  : an existing CA you supply as a Secret."
    info "  self-signed : no public DNS and no ACME reachability. Browsers will warn."
    local v
    while true; do
        read -rp "  issuerMode [${valid// /|}] (default: acme-dns01): " v
        v="${v:-acme-dns01}"
        case " ${valid} " in *" ${v} "*) break ;; esac
        warn "Invalid value '${v}'."
    done
    export CERT_ISSUER_MODE="$v"
}

# explain_issuer_mode — what the issuer answer settles, with the exposure one.
explain_issuer_mode() {
    case "${CERT_ISSUER_MODE:-acme-dns01}" in
        acme-dns01)
            _decided "a DNS API token for the zone is asked for with the credentials."
            if [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]]; then
                _decided "external-dns is installed and writes every record of the zone, pointing at the edge's public address (nodeIp)."
            else
                _decided "external-dns is installed and writes every record of the zone, pointing at the tunnel."
            fi
            ;;
        acme-http01)
            _decided "port 80 must reach this cluster from the internet; no wildcard certificate."
            _decided "dnsProvider: who publishes the cluster's names (none: you keep them in the zone)."
            ;;
        *)
            _decided "acmeEnv and dnsProvider: not asked — only the ACME issuers use them."
            ;;
    esac
    return 0
}

# =============================================================================
# prompt_mail_mode — where this cluster's mail goes.
#
# Asked because every answer needs something else supplied with it: relay
# needs a relay address here and a credential after the install, external
# needs the mail server's two addresses and the same credential, internal
# needs static-ip. A silent default leaves a cluster that cannot send an
# invitation or a password reset, and nothing reports that until someone tries.
# =============================================================================
prompt_mail_mode() {
    # A word the claim no longer takes is refused here, as the schema refuses
    # it: "system" and "kernel" are what "internal" used to be called.
    local renamed
    renamed="$(mail_mode_renamed_message "${MAIL_SERVICE_MODE:-}")"
    if [[ -n "${renamed}" ]]; then
        error "${renamed}"
        exit 1
    fi
    if [[ -z "${MAIL_SERVICE_MODE:-}" ]]; then
        # internal is not on offer on a tunnel: the tunnel carries HTTP and
        # HTTPS only, so nothing can deliver mail to the cluster on port 25.
        local offer="relay|external|internal"
        [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]] || offer="relay|external"
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
            MAIL_SERVICE_MODE="relay"
        else
            echo ""
            info "Mail — where this cluster's mail is:"
            info "  relay    : send through an SMTP provider; no mailboxes. Needs its address and credentials."
            info "  external : a mail server outside the cluster holds the mailboxes. Needs its"
            info "             submission and IMAP addresses, and credentials to send with."
            if [[ "${offer}" == *internal* ]]; then
                info "  internal : in-cluster Postfix/Dovecot. Inbound mail takes a second public address"
                info "             of its own, and sending a third."
            else
                info "  (internal, in-cluster mail, needs networkMode static-ip: a tunnel carries HTTP(S) only.)"
            fi
            local v
            while true; do
                read -rp "  mail.serviceMode [${offer}] (default: relay): " v
                v="${v:-relay}"
                [[ "|${offer}|" == *"|${v}|"* ]] && break
                renamed="$(mail_mode_renamed_message "${v}")"
                warn "Invalid value '${v}'.${renamed:+ ${renamed}}"
            done
            MAIL_SERVICE_MODE="$v"
        fi
    fi
    export MAIL_SERVICE_MODE

    if ! mail_mode_valid "${MAIL_SERVICE_MODE}"; then
        error "mail.serviceMode '${MAIL_SERVICE_MODE}' is not one of relay, external, internal."
        exit 1
    fi
    case "${MAIL_MAILBOXES:-}" in
        ""|none|hosted|outside) ;;
        *) error "mail.mailboxes '${MAIL_MAILBOXES}' is not one of none, hosted, outside."; exit 1 ;;
    esac
    case "${MAIL_LAST_HOP:-}" in
        ""|provider|direct) ;;
        *) error "mail.lastHop '${MAIL_LAST_HOP}' is not one of provider, direct."; exit 1 ;;
    esac
    # Hosted mailboxes need the mail edge, and the edge a reachable port 25.
    if [[ "$(gentian_mail_mailboxes)" == "hosted" && "${NETWORK_MODE:-tunnel}" != "static-ip" ]]; then
        error "Hosted mailboxes (mail.serviceMode=internal or mail.mailboxes=hosted) require networkMode=static-ip; this cluster is ${NETWORK_MODE:-tunnel}."
        error "  Choose relay or external, or re-run with NETWORK_MODE=static-ip."
        exit 1
    fi

    # The name the cluster's own mail leaves from.
    #
    # Asked here because the alternative was a line the operator had to add to
    # the claim by hand after step 0, with nothing saying so at the time: a
    # cluster then sent from the provider's shared address, whose reverse DNS
    # nobody owns, with an SPF record naming the inbound load balancer, and the
    # first signal was mail landing in spam.
    #
    # Only the name is asked. The address is not: the operator reads it from
    # the node that carries it, publishes the A record and pins Postfix there
    # (mail_dnsendpoint.go, mail_egress_node.go), and the pre-flight refuses a
    # cluster where no node does (check_mail_egress).
    if [[ "$(gentian_mail_last_hop)" == "direct" && -z "${MAIL_EGRESS_HOST:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" != "1" ]]; then
            echo ""
            info "  The name outbound mail leaves from, e.g. mail-egress.${KERNEL_DOMAIN:-example.com}."
            info "  It needs a floating IP of your own attached to one node, with its"
            info "  reverse DNS set to this name — docs/concepts/mail.md §9c says how."
            info "  Blank sends from the provider's shared address: most receivers"
            info "  then treat the cluster's mail as spam."
            while true; do
                read -rp "  mail.egressHost [blank: the shared address]: " MAIL_EGRESS_HOST
                [[ -z "${MAIL_EGRESS_HOST}" ]] && break
                if _is_ip_address "${MAIL_EGRESS_HOST}"; then
                    warn "That is an address. The name is asked for; the address is read from the node that carries it."
                    continue
                fi
                if [[ ! "${MAIL_EGRESS_HOST}" =~ ^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$ || "${MAIL_EGRESS_HOST}" != *.* ]]; then
                    warn "A host name with a domain in it, e.g. mail-egress.${KERNEL_DOMAIN:-example.com}."
                    continue
                fi
                break
            done
        fi
        if [[ -n "${MAIL_EGRESS_HOST:-}" ]]; then
            export MAIL_EGRESS_HOST
            _decided "mail.egressHost ${MAIL_EGRESS_HOST}: its A record is published for you; the floating IP and its reverse DNS are yours to set before the install goes on."
        else
            _decided "mail.egressHost: unset — outbound mail leaves from the provider's shared address. Set it on the claim to change that."
        fi
    fi

    # relay and external have a server outside the cluster to name: where mail
    # is submitted. external has a second address, where it is read, asked
    # first because a claim without it is refused.
    #
    # Not blank: 'external' without mail.imap.host is what a relay used to be
    # called, and the schema refuses it so that no claim written before the
    # rename silently means something else.
    if [[ "$(gentian_mail_mailboxes)" == "outside" && -z "${MAIL_IMAP_HOST:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
            error "mail.serviceMode=external needs mail.imap.host (MAIL_IMAP_HOST): where the mail server outside the cluster is read."
            error "  A cluster that only sends through a provider is 'relay', which is what 'external' used to mean."
            exit 1
        fi
        echo ""
        info "  The mail server's IMAP hostname, e.g. imap.example.com: where mail is"
        info "  read, on port 993 with TLS. Apps that read mail are handed it."
        info "  Mailboxes and their logins are made on that server, not by the cluster."
        while true; do
            read -rp "  mail.imap.host: " MAIL_IMAP_HOST
            if [[ ! "${MAIL_IMAP_HOST}" =~ ^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$ || "${MAIL_IMAP_HOST}" != *.* ]]; then
                warn "A lower-case host name with a domain in it, e.g. imap.example.com."
                continue
            fi
            break
        done
    fi
    if [[ "$(gentian_mail_mailboxes)" == "outside" ]]; then
        export MAIL_IMAP_HOST
    fi

    # The address is asked for and the credentials are not, which is worth
    # saying out loud: the address is configuration and belongs on the claim in
    # Git, while the username and password are a credential and belong in
    # OpenBao. Asking for all three together would put a password in a file the
    # operator is about to commit.
    #
    # --lite does not ask: it starts without mail. Invitations are then shown
    # as links to whoever invites, and a relay is set on the claim later.
    if mail_last_hop_is_provider && [[ -z "${EXTERNAL_SMTP_HOST:-}" ]]; then
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" != "1" && "${GENTIAN_LITE:-}" != "1" ]]; then
            echo ""
            if [[ "${MAIL_SERVICE_MODE}" == "external" ]]; then
                info "  Where mail is submitted — the mail server's hostname, e.g. smtp.example.com."
            else
                info "  The relay's ADDRESS only — its hostname, e.g. smtp.gmail.com."
            fi
            info "  The username and password are supplied after the install, through"
            info "  the custodian. They are not asked for here and are not"
            info "  written to Git."
            while true; do
                read -rp "  mail.host [blank to set later]: " EXTERNAL_SMTP_HOST
                [[ -z "${EXTERNAL_SMTP_HOST}" ]] && break
                # An @ means an account was entered where a host belongs. The
                # claim would then carry a value that looks configured, and mail
                # would fail at send time against a hostname that never resolves.
                if [[ "${EXTERNAL_SMTP_HOST}" == *"@"* ]]; then
                    warn "That looks like an account, not a hostname."
                    warn "  The relay for user@gmail.com is smtp.gmail.com."
                    warn "  The username goes to the custodian after the install."
                    continue
                fi
                if [[ "${EXTERNAL_SMTP_HOST}" != *.* ]]; then
                    warn "A relay hostname has a domain in it, e.g. smtp.gmail.com."
                    continue
                fi
                break
            done
        fi
        # An `if`, not `[[ ... ]] && export`, because this is the last statement
        # in the function and its status becomes the function's.
        #
        # Unset is the normal case: a non-interactive run has nobody to ask, and
        # a blank answer is explicitly allowed above ("blank to set later"). But
        # a false [[ ]] at the end of an && list returns 1, so prompt_mail_mode
        # returned 1, and under set -Eeuo pipefail the ERR trap turned "the
        # operator did not name a relay" into:
        #
        #   [ABORT] Install stopped: a command failed and was not handled.
        #     command   : [[ -n "${EXTERNAL_SMTP_HOST:-}" ]]
        #     call stack: ./install.sh:322 in prepare_run()
        #
        # which stopped step 0 before it wrote anything at all.
        if [[ -n "${EXTERNAL_SMTP_HOST:-}" ]]; then
            export EXTERNAL_SMTP_HOST
        else
            _decided "mail.host: unset — no mail until a relay is set on the claim. Invitations are shown as links to whoever invites."
        fi
    fi
    return 0
}

# _claim_value_valid <value> <valid...> — is value one of the words in valid?
_claim_value_valid() {
    local value="$1" valid="$2"
    case " ${valid} " in *" ${value} "*) return 0 ;; esac
    return 1
}

# prompt_claim_value <VAR> <label> <default> [valid] — one claim setting.
#
# Every setting an operator can decide is asked, with its default already in
# the answer: Enter takes it. An environment value wins without a question
# (that is how a re-run and an unattended run answer), a non-interactive run
# takes the default, and an answer outside the valid list is asked again.
# An empty default with an empty answer means "leave it unset" -- the claim
# then carries the field commented with what the cluster does instead.
prompt_claim_value() {
    local var="$1" label="$2" default="$3" valid="${4:-}" v current
    current="${!var:-}"
    if [[ -n "${current}" ]]; then
        if [[ -n "${valid}" ]] && ! _claim_value_valid "${current}" "${valid}"; then
            error "${var}=${current} is invalid. One of: ${valid}."
            exit 1
        fi
        info "Using ${var}=${current}"
        export "${var?}"
        return 0
    fi
    # --lite takes every default it did not answer itself, unasked.
    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" || "${GENTIAN_LITE:-}" == "1" ]]; then
        if [[ -n "${default}" ]]; then
            printf -v "${var}" '%s' "${default}"
            export "${var?}"
        fi
        return 0
    fi
    local choices=""
    [[ -n "${valid}" ]] && choices=" [${valid// /|}]"
    while true; do
        read -rp "  ${label}${choices} (default: ${default:-unset}): " v
        v="${v:-${default}}"
        if [[ -z "${v}" || -z "${valid}" ]] || _claim_value_valid "${v}" "${valid}"; then
            break
        fi
        warn "Invalid value '${v}'. One of: ${valid}."
    done
    if [[ -n "${v}" ]]; then
        printf -v "${var}" '%s' "${v}"
        export "${var?}"
    fi
    return 0
}

# _dns_param <key> — one value out of DNS_PARAMS (k=v,k=v), or nothing.
_dns_param() {
    local want="$1" pair
    while IFS= read -r pair; do
        if [[ "${pair%%=*}" == "${want}" && "${pair}" == *=* ]]; then
            printf '%s' "${pair#*=}"
            return 0
        fi
    done < <(printf '%s\n' "${DNS_PARAMS:-}" | tr ',' '\n')
    return 1
}

# _dns_provider_names solving|publishing — the dnsProviders entries of
# kernel/platforms.yaml with a DNS-01 solver, or without one, space-separated.
_dns_provider_names() {
    local want="$1" name n out=()
    for name in $(yq_get '.dnsProviders | keys | .[]' \
            "${GENTIAN_PLATFORMS_FILE:-${SCRIPT_DIR}/kernel/platforms.yaml}" 2>/dev/null); do
        n="$(yq_get ".dnsProviders.\"${name}\".solver | length" \
            "${GENTIAN_PLATFORMS_FILE:-${SCRIPT_DIR}/kernel/platforms.yaml}" 2>/dev/null || true)"
        if [[ -n "${n}" && "${n}" != "0" ]]; then
            [[ "${want}" == "solving" ]] && out+=("${name}")
        else
            [[ "${want}" == "publishing" ]] && out+=("${name}")
        fi
    done
    printf '%s' "${out[*]}"
}

# _detect_dns_provider — the default answer under HTTP-01: the first entry
# whose detectCRD the cluster serves (a Gardener shoot's dns.gardener.cloud),
# else none. Like the platform from the nodes' providerID: a guess the
# operator confirms, never a decision made for them.
_detect_dns_provider() {
    local file="${GENTIAN_PLATFORMS_FILE:-${SCRIPT_DIR}/kernel/platforms.yaml}" name crd
    for name in $(yq_get '.dnsProviders | keys | .[]' "${file}" 2>/dev/null); do
        crd="$(yq_get ".dnsProviders.\"${name}\".detectCRD" "${file}" 2>/dev/null || true)"
        [[ -n "${crd}" ]] || continue
        if kubectl get crd "${crd}" >/dev/null 2>&1; then
            printf '%s' "${name}"
            return 0
        fi
    done
    printf 'none'
}

# _dns_provider_list <yq filter under the provider's entry> — one item a line.
_dns_provider_list() {
    yq_get ".dnsProviders.\"${DNS_PROVIDER:-cloudflare}\"$1" \
        "${GENTIAN_PLATFORMS_FILE:-${SCRIPT_DIR}/kernel/platforms.yaml}" 2>/dev/null || true
}

# prompt_dns_params — what the zone's host needs beyond its credential.
#
# Each DNS provider names its required params in kernel/platforms.yaml
# (certificates.dnsParams on the claim): the nameserver, zone and key name of a
# self-hosted zone. They were read from the claim and never
# asked for, so a first install that chose such a provider wrote a claim
# without them and stopped several steps in, at the first chart that needed
# one. Asked here instead, and added to DNS_PARAMS so the scaffold writes them.
prompt_dns_params() {
    [[ "${CERT_ISSUER_MODE:-acme-dns01}" == "acme-dns01" ]] || return 0
    local key value
    for key in $(_dns_provider_list '.requiredParams[]'); do
        _dns_param "${key}" >/dev/null && continue
        [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]] && continue   # check_dns_params reports it
        value=""
        while [[ -z "${value}" ]]; do
            read -rp "  certificates.dnsParams.${key} (required by dnsProvider ${DNS_PROVIDER}): " value
            if [[ "${value}" == *,* || "${value}" == *=* ]]; then
                warn "A value may not contain ',' or '='."
                value=""
            fi
        done
        DNS_PARAMS="${DNS_PARAMS:+${DNS_PARAMS},}${key}=${value}"
    done
    export DNS_PARAMS
    return 0
}

# check_dns_params — stop before anything is applied when the provider's
# params are missing or malformed.
#
# The charts make the same two checks at render (requiredParams and
# paramPatterns, both from kernel/platforms.yaml), but the first of them
# renders at A-06, with half a cluster already installed. This is the same
# answer at the point where stopping costs nothing.
check_dns_params() {
    [[ "${CERT_ISSUER_MODE:-acme-dns01}" == "acme-dns01" ]] || return 0
    local key value pattern failed=0
    local solver
    solver="$(_dns_provider_list '.solver | length')"
    if [[ -z "${solver}" || "${solver}" == "0" ]]; then
        error "issuerMode acme-dns01 needs a DNS provider that answers DNS-01;"
        error "  dnsProvider ${DNS_PROVIDER:-cloudflare} does not. Choose acme-http01, or one of:"
        error "  $(_dns_provider_names solving)"
        exit 1
    fi
    for key in $(_dns_provider_list '.requiredParams[]'); do
        if ! _dns_param "${key}" >/dev/null; then
            error "dnsProvider ${DNS_PROVIDER} requires certificates.dnsParams.${key}."
            failed=1
        fi
    done
    for key in $(_dns_provider_list '.paramPatterns | keys | .[]'); do
        value="$(_dns_param "${key}" || true)"
        [[ -n "${value}" ]] || continue
        pattern="$(_dns_provider_list ".paramPatterns.${key}")"
        if [[ -n "${pattern}" && ! "${value}" =~ ${pattern} ]]; then
            error "certificates.dnsParams.${key} is '${value}', which dnsProvider ${DNS_PROVIDER} does not accept."
            error "  It has to match ${pattern}"
            failed=1
        fi
    done
    if (( failed )); then
        error "  Set them under spec.certificates.dnsParams on the Cluster claim"
        error "  (or DNS_PARAMS=key=value,key=value for a first install); see the"
        error "  provider's entry in kernel/platforms.yaml for what each one is."
        exit 1
    fi
    return 0
}

# apply_first_run_presets — what --lite and --llm answer for a first run.
#
# Called only where the interview is about to run, on a cluster without a
# claim: a value in the environment wins over the claim (claim_setting), so
# setting these on a later run would undo an edit of the claim. A value the
# operator exported for this run is kept.
#
# --lite is one machine behind a tunnel, for one organization. What it does
# not name here takes its default unasked (prompt_claim_value).
# _preset <variable> <answer> — the answer to a question, unless the operator
# exported one for this run. It is an answer and not a default: the defaults
# are the XRD's.
_preset() {
    if [[ -z "${!1:-}" ]]; then
        printf -v "$1" '%s' "$2"
    fi
    export "${1?}"
}

apply_first_run_presets() {
    if [[ "${GENTIAN_LLM:-}" == "1" ]]; then
        _preset LLM_SUPPORT true
    fi
    [[ "${GENTIAN_LITE:-}" == "1" ]] || return 0
    _preset NETWORK_MODE tunnel
    _preset CERT_ISSUER_MODE acme-dns01
    _preset DNS_PROVIDER cloudflare
    _preset MAIL_SERVICE_MODE relay
    _preset TENANCY_MODE single
    _preset LLM_SUPPORT false
    # The quickstart's MicroK8s runs its API server with an encryption
    # config for Secrets (docs/guides/quickstart.mdx §4), and the
    # claim records that.
    _preset SECRETS_AT_REST cluster
    # The App Store app and the Aluvian Center, without the enterprise
    # services: one small machine.
    _preset GENTIAN_NO_ENTERPRISE_SERVICES 1
    info "--lite: one machine behind a tunnel, for one organization, no mail to start with, no enterprise services. Asked: the domain."
    return 0
}

# prompt_cluster_settings — the rest of what the Cluster claim decides.
#
# The exposure model, the issuer and the mail model are asked by their own
# functions above because they gate what else is asked. Everything else the
# operator can meaningfully choose is here, each with the default the XRD
# applies, so the interview IS the review: nothing is left to "edit the file
# afterwards", which under AD-2 is not a thing an operator does casually.
prompt_cluster_settings() {
    echo ""
    info "Cluster settings — Enter takes the default shown."
    prompt_claim_value PLATFORM "platform (blank = detect from the nodes)" "" \
        "self-hosted openstack infomaniak hetzner kubevirt swisscom aws gcp azure none"
    prompt_claim_value STORAGE_CLASS "storageClass (blank = the cluster default)" ""
    if [[ -z "${TENANCY_MODE:-}" && "${GENTIAN_NONINTERACTIVE:-0}" != "1" ]]; then
        info "  tenancyMode — who this cluster is for:"
        info "    multi  : the platform tenant plus any number of user tenants (an MSP, a shared cluster)."
        info "    single : the platform tenant plus exactly one user tenant, on the cluster's own domain"
        info "             (one organization). The install creates that tenant after the handover."
    fi
    prompt_claim_value TENANCY_MODE "tenancyMode" multi "multi single"
    explain_tenancy_mode
    prompt_claim_value SECRET_MODE "secretMode" derived "derived random"
    if [[ -z "${SECRETS_AT_REST:-}" && "${GENTIAN_NONINTERACTIVE:-0}" != "1" ]]; then
        info "  controlPlane.secretsAtRest — are Kubernetes Secrets encrypted at rest in etcd?"
        info "    provider : a managed control plane whose provider states it (you will be asked where)."
        info "    cluster  : your own API server runs with --encryption-provider-config."
        info "    none     : not encrypted, or not known. Pre-flight warns on every run until it is."
        info "  The platform cannot see this on a managed control plane; the claim records your answer."
    fi
    prompt_claim_value SECRETS_AT_REST "controlPlane.secretsAtRest" none "provider cluster none"
    if [[ "${SECRETS_AT_REST:-}" == "provider" ]]; then
        prompt_claim_value SECRETS_AT_REST_EVIDENCE "controlPlane.evidence (where the provider states it, and when)" ""
    fi
    if [[ "${CERT_ISSUER_MODE:-acme-dns01}" == acme-* ]]; then
        # Production on every stage: see the scaffold in bootstrap.sh for why
        # staging stopped being the dev default.
        prompt_claim_value ACME_ENV "certificates.acmeEnv" production "production staging"
        if [[ "${ACME_ENV}" == "staging" ]]; then
            warn "  acmeEnv staging: not needed for rebuilds (the issued wildcard is kept"
            warn "  across purges), and the kernel sign-in (D-03) will not come up --"
            warn "  Envoy Gateway does not trust a staging chain. May be removed."
        else
            _decided "rebuilds reuse the issued wildcard (kept in ~/.gentian/certs), so"
            _decided "  a purge-and-reinstall orders no new certificate."
        fi
    fi
    if [[ "${CERT_ISSUER_MODE:-acme-dns01}" == acme-* ]]; then
        # DNS-01 needs a provider that solves it; HTTP-01 is offered the ones
        # that do not, which publish the cluster's names or leave them to
        # you. Both lists are read from kernel/platforms.yaml.
        if [[ "${CERT_ISSUER_MODE:-acme-dns01}" == "acme-dns01" ]]; then
            prompt_claim_value DNS_PROVIDER "certificates.dnsProvider" cloudflare \
                "$(_dns_provider_names solving)"
        else
            prompt_claim_value DNS_PROVIDER "certificates.dnsProvider" "$(_detect_dns_provider)" \
                "$(_dns_provider_names publishing)"
        fi
        prompt_dns_params
    fi
    # Written to the platform tenant, not the claim: the same spec.admin every
    # tenant's administrator is handed over by.
    prompt_claim_value CLUSTER_ADMIN_REQUIRE_MFA \
        "cluster administrator must set up a second factor when activating" true "true false"
    prompt_claim_value BACKUP_ESCROW_IDENTITY \
        "backup.escrowIdentity (also keep the backup key in OpenBao)" true "true false"
    prompt_claim_value LLM_SUPPORT "llm.enabled (this cluster serves models)" false "true false"
    if [[ "${LLM_SUPPORT:-false}" == "true" ]]; then
        prompt_claim_value GPU_ACCELERATION "llm.gpuAcceleration (the cluster has GPUs)" false "true false"
    else
        _decided "llm.gpuAcceleration: not asked — this cluster serves no models."
    fi
    if [[ "${SECRET_MODE:-derived}" == "random" ]]; then
        _decided "secretMode random: generated credentials exist only in OpenBao, and nothing backs it up — snapshot OpenBao yourself."
    fi
    return 0
}

# platform_admin_console_host — where the platform admin's console answers.
# Below the platform tenant's own name on a multi-tenancy cluster; directly
# under the cluster's domain on a single-tenancy one, where every address is
# one label deep (the operator's rule: internal/addresses, Host).
platform_admin_console_host() {
    local domain="${1:-${KERNEL_DOMAIN:-<kernel-domain>}}"
    if [[ "${TENANCY_MODE:-multi}" == "single" ]]; then
        echo "cluster-admin.${domain}"
    else
        echo "admin.platform.${domain}"
    fi
}

# explain_tenancy_mode — what the tenancyMode answer settles: which addresses
# the cluster has, and whether the install creates a tenant for users.
#
# Said at the question because it is the one setting that moves every address
# a person will be given, and because single makes the install go on after
# the handover. Either way the platform admin signs in at platform.<domain>.
explain_tenancy_mode() {
    local domain="${KERNEL_DOMAIN:-<kernel-domain>}"
    _decided "the platform admin signs in at platform.${domain} (admin console: $(platform_admin_console_host "${domain}"))."
    if [[ "${TENANCY_MODE:-multi}" == "single" ]]; then
        _decided "single: the platform tenant plus exactly one user tenant, named user."
        _decided "  Its desktop is desktop.${domain}, its admin console admin.${domain}, its apps"
        _decided "  <app>.${domain}; ${domain} itself leads to the desktop. The install creates it"
        _decided "  after the handover; the platform admin administers it, signing in on its"
        _decided "  page as the administrator. No second account."
    else
        _decided "multi: the platform tenant plus any number of user tenants, each at"
        _decided "  desktop.<tenant>.${domain}; ${domain} asks for an e-mail address. The install"
        _decided "  creates none: the platform admin does, in the admin console or with"
        _decided "  kubectl gentian tenants create."
    fi
    return 0
}


prompt_network_mode() {
    if [[ -n "${NETWORK_MODE:-}" ]]; then
        if [[ "${NETWORK_MODE}" != "tunnel" && "${NETWORK_MODE}" != "static-ip" ]]; then
            error "NETWORK_MODE=${NETWORK_MODE} is invalid. Must be 'tunnel' or 'static-ip'."
            exit 1
        fi
        info "Using NETWORK_MODE=${NETWORK_MODE}"
        export NETWORK_MODE
        _prompt_node_ip
        return
    fi

    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
        NETWORK_MODE="tunnel"
        info "NETWORK_MODE not set; defaulting to tunnel (non-interactive)."
        export NETWORK_MODE
        save_install_state
        return
    fi

    echo ""
    info "Networking mode — how external traffic reaches this cluster:"
    info "  tunnel    : cluster is behind a tunnel/proxy (e.g. Cloudflare Tunnel)"
    info "  static-ip : the edge answers on one fixed public address: a floating IP reserved"
    info "              at the cloud provider, or the address of a single machine"
    local v
    while true; do
        read -rp "  NETWORK_MODE [tunnel|static-ip] (default: tunnel): " v
        v="${v:-tunnel}"
        if [[ "$v" == "tunnel" || "$v" == "static-ip" ]]; then
            break
        fi
        warn "Invalid value '${v}'. Enter 'tunnel' or 'static-ip'."
    done
    export NETWORK_MODE="$v"
    save_install_state
    _prompt_node_ip
}

# _is_ip_address <value> — dotted-quad or IPv6. NODE_IP becomes the Service's
# loadBalancerIP, which Kubernetes rejects unless it is an address, so a
# hostname typed here fails much later and somewhere else.
_is_ip_address() {
    local ip="$1" octet
    [[ "$ip" == *:* ]] && return 0
    [[ "$ip" =~ ^[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}$ ]] || return 1
    local IFS=.
    for octet in $ip; do
        # A leading zero is rejected by Go's IP parser, so Kubernetes would
        # refuse the address the Service is eventually given.
        [[ "$octet" =~ ^(0|[1-9][0-9]{0,2})$ ]] || return 1
        (( octet <= 255 )) || return 1
    done
    return 0
}

# _prompt_node_ip — ask for NODE_IP when static-ip mode needs one.
#
# Only auto-detection would fill this in otherwise, and that reads the first
# node's InternalIP from a running cluster: wrong for the public address DNS
# points at, and unavailable altogether to step 0, which writes
# cluster-settings.env without contacting a cluster.
_prompt_node_ip() {
    [[ "${NETWORK_MODE}" == "static-ip" ]] || return 0

    if [[ -n "${NODE_IP:-}" ]]; then
        info "Using NODE_IP=${NODE_IP}"
        export NODE_IP
        return 0
    fi

    # Non-interactive keeps the cluster-side auto-detection it had; there is no
    # one to ask, and validate_config already reports an unset NODE_IP here.
    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
        return 0
    fi

    echo ""
    info "NETWORK_MODE=static-ip: DNS for this cluster points straight at the edge's public address."
    info "  At a cloud provider: the floating IP you reserved. On a single machine: its address."
    local v
    while true; do
        read -rp "  NODE_IP (the edge's public address): " v
        if [[ -n "$v" ]] && _is_ip_address "$v"; then
            break
        fi
        warn "Enter an IP address, not a hostname — it becomes the edge Service's loadBalancerIP."
    done
    export NODE_IP="$v"
    save_install_state
}

# =============================================================================
# Prompt for kernel-level secrets that depend on KERNEL_DOMAIN. Currently:
#
#   - CF_API_TOKEN: Cloudflare API token with Zone:Read + DNS:Edit on the
#     KERNEL_DOMAIN's zone. Used to solve DNS-01 ACME challenges for the
#     kernel wildcard *.${KERNEL_DOMAIN} (platform UIs only). Tenant apps
#     use per-tenant DNS-01 wildcards via TENANT_DNS01_CLUSTER_ISSUER.
#     Optional — see docs/concepts/multi-tenancy.md §3.
#
# Declared in credentials.yaml as acme-dns-cloudflare; collected and validated
# by collect_bootstrap_credentials. Never written to local disk.
# =============================================================================
# RFC 5737 documentation addresses (TEST-NET-1/2/3).
_is_testnet_ip() {
    local ip="$1"
    [[ "$ip" =~ ^192\.0\.2\.[0-9]+$ || "$ip" =~ ^198\.51\.100\.[0-9]+$ || "$ip" =~ ^203\.0\.113\.[0-9]+$ ]]
}


# =============================================================================
# cleanup_orphaned_kyverno_webhooks — self-heal for a specific, cluster-breaking
# leftover state. Kyverno's MutatingWebhookConfiguration/ValidatingWebhookConfiguration
# objects are cluster-scoped and survive a `kubectl delete namespace kyverno`
# (or any teardown that doesn't go through Kyverno's own Helm uninstall hooks,
# e.g. a manual/partial teardown outside install.sh). Kyverno's
# webhooks fail-closed by default, so an orphaned one with no backing service
# blocks ALL matching resource creation cluster-wide — including Crossplane's
# own pods, before Kyverno is ever reinstalled later in the sequence.
#
# Safe to call unconditionally: only acts when no Kyverno admission controller
# is deployed anywhere (i.e. Kyverno is not actually running) but its webhook
# registrations remain. A healthy, running Kyverno is left untouched.
#
# Presence is read from the workload, not from a namespace name: which
# namespace Kyverno lives in is the layout's business, or a distribution's,
# and asking for one name would tear the live webhooks off a perfectly
# healthy Kyverno installed under another.
# =============================================================================
cleanup_orphaned_kyverno_webhooks() {
    kubectl get deployments --all-namespaces \
        -l app.kubernetes.io/part-of=kyverno -o name 2>/dev/null \
        | grep -q . && return 0

    local hooks
    hooks=$(kubectl get mutatingwebhookconfiguration,validatingwebhookconfiguration \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null \
        | grep '^kyverno-' || true)
    [[ -z "${hooks}" ]] && return 0

    warn "Orphaned Kyverno webhook configuration(s) found with no kyverno namespace behind them:"
    warn "  $(printf '%s' "${hooks}" | tr '\n' ' ')"
    warn "  These fail closed by default and block ALL matching resource creation"
    warn "  cluster-wide (e.g. Crossplane's own pods). Removing them now —"
    warn "  Kyverno recreates them cleanly when reinstalled."
    while IFS= read -r hook; do
        [[ -z "${hook}" ]] && continue
        kubectl delete mutatingwebhookconfiguration "${hook}" --ignore-not-found=true 2>/dev/null || true
        kubectl delete validatingwebhookconfiguration "${hook}" --ignore-not-found=true 2>/dev/null || true
    done <<< "${hooks}"
    success "Orphaned Kyverno webhook configuration(s) removed."
}

# =============================================================================
# force_reconcile_failed_helm_releases — self-heal for Crossplane
# helm.crossplane.io Release CRs stuck in Helm's own "failed" state.
#
# provider-helm does not retry on its own: once a `helm upgrade` fails (e.g.
# two ConfigMaps colliding on the same values key — see 334fae7, which sat
# stuck for 2+ hours until manually annotated), the Release's Synced
# condition still reports ReconcileSuccess (Crossplane executed the
# reconcile; the reconcile just happened to conclude "failed") — so nothing
# about the object's own status signals "needs another look" or triggers
# another attempt on its own.
#
# Globbing committed kernel/services/*/manifests/${env}/release.yaml files
# (as the deleted update.sh --reconcile-releases did) misses most Release
# CRs in this cluster: they are Crossplane-composition-generated (owned by
# XApp/XCluster, e.g. the system tier's mariadb, cache and seaweedfs), which
# a file-globbing approach can't see at all.
# This checks live Release objects directly instead, regardless of how
# they were created, and force-reconciles (annotate + let Crossplane retry)
# any genuinely in Helm's "failed" state. Safe to call unconditionally —
# a no-op when everything is deployed/healthy.
# =============================================================================
# A Helm release that Helm itself marks `failed` does not recover by being
# poked, and this used to poke it and report success.
#
# It annotated each Release MR and printed "Requested re-reconcile for: …",
# which reads as an action that worked. It is not: Crossplane re-reads the
# object, provider-helm reports Synced=True ReconcileSuccess because the desired
# state has not changed since the last attempt, and no `helm upgrade` runs. The
# release stays at its last DEPLOYED revision — which is the one with whatever
# broke it — while every later revision sits `failed`.
#
# postfix-dev spent fourteen hours that way. The values that fixed it were
# corrected in Git, synced into the cluster, and never applied: five upgrades
# timed out waiting for a pod that could not start because it was still running
# the old spec. Every install run reported "Requested re-reconcile" and moved on.
#
# So this now reports the state honestly and names the one thing that clears it.
# Deleting the MR is left to a human by default: Crossplane uninstalls the Helm
# release on the way out, so it is a brief outage for that service, and a
# pre-flight check is not the place to decide that unprompted.
force_reconcile_failed_helm_releases() {
    local failed
    failed=$(kubectl get release.helm.crossplane.io \
        -o jsonpath='{range .items[?(@.status.atProvider.state=="failed")]}{.metadata.name}{"\n"}{end}' \
        2>/dev/null || true)
    [[ -z "${failed}" ]] && return 0

    warn "Crossplane Release(s) in Helm 'failed' state:"
    warn "  $(printf '%s' "${failed}" | tr '\n' ' ')"
    warn ""
    warn "  provider-helm does not retry these, and reports Synced because the"
    warn "  desired state has not changed since the attempt that failed. The"
    warn "  release therefore stays at its last DEPLOYED revision — so a fix"
    warn "  committed to Git and synced into the cluster is never applied."

    if [[ "${GENTIAN_RESET_FAILED_RELEASES:-0}" != "1" ]]; then
        warn ""
        warn "  To clear one, delete its Release; Argo CD recreates it and"
        warn "  provider-helm installs fresh from the current values:"
        while IFS= read -r name; do
            [[ -z "${name}" ]] && continue
            warn "    kubectl delete release.helm.crossplane.io/${name}"
        done <<< "${failed}"
        warn ""
        warn "  StatefulSet PVCs are retained, so persistent data survives — but"
        warn "  the service is down while it reinstalls. Re-run with"
        warn "  GENTIAN_RESET_FAILED_RELEASES=1 to have the installer do it."
        return 0
    fi

    warn "  GENTIAN_RESET_FAILED_RELEASES=1 — deleting so they reinstall..."
    while IFS= read -r name; do
        [[ -z "${name}" ]] && continue
        gentian_run kubectl delete release.helm.crossplane.io/"${name}" \
            --wait=true --timeout=180s || true
    done <<< "${failed}"
    success "Deleted: $(printf '%s' "${failed}" | tr '\n' ' ') — Argo CD will recreate them."
    info "  Watch with: kubectl get release.helm.crossplane.io"
}

# =============================================================================
# clear_interrupted_helm_installs — a Release whose install a provider-helm
# restart cut off.
#
# Crossplane marks a create with crossplane.io/external-create-pending before
# it calls the provider, and records the outcome afterwards. When provider-helm
# restarts in between (B-05 rolls it whenever its requests change), no outcome
# is recorded: Crossplane refuses the Release from then on ("cannot determine
# creation result"), and Helm's own record stays at pending-install, which no
# later `helm install` gets past.
#
# Only a create the running provider can no longer finish is cleared: the
# pending mark is newer than any recorded outcome and older than every running
# provider-helm pod, so the pod that started it is gone. A pod being deleted
# still reports Running while it shuts down, and may still finish the install,
# so nothing is judged while one exists. Clearing deletes the pending-install
# Helm record and the mark; provider-helm installs again, and Helm adopts the
# objects the cut-off install already made.
#
# For an install run, which may have no operator yet. On a running cluster the
# operator does the same (internal/controller/interrupted_installs.go).
# =============================================================================
clear_interrupted_helm_installs() {
    local pods started stuck name release ns
    pods=$(kubectl get pods -A -l pkg.crossplane.io/provider=provider-helm -o json 2>/dev/null)
    if jq -e 'any(.items[]; .metadata.deletionTimestamp != null)' <<<"${pods}" >/dev/null 2>&1; then
        info "A provider-helm pod is shutting down; interrupted installs are looked at on the next run."
        return 0
    fi
    started=$(jq -r '[.items[] | select(.status.phase == "Running") | .metadata.creationTimestamp] | min // empty' \
        <<<"${pods}" 2>/dev/null)
    [[ -z "${started}" ]] && return 0

    stuck=$(kubectl get release.helm.crossplane.io -o json 2>/dev/null | jq -r --arg started "${started}" '
        .items[]
        | (.metadata.annotations // {}) as $a
        | select($a["crossplane.io/external-create-pending"] != null)
        | select($a["crossplane.io/external-create-pending"] > ($a["crossplane.io/external-create-succeeded"] // ""))
        | select($a["crossplane.io/external-create-pending"] > ($a["crossplane.io/external-create-failed"] // ""))
        | select($a["crossplane.io/external-create-pending"] < $started)
        | [.metadata.name, ($a["crossplane.io/external-name"] // .metadata.name), (.spec.forProvider.namespace // "")]
        | @tsv' 2>/dev/null || true)
    [[ -z "${stuck}" ]] && return 0

    while IFS=$'\t' read -r name release ns; do
        [[ -z "${name}" ]] && continue
        warn "Release ${name}: provider-helm restarted while installing it; installing it again."
        if [[ -n "${ns}" ]]; then
            gentian_run kubectl delete secret -n "${ns}" \
                -l "owner=helm,name=${release},status=pending-install" --ignore-not-found || true
        fi
        gentian_run kubectl annotate release.helm.crossplane.io/"${name}" \
            crossplane.io/external-create-pending- || true
    done <<< "${stuck}"
}

# =============================================================================
# 0. Pre-flight checks
# =============================================================================
# secrets_at_rest_verdict — one word for what is known about Secret encryption
# in etcd.
#
#   flag      the API server is visible and runs --encryption-provider-config
#             (kubeadm's static pod) or --secrets-encryption (k3s, rke2)
#   no-flag   the API server is visible and runs without either
#   provider  nothing visible; the claim says the provider encrypts
#   cluster   nothing visible; the claim says this cluster's API server does
#   none      nothing visible; the claim says it is not encrypted
#   unknown   nothing visible and nothing attested
#
# What the API server runs with wins over the claim: an attestation is for the
# control plane nobody here can read. Pre-flight has only kubectl, and a managed
# control plane shows no API server pod and no node arguments, which is the
# case the claim's controlPlane.secretsAtRest exists for.
secrets_at_rest_verdict() {
    local args
    args="$(kubectl get pods -n kube-system -l component=kube-apiserver \
        -o jsonpath='{range .items[*]}{.spec.containers[0].command}{.spec.containers[0].args}{end}' 2>/dev/null || true)"
    if [[ -n "${args}" ]]; then
        [[ "${args}" == *encryption-provider-config* ]] && { echo flag; return 0; }
        echo no-flag; return 0
    fi
    args="$(kubectl get nodes \
        -o jsonpath='{range .items[*]}{.metadata.annotations.k3s\.io/node-args}{.metadata.annotations.rke2\.io/node-args}{end}' 2>/dev/null || true)"
    if [[ -n "${args}" ]]; then
        [[ "${args}" == *secrets-encryption* ]] && { echo flag; return 0; }
        echo no-flag; return 0
    fi
    case "${SECRETS_AT_REST:-}" in
        provider|cluster|none) echo "${SECRETS_AT_REST}" ;;
        *) echo unknown ;;
    esac
}

# check_secrets_at_rest — the pre-flight line for the verdict above.
#
# A warning, not a refusal, by default: the development clusters this is first
# run on do not encrypt, and a pre-flight that refused them would be switched
# off rather than acted on. GENTIAN_REQUIRE_SECRET_ENCRYPTION=true makes every
# verdict but flag, cluster and provider a refusal; it becomes the default once
# the clusters that run this have it.
check_secrets_at_rest() {
    local verdict msg
    verdict="$(secrets_at_rest_verdict)"
    case "${verdict}" in
        flag)
            success "Secrets encrypted at rest: the API server runs with an encryption provider"
            return 0 ;;
        cluster)
            success "Secrets encrypted at rest: attested on the claim (controlPlane.secretsAtRest: cluster)${SECRETS_AT_REST_EVIDENCE:+ — ${SECRETS_AT_REST_EVIDENCE}}"
            return 0 ;;
        provider)
            success "Secrets encrypted at rest: the provider's, per the claim${SECRETS_AT_REST_EVIDENCE:+ — ${SECRETS_AT_REST_EVIDENCE}}"
            [[ -z "${SECRETS_AT_REST_EVIDENCE:-}" ]] && warn "  controlPlane.evidence is empty: say where the provider states it, so the claim is the record."
            return 0 ;;
        no-flag)
            msg="the API server runs without an encryption provider: every Secret sits in etcd as plain base64" ;;
        none)
            msg="not encrypted, as the claim records (controlPlane.secretsAtRest: none)" ;;
        *)
            msg="unknown: the control plane is managed and the claim does not say what its provider does" ;;
    esac
    local say=warn rc=0
    if [[ "${GENTIAN_REQUIRE_SECRET_ENCRYPTION:-false}" == "true" ]]; then say=error; rc=1; fi
    "${say}" "Secrets at rest: ${msg}."
    case "${verdict}" in
        no-flag)
            "${say}" "  Give the API server an EncryptionConfiguration (aescbc or secretbox with a local key, or a"
            "${say}" "  KMS provider), restart it, then run scripts/tools/rewrite-secrets.sh --apply: a Secret"
            "${say}" "  written before the change stays plain in etcd until it is written again." ;;
        *)
            "${say}" "  Ask the provider whether etcd is encrypted at rest and with whose keys, and record the answer"
            "${say}" "  on the Cluster claim: spec.controlPlane.secretsAtRest (provider | cluster | none) and evidence." ;;
    esac
    [[ ${rc} -eq 1 ]] && "${say}" "  GENTIAN_REQUIRE_SECRET_ENCRYPTION=true made this a refusal."
    return ${rc}
}

# gentian_age_makes_hybrid_keys — this machine's age-keygen makes a hybrid key
# (ML-KEM-768 with X25519), which is what age 1.3 added and what the same
# version's age opens. Read from the tool's own usage, not from a version
# string, which a distribution's build may not carry; no key is made to ask.
gentian_age_makes_hybrid_keys() {
    age-keygen --help 2>&1 | grep -q -- '-pq'
}

# check_credential_variables — the credential part of check_prereqs. Returns 1
# when a credential this run needs is missing, after printing what it found.
# The comment in check_prereqs above its call says which runs need none.
check_credential_variables() {
    local missing=0
    if gentian_read_only; then
        info "Dry run or validation: credential variables not checked (none were collected)."
    elif [[ "${GENTIAN_DIRECTION:-forward}" == "reverse" ]]; then
        info "Teardown: credential variables not checked (none were collected)."
    elif [[ "${GENTIAN_CREDENTIALS_UNREAD:-0}" == "1" ]]; then
        # prepare_run found that no selected step reads a credential
        # (`# credentials: none`) and collected none.
        info "No step of this run reads a credential: credential variables not checked."
    else
        if [[ -z "${MASTER_PASSWORD:-}" ]]; then
            error "MASTER_PASSWORD is not set"
            missing=1
        else
            success "MASTER_PASSWORD set"
        fi

        # The relay credential is NOT a prerequisite. credentials.yaml declares
        # smtp-relay as phase: runtime and optional, which means the credential
        # manager supplies it once the cluster is up — so requiring it here made
        # the installer a second, stricter opinion about the same credential, and
        # the catalog is the one that decides (§4).
        #
        # It aborted every install that relays, which is the default. The
        # values used to arrive from install.secrets.env; nothing has loaded that
        # file since it was removed, so the check could no longer be satisfied by
        # the means it was written for.
        #
        # A cluster with no relay credential comes up and cannot send mail. That
        # is a reported gap, not a failed install: `make check-credentials` names
        # it, and the claim that needs it says so itself.
        if mail_last_hop_is_provider; then
            if [[ -n "${SMTP_RELAY_USERNAME:-}" && -n "${SMTP_RELAY_PASSWORD:-}" ]]; then
                success "SMTP relay credentials present; they will be seeded with the rest"
            else
                info "SMTP relay credentials not supplied — mail will not send until they are."
                info "  They are a runtime credential: supply them after the install with"
                info "  the custodian. 'make check-credentials' lists what is open."
            fi
        else
            info "mail.lastHop direct: relay credentials not used (Postfix delivers directly)"
        fi
    fi
    return "${missing}"
}

check_prereqs() {
    banner "Pre-flight checks"

    local missing=0

    # ── CLI tools ─────────────────────────────────────────────────────────────
    # age is required: E-02 generates the cluster's backup key with it, and
    # there is no fallback. Without it the install finishes with no key and
    # every nightly export fails.
    local base_tools=(kubectl helm jq yq openssl curl git gpg bao age age-keygen)
    # Crossplane-based installer also needs the crossplane CLI and python3.
    local extra_tools=()
    [[ "${CROSSPLANE_MODE:-0}" == "1" ]] && extra_tools=(crossplane python3)

    local missing_age=0
    for cmd in "${base_tools[@]}" "${extra_tools[@]}"; do
        if [[ "$cmd" == "bao" ]] && gentian_read_only && ! command -v bao &>/dev/null; then
            # The one tool the installer fetches itself, and a read-only run
            # does not fetch (_ensure_bao). Its absence is what an install
            # would repair, not a missing prerequisite.
            warn "bao not found — an install fetches it; checks that ask OpenBao cannot answer in this run."
        elif ! command -v "$cmd" &>/dev/null; then
            error "Required command not found: $cmd"
            missing=$((missing + 1))
            case "$cmd" in age|age-keygen) missing_age=1 ;; esac
        else
            success "$cmd found"
        fi
    done
    # age that makes and opens hybrid keys: the cluster's backup key is one,
    # and so is everything encrypted to it.
    if [[ ${missing_age} -eq 0 ]] && ! gentian_age_makes_hybrid_keys; then
        error "age $(age --version 2>/dev/null || echo '?') is too old: 1.3 or newer is required."
        error "  The cluster's backup key is a hybrid key (ML-KEM-768 with X25519),"
        error "  which older versions neither make nor open. Distribution packages"
        error "  are often older; the releases are at"
        error "    https://github.com/FiloSottile/age/releases"
        missing=$((missing + 1))
    fi
    # Named once for the pair: "age not found" reads like a missing convenience.
    if [[ ${missing_age} -eq 1 ]]; then
        error ""
        error "  age and age-keygen ship together and both are required."
        error "  They generate this cluster's backup key, which every scheduled"
        error "  export encrypts to. Without one, the install would finish and"
        error "  every nightly backup would fail with \"no age recipients configured\"."
        error "  Version 1.3 or newer:"
        error "    macOS           brew install age"
        error "    elsewhere       https://github.com/FiloSottile/age/releases"
        error ""
    fi

    # ── Optional tools ────────────────────────────────────────────────────────
    # Reported here rather than where they are used, because by the time the
    # fallback announces itself it is too late to act on.
    if command -v qrencode &>/dev/null; then
        success "qrencode found (optional)"
    else
        warn "Optional command not found: qrencode"
        warn "  The recovery kit prints the backup key as text either way; with"
        warn "  qrencode it also prints a QR code to keep on paper."
    fi

    # ── Cluster connectivity ──────────────────────────────────────────────────
    if ! kubectl cluster-info --request-timeout=5s >/dev/null 2>&1; then
        error "No reachable Kubernetes cluster — set KUBECONFIG or connect to your cluster first."
        missing=$((missing + 1))
    else
        success "cluster reachable (context: $(kubectl config current-context 2>/dev/null || echo unknown))"
        # The cluster's own version, read from the API server. Managed
        # clusters report a minor like "33+", so only the digits are compared.
        local k8s_major k8s_minor
        k8s_major="$(kubectl version -o json 2>/dev/null | jq -r '.serverVersion.major // empty' 2>/dev/null | tr -cd '0-9')"
        k8s_minor="$(kubectl version -o json 2>/dev/null | jq -r '.serverVersion.minor // empty' 2>/dev/null | tr -cd '0-9')"
        if [[ -z "${k8s_major}" || -z "${k8s_minor}" ]]; then
            warn "Could not read the cluster's Kubernetes version; this release needs 1.${GENTIAN_MIN_KUBERNETES_MINOR} or newer."
        elif (( k8s_major == 1 && k8s_minor < GENTIAN_MIN_KUBERNETES_MINOR )); then
            error "Kubernetes ${k8s_major}.${k8s_minor} is older than this release supports: 1.${GENTIAN_MIN_KUBERNETES_MINOR} or newer is required."
            error "  The edge (Envoy Gateway $(gentian_pin envoy-gateway chart)) is not tested on anything older."
            missing=$((missing + 1))
        else
            success "Kubernetes ${k8s_major}.${k8s_minor} (1.${GENTIAN_MIN_KUBERNETES_MINOR} or newer required)"
        fi
        check_secrets_at_rest || missing=$((missing + 1))
        # These HEAL rather than check: they delete orphaned webhooks, reset
        # failed Releases and clear interrupted installs. Preflight runs before
        # the --dry-run gate, so without this guard `--dry-run` would mutate the
        # cluster — which is exactly the command someone runs to find out
        # whether it is safe to.
        if gentian_read_only; then
            info "Dry run: skipping the self-heal hooks (they would mutate the cluster)."
        else
            cleanup_orphaned_kyverno_webhooks
            force_reconcile_failed_helm_releases
            clear_interrupted_helm_installs
        fi

        # ── The tunnel, on a cluster that is reached through one ─────────────
        # The installer neither creates the Cloudflare Tunnel nor runs
        # cloudflared. All it has of the tunnel is its id, read at B-08 from
        # the Secret cloudflared runs with, and that is the only source there
        # is: the operator is given <id>.cfargotunnel.com and, without it,
        # programs no edge at all -- no route and no DNS record for any
        # hostname. That used to be one warning in the middle of B-08, and the
        # install went on to wait at D-02 and fail at D-03 on a sign-in address
        # that never resolved. Asked here, before the first step.
        if [[ "${GENTIAN_DIRECTION:-forward}" == "forward" && "$(_edge_ingress_provider)" == "cf-tunnel" ]]; then
            if [[ -n "$(_cloudflare_tunnel_id)" ]]; then
                success "Cloudflare Tunnel found (its Secret in the namespace default)"
            else
                local _say=error
                gentian_read_only && _say=warn
                "${_say}" "This cluster's network mode is tunnel, and the cluster does not hold the tunnel."
                "${_say}" "  The installer does not create the Cloudflare Tunnel and does not run"
                "${_say}" "  cloudflared. It reads the tunnel's id from the Secret cloudflared runs"
                "${_say}" "  with, in the namespace default, and found neither of the two it knows."
                "${_say}" "  Without the id no hostname of this cluster gets a route or a DNS record."
                "${_say}" "  Create the tunnel in the Cloudflare account, then one of:"
                "${_say}" "    kubectl create secret generic cf-tunnel -n default \\"
                "${_say}" "        --from-literal=token=<the tunnel's token>"
                "${_say}" "    kubectl create secret generic tunnel-credentials -n default \\"
                "${_say}" "        --from-file=<tunnel-id>.json=<the tunnel's credentials file>"
                "${_say}" "  and run cloudflared in the cluster with it. If this cluster has no"
                "${_say}" "  tunnel, set networkMode: static-ip on the Cluster claim."
                if gentian_read_only; then
                    warn "  An install stops here for that reason; this run goes on."
                else
                    missing=$((missing + 1))
                fi
            fi
        fi
    fi

    # ── MicroK8s kubelet max-pods ─────────────────────────────────────────────
    # Gentian OS runs many pods (100+). The microk8s default of --max-pods=110
    # is too low and causes silent scheduling failures once the limit is reached.
    # If this is a microk8s cluster and the limit is below 220, increase it now
    # and restart microk8s so the new limit takes effect before any workloads
    # are deployed. This is idempotent.
    local kubelet_args_file="/var/snap/microk8s/current/args/kubelet"
    # Also a mutation, and a privileged one: it edits a root-owned file and
    # restarts microk8s. Same reasoning as the heal hooks above.
    if gentian_read_only && [[ -f "${kubelet_args_file}" ]]; then
        info "Dry run: skipping the microk8s max-pods adjustment."
    elif [[ -f "${kubelet_args_file}" ]]; then
        local cur_max_pods
        cur_max_pods=$(grep -E '^--max-pods=' "${kubelet_args_file}" | cut -d= -f2 || true)
        cur_max_pods=${cur_max_pods:-110}
        local target_max_pods=220
        if (( cur_max_pods < target_max_pods )); then
            info "microk8s kubelet max-pods=${cur_max_pods} is below ${target_max_pods}; updating to ${target_max_pods}..."
            local _kubelet_args_filtered
            _kubelet_args_filtered="$(sed '/^--max-pods=/d' "${kubelet_args_file}")"
            printf '%s\n' "${_kubelet_args_filtered}" | sudo tee "${kubelet_args_file}" >/dev/null
            echo "--max-pods=${target_max_pods}" | sudo tee -a "${kubelet_args_file}" >/dev/null
            info "Restarting microk8s to apply new max-pods limit (this takes ~30 s)..."
            sudo microk8s stop
            sudo microk8s start
            if kubectl wait node --all --for=condition=Ready --timeout=120s; then
                success "microk8s max-pods updated to ${target_max_pods} and cluster is Ready."
            else
                warn "Cluster not Ready after 120 s — continuing anyway."
            fi
        else
            success "microk8s max-pods=${cur_max_pods} (≥ ${target_max_pods}, ok)"
        fi
    fi

    # ── Required environment variables ───────────────────────────────────────
    # A dry run or a validation collects no credentials, and neither does a
    # teardown or a run whose selected steps read none, so their
    # absence is the expected state rather than a missing prerequisite. Counting
    # it as one aborts over values the run was never going to use — and on a
    # teardown that means refusing to remove a cluster because the operator no
    # longer has the password to the thing being removed.
    MAIL_SERVICE_MODE="$(gentian_mail_service_mode)"
    export MAIL_SERVICE_MODE

    check_credential_variables || missing=$((missing + 1))

    if ! mail_network_mode_compatible "${MAIL_SERVICE_MODE}" "${NETWORK_MODE:-tunnel}"; then
        error "$(mail_network_mode_incompatibility_message)"
        missing=$((missing + 1))
    fi

    # ── Operator image ────────────────────────────────────────────────────────
    # The tags the cluster may run: the one in clusters/<id>/kernel/values.yaml
    # and the one this run renders (GENTIAN_OS_IMAGE_TAG). Both are checked
    # below, for the reason given there.
    local _os_repo _os_tag _os_values
    _os_repo="ghcr.io/gentian-org/gentian-os"
    _os_values="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/values.yaml"
    # yq_get, not a bare `yq`: mikefarah/yq takes `eval` and kislyuk/yq takes a
    # jq filter, and both ship as `yq`. Calling one syntax directly fails
    # silently here, and the fallback below would then validate a tag the
    # cluster is not going to pull — passing the check for the wrong image.
    _os_tag=""
    if [[ -r "${_os_values}" ]]; then
        _os_tag="$(yq_get '.image.tag' "${_os_values}" 2>/dev/null || true)"
    fi
    # Whether the tag this run renders is one somebody named, or the one
    # worked out from the branch the cluster follows and this checkout's commit.
    local _os_tag_named="${GENTIAN_OS_IMAGE_TAG:-}"
    resolve_gentian_os_image_tag
    # Two tags can decide what runs — the one in the cluster's values file and
    # the one the installer renders into the Application — and which of them
    # wins is the Application's business, not this check's. Checking one and
    # announcing it as "the operator image" is how a run reported a tag the
    # cluster was never going to pull. Both are checked, and each is named.
    local _os_ok=1
    check_build_images "${_os_values}" "${_os_tag}" "${GENTIAN_OS_IMAGE_TAG:-}" || _os_ok=0
    # The commonest cause of a missing <branch>-<sha>: the checkout is not a
    # commit of the branch the cluster follows (a release's tag, most often).
    if [[ "${_os_ok}" != "1" && -z "${_os_tag_named}" \
        && "${GENTIAN_OS_IMAGE_TAG:-}" == "${GENTIAN_OS_BRANCH:-}-"* ]] \
        && ! validate_image_tag "${_os_repo}" "${GENTIAN_OS_IMAGE_TAG}"; then
        gentian_os_off_track_hint "${GENTIAN_OS_BRANCH}"
    fi
    if [[ -n "${_os_tag}" && -n "${GENTIAN_OS_IMAGE_TAG:-}" && "${_os_tag}" != "${GENTIAN_OS_IMAGE_TAG}" ]]; then
        info "  The cluster's values file says ${_os_tag}; this run renders ${GENTIAN_OS_IMAGE_TAG}."
    fi
    # A prod cluster never runs a moving tag: a pod that restarts there would
    # pull whatever the tag means at that second, with no rollout and no record.
    if [[ "${GENTIAN_DEPLOYMENTS_STAGE:-}" == "prod" && -n "${GENTIAN_OS_IMAGE_TAG:-}" ]] \
        && gentian_os_image_tag_moves "${GENTIAN_OS_IMAGE_TAG}"; then
        error "  ${_os_repo}:${GENTIAN_OS_IMAGE_TAG} is a moving tag, and this is a prod cluster."
        error "  Install from a release tag (GENTIAN_OS_BRANCH=v<version>), or a git checkout"
        error "  of a branch CI publishes from, or set GENTIAN_OS_IMAGE_TAG to a version or"
        error "  <branch>-<short-sha>."
        _os_ok=0
    fi
    if [[ "${_os_ok}" != "1" ]]; then
        missing=$((missing + 1))
    fi

    if [[ "$missing" -gt 0 ]]; then
        error "$missing prerequisite(s) missing. Aborting."
        exit 1
    fi

    if [[ -z "${NODE_IP:-}" ]]; then
        NODE_IP=$(kubectl get nodes -o jsonpath='{.items[0].status.addresses[?(@.type=="InternalIP")].address}')
        info "Auto-detected NODE_IP: $NODE_IP"
    fi
    export NODE_IP

    # In static-ip mode NODE_IP must be a real, non-documentation address.
    if [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]]; then
        if _is_testnet_ip "${NODE_IP}"; then
            error "NETWORK_MODE=static-ip requires a real NODE_IP, but NODE_IP=${NODE_IP} looks like a documentation/testnet address."
            error "Set NODE_IP to the cluster node's actual public or reachable IP and re-run."
            exit 1
        fi
        # Check that the edge LoadBalancer service has an external IP.
        local lb_ip lb_label
        # The data plane's Service, which Envoy Gateway labels with the
        # GatewayClass it serves. Not app.kubernetes.io/name=gateway-helm:
        # that is the controller's own Service, a ClusterIP that never has
        # an external address, so looking there always reported none.
        lb_label="gateway.envoyproxy.io/owning-gatewayclass=${GENTIAN_GATEWAY_CLASS_NAME:-gentian-envoy}"
        lb_ip=$(kubectl get svc -A -l "${lb_label}" \
            -o jsonpath='{.items[0].status.loadBalancer.ingress[0].ip}' 2>/dev/null || true)
        if [[ -z "$lb_ip" ]]; then
            warn "NETWORK_MODE=static-ip: Envoy Gateway LoadBalancer has no external IP yet."
            warn "  Make sure MetalLB (or a cloud LB) is configured with ${NODE_IP} before traffic can reach the cluster."
        else
            info "Gateway LoadBalancer external IP: ${lb_ip}"
        fi
    fi

    # Before anything is applied: a cluster that names an egress host and
    # has no node to send from installs up to the tenant and waits there.
    if [[ "${GENTIAN_DIRECTION:-forward}" == "forward" ]]; then
        check_mail_egress || exit 1
    fi

    resolve_storage_class || exit 1

    success "All pre-flight checks passed."
}

# =============================================================================
# check_mail_egress — can this cluster send mail from the name it claims?
#
# Only for a cluster that runs its own mail and names mail.egressHost. Two
# things have to be true, and both are made true at the provider, outside
# anything this repository applies (docs/concepts/mail.md §9c):
#
#   - exactly one node reports an ExternalIP: the floating IP attached to that
#     node's port, which is the address its pods then leave from. The operator
#     reads the same field to publish the A record of the egress host and to
#     label the node Postfix is pinned to. None, and Postfix has no node it
#     may run on: its Pod stays Pending, the tenant's mail never becomes
#     ready, and the install waits for the tenant until it times out. More
#     than one, and nothing can say which address mail leaves from.
#   - that address resolves back to the egress host. Receivers check it; mail
#     from an address whose reverse DNS says something else passes SPF and DKIM
#     and is binned all the same.
#
# The forward half is not checked: the operator publishes that record itself,
# and on a first install it does not exist yet.
# =============================================================================
_mail_egress_reverse_name() {
    local addr="$1" name=""
    if command -v dig >/dev/null 2>&1; then
        name="$(dig +short -x "${addr}" 2>/dev/null | head -1)"
    else
        name="$(python3 -c 'import socket, sys
try:
    print(socket.gethostbyaddr(sys.argv[1])[0])
except Exception:
    pass' "${addr}" 2>/dev/null || true)"
    fi
    printf '%s' "${name%.}"
}

check_mail_egress() {
    [[ "$(gentian_mail_last_hop)" == "direct" ]] || return 0
    local host="${MAIL_EGRESS_HOST:-}"
    if [[ -z "${host}" ]]; then
        warn "mail.egressHost is not set: outbound mail leaves from the provider's shared address,"
        warn "  whose reverse DNS is not yours. Most receivers will treat it as spam."
        warn "  docs/concepts/mail.md §9c says what a sending address of your own takes."
        return 0
    fi

    local addrs count
    addrs="$(kubectl get nodes \
        -o jsonpath='{range .items[*]}{range .status.addresses[?(@.type=="ExternalIP")]}{.address}{"\n"}{end}{end}' \
        2>/dev/null | sed '/^$/d' | sort -u || true)"
    count="$(printf '%s' "${addrs}" | grep -c . || true)"
    if [[ "${count}" == "0" ]]; then
        error "mail.egressHost is ${host}, and no node reports an external address."
        error "  Outbound mail leaves from a floating IP attached to one node. Attach it"
        error "  (docs/concepts/mail.md §9c) and run this again once kubectl get nodes -o wide"
        error "  shows it as that node's EXTERNAL-IP."
        error "  Without it Postfix has no node it may run on, and the install would wait"
        error "  for the tenant's mail until it timed out."
        return 1
    fi
    if [[ "${count}" != "1" ]]; then
        error "mail.egressHost is ${host}, and ${count} different external addresses are reported by the nodes:"
        error "  $(printf '%s' "${addrs}" | tr '\n' ' ')"
        error "  Mail has to leave from one. Nothing can say which of these it is, so"
        error "  no record is published and Postfix is pinned to no node."
        return 1
    fi

    local reverse
    reverse="$(_mail_egress_reverse_name "${addrs}")"
    # Compared without regard to case, as DNS does. tr, because the bash a
    # Mac ships has no ${var,,}.
    if [[ "$(printf '%s' "${reverse}" | tr '[:upper:]' '[:lower:]')" != "$(printf '%s' "${host}" | tr '[:upper:]' '[:lower:]')" ]]; then
        error "mail.egressHost is ${host}, and ${addrs} resolves back to ${reverse:-nothing}."
        error "  Set the reverse DNS (PTR) of ${addrs} to ${host} at the provider that"
        error "  hands the address out (docs/concepts/mail.md §9c), and run this again."
        error "  Receivers check it, and bin mail from an address that says otherwise."
        return 1
    fi
    success "mail leaves from ${addrs}, which resolves back to ${host}."
}

# =============================================================================
# resolve_storage_class — settle on ONE StorageClass name for the whole install
#
# cluster-settings.env documents STORAGE_CLASS as "leave unset to use the
# cluster's own default StorageClass". That promise only holds if something
# actually resolves "unset" into a concrete name: kernel components are Helm
# charts fed from Git, and a chart cannot read the operator's shell. So resolve
# it here, once, and export it — bootstrap Applications pass the result down as
# a Helm parameter (see kernel/bootstrap/chart/templates/gentian-{os,portal}.yaml).
#
# Resolution order:
#   1. STORAGE_CLASS from cluster-settings.env / environment (explicit wins)
#   2. the cluster's default StorageClass (is-default-class annotation)
#   3. hard error — a silent fallback here surfaces much later as a PVC that
#      sits Pending forever, which is a far worse failure mode.
# =============================================================================
resolve_storage_class() {
    if [[ -n "${STORAGE_CLASS:-}" ]]; then
        if ! kubectl get storageclass "${STORAGE_CLASS}" &>/dev/null; then
            error "STORAGE_CLASS=${STORAGE_CLASS} does not exist on this cluster."
            error "  Available: $(kubectl get storageclass -o jsonpath='{range .items[*]}{.metadata.name}{" "}{end}' 2>/dev/null)"
            error "  Fix storageClass in claims/cluster.yaml, or leave it unset to use the cluster default."
            return 1
        fi
        info "StorageClass: ${STORAGE_CLASS} (explicit, from claims/cluster.yaml)"
        export STORAGE_CLASS
        return 0
    fi

    local default_sc
    default_sc=$(kubectl get storageclass \
        -o jsonpath='{range .items[?(@.metadata.annotations.storageclass\.kubernetes\.io/is-default-class=="true")]}{.metadata.name}{"\n"}{end}' \
        2>/dev/null | head -1)

    if [[ -z "${default_sc}" ]]; then
        error "STORAGE_CLASS is unset and this cluster has no default StorageClass."
        error "  Available: $(kubectl get storageclass -o jsonpath='{range .items[*]}{.metadata.name}{" "}{end}' 2>/dev/null)"
        error "  Set storageClass in claims/cluster.yaml, or annotate one class"
        error "  with storageclass.kubernetes.io/is-default-class=true, and re-run."
        return 1
    fi

    STORAGE_CLASS="${default_sc}"
    export STORAGE_CLASS
    info "StorageClass: ${STORAGE_CLASS} (cluster default; STORAGE_CLASS unset)"
    return 0
}

# =============================================================================
# gentian_report_abort — say something before `set -e` kills the run
#
# These scripts run under `set -euo pipefail`, so any unguarded command that
# exits non-zero terminates the install immediately. When that command also had
# its stderr redirected — the common `kubectl ... 2>/dev/null` idiom — the run
# ends with no output whatsoever: the last thing printed is whatever INFO line
# preceded it, and the operator is left staring at a shell prompt with no clue
# which step failed or why. That happened at Step 10b, where a missing
# tunnel-credentials Secret made kubectl exit 1 inside a pipeline.
#
# Registered as an ERR trap by load.sh (which also sets -E so it fires inside
# functions). Failures that are already handled — `|| true`, `if cmd; then`,
# `cmd && ...` — do not trigger ERR, so this only speaks up for genuinely
# unhandled ones.
# =============================================================================
gentian_report_abort() {
    local exit_code=$?
    local cmd="${BASH_COMMAND:-<unknown>}"

    # Inside a subshell -- a $(...) above all -- say nothing: the shell that
    # runs it decides whether the failure is handled. bash 3.2, macOS's
    # /bin/bash, fires an inherited ERR trap inside a substitution that is
    # part of a condition, where bash 5 does not, and every check reading a
    # resource that did not exist yet printed an ABORT and went on (#1727).
    # An unhandled one fails the command that holds the substitution, and
    # that shell's own trap reports it, once.
    if (( BASH_SUBSHELL > 0 )); then
        return "${exit_code}"
    fi

    # ERR fires again at every enclosing frame as the failure unwinds, so one
    # failed command printed the banner once per nesting level — three times for
    # a failure three functions deep, each with a shorter stack, which reads like
    # three separate faults. Report only the first (innermost) occurrence, whose
    # stack is the complete one.
    if [[ -n "${_GENTIAN_ABORT_REPORTED:-}" ]]; then
        return "${exit_code}"
    fi
    _GENTIAN_ABORT_REPORTED=1

    # A bare `exit N` is a deliberate stop: the step that called it has already
    # printed its own diagnosis (which chart, which resource, what to run next).
    # Appending an ABORT banner to that only buries the useful message under a
    # generic one — and the frame it would name is wherever bash happened to be
    # unwinding, not where the problem is. Stay quiet and let the real error
    # stand.
    case "${cmd}" in
        exit|exit\ *|return|return\ *)
            # Still say which step stopped the run, and what re-running does.
            #
            # That is the one thing the step's own message cannot know, and it
            # used to come from the driver, which printed it after apply()
            # returned. apply() is called bare now (so that an unchecked
            # failure inside it actually stops the step rather than being
            # skipped over), which means errexit ends the run here and the
            # driver never gets to speak. Two lines, not the banner: the
            # step's own diagnosis is the useful part and stays on top.
            if [[ -n "${GENTIAN_CURRENT_STEP:-}" ]]; then
                echo "" >&2
                echo -e "\033[0;31m[ERROR]\033[0m Step ${GENTIAN_CURRENT_STEP} stopped the install (exit ${exit_code})." >&2
                echo "  Nothing after it has run. Fix the cause and re-run — steps that" >&2
                echo "  already succeeded report satisfied and are skipped." >&2
            fi
            return "${exit_code}" ;;
    esac

    # Walk the actual call stack rather than guessing one frame. Frame 0 is this
    # function; start at 1. This is what makes the report trustworthy — the
    # single-frame version pointed at whichever library was on the stack instead
    # of the failing command's own file.
    echo "" >&2
    echo -e "\033[0;31m[ABORT]\033[0m Install stopped: a command failed and was not handled." >&2
    # The driver sets GENTIAN_CURRENT_STEP around each step, so the report names
    # the step file to open rather than only the library frame that failed.
    [[ -n "${GENTIAN_CURRENT_STEP:-}" ]] && \
        echo "  step      : ${GENTIAN_CURRENT_STEP} (scripts/steps/${GENTIAN_CURRENT_STEP}.sh)" >&2
    echo "  exit code : ${exit_code}" >&2
    echo "  command   : ${cmd}" >&2
    echo "  call stack:" >&2
    local i=1
    while [[ -n "${BASH_SOURCE[i]:-}" ]]; do
        echo "    ${BASH_SOURCE[i]}:${BASH_LINENO[i-1]:-?}  in ${FUNCNAME[i]:-main}()" >&2
        i=$((i + 1))
    done
    echo "" >&2
    echo "  If the command above ends in 2>/dev/null its error text was" >&2
    echo "  suppressed — re-run it by hand without that redirect to see why." >&2
    return "${exit_code}"
}

# =============================================================================
# gentian_services_namespace — where the kernel SERVICES live
#
# The edge: the Gateways, their routes and their reference grants. That is the
# operator's servicesNamespace (charts/gentian-os/values.yaml), which it uses
# to place the Gateway, so it is the authoritative value.
#
# The shell half used to answer a namespace of its own, so the two halves
# disagreed about which namespace was "services". That is what made the wildcard
# certificate land somewhere the Gateway could not see it, leaving the cluster
# serving nothing. Both halves now resolve to the same place.
# =============================================================================
gentian_services_namespace() {
    echo "${SERVICES_NAMESPACE:-$(ns_kernel edge)}"
}

# =============================================================================
# gentian_mail_service_mode — where the cluster's mail is, resolved once.
#
# internal runs Postfix and Dovecot here with local mailboxes; relay sends
# through a smarthost and external through a mail server outside the cluster,
# and neither has a Dovecot at all. Eighteen sites decided that by
# writing $(gentian_mail_service_mode), which is a second default beside the
# one the Cluster XRD declares — they agree only until the XRD moves, and then
# half the callers are left behind.
#
# That is not a hypothetical here. The claim said the cluster ran its own mail
# while the operator, reading its own Helm value, said it relayed: Dovecot ran unprovisioned and the
# ApplicationSet that would have managed it was never rendered, with git showing
# the correct answer the whole time.
#
# So the fallback is the XRD's, read from the schema. seed-openbao.sh keeps its
# literal deliberately — it is standalone, sources nothing, and takes everything
# from the environment, which is the "legitimately local" case rather than a
# second opinion.
# =============================================================================
gentian_mail_service_mode() {
    if [[ -n "${MAIL_SERVICE_MODE:-}" ]]; then
        printf '%s' "${MAIL_SERVICE_MODE}"
        return 0
    fi
    xrd_default mail.serviceMode
}

# =============================================================================
# gentian_usage_statistics_enabled — "true" or "false": does this cluster report
# what it runs?
#
# --no-usage-statistics (GENTIAN_NO_USAGE_STATISTICS=1) says no and
# GENTIAN_NO_USAGE_STATISTICS=0 says yes. A run that says neither keeps what the
# Cluster claim records (spec.usageStatistics.enabled, which step 0 writes
# from the flag): the flag is typed once, and a later run of one step without
# it must not start sending reports from a cluster whose owner turned them
# off. A claim that records nothing is asked of the cluster: what its
# operator Application says stays, and step 0 writes an "off" found there
# into the claim. A cluster that has no operator Application yet has said
# nothing, and reports.
#
# The switch was called licenceReport before it had this name. A cluster
# whose owner turned it off then is still off: a rename must not be what
# starts sending from it.
# =============================================================================
gentian_usage_statistics_enabled() {
    case "${GENTIAN_NO_USAGE_STATISTICS:-}" in
        1) echo false; return 0 ;;
        0) echo true; return 0 ;;
    esac
    local have before recorded
    recorded="$(gentian_usage_statistics_recorded)"
    if [[ -n "${recorded}" ]]; then
        echo "${recorded}"
        return 0
    fi
    have="$(kubectl get application gentian-os -n "$(ns_kernel gitops)" \
        -o jsonpath='{.spec.sources[0].helm.valuesObject.usageStatistics.enabled}' 2>/dev/null || true)"
    before="$(kubectl get application gentian-os -n "$(ns_kernel gitops)" \
        -o jsonpath='{.spec.sources[0].helm.valuesObject.licenceReport.enabled}' 2>/dev/null || true)"
    if [[ "${have}" == "false" || ( -z "${have}" && "${before}" == "false" ) ]]; then
        echo false
    else
        echo true
    fi
}

# gentian_usage_statistics_recorded [claim file] — "true" or "false" where the
# Cluster claim says whether the cluster reports (spec.usageStatistics.enabled),
# nothing where it does not say. Without an argument, the claim of the
# cluster this run is for.
gentian_usage_statistics_recorded() {
    local claim="${1:-${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/cluster.yaml}" recorded
    recorded="$(yq_get '.spec.usageStatistics.enabled' "${claim}" 2>/dev/null || true)"
    case "${recorded}" in
        true|false) echo "${recorded}" ;;
    esac
    return 0
}

# =============================================================================
# gentian_extra_services_enabled [claim file] — "true" or "false": does this
# cluster get the store's extra services (the Operations Console and what
# comes with it, the App Store app, the Aluvian Center)?
#
# It does unless told not to: --no-extra-services (GENTIAN_NO_EXTRA_SERVICES=1)
# says no and --extra-services (0) says yes. A run that says neither keeps
# what the Cluster claim records (spec.catalogue.extraServices), and a claim
# that records nothing has them.
#
# A cluster without usage statistics (--no-usage-statistics, or turned off
# earlier) gets none of them whatever else is said: the store's services are
# for clusters that report.
# =============================================================================
gentian_extra_services_enabled() {
    local claim="${1:-}"
    if [[ "${GENTIAN_NO_USAGE_STATISTICS:-}" == "1" || "$(gentian_usage_statistics_enabled)" == "false" ]]; then
        echo false
        return 0
    fi
    _gentian_catalogue_switch "${GENTIAN_NO_EXTRA_SERVICES:-}" extraServices "${claim}"
}

# gentian_enterprise_services_enabled [claim file] — "true" or "false": does
# this cluster get the enterprise services among the extra services (the
# Operations Console and what comes with it, the monitoring chart)?
#
# Only with the extra services. Then it does unless told not to:
# --no-enterprise-services (GENTIAN_NO_ENTERPRISE_SERVICES=1) says no and
# --enterprise-services (0) says yes; a run that says neither keeps what the
# claim records (spec.catalogue.enterpriseServices), and a claim that records
# nothing has them. --lite says no on its first run.
gentian_enterprise_services_enabled() {
    local claim="${1:-}"
    if [[ "$(gentian_extra_services_enabled "${claim}")" != "true" ]]; then
        echo false
        return 0
    fi
    _gentian_catalogue_switch "${GENTIAN_NO_ENTERPRISE_SERVICES:-}" enterpriseServices "${claim}"
}

# _gentian_catalogue_switch <said> <key> [claim file] — "true" or "false" for
# a switch under spec.catalogue that is on unless said or recorded off: what
# the run said (1 off, 0 on), else what the claim records, else on.
_gentian_catalogue_switch() {
    local said="$1" key="$2" claim="${3:-}"
    case "${said}" in
        1) echo false; return 0 ;;
        0) echo true; return 0 ;;
    esac
    if [[ -n "${claim}" && -f "${claim}" ]] && grep -qE "^    ${key}: *false *(#.*)?\$" "${claim}"; then
        echo false
        return 0
    fi
    echo true
}

# =============================================================================
# gentian_cluster_derivation_salt — the salt this cluster's secrets were
# derived with, asked of the cluster.
#
# Every kernel credential is HMAC(MASTER_PASSWORD+DERIVATION_SALT, …), so the
# salt is not a preference an installer run may choose: once a cluster exists,
# it has exactly one, and a run that derives with any other computes passwords
# nothing on the cluster accepts.
#
# Read from the Secret create_crossplane_secrets writes, which is where the
# Cluster claim's masterPasswordSecretRef points. Deliberately not OpenBao:
# reading OpenBao needs a root token, and E-03 revokes the installer's at
# handover — which is precisely when a re-run most needs this answer.
#
# Prints nothing and returns 1 when the cluster has no salt yet (a first
# install), which is the one case where generating one is correct.
# =============================================================================
gentian_cluster_derivation_salt() {
    local salt
    salt="$(kubectl get secret gentian-os-master-password \
        -n "${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}" \
        -o jsonpath='{.data.salt}' 2>/dev/null | base64 -d 2>/dev/null || true)"
    [[ -n "${salt}" ]] || return 1
    printf '%s' "${salt}"
}

# =============================================================================
# load_status_context — the configuration a read-only pass needs, and no more.
#
# --status skips prepare_run, because prepare_run prompts, writes ~/.gentian and
# scaffolds a deployments tree. But every check() that resolves a stage-scoped
# name, a claim name or a cluster id reads that same configuration, so without
# it they answer against defaults: A-03 asks for gentian-infra-dev on a prod
# cluster, C-02 compares against an empty cluster id, B-08 cannot name the claim
# to look up. Each then reports missing on a cluster where the thing is present,
# which is worse than not reporting at all — it is a wrong answer that looks
# like a right one.
#
# Loads files and derives names. Prompts for nothing, writes nothing.
# =============================================================================
load_status_context() {
    load_operator_config
    load_deployments_cluster_settings

    # Same derivation as prompt_app_repos, without the prompting: ENV is the
    # stage, and a dozen namespace and hostname lookups are built from it.
    ENV="${ENV:-${GENTIAN_DEPLOYMENTS_STAGE:-dev}}"
    export ENV
}

# =============================================================================
# gentian_cluster_claim_name — the Cluster claim's metadata.name for THIS cluster
#
# The name used to be the literal "dev-cluster" everywhere: the scaffolder wrote
# it, and the installer looked the object up by that same literal, in both
# directions. That
# is plainly wrong on any cluster that is not the original dev one — a prod
# cluster ends up owning a claim called "dev-cluster" — but it also cannot simply
# be recomputed, because clusters provisioned under the old name have a live
# XCluster called dev-cluster. Recomputing would make install/uninstall look for
# an object that does not exist and silently orphan the real one.
#
# So read it from the claim the scaffolder wrote: new clusters get
# <cluster>-<stage>, existing ones keep whatever their checked-in claim says.
# =============================================================================
gentian_claim_name() {
    local claim_file="$1" fallback="$2"
    local path="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/${claim_file}.yaml"
    local name=""
    name=$(yq_get '.metadata.name' "${path}" 2>/dev/null || true)
    if [[ -n "${name}" ]]; then
        echo "${name}"
        return 0
    fi
    # Fall back to the historical literal: a missing or unreadable claim then
    # behaves exactly as before rather than targeting some other object.
    echo "${fallback}"
}

gentian_cluster_claim_name()  { gentian_claim_name cluster    dev-cluster;    }

# =============================================================================
# resolve_gentian_os_branch — the git ref every in-cluster Application tracks
# back to this repo.
#
# Exports GENTIAN_OS_BRANCH, which B-01 passes to the bootstrap chart as
# gentianOsBranch. install.env may state it, and has to for a release tag.
#
# Where it is unset, the checkout's own branch answers (gentian_os_ref) — an
# observation, not a guess, and it cannot disagree with the code doing the
# installing.
#
# What this refuses to do is guess. A detached checkout — which is what `git
# checkout v0.4.0` gives you — returns the literal "HEAD" from rev-parse, and
# this used to answer "develop" for it. That is the worst possible answer to the
# one case where being wrong is expensive: an operator pinning a release gets a
# cluster tracking the tip of the development branch, with every Application
# healthy and pointing somewhere they did not choose. Refusing is better, and it
# is the only case where the ref cannot be observed — LOCALLY.
#
# It is not the only case where the ref cannot be RESOLVED, and that gap is what
# _verify_gentian_os_ref_exists below closes. A ref only has to be spellable to
# get this far; it has to actually EXIST on GENTIAN_OS_REPO for a single
# Application to sync. `GENTIAN_OS_BRANCH=devleop` against a remote whose branch
# is `develop` is two transposed characters, and it installs a whole cluster:
# every bootstrap Application sits SYNC=Unknown, HEALTH=Healthy — healthy because
# it owns nothing yet, not because anything worked — until B-01 times out after
# 300s on a StatefulSet that is never going to appear. ArgoCD's own error names
# the repo and not the ref ("failed to get git client for repo ..."), so the
# search starts at credentials and network and reaches the typo last.
#
# An unpublished local branch reads from rev-parse exactly like a real one and
# fails identically, so both paths are checked, not just the typo-able one.
# =============================================================================
# gentian_os_ref — the gentian-os ref this run installs, read without the
# network: GENTIAN_OS_BRANCH, else the branch of the checkout the installer is
# run from, else nothing (a detached checkout, or no .git).
#
# The one place that default lives. The Repository claim step 0 writes, the
# bootstrap chart B-01 renders and the catalog a new claim names each had
# their own -- main, develop and the checkout's branch -- so a run with
# GENTIAN_OS_BRANCH unset could describe three different refs.
gentian_os_ref() {
    local ref
    # The claim first: spec.release is where a cluster's release is declared
    # once it exists (docs/concepts/versioning.md §2), and the installer
    # renders what the claim says. install.env names the ref of the first
    # install, which the scaffold writes into the claim.
    ref="$(claim_release_ref || true)"
    [[ -n "${ref}" ]] || ref="${GENTIAN_OS_BRANCH:-}"
    if [[ -z "${ref}" ]]; then
        ref="$(git -C "${SCRIPT_DIR:-.}" rev-parse --abbrev-ref HEAD 2>/dev/null || true)"
        [[ "${ref}" != "HEAD" ]] || ref=""
    fi
    gentian_release_of_ref "${ref}"
}

# gentian_release_of_ref <ref> -- <ref>, with the release branch read as the
# newest release.
#
# main holds releases and nothing else, so it is no branch a cluster follows
# build by build: a cluster installed from it runs a release, and which one
# is what its claim then declares (spec.release.version). Whoever installs
# says "main" and never has to look a version number up; the newest is read
# from the release index of this checkout, which is the release these files
# are. Where the index names none, the ref stays as it is.
GENTIAN_OS_RELEASE_BRANCH="main"
gentian_release_of_ref() {
    local ref="$1" newest
    if [[ "${ref}" == "${GENTIAN_OS_RELEASE_BRANCH}" ]]; then
        newest="$(gentian_newest_release)"
        [[ -z "${newest}" ]] || ref="${newest}"
    fi
    printf '%s\n' "${ref}"
}

# gentian_newest_release -- the highest version the release index of this
# checkout lists (docs/releases/index.yaml), or nothing.
gentian_newest_release() {
    sed -nE 's/^  - version: (v[0-9]+\.[0-9]+\.[0-9]+)[[:space:]]*$/\1/p' \
        "${SCRIPT_DIR:-.}/docs/releases/index.yaml" 2>/dev/null | sort -V | tail -n 1
}

# cluster_claim_path -- this cluster's Cluster claim in the deployments
# checkout, whether or not it exists yet.
cluster_claim_path() {
    printf '%s/clusters/%s/kernel/claims/cluster.yaml\n' \
        "${GENTIAN_DEPLOYMENTS_PATH:-${HOME}/.gentian/gentian-deployments}" \
        "${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-default-cluster}"
}

# claim_release_ref -- the ref the Cluster claim's spec.release names: its
# version (a tag) or its track (a branch). Nothing when the claim does not
# exist or names no release. Read with yq where there is one, else with awk
# over the two-space indented block, which is the shape the scaffold and the
# director write.
claim_release_ref() {
    local claim out
    claim="$(cluster_claim_path)"
    [[ -f "${claim}" ]] || return 1
    if out="$(yq_get '.spec.release.version // .spec.release.track' "${claim}" 2>/dev/null)" && [[ -n "${out}" ]]; then
        printf '%s\n' "${out}"
        return 0
    fi
    out="$(awk '
        /^  release:[[:space:]]*$/ { inblock = 1; next }
        inblock && /^  [^ #]/ { inblock = 0 }
        inblock && /^    (version|track):/ {
            sub(/^    (version|track):[[:space:]]*/, ""); sub(/[[:space:]]*#.*$/, ""); gsub(/["'"'"']/, "")
            if ($0 != "") { print; exit }
        }' "${claim}")"
    [[ -n "${out}" ]] || return 1
    printf '%s\n' "${out}"
}

# The gentian-ui branch written to the gentian-ui Repository claim when
# install.env names none: main. Which of its charts a cluster installs is not
# a branch's to say: a release's are the release's, and a cluster that
# follows a branch takes the newest build (scripts/steps/D-03-portal-login.sh).
GENTIAN_UI_DEFAULT_BRANCH="main"
gentian_ui_branch()        { printf '%s\n' "${GENTIAN_UI_BRANCH:-${GENTIAN_UI_DEFAULT_BRANCH}}"; }

resolve_gentian_os_branch() {
    local branch declared
    declared="$(gentian_release_of_ref "$(claim_release_ref || true)")"
    # install.env may go on saying main beside a claim that names a version:
    # main says "a release", and the claim says which.
    if [[ "${GENTIAN_OS_BRANCH:-}" == "${GENTIAN_OS_RELEASE_BRANCH}" && "${declared}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+ ]]; then
        :
    elif [[ -n "${declared}" && -n "${GENTIAN_OS_BRANCH:-}" && "${declared}" != "${GENTIAN_OS_BRANCH}" ]]; then
        error "install.env names GENTIAN_OS_BRANCH=${GENTIAN_OS_BRANCH}, and the Cluster claim's"
        error "  spec.release names ${declared}. The claim is where the cluster's release is"
        error "  declared, and this run renders what it says. To move the cluster:"
        error "    kubectl gentian release set vX.Y.Z    (or: release track <branch>)"
        error "  then remove GENTIAN_OS_BRANCH from install.env, or set it to ${declared}."
        return 1
    fi
    if [[ -n "${declared}" ]]; then
        branch="${declared}"
    elif [[ -n "${GENTIAN_OS_BRANCH:-}" ]]; then
        branch="$(gentian_release_of_ref "${GENTIAN_OS_BRANCH}")"
    else
        branch="$(gentian_os_ref)"
        if [[ -z "${branch}" ]]; then
            error "GENTIAN_OS_BRANCH is not set and this checkout has no branch to read."
            error "  Every in-cluster Application tracks this ref, so it decides which"
            error "  gentian-os a cluster runs. It cannot be inferred from a detached"
            error "  checkout or a missing .git, and guessing it wrong is a cluster"
            error "  following a ref nobody chose."
            error ""
            error "  Set it in install.env:"
            error "    GENTIAN_OS_BRANCH=v0.4.0   pin this cluster to a release"
            error "    GENTIAN_OS_BRANCH=develop  track the development line"
            return 1
        fi
    fi

    # Verified once per install run, not once per call: apply_bootstrap_application
    # alone calls this once per template — ten-odd times — and a network round
    # trip on each would add up for an answer that cannot have changed since the
    # last one. Keyed on the value, not a bare flag, so a branch that somehow
    # changes mid-run is re-checked rather than trusted from a stale cache.
    if [[ "${_GENTIAN_OS_BRANCH_VERIFIED:-}" != "${branch}" ]]; then
        _verify_gentian_os_ref_exists "${branch}" || return 1
        _GENTIAN_OS_BRANCH_VERIFIED="${branch}"
    fi
    export GENTIAN_OS_BRANCH="${branch}"
}

# _verify_gentian_os_ref_exists <ref> — confirms the ref this cluster is about
# to track exists on GENTIAN_OS_REPO, not just in this checkout.
#
# Branches and tags in one call, since GENTIAN_OS_BRANCH is documented to hold
# either. ls-remote's exit status is what makes this safe to gate an install on:
#
#   0   the ref is there
#   2   the remote answered and does not have it — the only status that refuses
#   *   the remote could not be asked at all
#
# The third case does NOT fail the install. Since GENTIAN_OS_REPO may be a
# private mirror (12a), an unreachable or unauthenticated remote is a statement
# about this shell's credentials, not about the ref, and blocking on it would
# break exactly the air-gapped installs the mirror exists to serve. It warns,
# because a check that cannot run must say so rather than pass quietly.
#
# GIT_TERMINAL_PROMPT=0 for the same reason: against a private mirror git would
# otherwise stop and ask for a username, and an installer that hangs on a
# hidden prompt is worse than one that fails. The low-speed knobs bound a
# stalled connection without a timeout(1) dependency — the tool's own flags,
# same rule scripts/lib/validators.sh follows.
_verify_gentian_os_ref_exists() {
    local ref="$1"
    local repo="${GENTIAN_OS_REPO:-https://github.com/gentian-org/gentian-os}"
    local rc=0
    GIT_TERMINAL_PROMPT=0 \
    GIT_HTTP_LOW_SPEED_LIMIT=1000 GIT_HTTP_LOW_SPEED_TIME="${GENTIAN_VALIDATE_TIMEOUT:-15}" \
        git ls-remote --exit-code --heads --tags "${repo}" \
            "refs/heads/${ref}" "refs/tags/${ref}" >/dev/null 2>&1 || rc=$?

    case "${rc}" in
        0) return 0 ;;
        2) ;;
        *)
            warn "Could not reach ${repo} to confirm GENTIAN_OS_BRANCH=${ref} exists."
            warn "  Continuing: a private or air-gapped mirror that this shell cannot"
            warn "  read says nothing about whether the ref is there. If every Argo CD"
            warn "  Application later sits SYNC=Unknown, check this ref first."
            return 0
            ;;
    esac

    error "GENTIAN_OS_BRANCH=${ref} does not exist on ${repo}."
    error "  Every in-cluster Application tracks this ref. Applying them against a"
    error "  ref the remote does not have produces Applications that never sync —"
    error "  SYNC=Unknown with HEALTH=Healthy, healthy only because they own"
    error "  nothing — and the first symptom is a step timing out much later."
    error ""
    if [[ -z "${GENTIAN_OS_BRANCH:-}" ]]; then
        error "  This is the branch of the checkout you are installing FROM, taken"
        error "  because install.env sets no GENTIAN_OS_BRANCH. It exists here and"
        error "  not on the remote, so push it, or name a published ref instead."
    else
        error "  This came from install.env. Check it against the list below — a"
        error "  transposition (devleop for develop) reads correctly right up until"
        error "  nothing syncs."
    fi

    # The list is the point: a typo is obvious next to the real name, and
    # invisible on its own. Failure here is not fatal — the refusal above
    # already stands on ls-remote's own verdict.
    local available
    available="$(GIT_TERMINAL_PROMPT=0 git ls-remote --heads --tags "${repo}" 2>/dev/null \
        | sed -e 's#.*refs/heads/#  #' -e 's#.*refs/tags/#  #' -e '/\^{}$/d' \
        | sort -u | head -25)"
    if [[ -n "${available}" ]]; then
        error ""
        error "  Refs on ${repo}:"
        while IFS= read -r line; do error "  ${line}"; done <<<"${available}"
    fi
    return 1
}

# =============================================================================
# resolve_gentian_os_image_tag — the operator image that goes with the ref this
# cluster tracks.
#
# GENTIAN_OS_BRANCH says which ref every in-cluster Application follows. This
# says which image runs alongside it, and the two used to be unrelated: the tag
# defaulted to the literal "develop" whatever the branch was. A cluster pinned
# to a release tag was helm-installed with develop code and left for
# argocd-image-updater to correct — except that on a release pin the updater
# never corrects it. allow-tags matches no candidate for a release tag, which is
# deliberate ("the pinned image is left alone"), so the pin ran develop for the
# life of the cluster while every Application reported the release it tracked.
#
# The mapping is CI's own, from .github/workflows/ci.yaml:
#   v1.2.3        → 1.2.3    type=semver publishes the version, not the tag name
#   main/develop  → same     type=ref,event=branch — the moving branch tag
#   feat/xyz      → none     a feature branch builds the image and pushes nothing
#
# Exported, not printed, because two callers need the same answer: the preflight
# asks ghcr.io whether the tag exists, and the helm install pulls it. Validating
# a different tag than the install pulls is a check that passes for the wrong
# image — which is what the shared "develop" default was doing.
#
# WHY A BRANCH RESOLVES TO A COMMIT AND NOT TO THE BRANCH TAG
# ------------------------------------------------------------
# CI publishes both `<branch>` and `<branch>-<sha>`, and the branch tag moves.
# A Deployment that names it never rolls on its own — the tag string does not
# change, so nothing reconciles — and a pod that restarts for an unrelated
# reason silently picks up whatever the tag meant at that second. That is not
# hypothetical: the director spent an afternoon serving a binary from before
# the branch, because it restarted while CI was still building, and nothing
# anywhere said so.
#
# So a branch resolves to the image of THIS CHECKOUT'S COMMIT. It is the right
# answer for a second reason: B-01 renders the bootstrap manifests from this
# checkout, so pinning the image built from the same commit makes the manifests
# and the binary one thing rather than two that agree by habit. A commit CI has
# not published yet resolves to nothing, and validate_image_tag says so before
# anything is deployed — which is the failure we want, and the opposite of
# running an older build without noticing.
#
# Nothing rolls the cluster forward on its own any more. That is a real loss
# and a deliberate one: nothing ever did here either, because the image-updater
# annotations the bootstrap chart wrote were read by nobody (the deployed
# updater is v1.x, which acts on `ImageUpdater` CRs and reads an Application's
# annotations only when a CR points it at them). A run of the installer from a
# newer checkout advances the pin: B-01's check compares it with this
# checkout's build (_v5_os_build_pinned). `./install.sh --only B-01` is that
# and nothing else.
# =============================================================================
# gentian_os_build_images — the images CI builds from one gentian-os commit
# (.github/workflows/ci.yaml: the docker job's gentian-os, the images job's
# matrix), one per line. A run pins the operator chart's and storage-tools to
# the operator's tag; keycloak-event-listener and mail-policy are named by the
# hash of their sources (scripts/tools/listener-tag.sh, mail-policy-tag.sh).
# They are published by
# separate jobs, so one can be missing while the operator's exists.
# scripts/tests/test-build-images.sh keeps the list in step with both.
gentian_os_build_images() {
    printf '%s\n' gentian-os keycloak-event-listener mail-policy storage-tools
}

# check_build_images VALUES_FILE TAG... — every image of gentian_os_build_images
# exists at every TAG given (empty ones and repeats skipped); each missing one is
# named. Returns 1 when any is missing.
#
# CI publishes them in separate jobs, so the operator's can exist while another
# does not. A run that checked the operator's alone moved Keycloak to a listener
# image that was never published, and nobody could sign in.
check_build_images() {
    local values="$1" t want img seen=" " asked=" " rc=0 listener policy
    shift
    # The listener is named by its sources, not by the operator's tag: one
    # tag for every TAG given, asked for once.
    listener="$(bash "${SCRIPT_DIR}/scripts/tools/listener-tag.sh" "${SCRIPT_DIR}")" || {
        error "  Could not work out the Keycloak event listener's tag from ${SCRIPT_DIR}."
        return 1
    }
    # So is the mail policy image.
    policy="$(bash "${SCRIPT_DIR}/scripts/tools/mail-policy-tag.sh" "${SCRIPT_DIR}")" || {
        error "  Could not work out the mail policy image's tag from ${SCRIPT_DIR}."
        return 1
    }
    for t in "$@"; do
        [[ -n "${t}" && "${seen}" != *" ${t} "* ]] || continue
        seen+="${t} "
        while IFS= read -r img; do
            want="${t}"
            [[ "${img}" == "keycloak-event-listener" ]] && want="${listener}"
            [[ "${img}" == "mail-policy" ]] && want="${policy}"
            [[ "${asked}" != *" ${img}:${want} "* ]] || continue
            asked+="${img}:${want} "
            if validate_image_tag "ghcr.io/gentian-org/${img}" "${want}"; then
                if [[ "${img}" == "gentian-os" ]]; then
                    success "Operator image ghcr.io/gentian-org/${img}:${want} exists"
                else
                    success "Image ghcr.io/gentian-org/${img}:${want} exists"
                fi
            else
                error "  ghcr.io/gentian-org/${img}:${want} does not exist."
                if [[ "${img}" == "gentian-os" ]]; then
                    error "  Set image.tag in ${values}, or GENTIAN_OS_IMAGE_TAG, to a tag that does."
                else
                    error "  CI builds it beside the operator's image from the same commit. Wait until"
                    error "  that CI run is green, or re-run its failed job, before installing this tag."
                fi
                rc=1
            fi
        done < <(gentian_os_build_images)
    done
    return "${rc}"
}

# gentian_os_image_tag_moves TAG — true when TAG is not one CI publishes once
# and never again: a release version (1.2.3) or <branch>-<short-sha>.
gentian_os_image_tag_moves() {
    case "$1" in
        *-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]*|[0-9]*.[0-9]*.[0-9]*) return 1 ;;
    esac
    return 0
}

# gentian_os_checkout_release — the release this checkout is at (vX.Y.Z), when
# its commit is exactly a release's tag; nothing otherwise.
gentian_os_checkout_release() {
    git -C "${SCRIPT_DIR}" describe --exact-match --tags --match 'v[0-9]*.[0-9]*.[0-9]*' HEAD 2>/dev/null
}

# gentian_os_off_track_hint <branch> — why <branch>-<sha> of this checkout does
# not exist, and the two ways on, when the cluster follows <branch> and the
# installer is run from somewhere else. CI publishes <branch>-<sha> for the
# commits of <branch> alone: a release's commit is published as its version.
gentian_os_off_track_hint() {
    local branch="$1" release sha
    release="$(gentian_os_checkout_release || true)"
    sha="$(git -C "${SCRIPT_DIR}" rev-parse --short=7 HEAD 2>/dev/null || true)"
    if [[ -n "${release}" ]]; then
        error "  This checkout is the release ${release}, and the cluster follows ${branch}:"
        error "  CI publishes a release's commit as ${release#v}, never as ${branch}-${sha}."
        error "  Either run the installer from a checkout of ${branch}, or move the cluster"
        error "  to the release first:"
        error "    kubectl gentian release set ${release}"
    else
        error "  The cluster follows ${branch}, and CI publishes ${branch}-<sha> for the commits"
        error "  of ${branch} alone. Run the installer from a commit of ${branch} whose CI run"
        error "  is green, or move the cluster: kubectl gentian release set vX.Y.Z"
    fi
}

resolve_gentian_os_image_tag() {
    # The ref first, whether or not the tag is given: every Application
    # follows it either way. With GENTIAN_OS_IMAGE_TAG set this returned
    # before the ref was settled, and B-01 then rendered its own default.
    resolve_gentian_os_branch
    if [[ -n "${GENTIAN_OS_IMAGE_TAG:-}" ]]; then
        export GENTIAN_OS_IMAGE_TAG
        if gentian_os_image_tag_moves "${GENTIAN_OS_IMAGE_TAG}"; then
            warn "GENTIAN_OS_IMAGE_TAG=${GENTIAN_OS_IMAGE_TAG} names a tag that moves."
            warn "  A Deployment on a moving tag never rolls by itself, and a pod that"
            warn "  restarts picks up whatever the tag means then. Unset it to pin the"
            warn "  image built from this checkout's commit."
        fi
        return 0
    fi
    case "${GENTIAN_OS_BRANCH}" in
        v[0-9]*.[0-9]*.[0-9]*)
            export GENTIAN_OS_IMAGE_TAG="${GENTIAN_OS_BRANCH#v}"
            ;;
        */*)
            # Nothing was published for this ref, so there is no right answer —
            # only a said-out-loud wrong one. develop is the tag certain to
            # exist, and it is what this resolved to before; the difference is
            # that the cluster no longer runs it silently.
            warn "CI publishes no image for ${GENTIAN_OS_BRANCH} — the operator will run develop."
            warn "  Set GENTIAN_OS_IMAGE_TAG in install.env to choose another, or track a"
            warn "  branch CI publishes from (main, develop)."
            export GENTIAN_OS_IMAGE_TAG="develop"
            ;;
        *)
            # A branch CI publishes from: the image of this checkout's commit.
            # A branch it does not publish from resolves to a tag that does not
            # exist, and validate_image_tag answers that with a 404 before
            # anything is deployed, which is the whole reason that check exists.
            local _sha
            _sha="$(git -C "${SCRIPT_DIR}" rev-parse --short=7 HEAD 2>/dev/null || true)"
            if [[ -n "${_sha}" ]]; then
                export GENTIAN_OS_IMAGE_TAG="${GENTIAN_OS_BRANCH}-${_sha}"
            else
                # No checkout to read a commit from — an install from a tarball.
                # The branch tag is all there is, and it moves.
                warn "This is not a git checkout, so the operator image is the branch tag ${GENTIAN_OS_BRANCH}, which moves."
                export GENTIAN_OS_IMAGE_TAG="${GENTIAN_OS_BRANCH}"
            fi
            ;;
    esac
}

# =============================================================================
# gentian_os_revision — the git revision every Application on the gentian-os
# repository follows: the commit of this checkout, which is the commit the
# operator image is built from (resolve_gentian_os_image_tag). A release tag
# is the tag. Without a checkout to read, the ref.
#
# Not the branch: an Application that follows a branch takes every commit
# merged after this checkout at once, beside a binary from before them. A
# release that removed a step and the vault rights it used left the old
# migrator running against the new rights, refused, until the install failed.
# A run of the installer from a newer checkout moves the revision with the
# image.
# =============================================================================
gentian_os_revision() {
    local ref sha
    ref="$(gentian_os_ref)"
    case "${ref}" in
        v[0-9]*.[0-9]*.[0-9]*) printf '%s\n' "${ref}"; return 0 ;;
    esac
    sha="$(git -C "${SCRIPT_DIR:-.}" rev-parse HEAD 2>/dev/null || true)"
    printf '%s\n' "${sha:-${ref}}"
}

# =============================================================================
# resolve_kernel_domain_from_claim — an already-bootstrapped cluster's
# KERNEL_DOMAIN lives solely in its Crossplane Cluster claim
# (gentian-deployments/clusters/<cluster>/kernel/claims/cluster.yaml), not in
# cluster-settings.env. Read it from there. No-op (KERNEL_DOMAIN stays unset)
# for a brand-new cluster that has no claim file yet — install.sh's
# prompt_kernel_domain/scaffold_cluster_deployment handle that case.
# =============================================================================
resolve_kernel_domain_from_claim() {
    # Both defaulted, because this runs under `set -u` and is documented to be
    # a no-op when there is no claim to read. Dereferenced bare, an unset
    # cluster id aborted the whole run with "GENTIAN_DEPLOYMENTS_CLUSTER_ID:
    # unbound variable" — which is what --validate did outside a configured
    # checkout, the one place the no-op was most obviously the intent.
    local claim_file="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/cluster.yaml"

    local domain
    if [[ -n "${KERNEL_DOMAIN:-}" ]]; then
        # Already answered — by install.env, or by the prompt on a first run.
        #
        # Legitimate before the claim exists, which is the whole reason the
        # variable is accepted at all. After it exists, an install.env value
        # silently decides the cluster's domain while the claim says otherwise,
        # and the domain is the last value in the system worth resolving
        # quietly: every hostname, certificate and OIDC redirect follows it.
        #
        # Not fatal, for the same reason the cluster-property loop is not: an
        # operator who wrote it there meant something. Said out loud, though.
        if domain=$(yq_get '.spec.kernelDomain' "${claim_file}") &&
           [[ -n "${domain}" && "${domain}" != "${KERNEL_DOMAIN}" ]]; then
            warn "KERNEL_DOMAIN=${KERNEL_DOMAIN} overrides the claim, which says ${domain}."
            warn "  ${claim_file} is where the domain is authored; unset it in"
            warn "  install.env unless you mean to install a different cluster."
        fi
        return 0
    fi

    if domain=$(yq_get '.spec.kernelDomain' "${claim_file}"); then
        export KERNEL_DOMAIN="${domain}"
        info "KERNEL_DOMAIN=${KERNEL_DOMAIN} (read from ${claim_file})"
    fi
}


# =============================================================================
# 1b. Pre-warm cluster (distro-agnostic PLEG/CRI-race mitigation)
# =============================================================================
# On a freshly-bootstrapped cluster, the very first workload pod often races
# against kubelet's Pod Lifecycle Event Generator (PLEG) and containerd's
# event-subscription init. Symptom: pod stuck in ContainerCreating with no IP
# even though containerd has the sandbox RUNNING and CNI assigned an address.
# This is well-known across containerd-based distros (kind, k3d, microk8s,
# kubeadm) and is what install.sh's auto-recovery was designed to clean up
# after the fact.
#
# Pre-warming with a throwaway pod forces one full successful pod-create cycle
# through kubelet+containerd+CNI BEFORE any real workload is deployed. By the
# time cert-manager / ESO / ArgoCD pods land, the kubelet<->containerd event
# pipe is fully wired and the race is gone.
#
# This is the same trick kind/k3d use internally and is purely kubectl-based,
# so it works on any conformant cluster.
prewarm_cluster() {
    if [[ "${SKIP_PREWARM:-0}" == "1" ]]; then
        warn "Pre-warm disabled via SKIP_PREWARM=1; skipping."
        return
    fi

    banner "Pre-warming cluster (PLEG/CRI race mitigation)"

    # We pre-warm TWO things, in order, because they are independent races:
    #
    #   (a) volumeless pod  → exercises kubelet ↔ containerd ↔ CNI event pipe
    #                         (fixes the classic PLEG/CRI race that kind/k3d
    #                         work around the same way).
    #   (b) pod + hostpath PVC → exercises kubelet's volume_manager + the
    #                         microk8s.io/hostpath provisioner. On microk8s
    #                         specifically, the FIRST pod to bind a hostpath
    #                         PVC after a fresh cluster / kubelite restart
    #                         frequently wedges in ContainerCreating with
    #                         the container `Started` but PodReadyToStart-
    #                         Containers stuck False (kubelet status-sync
    #                         hang on first volume attach). Burning that
    #                         race on a throwaway pod here means
    #                         openbao-transit-0 (the first real PVC
    #                         consumer) lands cleanly.
    #
    # Both pre-warm pods get auto-recovery if they wedge, so worst case we
    # spend ~60s on cleanup at install time instead of 240s of
    # ContainerCreating later.

    local stamp pod_no_vol pod_pvc pvc_name
    stamp="$(date +%s)"
    pod_no_vol="prewarm-${stamp}"
    pod_pvc="prewarm-pvc-${stamp}"
    pvc_name="prewarm-pvc-${stamp}"

    # ── (a) volumeless pre-warm ─────────────────────────────────────────────
    info "Applying throwaway pod kube-system/${pod_no_vol}..."
    kubectl apply -f - <<EOF >/dev/null
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_no_vol}
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: gentian-install
    app.kubernetes.io/component: prewarm
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: prewarm
      image: busybox:1.36
      imagePullPolicy: IfNotPresent
      command: ["sh","-c","exit 0"]
      resources:
        requests: {cpu: "10m", memory: "8Mi"}
        limits:   {cpu: "50m", memory: "32Mi"}
EOF
    _wait_prewarm_pod "${pod_no_vol}" 180 "volumeless"

    # ── (b) PVC-backed pre-warm ─────────────────────────────────────────────
    # The volume_manager race we're mitigating is specific to node-local
    # provisioners (microk8s.io/hostpath, rancher.io/local-path, etc.):
    # the FIRST pod to bind one of these PVCs on a freshly-started kubelet
    # wedges in ContainerCreating because kubelet's volume_manager lags
    # the CRI sandbox. Network provisioners like nfs.csi.k8s.io do NOT
    # exhibit this — they use a separate attach/mount path. So we do NOT
    # prewarm the *default* SC; we prewarm every hostpath/local-path SC
    # we can find (typically just one, microk8s-hostpath). On clusters
    # that have no such SC (pure NFS / cloud CSI), we skip silently.
    local racy_scs sc
    racy_scs=$(kubectl get sc -o jsonpath='{range .items[*]}{.metadata.name}{"="}{.provisioner}{"\n"}{end}' 2>/dev/null \
        | awk -F= 'tolower($2) ~ /hostpath|local-path/ {print $1}')
    if [[ -z "${racy_scs}" ]]; then
        info "No hostpath/local-path StorageClass detected; skipping PVC pre-warm."
    else
        local idx=0
        while IFS= read -r sc; do
            [[ -z "${sc}" ]] && continue
            idx=$((idx + 1))
            local pod_n="${pod_pvc}-${idx}"
            local pvc_n="${pvc_name}-${idx}"
            info "Applying throwaway PVC + pod kube-system/${pod_n} (sc=${sc})..."
            kubectl apply -f - <<EOF >/dev/null
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: ${pvc_n}
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: gentian-install
    app.kubernetes.io/component: prewarm
spec:
  storageClassName: ${sc}
  accessModes: ["ReadWriteOnce"]
  resources:
    requests:
      storage: 16Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: ${pod_n}
  namespace: kube-system
  labels:
    app.kubernetes.io/managed-by: gentian-install
    app.kubernetes.io/component: prewarm
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: prewarm
      image: busybox:1.36
      imagePullPolicy: IfNotPresent
      command: ["sh","-c","echo ok > /data/ok && exit 0"]
      volumeMounts:
        - name: data
          mountPath: /data
      resources:
        requests: {cpu: "10m", memory: "8Mi"}
        limits:   {cpu: "50m", memory: "32Mi"}
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: ${pvc_n}
EOF
            _wait_prewarm_pod "${pod_n}" 240 "PVC-backed (${sc})"
            kubectl delete pvc -n kube-system "${pvc_n}" --grace-period=1 --wait=false >/dev/null 2>&1 || true
        done <<<"${racy_scs}"
    fi
}

# Helper for prewarm_cluster: wait for ${1} pod in kube-system to reach a
# terminal phase (Succeeded/Failed). Auto-recovers via cri_cleanup +
# kubelite_restart if it wedges in ContainerCreating with no IP. Always
# best-effort: caller continues regardless.
_wait_prewarm_pod() {
    local pod="$1" timeout="${2:-180}" label="${3:-prewarm}"
    info "Waiting for ${label} pre-warm pod to reach a terminal phase (up to ${timeout}s)..."
    local deadline=$((SECONDS + timeout))
    local phase="" stuck_for=0 last_phase="" recovery_done=0
    while (( SECONDS < deadline )); do
        phase=$(kubectl get pod -n kube-system "${pod}" -o jsonpath='{.status.phase}' 2>/dev/null || true)
        case "${phase}" in
            Succeeded) success "${label} pre-warm pod completed."; break ;;
            Failed)    warn "${label} pre-warm pod failed (phase=Failed); continuing anyway."; break ;;
        esac
        # Track ContainerCreating wedge identical to wait_for_running_pod.
        local pod_ip
        pod_ip=$(kubectl get pod -n kube-system "${pod}" -o jsonpath='{.status.podIP}' 2>/dev/null || true)
        if [[ "${phase}" == "Pending" && -z "${pod_ip}" ]]; then
            if [[ "${phase}" == "${last_phase}" ]]; then
                stuck_for=$(( stuck_for + 3 ))
            else
                stuck_for=0
            fi
        else
            stuck_for=0
        fi
        last_phase="${phase}"
        if (( stuck_for >= 90 && recovery_done == 0 )); then
            warn "${label} pre-warm pod wedged in ContainerCreating with no IP after ${stuck_for}s — running recovery."
            kubectl delete pod -n kube-system "${pod}" --grace-period=0 --force >/dev/null 2>&1 || true
            cri_cleanup
            kubelite_restart
            recovery_done=1
            stuck_for=0
            # Re-apply the same pod so the wait loop has something to poll.
            # The owning controller (none — bare Pod) won't recreate it.
            # We bail out instead and rely on the next prewarm step / real
            # workload, which now lands on a freshly-restarted kubelite.
            warn "${label} pre-warm pod recovery issued; not re-creating bare pod. Continuing."
            return 0
        fi
        sleep 3
    done
    if [[ "${phase}" != "Succeeded" && "${phase}" != "Failed" ]]; then
        warn "${label} pre-warm pod did not finish within ${timeout}s (last phase: ${phase:-unknown})."
        kubectl describe pod -n kube-system "${pod}" 2>/dev/null | tail -20 || true
    fi
    kubectl delete pod -n kube-system "${pod}" --grace-period=1 --wait=false >/dev/null 2>&1 || true
}

save_install_state() {
    [[ "${INSTALL_STATE_FILE}" == "/dev/null" ]] && return 0
    # A file in the installer's own checkout is still a file this run wrote.
    gentian_read_only && return 0
    local tmp
    local val
    tmp="$(mktemp)"
    {
        echo "# Auto-generated by install.sh — installer-local state only."
        echo "# Cluster runtime settings: gentian-deployments/clusters/<cluster>/kernel/claims/cluster.yaml"
        echo "# Delete this file to reset installer-local caches."
        val="${GENTIAN_MANAGED_CERT_MANAGER:-}"
        [[ -n "$val" ]] && printf 'export GENTIAN_MANAGED_CERT_MANAGER=%q\n' "$val"
        val="${INSTALL_START_EPOCH:-}"
        [[ -n "$val" ]] && printf 'export INSTALL_START_EPOCH=%q\n' "$val"
    } >"$tmp"
    install -m 0644 "$tmp" "${INSTALL_STATE_FILE}"
    rm -f "$tmp"
    info "Saved installer state to ${INSTALL_STATE_FILE}."
}

# ghcr_tags <repository> <variable> -- the tags of a repository on ghcr.io
# (owner/path/name), one a line, into the variable, read anonymously the way
# a cluster pulls, following the registry's pages. Returns 1 with the reason
# in GHCR_TAGS_ERROR when the registry does not answer.
GHCR_TAGS_ERROR=""
# shellcheck disable=SC2034 # GHCR_TAGS_ERROR is read by the callers
ghcr_tags() {
    # Locals named so no caller's variable is hidden from printf -v below.
    local _ghcr_repo="$1" _ghcr_out="$2" _ghcr_token _ghcr_url _ghcr_headers _ghcr_body _ghcr_tags="" _ghcr_pages=0
    GHCR_TAGS_ERROR=""
    _ghcr_token="$(curl_retry -sf --max-time 20 "https://ghcr.io/token?scope=repository:${_ghcr_repo}:pull&service=ghcr.io" | jq -r '.token // empty')"
    if [[ -z "${_ghcr_token}" ]]; then
        GHCR_TAGS_ERROR="could not get a pull token for ${_ghcr_repo} from ghcr.io"
        return 1
    fi
    _ghcr_headers="$(mktemp)"
    _ghcr_url="https://ghcr.io/v2/${_ghcr_repo}/tags/list?n=1000"
    while [[ -n "${_ghcr_url}" ]]; do
        _ghcr_pages=$((_ghcr_pages + 1))
        if (( _ghcr_pages > 200 )); then
            rm -f "${_ghcr_headers}"
            GHCR_TAGS_ERROR="${_ghcr_repo} lists more than 200 pages of tags"
            return 1
        fi
        if ! _ghcr_body="$(curl -sf --max-time 20 -D "${_ghcr_headers}" -H @<(printf 'Authorization: Bearer %s\n' "${_ghcr_token}") "${_ghcr_url}")"; then
            rm -f "${_ghcr_headers}"
            GHCR_TAGS_ERROR="the tags of ${_ghcr_repo} could not be read from ghcr.io"
            return 1
        fi
        _ghcr_tags+="$(jq -r '.tags[]? // empty' <<<"${_ghcr_body}")"$'\n'
        # The next page, when the registry names one: Link: </v2/...>; rel="next".
        _ghcr_url="$(tr -d '\r' < "${_ghcr_headers}" | sed -nE 's/^[Ll]ink: *<([^>]+)> *; *rel="?next"?.*$/\1/p' | head -n 1)"
        [[ "${_ghcr_url}" != /* ]] || _ghcr_url="https://ghcr.io${_ghcr_url}"
    done
    rm -f "${_ghcr_headers}"
    printf -v "${_ghcr_out}" '%s' "${_ghcr_tags}"
}
