#!/usr/bin/env bash
# =============================================================================
# scripts/lib/validators.sh — pre-write probes for bootstrap credentials
# =============================================================================
# A credential is tested against its target endpoint BEFORE it is written to
# OpenBao. That converts a whole class of latent failure — "tenant provisioning
# stalled, the path exists, the password was pasted with a trailing newline" —
# into a red field at install time.
#
# Scope is deliberately small and fixed. These validators cover the
# `phase: bootstrap` set only; every `phase: runtime` credential is validated by
# the on-cluster custodian, which has SDKs and a real HTTP client.
#
# The rule that keeps this file from growing: **every validator here is
# expressible in curl or openssl.** A credential needing request signing (s3) or
# a provider SDK (dns-provider) is `phase: runtime` by that fact. Two
# implementations of the same validator will drift, so the shell one is kept
# tiny rather than kept in sync.
#
# The single exception is tsig-secret's server check, which needs dig and
# nsupdate and falls back to the key's form when they are absent; see there.
#
# Each validator:
#   - returns 0 on success, non-zero on failure
#   - prints an actionable message naming the endpoint and the failure class
#   - distinguishes UNREACHABLE from REJECTED, because they need different fixes
#   - bounds its own timeout via the tool's flag; no timeout(1) dependency
# =============================================================================

[[ -n "${GENTIAN_VALIDATORS_LOADED:-}" ]] && return 0
GENTIAN_VALIDATORS_LOADED=1

# Seconds any single probe may take. An unreachable endpoint must not hang the
# installer behind a prompt the operator has already answered.
GENTIAN_VALIDATE_TIMEOUT="${GENTIAN_VALIDATE_TIMEOUT:-15}"

# _v_fail <endpoint> <class> <detail>
_v_fail() {
    error "Validation failed: ${2}"
    error "  endpoint: ${1}"
    [[ -n "${3:-}" ]] && error "  detail:   ${3}"
    return 1
}

# validate_whitespace <label> <value>
#
# Runs before every other check. A pasted secret with a trailing newline or a
# leading space is accepted by every endpoint that ignores surrounding
# whitespace and rejected by every one that does not, which makes it one of the
# most expensive and least obvious ways to break an install.
validate_whitespace() {
    local label="$1" value="$2"
    case "${value}" in
        ' '*|*' '|"$(printf '\t')"*|*"$(printf '\t')")
            error "${label} has leading or trailing whitespace — remove it and re-enter."
            return 1
            ;;
    esac
    if [[ "${value}" == *$'\n'* || "${value}" == *$'\r'* ]]; then
        error "${label} contains a newline — it was probably pasted with one. Re-enter it."
        return 1
    fi
    return 0
}

# =============================================================================
# oci-registry — curl the v2 API root with the credential
# =============================================================================
# _v_basic <user> <password> — the header curl -u sends, for curl to read from
# a pipe with -H @file: the credential is then not one of curl's arguments.
_v_basic() {
    printf 'Authorization: Basic %s\n' "$(printf '%s:%s' "$1" "$2" | base64 | tr -d '\n')"
}

validate_oci_registry() {
    local host="$1" user="$2" pass="$3" url code
    host="${host#https://}"; host="${host#http://}"; host="${host%%/*}"
    url="https://${host}/v2/"

    local auth=""
    [[ -n "${pass}" ]] && auth="$(_v_basic "${user}" "${pass}")"

    code=$(curl -s -o /dev/null -w '%{http_code}' \
        --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        -H @<(printf '%s' "${auth}") "${url}" 2>/dev/null) || code="000"

    case "${code}" in
        # 200 is an authenticated OK. Some registries answer the v2 root with a
        # token challenge even for valid credentials, so 401 alone is not proof
        # of a bad password — but 403 is a definite reject.
        200|204) return 0 ;;
        401)
            _v_fail "${url}" "credentials rejected (HTTP 401)" \
                "the registry did not accept this username/password pair"
            ;;
        403) _v_fail "${url}" "authenticated but forbidden (HTTP 403)" \
                "the credential is valid but lacks pull rights" ;;
        000) _v_fail "${url}" "unreachable" \
                "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s — check the host and your network" ;;
        *)   _v_fail "${url}" "unexpected response (HTTP ${code})" ;;
    esac
}

# =============================================================================
# git-https — the smart-HTTP ref advertisement, the cheapest authenticated read
# =============================================================================
validate_git_https() {
    local repo="$1" user="$2" token="$3" url code auth=""
    local mode="${4:-basic}"
    repo="${repo%.git}"; repo="${repo%/}"
    url="${repo}.git/info/refs?service=git-upload-pack"
    # The repository inside the cluster is reached from here through the
    # forward that scripts/lib/in-cluster-git.sh set up for this run.
    if declare -F in_cluster_git_host_url >/dev/null; then
        local host
        host="$(in_cluster_git_host_url "${repo}.git")"
        url="${host%.git}.git/info/refs?service=git-upload-pack"
    fi

    # Only send credentials when there are some. Passing -u with an empty
    # password makes a public repository answer 401, which would report a
    # perfectly good public repo as a rejected credential.
    case "${token:+${mode}}" in
        "")     ;;
        bearer) auth="$(printf 'Authorization: Bearer %s\n' "${token}")" ;;
        *)      auth="$(_v_basic "${user}" "${token}")" ;;
    esac

    code=$(curl -s -o /dev/null -w '%{http_code}' \
        --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        -H @<(printf '%s' "${auth}") "${url}" 2>/dev/null) || code="000"

    case "${code}" in
        200) return 0 ;;
        401|403)
            _v_fail "${repo}" "credentials rejected (HTTP ${code})" \
                "the token was refused, or lacks read access to this repository"
            ;;
        404) _v_fail "${repo}" "repository not found (HTTP 404)" \
                "private repositories also answer 404 when the token cannot see them" ;;
        000) _v_fail "${repo}" "unreachable" \
                "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s" ;;
        *)   _v_fail "${repo}" "unexpected response (HTTP ${code})" ;;
    esac
}

# =============================================================================
# oidc-discovery — an authenticated GET returning JSON
#
# Also serves any endpoint whose validity check is "does this token authenticate
# against this URL", such as Cloudflare's token-verify route.
# =============================================================================
# validate_cloudflare_dns <zone> <token>
#
# Asks whether the token can see the zone DNS-01 will write to, rather than what
# kind of token it is. /user/tokens/verify answers the second question: it
# accepts only user-owned tokens and rejects an account-owned one — the `cfat_`
# prefix — with "Invalid API Token", even when that token has full DNS rights on
# the zone. It also passes for a valid token with no access to this domain,
# which is the failure that actually matters.
validate_cloudflare_dns() {
    local name="$1" token="${2:-}" candidate url body code count matched="" account_id="" zone_id=""

    # The kernel domain is a HOSTNAME; Cloudflare zones are registrable domains.
    # test.gentian-os.org is not a zone — gentian-os.org is, and the DNS-01
    # challenge record _acme-challenge.test.gentian-os.org is created inside it.
    # Asking for a zone named after the host therefore returns an empty list for
    # a token with exactly the right access, which reads as "no access to this
    # domain".
    #
    # So walk up the labels to the closest enclosing zone, which is what
    # cert-manager's solver does with the same token. Stops before the public
    # suffix: a two-label candidate is the last one worth asking about.
    candidate="${name}"
    while [[ "${candidate}" == *.*.* || "${candidate}" == *.* ]]; do
        url="https://api.cloudflare.com/client/v4/zones?name=${candidate}"
        body="$(curl -s -w $'\n%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
            -H @<(printf 'Authorization: Bearer %s\n' "${token}") "${url}" 2>/dev/null)" || body=$'\n000'
        code="${body##*$'\n'}"
        body="${body%$'\n'*}"

        case "${code}" in
            200) ;;
            401|403)
                # Terminal: a rejected token is rejected for every zone, so
                # walking further would just resend it.
                _v_fail "${url}" "token rejected (HTTP ${code})" \
                    "$(jq -r '.errors[0].message // empty' <<<"${body}" 2>/dev/null)"
                return 1 ;;
            000) _v_fail "${url}" "unreachable" \
                     "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s"
                 return 1 ;;
            *)   _v_fail "${url}" "unexpected response (HTTP ${code})"
                 return 1 ;;
        esac

        count="$(jq -r '.result | length' <<<"${body}" 2>/dev/null || echo 0)"
        if [[ "${count}" != "0" ]]; then
            matched="${candidate}"
            # The tunnel probe below needs the account, and this response already
            # carries it — the operator resolves it the same way rather than
            # asking the token to enumerate accounts, which is a permission of
            # its own. The zone id comes from the same response for the same
            # reason: the write probe addresses records by zone id, and looking
            # it up twice invites the two lookups to disagree.
            account_id="$(jq -r '.result[0].account.id // empty' <<<"${body}" 2>/dev/null || true)"
            zone_id="$(jq -r '.result[0].id // empty' <<<"${body}" 2>/dev/null || true)"
            break
        fi

        # Two labels left and still nothing: the next strip is a public suffix.
        [[ "${candidate}" == *.*.* ]] || break
        candidate="${candidate#*.}"
    done

    if [[ -z "${matched}" ]]; then
        _v_fail "https://api.cloudflare.com/client/v4/zones?name=${name}" \
            "no Cloudflare zone found for ${name}" \
            "the token authenticated, but none of ${name} up to the registrable domain is a zone it can see — check which domains the token's policy names, or set CF_ZONE_NAME to the zone by hand"
        return 1
    fi

    [[ "${matched}" != "${name}" ]] &&
        info "  Cloudflare zone for ${name}: ${matched}"

    _validate_cloudflare_dns_write "${token}" "${zone_id}" "${matched}" || return 1

    # The tunnel is NOT validated here any more. It is a different credential
    # with a different scope (account, not zone), validated by
    # validate_cloudflare_tunnel against whichever token actually configures
    # the tunnel — which is this one only when the operator supplied no
    # separate one. Checking it here would have passed a DNS token that
    # happens to carry the account permission and said nothing about the token
    # the tunnel half will really use.
    #
    # The account id is exported rather than dropped: the tunnel probe is
    # addressed by account, and resolving it needs the zone read that just
    # happened. Without this the tunnel validator would need Zone:Read on a
    # token that should not require it.
    GENTIAN_CLOUDFLARE_ACCOUNT_ID="${account_id}"
    export GENTIAN_CLOUDFLARE_ACCOUNT_ID
    return 0
}

# validate_cloudflare_tunnel <token>
#
# The ingress half's own credential, checked on its own. Account -> Cloudflare
# One Connector: cloudflared -> Edit, which is account-scoped where the DNS
# token's grant is zone-scoped; a token can hold either without the other,
# which is exactly why they are two requirements rather than one.
#
# The account id comes from the DNS validator, which resolved it from the zone
# it had to read anyway. When that has not run -- this credential supplied
# alone, or re-validated by itself -- CLOUDFLARE_ACCOUNT_ID answers, and
# failing both the probe says it could not run rather than guessing.
validate_cloudflare_tunnel() {
    local token="${1:-}" account_id

    [[ -n "${token}" ]] || return 0

    account_id="${GENTIAN_CLOUDFLARE_ACCOUNT_ID:-${CLOUDFLARE_ACCOUNT_ID:-}}"
    if [[ -z "${account_id}" ]]; then
        warn "Cannot check the Cloudflare Tunnel token: this cluster's account id is unknown."
        warn "  It is normally resolved from the zone while validating the DNS token."
        warn "  Set CLOUDFLARE_ACCOUNT_ID to check this credential on its own."
        return 0
    fi

    _validate_cloudflare_tunnel_scope "${token}" "${account_id}"
}

# _validate_cloudflare_dns_write <token> <zone_id> <zone_name>
#
# Everything above this proves the token can SEE the zone. Nothing proved it can
# write a record into it, and seeing is the lesser half: Zone → Zone → Read is a
# separate permission from Zone → DNS → Edit, and a token carrying only the
# first passes every check that existed before this one.
#
# That gap is not hypothetical. The operator writes a CNAME per kernel and
# tenant hostname, and a read-scoped token fails every one of them at reconcile
# time — hours after the installer said the credential was good, surfacing as
# hostnames that never resolve rather than as anything naming a permission.
#
# Cloudflare exposes no "may I write" question, so the probe is the write: a TXT
# record created and immediately deleted. Deliberately a TXT and deliberately
# under a name of ours — it resolves to nothing, collides with nothing, and
# affects no traffic even in the window where it exists or if cleanup is the
# thing that fails.
_validate_cloudflare_dns_write() {
    local token="$1" zone_id="$2" zone_name="$3"
    local probe_name="_gentian-preflight.${zone_name}"
    local url="https://api.cloudflare.com/client/v4/zones/${zone_id}/dns_records"
    local body code rec_id

    # No zone id means the walk matched a zone whose response carried none,
    # which Cloudflare does not do. The read result stands on its own rather
    # than failing an install over a probe that cannot be addressed.
    [[ -n "${zone_id}" ]] || return 0

    body="$(curl -s -w $'\n%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        -X POST -H @<(printf 'Authorization: Bearer %s\n' "${token}") -H "Content-Type: application/json" \
        --data "{\"type\":\"TXT\",\"name\":\"${probe_name}\",\"content\":\"gentian-os installer permission probe\",\"ttl\":60}" \
        "${url}" 2>/dev/null)" || body=$'\n000'
    code="${body##*$'\n'}"
    body="${body%$'\n'*}"

    if [[ "${code}" == "000" ]]; then
        _v_fail "${url}" "unreachable" \
            "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s"
        return 1
    fi

    # As elsewhere on this API, 200 with success:false is a real refusal.
    if [[ "${code}" != "200" ]] || \
       [[ "$(jq -r '.success // false' <<<"${body}" 2>/dev/null)" != "true" ]]; then
        _v_fail "${url}" "token cannot write DNS records in ${zone_name} (HTTP ${code})" \
            "$(jq -r '.errors[0].message // empty' <<<"${body}" 2>/dev/null)"
        error "  The token can READ this zone — that is what the check above"
        error "  confirmed — but reading is not the permission the platform"
        error "  needs. Every kernel and tenant hostname is a CNAME this token"
        error "  writes, so without Zone -> DNS -> Edit no name this cluster"
        error "  serves will ever resolve, and the failure appears at reconcile"
        error "  time rather than here."
        error "  Add Zone -> DNS -> Edit on ${zone_name} and re-enter the token."
        return 1
    fi

    # Clean up. A leftover TXT is harmless, so a failed delete warns rather than
    # failing an install over a record that resolves to nothing.
    rec_id="$(jq -r '.result.id // empty' <<<"${body}" 2>/dev/null || true)"
    if [[ -n "${rec_id}" ]]; then
        if ! curl -s -o /dev/null --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
            -X DELETE -H @<(printf 'Authorization: Bearer %s\n' "${token}") "${url}/${rec_id}" 2>/dev/null; then
            warn "Left the permission-probe record ${probe_name} behind; delete it by hand."
        fi
    fi
    return 0
}

# validate_infomaniak_dns <domain> <token>
#
# The Infomaniak API token of dnsProvider infomaniak, asked the three things
# the cluster will ask with it, one per scope:
#
#   dns:read     the zone the kernel domain lies in is one the token sees.
#                The kernel domain is a hostname and the zone a registrable
#                domain, so the labels are walked up, as cert-manager's
#                webhook does (GET /2/zones/<name>/exists).
#   domain:read  the account's domains can be listed, which is how
#                external-dns's webhook provider finds the zones.
#   dns:write    a TXT record under a name of ours is created and removed
#                again: the API has no "may I write" question, and a token
#                that only reads passes everything else.
#
# What the API answers is read off its envelope ({"result": "success" | "error",
# "data": ..., "error": {"code", "description"}}), which names a missing scope.
#
# The token goes to curl as a header file, so it is never on a command line.
# The process substitution sits on curl's own command line: bash closes one
# when the command that opened it ends, so made in an assignment it is gone
# before curl reads it.
_infomaniak_api() {   # <method> <path> <token> [json-body]
    local args=(-s -w $'\n%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT}" -X "$1"
        -H "Content-Type: application/json")
    [[ -n "${4:-}" ]] && args+=(--data "$4")
    curl "${args[@]}" -H @<(printf 'Authorization: Bearer %s\n' "$3") \
        "https://api.infomaniak.com$2" 2>/dev/null || printf '\n000'
}

_infomaniak_error() {   # <body> — "code: description", or nothing
    jq -r 'select(.error != null) | [.error.code, .error.description] | map(select(. != null and . != "")) | join(": ")' \
        <<<"$1" 2>/dev/null || true
}

validate_infomaniak_dns() {
    local name="$1" token="${2:-}" candidate answer code body url zone=""

    candidate="${name}"
    while [[ "${candidate}" == *.* ]]; do
        url="https://api.infomaniak.com/2/zones/${candidate}/exists"
        answer="$(_infomaniak_api GET "/2/zones/${candidate}/exists" "${token}")"
        code="${answer##*$'\n'}"; body="${answer%$'\n'*}"
        case "${code}" in
            000) _v_fail "${url}" "unreachable" "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s"
                 return 1 ;;
            401) _v_fail "${url}" "token rejected (HTTP 401)" "$(_infomaniak_error "${body}")"
                 return 1 ;;
        esac
        if [[ "$(jq -r '.result // empty' <<<"${body}" 2>/dev/null)" == "success" ]]; then
            if [[ "$(jq -r '.data' <<<"${body}" 2>/dev/null)" == "true" ]]; then
                zone="${candidate}"
                break
            fi
        elif [[ "$(jq -r '.error.code // empty' <<<"${body}" 2>/dev/null)" != "object_not_found" ]]; then
            # Not "no such zone": a refusal, which is the same for every name.
            _v_fail "${url}" "the token cannot read DNS zones (HTTP ${code})" "$(_infomaniak_error "${body}")"
            error "  The token needs the scopes domain:read, dns:read and dns:write."
            return 1
        fi
        # Two labels left and still nothing: the next strip is a public suffix.
        [[ "${candidate}" == *.*.* ]] || break
        candidate="${candidate#*.}"
    done

    if [[ -z "${zone}" ]]; then
        _v_fail "https://api.infomaniak.com/2/zones/${name}/exists" \
            "no Infomaniak DNS zone found for ${name}" \
            "the token authenticated, but none of ${name} up to the registrable domain is a zone of its account"
        return 1
    fi
    [[ "${zone}" != "${name}" ]] && info "  Infomaniak zone for ${name}: ${zone}"

    url="https://api.infomaniak.com/2/domains/domains"
    answer="$(_infomaniak_api GET "/2/domains/domains" "${token}")"
    code="${answer##*$'\n'}"; body="${answer%$'\n'*}"
    if [[ "$(jq -r '.result // empty' <<<"${body}" 2>/dev/null)" != "success" ]]; then
        _v_fail "${url}" "the token cannot list the account's domains (HTTP ${code})" "$(_infomaniak_error "${body}")"
        error "  external-dns finds the zones it writes through this list: without the"
        error "  scope domain:read no name this cluster serves is published."
        return 1
    fi

    local probe="_gentian-preflight" rec_id
    url="https://api.infomaniak.com/2/zones/${zone}/records"
    answer="$(_infomaniak_api POST "/2/zones/${zone}/records" "${token}" \
        "{\"source\":\"${probe}\",\"type\":\"TXT\",\"target\":\"gentian-os installer permission probe\",\"ttl\":300}")"
    code="${answer##*$'\n'}"; body="${answer%$'\n'*}"
    if [[ "$(jq -r '.result // empty' <<<"${body}" 2>/dev/null)" != "success" ]]; then
        _v_fail "${url}" "the token cannot write DNS records in ${zone} (HTTP ${code})" "$(_infomaniak_error "${body}")"
        error "  The token can read this zone, and reading is not what the platform"
        error "  needs: every certificate's challenge and every name the cluster serves"
        error "  is a record this token writes. Add the scope dns:write."
        return 1
    fi
    # A leftover TXT is harmless, so a failed removal warns.
    rec_id="$(jq -r '.data.id // empty' <<<"${body}" 2>/dev/null || true)"
    answer=""
    [[ -n "${rec_id}" ]] && answer="$(_infomaniak_api DELETE "/2/zones/${zone}/records/${rec_id}" "${token}")"
    if [[ "$(jq -r '.result // empty' <<<"${answer%$'\n'*}" 2>/dev/null)" != "success" ]]; then
        warn "Left the permission-probe record ${probe}.${zone} behind; delete it by hand."
    fi
    return 0
}

# _validate_cloudflare_tunnel_scope <token> <account_id>
#
# The second scope the same token needs, and the one nothing used to ask about.
#
# On a tunnel cluster the operator does more than write DNS records: it reads and
# rewrites the tunnel's ingress rules so a new tenant hostname reaches the
# gateway. Those endpoints are account-scoped, not zone-scoped, so a token
# holding exactly the DNS rights this validator has just confirmed still fails
# there with 1001 Not authorized — and not until a tenant is deployed, half an
# hour of retries after the install said it was finished.
#
# Two probes, because the cheap one does not discriminate. Listing an account's
# tunnels with a DNS-only token returns 200 and an EMPTY result rather than 403:
# the token can address the account, it simply cannot see the resource. An empty
# list is therefore ambiguous — a token with no tunnel permission and an account
# whose tunnel has not been created yet look identical. Only the configurations
# endpoint answers definitively, and it needs the tunnel's id, which exists once
# cloudflared is running. So: ask that when the id can be found, and say plainly
# that the answer is inconclusive when it cannot.
#
# Both are one authenticated GET, inside the curl-only ceiling bootstrap
# validators are held to. Neither proves the token may WRITE the configuration,
# because Cloudflare offers no way to ask that without writing.
_validate_cloudflare_tunnel_scope() {
    local token="$1" account_id="$2" tunnel_id url body code

    # static-ip clusters route through a load balancer and own no tunnel. Bare
    # ${NETWORK_MODE:-} on purpose: an unset value here means the claim does not
    # exist yet, on a first install, and the XRD's default is tunnel — so the
    # probe runs. A literal default would be a second opinion on the schema.
    [[ "${NETWORK_MODE:-}" == "static-ip" ]] && return 0

    # No account means the zone lookup matched without one, which is not a thing
    # Cloudflare does. Skipping is right: the DNS answer stands on its own.
    [[ -n "${account_id}" ]] || return 0

    tunnel_id="$(_cloudflare_tunnel_id)"

    if [[ -n "${tunnel_id}" ]]; then
        url="https://api.cloudflare.com/client/v4/accounts/${account_id}/cfd_tunnel/${tunnel_id}/configurations"
    else
        url="https://api.cloudflare.com/client/v4/accounts/${account_id}/cfd_tunnel?per_page=1"
    fi

    body="$(curl -s -w $'\n%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        -H @<(printf 'Authorization: Bearer %s\n' "${token}") "${url}" 2>/dev/null)" || body=$'\n000'
    code="${body##*$'\n'}"
    body="${body%$'\n'*}"

    if [[ "${code}" == "000" ]]; then
        _v_fail "${url}" "unreachable" \
            "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s"
        return 1
    fi

    # Cloudflare answers some authorization failures with 200 and success:false,
    # so the status alone is not the verdict.
    if [[ "${code}" == "200" && "$(jq -r '.success // false' <<<"${body}" 2>/dev/null)" == "true" ]]; then
        if [[ -n "${tunnel_id}" ]]; then
            return 0
        fi
        if [[ "$(jq -r '.result | length' <<<"${body}" 2>/dev/null || echo 0)" != "0" ]]; then
            return 0
        fi
        warn "Could not confirm this token may configure Cloudflare Tunnels."
        warn "  ${account_id} lists no tunnels, which happens both when none exists"
        warn "  yet and when the token has no Account -> Cloudflare One Connector:"
        warn "  cloudflared permission."
        warn "  On a networkMode: tunnel cluster the operator needs that permission to"
        warn "  route tenant hostnames; without it, tenants stall at TunnelIngressReady."
        return 0
    fi

    _v_fail "${url}" "token cannot read this account's Cloudflare Tunnel configuration (HTTP ${code})" \
        "$(jq -r '.errors[0].message // empty' <<<"${body}" 2>/dev/null)"
    error "  This cluster is networkMode: tunnel, so the operator rewrites the"
    error "  tunnel's ingress rules for every tenant hostname. That needs"
    error "  Account -> Cloudflare One Connector: cloudflared -> Edit on this"
    error "  token, in addition to the zone DNS rights it already has. Older"
    error "  accounts list the same permission as Cloudflare Tunnel."
    error "  Add the permission and re-enter the token, or set networkMode:"
    error "  static-ip on the Cluster claim if this cluster has no tunnel."
    return 1
}

# _cloudflare_tunnel_id — the running tunnel's id, when the cluster can name it.
#
# Best effort by design. On a first install nothing has been created yet and the
# answer is empty, which the caller handles; on a re-run against a live cluster
# — which is when this check earns its place, because the token is already in
# use and already failing — cloudflared's own credential names it. Read the same
# two Secrets, in the same order, as the seeding step that resolves the tunnel
# CNAME, so the two cannot disagree about which tunnel this cluster runs.
_cloudflare_tunnel_id() {
    local token_val id=""
    command -v kubectl >/dev/null 2>&1 || return 0

    token_val="$(kubectl get secret cf-tunnel -n default -o jsonpath='{.data.token}' 2>/dev/null \
        | base64 -d 2>/dev/null | base64 -d 2>/dev/null || true)"
    [[ -n "${token_val}" ]] && id="$(jq -r '.t // empty' <<<"${token_val}" 2>/dev/null || true)"

    if [[ -z "${id}" ]]; then
        id="$(kubectl get secret tunnel-credentials -n default -o jsonpath='{.data}' 2>/dev/null \
            | jq -r 'keys[0] // empty' 2>/dev/null | sed 's/\.json$//' || true)"
    fi
    printf '%s' "${id}"
}

# validate_image_tag <repository> <tag>
#
# A tag that does not exist is not discovered until kubelet has been retrying
# for hours. ImagePullBackOff names the image but nothing connects it back to
# the values file that chose the tag, and the visible symptom is somewhere else
# entirely — an operator that never starts, so a Gateway that is never created,
# so an install that waits out a timeout and reports success over a cluster with
# no ingress. One request answers it before anything is deployed.
validate_image_tag() {
    local repo="$1" tag="$2" registry path token code
    registry="${repo%%/*}"
    path="${repo#*/}"

    # ghcr.io is where the platform publishes. A mirror has its own auth, and
    # guessing at it would fail installs that are perfectly fine.
    if [[ "${registry}" != "ghcr.io" ]]; then
        info "Image tag check skipped: ${registry} is not ghcr.io."
        return 0
    fi

    token="$(curl -s --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        "https://ghcr.io/token?scope=repository:${path}:pull&service=ghcr.io" 2>/dev/null \
        | jq -r '.token // empty' 2>/dev/null || true)"
    if [[ -z "${token}" ]]; then
        warn "Could not get a ghcr.io pull token; skipping the image tag check."
        return 0
    fi

    code="$(curl -s -o /dev/null -w '%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        -H @<(printf 'Authorization: Bearer %s\n' "${token}") \
        -H "Accept: application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json" \
        "https://ghcr.io/v2/${path}/manifests/${tag}" 2>/dev/null || echo 000)"

    case "${code}" in
        200) return 0 ;;
        404)
            # Two very different 404s wear the same status. A tag shaped
            # <branch>-<sha> is the one the installer resolves from the
            # checkout's own commit, so it is not wrong -- it is early: CI
            # has not finished publishing that commit. Saying "there is no
            # stage-named tag" there sends somebody to edit a values file
            # when what they needed was to wait.
            case "${tag}" in
                *-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f])
                    _v_fail "${repo}:${tag}" "that commit has not been published yet" \
                        "this is the image of the commit this checkout is on. Wait for CI to finish building it, then run again — or set GENTIAN_OS_IMAGE_TAG to a tag that exists" ;;
                *)
                    _v_fail "${repo}:${tag}" "no such tag in the registry" \
                        "CI publishes v1.2.3 for a release, develop/main for a branch, and develop-abc1234 for a commit — there is no stage-named tag" ;;
            esac
            ;;
        000) warn "ghcr.io unreachable; skipping the image tag check for ${repo}:${tag}."
             return 0 ;;
        *)   warn "HTTP ${code} checking ${repo}:${tag}; continuing without the check."
             return 0 ;;
    esac
}

validate_oidc_discovery() {
    local url="$1" token="${2:-}" code auth=""
    [[ -n "${token}" ]] && auth="$(printf 'Authorization: Bearer %s' "${token}")"

    # GENTIAN_CURL_RESOLVE pins host:port:addr for this request, set by a caller
    # that has already resolved the name against the zone's own nameservers.
    # Without it this probe inherits the local resolver, which on the run that
    # prompted this held a negative for the A record — from the upstream router,
    # so flushing locally changed nothing — while the service was up and its
    # certificate valid. The probe would have reported the endpoint unreadable
    # for as long as that cache lived.
    local resolve=()
    [[ -n "${GENTIAN_CURL_RESOLVE:-}" ]] && resolve=(--resolve "${GENTIAN_CURL_RESOLVE}")

    code=$(curl -s -o /dev/null -w '%{http_code}' \
        --max-time "${GENTIAN_VALIDATE_TIMEOUT}" \
        "${resolve[@]}" -H @<(printf '%s' "${auth}") "${url}" 2>/dev/null) || code="000"

    case "${code}" in
        200) return 0 ;;
        401|403) _v_fail "${url}" "token rejected (HTTP ${code})" ;;
        000) _v_fail "${url}" "unreachable" \
                "no HTTP response within ${GENTIAN_VALIDATE_TIMEOUT}s" ;;
        *)   _v_fail "${url}" "unexpected response (HTTP ${code})" ;;
    esac
}

# =============================================================================
# tsig-secret — a TSIG key, and what its nameserver lets it do
#
# validate_tsig_secret <secret> [nameserver zone keyname algorithm]
#
# First its form: base64, and long enough to be an HMAC key -- 16 bytes, the
# same floor the custodian holds (tsigSecretShape in
# internal/custodian/validator.go). That catches the key's name pasted where
# the key belongs and a secret cut short in copying.
#
# Then, given the server and zone, it asks the server the two things the
# cluster will: a zone transfer (external-dns reads the zone that way) and a
# dynamic update (cert-manager's challenge and every record external-dns
# writes). The update adds a TXT record under the zone and removes it again.
#
# The one exception to the curl-or-openssl rule above, and an optional one: a
# TSIG-signed DNS message is beyond both, and dig and nsupdate are what sign
# one. The installer already reads DNS with dig where it finds it. Without them
# the form is all that is checked, said once, and a key the server refuses is
# reported by cert-manager when the wildcard is ordered.
# =============================================================================
validate_tsig_secret() {
    local secret="$1" nameserver="${2:-}" zone="${3:-}" keyname="${4:-}" alg="${5:-HMACSHA512}"
    local body pad bytes
    if [[ ! "${secret}" =~ ^[A-Za-z0-9+/]+={0,2}$ ]] || (( ${#secret} % 4 != 0 )); then
        _v_fail "the TSIG secret" "not base64" \
            "a TSIG key is entered as the nameserver prints it, not as its name"
        return 1
    fi
    body="${secret%%=*}"
    pad=$(( ${#secret} - ${#body} ))
    bytes=$(( ${#secret} * 3 / 4 - pad ))
    if (( bytes < 16 )); then
        _v_fail "the TSIG secret" "too short" \
            "it decodes to ${bytes} bytes; a TSIG key is at least 16"
        return 1
    fi

    [[ -n "${nameserver}" && -n "${zone}" && -n "${keyname}" ]] || return 0
    # The probe runs from this machine, not from the cluster. A server that
    # admits only the cluster's egress address refuses it while the cluster
    # itself would be let in; GENTIAN_TSIG_PROBE=0 then skips it, and the
    # failure message says so.
    [[ "${GENTIAN_TSIG_PROBE:-1}" == "0" ]] && return 0
    if ! command -v dig >/dev/null 2>&1 || ! command -v nsupdate >/dev/null 2>&1; then
        warn "dig and nsupdate are not both installed: the TSIG key's form is checked, not"
        warn "  whether ${nameserver} accepts it. A refusal shows when the wildcard is ordered."
        return 0
    fi
    _validate_tsig_server "${secret}" "${nameserver}" "${zone%.}" "${keyname%.}" "${alg}"
}

# _validate_tsig_server <secret> <nameserver> <zone> <keyname> <algorithm>
#
# The key goes to dig and nsupdate in a key file, 0600, never on the command
# line, where any user of the machine could read it from the process list.
_validate_tsig_server() {
    local secret="$1" nameserver="$2" zone="$3" keyname="$4" alg="$5"
    local host port dir keyfile out probe endpoint rc=0

    # The claim's form, which cert-manager reads: IP, IP:port, [v6] or [v6]:port.
    host="${nameserver}"; port=53
    if [[ "${host}" =~ ^\[(.*)\](:([0-9]+))?$ ]]; then
        host="${BASH_REMATCH[1]}"; port="${BASH_REMATCH[3]:-53}"
    elif [[ "${host}" =~ ^([^:]+):([0-9]+)$ ]]; then
        host="${BASH_REMATCH[1]}"; port="${BASH_REMATCH[2]}"
    fi
    endpoint="${host} port ${port}, zone ${zone}, key ${keyname}"

    # cert-manager's HMACSHA512 is BIND's hmac-sha512.
    alg="$(printf '%s' "${alg}" | tr '[:upper:]' '[:lower:]')"
    alg="${alg/hmacsha/hmac-sha}"

    dir="$(mktemp -d)" || return 1
    keyfile="${dir}/tsig.key"
    ( umask 077; printf 'key "%s" {\n\talgorithm %s;\n\tsecret "%s";\n};\n' \
        "${keyname}" "${alg}" "${secret}" > "${keyfile}" )

    # Zone transfer. A refused or unsigned transfer ends without the closing
    # SOA, so the answer is judged by the records and the comments together.
    out="$(dig -k "${keyfile}" -p "${port}" +time="${GENTIAN_VALIDATE_TIMEOUT}" +tries=1 \
        "@${host}" "${zone}" AXFR 2>&1)" || true
    if [[ "${out}" == *"no servers could be reached"* || "${out}" == *"connection refused"* \
        || "${out}" == *"timed out"* || "${out}" == *"couldn't get address"* ]]; then
        _v_fail "${endpoint}" "nameserver unreachable" \
            "no DNS answer over TCP within ${GENTIAN_VALIDATE_TIMEOUT}s; a zone transfer needs TCP ${port} from this machine and from the cluster"
        rc=1
    elif [[ "${out}" == *"tsig verify failure"* || "${out}" == *"BADKEY"* || "${out}" == *"BADSIG"* \
        || "${out}" == *"BADTIME"* ]]; then
        # A server that says why (BIND does).
        _v_fail "${endpoint}" "TSIG key rejected" \
            "the server does not know this key name, or the secret or algorithm differs from its own; BADTIME means this machine's clock is off"
        rc=1
    elif [[ "$(printf '%s\n' "${out}" | awk '$4=="SOA"' | wc -l)" -lt 2 ]]; then
        # PowerDNS does not say why: an unknown key, a wrong secret and a zone
        # that does not grant this key a transfer all come back as the same
        # unsigned refusal. Its log names the cause.
        _v_fail "${endpoint}" "zone transfer refused" \
            "the key name is not on the server, its secret or algorithm differs, or the zone does not allow this key a transfer (PowerDNS: TSIG-ALLOW-AXFR on the zone, and the cluster's egress address in allow-axfr-ips); the server's log says which. external-dns reads the zone by AXFR and cannot update or remove a record without it"
        rc=1
    fi

    # Dynamic update: add a TXT record and remove it again.
    if (( rc == 0 )); then
        probe="_gentian-probe-$$.${zone}."
        out="$(printf 'server %s %s\nzone %s.\nupdate add %s 60 TXT "gentian install probe"\nsend\nupdate delete %s TXT\nsend\n' \
            "${host}" "${port}" "${zone}" "${probe}" "${probe}" \
            | nsupdate -k "${keyfile}" -t "${GENTIAN_VALIDATE_TIMEOUT}" 2>&1)" || rc=1
        if (( rc != 0 )); then
            if [[ "${out}" == *"REFUSED"* || "${out}" == *"NOTAUTH"* || "${out}" == *"NOTZONE"* ]]; then
                _v_fail "${endpoint}" "dynamic update refused" \
                    "cert-manager and external-dns write records by RFC 2136 update; on PowerDNS set dnsupdate=yes, and on the zone TSIG-ALLOW-DNSUPDATE to this key and ALLOW-DNSUPDATE-FROM to the cluster's egress address (server said: $(printf '%s' "${out}" | tr '\n' ' ' | cut -c1-160))"
            else
                _v_fail "${endpoint}" "dynamic update failed" \
                    "$(printf '%s' "${out}" | tr '\n' ' ' | cut -c1-200)"
            fi
        else
            info "  ${zone} at ${host}:${port}: zone transfer and dynamic update accepted for key ${keyname}"
        fi
    fi
    rm -rf "${dir}"
    if (( rc != 0 )); then
        error "  The check ran from this machine. If the nameserver admits only the"
        error "  cluster's egress address, that refusal is expected: export"
        error "  GENTIAN_TSIG_PROBE=0 and re-run to check the key's form only."
    fi
    return "${rc}"
}

# =============================================================================
# Dispatch
# =============================================================================

# run_validator <type> [args...] — dispatch by spec.validate.type.
#
# An unknown type is an error rather than a pass: silently accepting a
# credential the catalog asked to have checked is the failure this file
# exists to prevent.
run_validator() {
    local type="$1"; shift
    case "${type}" in
        noop)           return 0 ;;
        oci-registry)   validate_oci_registry "$@" ;;
        git-https)      validate_git_https "$@" ;;
        oidc-discovery) validate_oidc_discovery "$@" ;;
        cloudflare-dns) validate_cloudflare_dns "$@" ;;
        infomaniak-dns) validate_infomaniak_dns "$@" ;;
        cloudflare-tunnel) validate_cloudflare_tunnel "$@" ;;
        tsig-secret)    validate_tsig_secret "$@" ;;
        *)
            error "Unknown validator type '${type}'."
            error "  Bootstrap validators are curl/openssl only; anything else is phase: runtime."
            return 1
            ;;
    esac
}
