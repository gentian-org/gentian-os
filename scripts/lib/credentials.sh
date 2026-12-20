#!/usr/bin/env bash
# =============================================================================
# scripts/lib/credentials.sh — catalogue-driven credential collection
# =============================================================================
# Prompting iterates credentials.yaml. Adding a credential is a YAML edit; no
# shell changes, no new prompt function, no third place to forget.
#
# Everything here runs BEFORE the first step's apply(), so aborting is free: a
# credential that fails validation stops the run with the cluster untouched.
#
# Two properties this file is built around:
#
#   1. OpenBao holds the credentials, and re-run recovery comes from it
#      (try_load_creds_from_openbao); step state comes from the cluster
#      (check()). The one gap is the bootstrap itself: the KV mount does not
#      exist until B-08 creates it and B-10 seeds it, so a run that fails before
#      then has nothing to recover from. A cache covers exactly that window and
#      B-10 deletes it — see "Bootstrap credential cache" below.
#
#   2. Only `phase: bootstrap` credentials are collected. Everything else is
#      `phase: runtime` and belongs to the on-cluster custodian, which
#      has SDKs and a real HTTP client. Keeping the shell half small is what
#      stops the two implementations drifting.
# =============================================================================

[[ -n "${GENTIAN_CREDENTIALS_LOADED:-}" ]] && return 0
GENTIAN_CREDENTIALS_LOADED=1

GENTIAN_CATALOGUE_FILE="${GENTIAN_CATALOGUE_FILE:-${SCRIPT_DIR}/credentials.yaml}"

# =============================================================================
# The DNS provider's credential, read from kernel/platforms.yaml
#
# credentials.yaml does not list it. Every DNS provider already declares its
# OpenBao path and fields there, next to the cert-manager solver that reads
# them, and restating that here would be one fact in two files — the drift that
# put a Secret name in an issuer and a different one in an ExternalSecret.
#
# Only the ACTIVE provider is exposed to the prompt loop. The catalog
# describes the platform, so it carries all of them (see
# scripts/gen/gen-credential-requirements.py); an installer that asked for all
# of them would ask an operator on Infomaniak for a Cloudflare token.
# =============================================================================
GENTIAN_PLATFORMS_FILE="${GENTIAN_PLATFORMS_FILE:-${SCRIPT_DIR}/kernel/platforms.yaml}"

# -----------------------------------------------------------------------------
# Provider tables
# -----------------------------------------------------------------------------
# kernel/platforms.yaml holds more than one table of providers, and any of them
# may carry a credential. This is the list of them, and it is the ONLY place
# that knowledge lives.
#
# It used to be one hard-coded hook for DNS. Then edgeIngress was added as a
# second table, generated correctly into the on-cluster catalog, and was
# invisible to the installer — which reads credentials.yaml plus that one hook.
# The operator was never prompted for the tunnel token, nothing was seeded, and
# nothing failed: the generator passed, the tests passed, and the only symptom
# was a prompt that did not happen. A second exception would have been a third
# way to make that mistake.
#
# Each row is  <table>:<requirement-prefix>:<selector-function>
#
#   table       the key in kernel/platforms.yaml
#   prefix      requirement names are <prefix>-<provider>, and the generator
#               (scripts/gen/gen-credential-requirements.py) uses the same rule
#   selector    a function echoing which provider of that table this cluster
#               runs, or "none"
#
# Adding a table is a row here plus the matching block in the generator. There
# is no third place, and lint-credential-catalogue.py fails if the two ever
# disagree about what exists.
GENTIAN_PROVIDER_TABLES=(
    "dnsProviders:acme-dns:_dns_provider"
    "edgeIngress:edge-ingress:_edge_ingress_provider"
)

# _dns_provider — which zone host this cluster uses.
_dns_provider() { printf '%s' "${DNS_PROVIDER:-cloudflare}"; }

# _provider_requirement_names — the requirement each table contributes for THIS
# cluster, one line each.
#
# Only the ACTIVE provider of each table. The catalog describes the platform
# and carries every provider; an installer that offered all of them would ask
# an operator on Infomaniak for a Cloudflare token.
_provider_requirement_names() {
    local row table prefix selector provider
    for row in "${GENTIAN_PROVIDER_TABLES[@]}"; do
        IFS=: read -r table prefix selector <<<"${row}"
        provider="$("${selector}")"
        [[ -z "${provider}" || "${provider}" == "none" ]] && continue
        # No credential block means access is not a secret — "none", and any
        # provider reached without one.
        # The provider is QUOTED in the path. yq reads .edgeIngress.cf-tunnel
        # as a subtraction, not a key, so an unquoted hyphenated provider
        # silently resolves to nothing -- which is how cf-tunnel had a working
        # req path, a bootstrap phase in the file, and still never reached the
        # prompt loop. Every dnsProviders key happens to be one word, so this
        # could only ever have shown up on the second table.
        yq_get ".${table}.\"${provider}\".credential.vaultPath" "${GENTIAN_PLATFORMS_FILE}" \
            >/dev/null 2>&1 || continue
        echo "${prefix}-${provider}"
    done
}

# _provider_req_path <name> — the platforms.yaml path for a requirement one of
# those tables owns, or nothing when the name belongs to credentials.yaml.
_provider_req_path() {
    local want="$1" row table prefix selector provider
    for row in "${GENTIAN_PROVIDER_TABLES[@]}"; do
        IFS=: read -r table prefix selector <<<"${row}"
        provider="$("${selector}")"
        [[ -z "${provider}" || "${provider}" == "none" ]] && continue
        if [[ "${want}" == "${prefix}-${provider}" ]]; then
            echo ".${table}.\"${provider}\".credential"
            return 0
        fi
    done
    return 1
}

# catalogue_names [phase] — requirement names, optionally filtered by phase.
catalogue_names() {
    local phase="${1:-}" name p
    if [[ -n "${phase}" ]]; then
        yq_get ".requirements[] | select(.phase == \"${phase}\") | .name" "${GENTIAN_CATALOGUE_FILE}"
    else
        yq_get '.requirements[].name' "${GENTIAN_CATALOGUE_FILE}"
    fi
    while IFS= read -r name; do
        [[ -n "${name}" ]] || continue
        p="$(catalogue_get "${name}" phase)"
        [[ -z "${phase}" || "${phase}" == "${p}" ]] && echo "${name}"
    done < <(_provider_requirement_names)
    return 0
}

# catalogue_get <name> <field> — one scalar from a requirement.
catalogue_get() {
    local base
    if base="$(_provider_req_path "$1")"; then
        case "$2" in
            # Constant for every DNS credential: a cluster uses at most one, and
            # a cluster on HTTP-01 or a private CA uses none.
            scope)    echo cluster ;;
            optional) echo true ;;
            phase)    yq_get "${base}.phase" "${GENTIAN_PLATFORMS_FILE}" 2>/dev/null || echo runtime ;;
            validate.type)
                      yq_get "${base}.validate" "${GENTIAN_PLATFORMS_FILE}" 2>/dev/null || echo noop ;;
            *)        yq_get "${base}.$2" "${GENTIAN_PLATFORMS_FILE}" 2>/dev/null || true ;;
        esac
        return 0
    fi
    yq_get ".requirements[] | select(.name == \"$1\") | .$2" "${GENTIAN_CATALOGUE_FILE}"
}

# catalogue_field_keys <name> — the field keys of a requirement, in order.
catalogue_field_keys() {
    local base
    if base="$(_provider_req_path "$1")"; then
        yq_get "${base}.fields[].key" "${GENTIAN_PLATFORMS_FILE}" 2>/dev/null || true
        return 0
    fi
    yq_get ".requirements[] | select(.name == \"$1\") | .fields[].key" "${GENTIAN_CATALOGUE_FILE}"
}

# catalogue_field_attr <name> <key> <attr>
catalogue_field_attr() {
    local base
    if base="$(_provider_req_path "$1")"; then
        yq_get "${base}.fields[] | select(.key == \"$2\") | .$3" \
            "${GENTIAN_PLATFORMS_FILE}" 2>/dev/null || true
        return 0
    fi
    yq_get ".requirements[] | select(.name == \"$1\") | .fields[] | select(.key == \"$2\") | .$3" "${GENTIAN_CATALOGUE_FILE}"
}

# =============================================================================
# Mapping the catalog onto the environment
#
# The installer's existing variables are the interface the rest of the shell
# still speaks. This table is the only place that mapping lives, and it shrinks
# to nothing once every consumer reads from OpenBao instead.
# =============================================================================
# _env_var_for <requirement> <field> — echo the env var, or nothing if the
# field has no shell consumer.
_env_var_for() {
    case "$1/$2" in
        master-password/value)             echo MASTER_PASSWORD ;;
        # No mapping for the salt: it is generated after collection, not
        # prompted for. A mapping here would put it in the prompt loop.
        deployments-repository/username)   echo GENTIAN_DEPLOYMENTS_GIT_USERNAME ;;
        deployments-repository/password)   echo GENTIAN_DEPLOYMENTS_GIT_TOKEN ;;
        # The platform's own repositories take their names from the table
        # under "Repository credentials" below.
        gentian-*-repository/username)     _repo_credential "$1" username || true ;;
        gentian-*-repository/password)     _repo_credential "$1" token || true ;;
        # The DNS credential, whichever provider hosts the zone. CF_API_TOKEN is
        # kept for Cloudflare because it is exported by hand, written in runbooks
        # and cached on disk from earlier installs; the rest get one generated
        # name each rather than a table entry per provider.
        # Two legacy names, kept deliberately and only these two: they are
        # exported by hand, written in runbooks and carried in recovery kits,
        # so renaming them breaks restores. Every other field of every provider
        # table gets one generated name, so a new table costs no entry here.
        acme-dns-cloudflare/api-token)     echo CF_API_TOKEN ;;
        edge-ingress-cf-tunnel/api-token)  echo CF_TUNNEL_TOKEN ;;
        acme-dns-*/*)                      echo "GENTIAN_DNS_$(printf '%s' "$2" | tr 'a-z.-' 'A-Z__')" ;;
        edge-ingress-*/*)                  echo "GENTIAN_EDGE_$(printf '%s' "$2" | tr 'a-z.-' 'A-Z__')" ;;
        smtp-relay/relay_username)         echo SMTP_RELAY_USERNAME ;;
        smtp-relay/relay_password)         echo SMTP_RELAY_PASSWORD ;;
        smtp-relay/host)                   echo EXTERNAL_SMTP_HOST ;;
        smtp-relay/port)                   echo EXTERNAL_SMTP_PORT ;;
        *)                                 echo "" ;;
    esac
}

# =============================================================================
# Bootstrap credential cache
#
# OpenBao is where credentials live, and try_load_creds_from_openbao recovers
# them on any later run — but only once the KV mount exists, which the Cluster
# XR creates at B-08 and B-10 seeds. Everything before that has no store, so a
# run that fails anywhere in phase A or early B asks for every credential again.
# On a bootstrap that takes several attempts, that is the same secrets retyped
# each time, which is where operators start pasting them into files that
# outlive the install.
#
# So: a cache with a fixed, short life. It is written after validation, read
# before prompting, and deleted the moment OpenBao holds the values, at which
# point it carries nothing OpenBao does not already have. It is a plain file
# with 0600 in a 0700 directory, because a cache that removed prompting while
# staying encrypted would need its key beside it.
#
# Set GENTIAN_NO_CREDENTIAL_CACHE=1 to keep credentials in the process only.
# =============================================================================
#
# Which cluster a cache belongs to is written into it, as its first line:
#
#   # cluster: <cluster id> <kernel domain>
#
# The path alone does not say: it is GENTIAN_CREDENTIAL_CACHE, which a shell
# can carry from one cluster's terminal to another's. A run whose salt came
# from the cluster it reached once wrote that salt into the cache of the
# cluster its checkout described -- a different one -- and the next install
# of that cluster derived every credential with it. So a cache that names
# another cluster is neither read nor written, and one that names none (made
# before this line existed) is not overwritten once its salt has been shown
# to be wrong. The loader below skips the line: it is not a variable.
_credential_cache_file() {
    echo "${GENTIAN_CREDENTIAL_CACHE:-${HOME}/.gentian/bootstrap-credentials.env}"
}

# _credential_cache_tag — the cluster this run is for, as the cache names it.
_credential_cache_tag() {
    printf '%s %s' "${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}" "${KERNEL_DOMAIN:-}"
}

# _credential_cache_owner <file> — the cluster a cache names, or nothing.
_credential_cache_owner() {
    sed -n 's/^# cluster: //p' "$1" 2>/dev/null | head -1
}

# Whether the salt now in the shell came from the cache, and whether the
# cluster then showed it to be wrong. Set by the loader and by
# _settle_derivation_salt; read by the writer.
_GENTIAN_SALT_FROM_CACHE=0
_GENTIAN_CACHE_SALT_WRONG=0

_load_credential_cache() {
    [[ "${GENTIAN_NO_CREDENTIAL_CACHE:-0}" == "1" ]] && return 0
    local f; f="$(_credential_cache_file)"
    [[ -r "${f}" ]] || return 0

    local owner tag
    owner="$(_credential_cache_owner "${f}")"
    tag="$(_credential_cache_tag)"
    if [[ -n "${owner}" && "${owner}" != "${tag}" ]]; then
        echo "" >&2
        error "The credential cache ${f} belongs to another cluster."
        error "  it names:   ${owner}"
        error "  this run:   ${tag}   (GENTIAN_DEPLOYMENTS_CLUSTER_ID and KERNEL_DOMAIN)"
        error "  The path is GENTIAN_CREDENTIAL_CACHE, $(_gentian_setting_source GENTIAN_CREDENTIAL_CACHE)."
        error "Stopped: the cache was not read and will not be written; nothing was applied."
        error "What to do:"
        _gentian_unset_hint
        error "  - run ./install.sh from the gentian-os checkout, and the terminal, of the cluster that cache belongs to."
        return 1
    fi

    # Same precedence as every other source: what is already set wins, so an
    # explicit export or a corrected value is never overwritten by the cache.
    local var val
    while IFS='=' read -r var val; do
        [[ "${var}" =~ ^[A-Z_][A-Z0-9_]*$ ]] || continue
        [[ -n "${!var:-}" ]] && continue
        printf -v "${var}" '%s' "$(printf '%b' "${val}")"
        export "${var?}"
        if [[ "${var}" == "DERIVATION_SALT" ]]; then _GENTIAN_SALT_FROM_CACHE=1; fi
    done < "${f}"
    info "Reusing credentials cached at ${f} (removed once OpenBao holds them)."
}

_save_credential_cache() {
    [[ "${GENTIAN_NO_CREDENTIAL_CACHE:-0}" == "1" ]] && return 0
    gentian_read_only && return 0
    local f dir var owner tag
    f="$(_credential_cache_file)"
    tag="$(_credential_cache_tag)"
    # Only once the run has established which cluster it is for; prepare_run
    # stops before this point otherwise, and this is for the caller that one
    # day does not.
    if ! gentian_one_cluster_confirmed; then
        warn "${f} not written: this run has not confirmed which cluster it is for."
        return 0
    fi
    if [[ -r "${f}" ]]; then
        owner="$(_credential_cache_owner "${f}")"
        if [[ -n "${owner}" && "${owner}" != "${tag}" ]]; then
            warn "${f} not written: it belongs to ${owner}, and this run is for ${tag}."
            return 0
        fi
        if [[ -z "${owner}" && "${_GENTIAN_CACHE_SALT_WRONG}" == "1" ]]; then
            warn "${f} not written: its derivation salt is not this cluster's, and it does not"
            warn "  say which cluster it was written for -- it may be another cluster's."
            warn "  Remove it if it is this cluster's; the next run then writes a fresh one."
            return 0
        fi
    fi
    dir="$(dirname "${f}")"
    mkdir -p "${dir}" || return 0
    chmod 0700 "${dir}" 2>/dev/null || true

    local tmp="${f}.tmp.$$"
    : >"${tmp}" && chmod 0600 "${tmp}" || return 0
    printf '# cluster: %s\n' "${tag}" >>"${tmp}"
    for var in "${_GENTIAN_CACHED_CREDENTIAL_VARS[@]}"; do
        [[ -n "${!var:-}" ]] || continue
        # printf %q would quote for the shell; this file is read by the loader
        # above, not sourced, so a literal newline is the only thing to escape.
        printf '%s=%s\n' "${var}" "${!var//$'\n'/\\n}" >>"${tmp}"
    done
    mv -f "${tmp}" "${f}" 2>/dev/null || { rm -f "${tmp}"; return 0; }
    info "Cached bootstrap credentials at ${f} (0600) so a re-run does not re-ask."
}

clear_credential_cache() {
    local f; f="$(_credential_cache_file)"
    [[ -e "${f}" ]] || return 0
    rm -f "${f}"
    success "Removed ${f} — OpenBao now holds these credentials."
}

# The bootstrap set, plus the salt: without the salt a recovered master password
# derives different values, which is worse than asking again.
_GENTIAN_CACHED_CREDENTIAL_VARS=(
    MASTER_PASSWORD
    DERIVATION_SALT
    GENTIAN_DEPLOYMENTS_GIT_USERNAME
    GENTIAN_DEPLOYMENTS_GIT_TOKEN
    CF_API_TOKEN
    CF_TUNNEL_TOKEN
)

# =============================================================================
# Repository credentials
#
# One row for every repository the installer may hold a credential for:
#
#   requirement | name in the vault | variable stem | mode when install.env is silent
#
# The stem gives the four variables a repository has -- GENTIAN_<stem>_REPO,
# _AUTH, _GIT_USERNAME and _GIT_TOKEN -- and the mode is none, basic or bearer.
# The deployments repository is private wherever it lives, so it authenticates
# unless told otherwise; the platform's own are public unless mirrored.
#
# Everything that prompts for, validates, stores, recovers or hands on one of
# these credentials reads this table, so a repository is added here and
# nowhere else.
# =============================================================================
GENTIAN_REPO_CREDENTIALS=(
    "deployments-repository|deployments|DEPLOYMENTS|basic"
    "gentian-os-repository|gentian-os|OS|none"
    "gentian-ui-repository|gentian-ui|UI|none"
)

# _repo_credential <requirement> <what> -- one fact about a repository's
# credential. `vault` and `default` answer a value; `repo`, `auth`, `username`
# and `token` answer the NAME of the variable that holds it. Fails, printing
# nothing, for a requirement that is not a repository's.
_repo_credential() {
    local row req vault stem default
    for row in "${GENTIAN_REPO_CREDENTIALS[@]}"; do
        IFS='|' read -r req vault stem default <<<"${row}"
        [[ "${req}" == "$1" ]] || continue
        case "$2" in
            vault)    echo "${vault}" ;;
            default)  echo "${default}" ;;
            repo)     echo "GENTIAN_${stem}_REPO" ;;
            auth)     echo "GENTIAN_${stem}_AUTH" ;;
            username) echo "GENTIAN_${stem}_GIT_USERNAME" ;;
            token)    echo "GENTIAN_${stem}_GIT_TOKEN" ;;
            *)        return 1 ;;
        esac
        return 0
    done
    return 1
}

# _repo_credential_mode <requirement> -- how that repository authenticates:
# what install.env says, else the table's default. Empty for a requirement
# that is not a repository's.
_repo_credential_mode() {
    local auth_var default
    auth_var="$(_repo_credential "$1" auth)" || return 0
    default="$(_repo_credential "$1" default)"
    echo "${!auth_var:-${default}}"
}

# Every repository's pair is cached, whichever repository it is.
for _row in "${GENTIAN_REPO_CREDENTIALS[@]}"; do
    for _what in username token; do
        _var="$(_repo_credential "${_row%%|*}" "${_what}")"
        if [[ " ${_GENTIAN_CACHED_CREDENTIAL_VARS[*]} " != *" ${_var} "* ]]; then
            _GENTIAN_CACHED_CREDENTIAL_VARS+=("${_var}")
        fi
    done
done
unset _row _what _var

# _edge_ingress_provider — which EdgeIngress this cluster runs.
#
# EDGE_INGRESS states it; otherwise it follows networkMode, which is the only
# thing that decides it today: a tunnel cluster runs the Cloudflare tunnel, a
# static-ip cluster routes by LoadBalancer address and programs no ingress at
# all. Kept as one function so that when a second ingress exists, this is the
# one place that learns to choose between them.
_edge_ingress_provider() {
    if [[ -n "${EDGE_INGRESS:-}" ]]; then
        printf '%s' "${EDGE_INGRESS}"
        return 0
    fi
    if [[ "${NETWORK_MODE:-tunnel}" == "static-ip" ]]; then
        printf 'none'
    else
        printf 'cf-tunnel'
    fi
}

# _requirement_applies <req> — whether this cluster needs the credential at all.
#
# The catalog describes the platform, so it can say a credential is optional
# but not whether this particular cluster uses the thing it unlocks. That answer
# comes from the cluster's own configuration, and it belongs here rather than in
# `optional:`, which would then mean two different things at once.
#
# A requirement that does not apply is never prompted for and never validated.
_requirement_applies() {
    case "$1" in
        acme-dns-*|edge-ingress-*)
            # One rule for every provider table: the requirement applies when
            # it names the provider this cluster actually runs. Which provider
            # that is comes from the table's own selector, so a new table needs
            # no case of its own here.
            # Captured, then matched in bash. NOT piped into grep -q: that
            # exits on the first match and SIGPIPEs the producer, so under
            # `set -o pipefail` the pipeline fails whenever the match is not
            # the LAST line. The symptom was the first requirement of the list
            # being silently skipped and the last one working -- so a tunnel
            # cluster stopped being asked for its DNS token the moment a second
            # provider table started contributing a name.
            local _selected
            _selected="$(_provider_requirement_names)"
            [[ $'\n'"${_selected}"$'\n' == *$'\n'"$1"$'\n'* ]] || return 1

            # Then any extra condition the table alone cannot answer. DNS has
            # one: on HTTP-01, a private CA or a self-signed anchor there is no
            # challenge to solve, so a zone credential unlocks nothing.
            #
            # Edge ingress has none. It is asked for whenever the cluster runs
            # that ingress, with no second switch deciding whether to ask — one
            # token often satisfies both it and DNS, and then the same value is
            # entered twice. That is the honest cost of storing and probing
            # them separately, and cheaper than a flag whose wrong setting is a
            # credential silently missing.
            case "$1" in
                acme-dns-*) [[ "${CERT_ISSUER_MODE:-acme-dns01}" == "acme-dns01" ]] ;;
                *)          return 0 ;;
            esac
            ;;
        # A repository's credential is wanted exactly when that repository
        # authenticates. Which ones do is install.env's to say, repository by
        # repository: it depends on where each one is hosted, so the catalog
        # cannot mark it optional or required once for every cluster.
        deployments-repository|gentian-*-repository)
            [[ "$(_repo_credential_mode "$1")" != "none" ]]
            ;;
        smtp-relay)
            # The provider's login, held by Postfix alone, wanted only where
            # Postfix hands mail on to a provider (mail.lastHop provider).
            # Where it delivers directly there is no provider to log in to.
            mail_last_hop_is_provider
            ;;
        argocd-github-webhook)
            # Nothing configures Argo CD's webhook from this credential yet, so
            # nothing on any cluster requests it. Applies again once something
            # reads it.
            return 1
            ;;
        *)
            return 0
            ;;
    esac
}

# _requirement_entered_later <req> — a credential this cluster may use and the
# installer neither asks for, checks nor stores.
#
# It applies, so its declaration and probe are on the cluster and the
# Credentials screen has a form for it; whoever needs it enters it there, and
# the custodian checks it. An install without it is complete.
_requirement_entered_later() {
    case "$1" in
        infra-chart-registry) return 0 ;;
        *)                    return 1 ;;
    esac
}

# =============================================================================
# Validation
# =============================================================================

# _validate_requirement <name> — run the declared probe against the collected
# values. Returns 0 when satisfied or when there is nothing to check.
_validate_requirement() {
    local name="$1" vtype vurl
    vtype="$(catalogue_get "${name}" 'validate.type' 2>/dev/null || echo noop)"
    [[ -n "${vtype}" && "${vtype}" != "null" ]] || vtype=noop
    [[ "${vtype}" == "noop" ]] && return 0

    vurl="$(catalogue_get "${name}" 'validate.url' 2>/dev/null || true)"

    case "${vtype}" in
        git-https)
            # Every repository credential is probed the same way: the table
            # names its variables and its mode says how the token is sent.
            local repo_name user_name token_name
            repo_name="$(_repo_credential "${name}" repo)" || {
                error "git-https: '${name}' is not a repository credential the installer knows."
                return 1
            }
            user_name="$(_repo_credential "${name}" username)"
            token_name="$(_repo_credential "${name}" token)"
            [[ -n "${!token_name:-}" ]] || return 0
            run_validator git-https "${!repo_name:-}" "${!user_name:-x-access-token}" \
                "${!token_name}" "$(_repo_credential_mode "${name}")"
            ;;
        oidc-discovery)
            [[ -n "${CF_API_TOKEN:-}" ]] || return 0
            run_validator oidc-discovery "${vurl}" "${CF_API_TOKEN}"
            ;;
        cloudflare-dns)
            [[ -n "${CF_API_TOKEN:-}" ]] || return 0
            # The zone is the kernel domain: that is the one DNS-01 solves in.
            run_validator cloudflare-dns "${CF_ZONE_NAME:-${KERNEL_DOMAIN:-}}" "${CF_API_TOKEN}"
            ;;
        infomaniak-dns)
            local ik_var
            ik_var="$(_env_var_for "${name}" api-token)"
            [[ -n "${ik_var}" && -n "${!ik_var:-}" ]] || return 0
            run_validator infomaniak-dns "${KERNEL_DOMAIN:-}" "${!ik_var}"
            ;;
        cloudflare-tunnel)
            [[ -n "${CF_TUNNEL_TOKEN:-}" ]] || return 0
            # Its own token, checked on its own. The account id comes from the
            # DNS validator, which resolved it from the zone it had to read.
            run_validator cloudflare-tunnel "${CF_TUNNEL_TOKEN}"
            ;;
        tsig-secret)
            # The field's own variable, whichever requirement declares it.
            local tsig_var
            tsig_var="$(_env_var_for "${name}" tsig-secret)"
            [[ -n "${tsig_var}" && -n "${!tsig_var:-}" ]] || return 0
            # With the server and zone from the claim, when they are known: a
            # provider without them (or a run before step 0 asked) checks the
            # key's form alone.
            run_validator tsig-secret "${!tsig_var}" \
                "$(_dns_param nameserver || true)" "$(_dns_param zone || true)" \
                "$(_dns_param tsigKeyName || true)" "$(_dns_param tsigAlgorithm || echo HMACSHA512)"
            ;;
        *)
            error "Requirement '${name}' declares validator '${vtype}', which the installer does not implement."
            error "  Bootstrap validators are curl/openssl only. A validator that needs more"
            error "  belongs to phase: runtime, where the custodian checks it in Go —"
            error "  which is where 'smtp' went, and why nothing here implements it."
            return 1
            ;;
    esac
}

# =============================================================================
# Collection
# =============================================================================

# _prompt_field <requirement> <key> — ask for one field, unless it is already
# set from the environment, install.env, or OpenBao.
# _requirement_source <req> — which file pre-supplied this requirement's value.
#
# install.env and the secrets file are auto-loaded when present, so a value can
# reach a run without anyone typing it — commonly a file left over from another
# cluster. Naming the file turns "fix the values above" into an instruction.
_requirement_source() {
    local req="$1" key var f
    key="$(catalogue_field_keys "${req}" | head -1)"
    var="$(_env_var_for "${req}" "${key}")"
    [[ -n "${var}" ]] || { echo "the environment"; return 0; }

    # install.env, and nothing else. The secrets file is no longer read, so
    # naming it here would report a source that cannot have supplied anything —
    # which was the point of this function.
    local f="${INSTALL_CONFIG_FILE:-}"
    if [[ -n "${f}" && -r "${f}" ]] &&
       grep -qE "^[[:space:]]*(export[[:space:]]+)?${var}=" "${f}"; then
        echo "${var} in ${f}"
        return 0
    fi
    echo "${var} in the environment"
}

# _reprompt_requirement <req> — clear a requirement's fields and ask again, so a
# rejected value can be corrected in place rather than by editing a file and
# starting the run over.
_reprompt_requirement() {
    local req="$1" key var
    for key in $(catalogue_field_keys "${req}"); do
        var="$(_env_var_for "${req}" "${key}")"
        [[ -n "${var}" ]] && unset "${var}"
    done

    for key in $(catalogue_field_keys "${req}"); do
        _prompt_field "${req}" "${key}"
    done
}

_prompt_field() {
    local req="$1" key="$2" var secret minlen example label value

    # A bearer credential is the token alone: there is no username to ask for.
    if [[ "${key}" == "username" && "$(_repo_credential_mode "${req}")" == "bearer" ]]; then
        return 0
    fi

    var="$(_env_var_for "${req}" "${key}")"
    if [[ -z "${var}" ]]; then
        # A field the catalog declares and this mapping does not know. Skipping
        # it silently is how a required credential goes uncollected: nothing
        # prompts, the noop validator reports OK, and the install fails much
        # later complaining that the variable is unset.
        if [[ "$(catalogue_get "${req}" optional 2>/dev/null)" != "true" ]]; then
            error "${req}/${key} has no environment-variable mapping in _env_var_for()."
            error "  It is a required credential, so this run cannot collect it."
            return 1
        fi
        return 0
    fi

    # Already supplied — from the environment, a config file, or a previous
    # partial install recovered out of OpenBao. Invariant 3.
    if [[ -n "${!var:-}" ]]; then
        return 0
    fi

    # --lite: one Cloudflare token does both, so it is asked for once. The
    # quickstart's token has the tunnel's permission beside the DNS ones;
    # validation below checks it for both.
    if [[ "${var}" == "CF_TUNNEL_TOKEN" && "${GENTIAN_LITE:-}" == "1" && -n "${CF_API_TOKEN:-}" ]]; then
        CF_TUNNEL_TOKEN="${CF_API_TOKEN}"
        export CF_TUNNEL_TOKEN
        info "${req}: the Cloudflare API token entered above (--lite)."
        return 0
    fi

    secret="$(catalogue_field_attr "${req}" "${key}" secret 2>/dev/null || echo false)"
    minlen="$(catalogue_field_attr "${req}" "${key}" minLength 2>/dev/null || echo 0)"
    example="$(catalogue_field_attr "${req}" "${key}" example 2>/dev/null || true)"
    label="$(catalogue_get "${req}" displayName)"

    if [[ "${GENTIAN_NONINTERACTIVE:-0}" == "1" ]]; then
        if [[ "$(catalogue_get "${req}" optional)" == "true" ]]; then
            return 0
        fi
        error "${var} is unset and GENTIAN_NONINTERACTIVE=1 — export it and re-run."
        error "  ${label}: $(catalogue_get "${req}" description | head -2 | tr '\n' ' ')"
        exit 1
    fi

    local prompt="  ${label} — ${key}"
    [[ -n "${example}" && "${example}" != "null" ]] && prompt+=" (e.g. ${example})"
    [[ "${minlen}" -gt 0 ]] 2>/dev/null && prompt+=" [min ${minlen} chars]"
    prompt+=": "

    local read_rc
    while :; do
        # Secret fields are read without echo, so a shoulder-surfer and a
        # scrollback buffer see nothing.
        # Input is echoed, including for secret fields. These values are pasted
        # far more often than typed, and a paste that lost a character or picked
        # up a wrapped line is otherwise invisible until the endpoint probe
        # rejects it — or, for a value with no probe, until something fails days
        # later. Seeing what was entered is worth more here than hiding it from
        # a terminal the operator is already installing a cluster from.
        #
        # Set GENTIAN_MASK_SECRETS=1 to read secret fields without echo, for a
        # shared screen or a recorded session.
        read_rc=0
        if [[ "${secret}" == "true" && "${GENTIAN_MASK_SECRETS:-0}" == "1" ]]; then
            read -rsp "${prompt}" value || read_rc=$?
            echo ""
        else
            read -rp "${prompt}" value || read_rc=$?
        fi

        # No more input — a closed stdin, or a run driven from a pipe. Looping
        # would spin forever on a required field, and letting the non-zero read
        # escape aborts the whole install through the ERR trap.
        if (( read_rc != 0 )); then
            if [[ -z "${value}" ]]; then
                # An optional field is simply left unset. A required one must
                # say so: its validator treats an absent value as nothing to
                # check, so staying quiet here turns a missing credential into a
                # passing probe and a failure somewhere far away.
                [[ "$(catalogue_get "${req}" optional)" == "true" ]] && return 0
                error "${label} — ${key}: no input available."
                return 1
            fi
            break
        fi

        # Optional and left blank: accept and move on.
        if [[ -z "${value}" && "$(catalogue_get "${req}" optional)" == "true" ]]; then
            return 0
        fi
        if [[ -z "${value}" ]]; then
            warn "${key} is required."
            continue
        fi
        if ! validate_whitespace "${key}" "${value}"; then
            continue
        fi
        if [[ "${minlen}" -gt 0 && ${#value} -lt ${minlen} ]] 2>/dev/null; then
            warn "${key} must be at least ${minlen} characters."
            continue
        fi
        break
    done

    printf -v "${var}" '%s' "${value}"
    export "${var?}"
}

# collect_bootstrap_credentials — the whole of install-time credential entry.
#
# One pass over credentials.yaml, so what the installer asks for is decided by
# the catalog rather than by a prompt written per credential. Adding a
# bootstrap credential is an entry in that file and nothing here.
collect_bootstrap_credentials() {
    if [[ ! -f "${GENTIAN_CATALOGUE_FILE}" ]]; then
        error "Credential catalogue not found: ${GENTIAN_CATALOGUE_FILE}"
        return 1
    fi

    banner "Credentials"
    info "From ${GENTIAN_CATALOGUE_FILE##*/} — phase: bootstrap only."

    # Before prompting: a previous attempt's answers, if this bootstrap has not
    # reached OpenBao yet -- and only if the cache is this cluster's.
    _load_credential_cache || return 1

    # Iterate over command substitution rather than `while read … done < <(…)`.
    # That form redirects the loop body's stdin to the catalog stream, so the
    # `read` inside _prompt_field consumes the next requirement name instead of
    # the operator's answer — every prompt returns empty and the install fails
    # later complaining the variable is unset. Names and field keys never
    # contain whitespace, so word splitting is the whole of the parsing.
    local req key
    for req in $(catalogue_names bootstrap); do
        if ! _requirement_applies "${req}"; then
            # Said out loud: a prompt that silently does not happen is
            # indistinguishable from one that was skipped by mistake.
            info "${req}: not required by this cluster's configuration."
            continue
        fi
        if _requirement_entered_later "${req}"; then
            info "${req}: optional and not asked for here; entered in the Credentials screen once the cluster runs."
            continue
        fi
        for key in $(catalogue_field_keys "${req}"); do
            _prompt_field "${req}" "${key}"
        done
    done

    # Validate only after everything is collected, so an operator answering a
    # long form is not stopped halfway by a probe against a host they have not
    # been asked about yet.
    echo ""
    info "Validating supplied credentials against their endpoints..."
    # Same reason as the prompt loop above: this one re-prompts on failure.
    local failed=0
    for req in $(catalogue_names bootstrap); do
        _requirement_applies "${req}" || continue
        _requirement_entered_later "${req}" && continue
        if _validate_requirement "${req}"; then
            success "${req}"
            continue
        fi

        # Successes are named, so a failure that is not leaves the operator
        # matching an endpoint URL against the catalog to find out which
        # credential to fix.
        error "  requirement: ${req} ($(catalogue_get "${req}" displayName 2>/dev/null))"
        error "  value from:  $(_requirement_source "${req}")"

        # A value that arrived from a file was never typed here, so "fix it and
        # re-run" asks the operator to correct something they may not know they
        # supplied — and the next run reads the same file and fails identically.
        # Ask for it instead, which is what the prompt would have done had the
        # file not pre-empted it.
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" != "1" ]]; then
            if [[ "$(catalogue_get "${req}" optional 2>/dev/null)" == "true" ]]; then
                info "  Enter a replacement, or leave it blank to continue without it."
            else
                info "  Enter a replacement."
            fi
            _reprompt_requirement "${req}"
            if _validate_requirement "${req}"; then
                success "${req}"
                continue
            fi
        fi
        failed=$((failed + 1))
    done

    if [[ ${failed} -gt 0 ]]; then
        echo ""
        error "${failed} credential(s) failed validation. Nothing has been applied to the cluster."
        error "Fix the values above and re-run — aborting here costs nothing."
        return 1
    fi

    # With the DNS credential known good: what is already in the zone at the
    # names this cluster publishes, before external-dns finds it there and
    # quietly publishes nothing (scripts/lib/dns-names.sh).
    check_dns_names_free || return 1

    # DERIVATION_SALT is generated rather than supplied on a first install.
    #
    # Generating is only ever correct when this cluster has no salt yet: every
    # kernel credential is HMAC(master+salt, …), so a second salt silently
    # renames every derived secret the cluster is already using. That is not
    # hypothetical — the recovery path used to be try_load_creds_from_openbao,
    # which needs a root token, and E-03 revokes the only one the installer
    # knows at handover. Every re-run after handover therefore found no salt,
    # minted a fresh one, and derived an administrator password that had never
    # been valid, while Keycloak still held the one derived from the original.
    #
    # gentian_cluster_derivation_salt asks the cluster instead. The Secret it
    # reads is the one create_crossplane_secrets writes the salt to, it needs no
    # OpenBao credential, and it outlives handover — so "does this cluster
    # already have a salt" is answered by the cluster, not by whether this shell
    # happens to hold a token.
    #
    # The cluster's salt wins over one already in this shell, rather than only
    # filling a gap. A stale salt is exactly as wrong as no salt and harder to
    # notice: the credential cache is written at the end of every run, so one
    # run that minted a salt persists it to ~/.gentian, and every later run
    # loads that file, finds the variable set, and never asks the cluster. The
    # cluster is the only party that knows which salt its secrets were built
    # with, and disagreeing with it cannot produce a working credential.
    _settle_derivation_salt || return 1

    # After the salt, so a resumed run derives the same values it started with.
    _save_credential_cache

    echo ""
    success "Credentials collected and validated."
}

# _settle_derivation_salt — the salt this run derives with: the cluster's
# when it has one, the one already here otherwise, a new one on a first
# install. See collect_bootstrap_credentials for why the cluster's wins.
#
# The cluster's wins only over a salt from a cluster that has been shown to be
# this one. A different salt on a cluster that is installed but whose identity
# could not be confirmed (it holds no Cluster object to compare with the
# definition yet) is the strongest sign there is that kubectl reaches the
# wrong cluster, and adopting its salt is how one cluster's salt reached
# another's cache. That stops the run instead.
_settle_derivation_salt() {
    local cluster_salt
    cluster_salt="$(gentian_cluster_derivation_salt || true)"
    if [[ -n "${cluster_salt}" ]]; then
        if [[ -n "${DERIVATION_SALT:-}" && "${DERIVATION_SALT}" != "${cluster_salt}" ]]; then
            if ! gentian_cluster_identity_verified; then
                local from
                from="DERIVATION_SALT, $(_gentian_setting_source DERIVATION_SALT)"
                [[ -n "${GENTIAN_RECOVER_FROM:-}" ]] && from="the recovery kit ${GENTIAN_RECOVER_FROM}"
                [[ "${_GENTIAN_SALT_FROM_CACHE}" == "1" ]] && from="the credential cache $(_credential_cache_file)"
                echo "" >&2
                error "The cluster kubectl reaches derives with a different salt from the one this run brought,"
                error "  and it cannot be confirmed to be the cluster clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-?} describes:"
                error "  it holds no Cluster object to compare with the definition yet."
                error "  kube context:   $(_gentian_kube_context)"
                error "  API server:     $(_gentian_kube_server)"
                error "  salt from:      ${from}"
                error "Stopped: nothing was cached, written or applied, and the salt was not changed."
                error "What to do:"
                _gentian_unset_hint
                error "  - check which cluster this is: kubectl config current-context; switch with"
                error "      kubectl config use-context <the cluster's context>"
                error "  - if it is this cluster and the salt here is stale, unset DERIVATION_SALT and"
                error "    remove $(_credential_cache_file), then run again: the cluster's salt is used."
                return 1
            fi
            warn "The derivation salt in this shell is not this cluster's; using the cluster's."
            warn "  Anything derived from the other one — including the portal password a"
            warn "  previous run may have printed — was never valid here."
            if [[ "${_GENTIAN_SALT_FROM_CACHE}" == "1" ]]; then _GENTIAN_CACHE_SALT_WRONG=1; fi
        fi
    fi
    if [[ -z "${cluster_salt}" && -z "${DERIVATION_SALT:-}" ]]; then
        info "Generated a new derivation salt."
    fi
    gentian_settle_derivation "" "${cluster_salt}"
}
