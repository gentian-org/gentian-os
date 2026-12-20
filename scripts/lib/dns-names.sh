#!/usr/bin/env bash
# =============================================================================
# scripts/lib/dns-names.sh — records that keep external-dns off a name
# =============================================================================
# external-dns runs with the TXT registry: next to every record it writes it
# keeps a marker, a TXT record at _extdns-<type>.<name> that names the owner
# (kernel/values/external-dns.yaml, txtPrefix). It creates a record only at a
# name where every record it finds is one it owns. One record it does not own
# at a name, and nothing is ever published there; the refusal is logged at
# debug level only, and the log says every record is up to date.
#
# Zones come with such records. Infomaniak puts TXT "v=spf1 -all" at the apex
# of every new zone, so a cluster whose kernel domain is the apex never got
# its apex A record. A record left from an earlier setup, or one owned by
# another cluster id, does the same at any name.
#
# So before anything is published, the installer reads the zone, names every
# record at a name this cluster publishes that external-dns does not own for
# it, and asks per record whether to delete it. It deletes nothing without
# that answer. Without one (GENTIAN_NONINTERACTIVE=1, or "no"), the install
# stops until the record is removed by hand.
#
# A record that already points where external-dns would point the name (the
# tunnel's <id>.cfargotunnel.com, or NODE_IP on a static-ip cluster) is the
# exception: the name resolves to this cluster as it is. Such a record, left
# by an earlier owner id or made by hand, is reported and the install goes on.
#
# Every provider that runs external-dns is read: cloudflare and infomaniak
# through their APIs with the token just validated, rfc2136 by zone transfer
# and dynamic update with the TSIG key (dig and nsupdate, as its validator).
# =============================================================================

[[ -n "${GENTIAN_DNS_NAMES_LOADED:-}" ]] && return 0
GENTIAN_DNS_NAMES_LOADED=1

# The record types external-dns manages here, and so the ones that block it.
GENTIAN_DNS_MANAGED_TYPES="A AAAA CNAME TXT MX"

# dns_published_names <kernel domain> — the kernel's own names, one per line:
# the hosts the edge serves for the kernel (kernelServedHosts in
# internal/controller/served_hosts.go), the www redirect
# (kernel_gateway_routes.go) and the TURN edge (turn_edge.go). The bare
# domain also carries the mail domain's MX and SPF. A tenant's names are made
# later, by the operator, and are not known here.
dns_published_names() {
    local d="$1" h
    [[ -n "${d}" ]] || return 0
    for h in "" www. desktop. platform. id. argocd. turn.; do
        printf '%s%s\n' "${h}" "${d}"
    done
}

# dns_foreign_records <owner> <names> — from the zone's records on stdin, one
# per line as "id<TAB>name<TAB>type<TAB>value", the ones at a name in <names>
# (one per line) that external-dns does not own for <owner>. Each comes out as
# its input line with a fifth field: the owner its marker names, empty when
# it has none. Names compare without case and without a trailing dot.
#
# A marker of any owner counts as owned when <owner> is empty.
dns_foreign_records() {
    local owner="$1" names="$2"
    awk -F'\t' -v OFS='\t' -v owner="${owner}" -v names="${names}" -v types="${GENTIAN_DNS_MANAGED_TYPES}" '
        function norm(n) { n = tolower(n); sub(/\.$/, "", n); return n }
        BEGIN {
            split(names, ns, "\n"); for (i in ns) if (ns[i] != "") want[norm(ns[i])] = 1
            split(types, ts, " "); for (i in ts) managed[ts[i]] = 1
        }
        {
            n = norm($2); t = toupper($3); v = $4
            if (t == "TXT" && index(v, "heritage=external-dns") > 0) {
                o = ""
                if (match(v, /external-dns\/owner=[^,"]*/)) o = substr(v, RSTART + 19, RLENGTH - 19)
                marker[n] = (n in marker) ? marker[n] : o
                next
            }
            if (!(n in want) || !(t in managed)) next
            rec[++count] = $1 OFS n OFS t OFS v
            key[count] = "_extdns-" tolower(t) "." n
        }
        END {
            for (i = 1; i <= count; i++) {
                k = key[i]
                if (k in marker && (owner == "" || marker[k] == owner)) continue
                print rec[i], (k in marker) ? marker[k] : ""
            }
        }'
}

# dns_cluster_targets — what external-dns points this cluster's names at, one
# per line: <id>.cfargotunnel.com on a cluster reached through a Cloudflare
# Tunnel, NODE_IP on a static-ip one. Empty while it is not known, as on a
# first install before the tunnel's Secret exists.
dns_cluster_targets() {
    local id
    if [[ "$(_edge_ingress_provider)" == "cf-tunnel" ]]; then
        id="$(_cloudflare_tunnel_id)"
        [[ -n "${id}" ]] && printf '%s.cfargotunnel.com\n' "${id}"
    elif [[ "${NETWORK_MODE:-tunnel}" == "static-ip" && -n "${NODE_IP:-}" ]]; then
        printf '%s\n' "${NODE_IP}"
    fi
    return 0
}

# dns_records_at_targets <targets> [--not] — of the records on stdin, as
# dns_foreign_records prints them, the A, AAAA and CNAME records whose value is
# one of <targets> (one per line); with --not, every other one. Values compare
# without case and without a trailing dot.
dns_records_at_targets() {
    awk -F'\t' -v targets="$1" -v invert="${2:-}" '
        function norm(v) { v = tolower(v); sub(/\.$/, "", v); return v }
        BEGIN { split(targets, ts, "\n"); for (i in ts) if (ts[i] != "") target[norm(ts[i])] = 1 }
        NF == 0 { next }
        {
            t = toupper($3)
            here = (t == "A" || t == "AAAA" || t == "CNAME") && (norm($4) in target)
            if (here != (invert == "--not")) print
        }'
}

# --- reading and deleting, per provider ----------------------------------------

# _dns_cf <method> <path> <token> — the Cloudflare API, the token in a header file.
_dns_cf() {
    curl -s -w $'\n%{http_code}' --max-time "${GENTIAN_VALIDATE_TIMEOUT:-15}" -X "$1" \
        -H @<(printf 'Authorization: Bearer %s\n' "$3") \
        "https://api.cloudflare.com/client/v4$2" 2>/dev/null || printf '\n000'
}

# _dns_cf_zone <name> <token> — "<zone id> <zone>" of the zone enclosing <name>.
_dns_cf_zone() {
    local candidate="$1" answer id
    while [[ "${candidate}" == *.* ]]; do
        answer="$(_dns_cf GET "/zones?name=${candidate}" "$2")"
        id="$(jq -r '.result[0].id // empty' <<<"${answer%$'\n'*}" 2>/dev/null || true)"
        [[ -n "${id}" ]] && { printf '%s %s\n' "${id}" "${candidate}"; return 0; }
        [[ "${candidate}" == *.*.* ]] || break
        candidate="${candidate#*.}"
    done
    return 1
}

_dns_records_cloudflare() {   # <zone id> <token>
    local page=1 pages=1 answer body
    while (( page <= pages )); do
        answer="$(_dns_cf GET "/zones/$1/dns_records?per_page=1000&page=${page}" "$2")"
        body="${answer%$'\n'*}"
        [[ "$(jq -r '.success // false' <<<"${body}" 2>/dev/null)" == "true" ]] || return 1
        jq -r '.result[] | [.id, .name, .type, (.content | gsub("\t"; " "))] | @tsv' <<<"${body}" \
            | awk -F'\t' -v OFS='\t' '{ if ($3 == "TXT") { gsub(/^"|"$/, "", $4); gsub(/" "/, "", $4) } print }'
        pages="$(jq -r '.result_info.total_pages // 1' <<<"${body}" 2>/dev/null || echo 1)"
        page=$(( page + 1 ))
    done
}

_dns_delete_cloudflare() {   # <zone id> <token> <record id>
    local answer
    answer="$(_dns_cf DELETE "/zones/$1/dns_records/$3" "$2")"
    [[ "$(jq -r '.success // false' <<<"${answer%$'\n'*}" 2>/dev/null)" == "true" ]]
}

# _dns_ik_zone <name> <token> — the Infomaniak zone enclosing <name>.
_dns_ik_zone() {
    local candidate="$1" answer
    while [[ "${candidate}" == *.* ]]; do
        answer="$(_infomaniak_api GET "/2/zones/${candidate}/exists" "$2")"
        if [[ "$(jq -r '.data // empty' <<<"${answer%$'\n'*}" 2>/dev/null)" == "true" ]]; then
            printf '%s\n' "${candidate}"
            return 0
        fi
        [[ "${candidate}" == *.*.* ]] || break
        candidate="${candidate#*.}"
    done
    return 1
}

# Infomaniak names a record relative to its zone, and the apex ".".
_dns_records_infomaniak() {   # <zone> <token>
    local answer body
    answer="$(_infomaniak_api GET "/2/zones/$1/records" "$2")"
    body="${answer%$'\n'*}"
    [[ "$(jq -r '.result // empty' <<<"${body}" 2>/dev/null)" == "success" ]] || return 1
    jq -r --arg zone "$1" '.data[]
        | [(.id | tostring),
           (if .source == "." or .source == "" or .source == "@" then $zone
            elif (.source | ascii_downcase | endswith("." + $zone)) then .source
            else .source + "." + $zone end),
           .type, (.target | gsub("\t"; " "))] | @tsv' <<<"${body}" \
        | awk -F'\t' -v OFS='\t' '{ if ($3 == "TXT") { gsub(/^"|"$/, "", $4); gsub(/" "/, "", $4) } print }'
}

_dns_delete_infomaniak() {   # <zone> <token> <record id>
    local answer
    answer="$(_infomaniak_api DELETE "/2/zones/$1/records/$3" "$2")"
    [[ "$(jq -r '.result // empty' <<<"${answer%$'\n'*}" 2>/dev/null)" == "success" ]]
}

# rfc2136: the key goes to dig and nsupdate in a 0600 file, as in
# _validate_tsig_server. The record's "id" is its data, which is what a
# dynamic update deletes one record of a set by.
_dns_tsig_keyfile() {   # <dir> <keyname> <algorithm> <secret>
    local alg
    alg="$(printf '%s' "$3" | tr '[:upper:]' '[:lower:]')"
    alg="${alg/hmacsha/hmac-sha}"
    ( umask 077; printf 'key "%s" {\n\talgorithm %s;\n\tsecret "%s";\n};\n' "$2" "${alg}" "$4" > "$1/tsig.key" )
}

_dns_hostport() {   # <nameserver> — "host port"
    local host="$1" port=53
    if [[ "${host}" =~ ^\[(.*)\](:([0-9]+))?$ ]]; then
        host="${BASH_REMATCH[1]}"; port="${BASH_REMATCH[3]:-53}"
    elif [[ "${host}" =~ ^([^:]+):([0-9]+)$ ]]; then
        host="${BASH_REMATCH[1]}"; port="${BASH_REMATCH[2]}"
    fi
    printf '%s %s\n' "${host}" "${port}"
}

_dns_records_rfc2136() {   # <nameserver> <zone> <keyname> <algorithm> <secret>
    local dir host port out rc=0
    read -r host port <<<"$(_dns_hostport "$1")"
    dir="$(mktemp -d)" || return 1
    _dns_tsig_keyfile "${dir}" "$3" "$4" "$5"
    out="$(dig -k "${dir}/tsig.key" -p "${port}" +time="${GENTIAN_VALIDATE_TIMEOUT:-15}" +tries=1 \
        +nocomments +nocmd +nostats "@${host}" "${2%.}" AXFR 2>/dev/null)" || rc=1
    rm -rf "${dir}"
    (( rc == 0 )) || return 1
    printf '%s\n' "${out}" | awk -v OFS='\t' '
        /^;/ || NF < 5 { next }
        $3 != "IN" { next }
        {
            data = $5; for (i = 6; i <= NF; i++) data = data " " $i
            value = data
            if ($4 == "TXT") { gsub(/^"|"$/, "", value); gsub(/" "/, "", value) }
            print data, $1, $4, value
        }'
}

_dns_delete_rfc2136() {   # <nameserver> <zone> <keyname> <algorithm> <secret> <name> <type> <data>
    local dir host port rc=0
    read -r host port <<<"$(_dns_hostport "$1")"
    dir="$(mktemp -d)" || return 1
    _dns_tsig_keyfile "${dir}" "$3" "$4" "$5"
    printf 'server %s %s\nzone %s.\nupdate delete %s. %s %s\nsend\n' \
        "${host}" "${port}" "${2%.}" "${6%.}" "$7" "$8" \
        | nsupdate -k "${dir}/tsig.key" -t "${GENTIAN_VALIDATE_TIMEOUT:-15}" >/dev/null 2>&1 || rc=1
    rm -rf "${dir}"
    return "${rc}"
}

# --- the check -------------------------------------------------------------------

# _dns_list_records — the records on stdin, as dns_foreign_records prints them,
# one warning line each.
_dns_list_records() {
    local id name type value marker
    while IFS=$'\t' read -r id name type value marker; do
        if [[ -n "${marker}" ]]; then
            warn "  ${name}  ${type}  ${value}   (owned by external-dns of cluster '${marker}')"
        else
            warn "  ${name}  ${type}  ${value}"
        fi
    done
}

# check_dns_names_free — the install's check, for the configured provider.
# Returns 0 when nothing at a published name is in external-dns's way (or the
# provider runs no external-dns), and 1 when a record stays.
check_dns_names_free() {
    local provider kd owner names records foreign zone="" zone_id="" ik_var tsig_var
    local ns="" tsig_zone="" keyname="" alg="" secret="" token=""
    provider="$(_dns_provider)"
    kd="${KERNEL_DOMAIN:-}"
    owner="${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}"
    [[ -n "${kd}" ]] || return 0
    names="$(dns_published_names "${kd}")"

    case "${provider}" in
        cloudflare)
            token="${CF_API_TOKEN:-}"
            [[ -n "${token}" ]] || return 0
            read -r zone_id zone <<<"$(_dns_cf_zone "${CF_ZONE_NAME:-${kd}}" "${token}" || true)"
            ;;
        infomaniak)
            ik_var="$(_env_var_for acme-dns-infomaniak api-token)"
            [[ -n "${ik_var}" ]] && token="${!ik_var:-}"
            [[ -n "${token}" ]] || return 0
            zone="$(_dns_ik_zone "${kd}" "${token}" || true)"
            ;;
        rfc2136)
            tsig_var="$(_env_var_for acme-dns-rfc2136 tsig-secret)"
            [[ -n "${tsig_var}" ]] && secret="${!tsig_var:-}"
            ns="$(_dns_param nameserver || true)"; tsig_zone="$(_dns_param zone || true)"
            keyname="$(_dns_param tsigKeyName || true)"; alg="$(_dns_param tsigAlgorithm || echo HMACSHA512)"
            [[ -n "${secret}" && -n "${ns}" && -n "${tsig_zone}" && -n "${keyname}" ]] || return 0
            if [[ "${GENTIAN_TSIG_PROBE:-1}" == "0" ]] || ! command -v dig >/dev/null 2>&1 \
                || ! command -v nsupdate >/dev/null 2>&1; then
                warn "The zone ${tsig_zone} is not read from this machine, so records that keep"
                warn "  external-dns from publishing a name of this cluster are not looked for."
                return 0
            fi
            zone="${tsig_zone%.}"
            ;;
        *) return 0 ;;
    esac

    case "${provider}" in
        cloudflare) [[ -n "${zone_id}" ]] && records="$(_dns_records_cloudflare "${zone_id}" "${token}")" ;;
        infomaniak) [[ -n "${zone}" ]] && records="$(_dns_records_infomaniak "${zone}" "${token}")" ;;
        rfc2136)    records="$(_dns_records_rfc2136 "${ns}" "${zone}" "${keyname}" "${alg}" "${secret}")" ;;
    esac || records=""
    if [[ -z "${zone}" || -z "${records}" ]]; then
        warn "Could not read the zone of ${kd}: records that keep external-dns from"
        warn "  publishing a name of this cluster are not looked for."
        return 0
    fi

    local id name type value marker left=0 targets here
    foreign="$(dns_foreign_records "${owner}" "${names}" <<<"${records}")"
    targets="$(dns_cluster_targets)"
    here="$(dns_records_at_targets "${targets}" <<<"${foreign}")"
    foreign="$(dns_records_at_targets "${targets}" --not <<<"${foreign}")"

    if [[ -n "${here}" ]]; then
        warn "Records in ${zone} that point at this cluster, not owned by its external-dns:"
        _dns_list_records <<<"${here}"
        warn "  They resolve to this cluster, so the install goes on. external-dns will not"
        warn "  change or remove them; delete them at the DNS provider to let it take them over."
    fi
    if [[ -z "${foreign}" ]]; then
        [[ -n "${here}" ]] || info "  No record in ${zone} keeps external-dns from publishing this cluster's names."
        return 0
    fi

    warn "Records in ${zone} at names this cluster publishes, not owned by it:"
    _dns_list_records <<<"${foreign}"
    warn "external-dns publishes nothing at a name that holds a record it does not own:"
    warn "  while these stay, the names above do not resolve to this cluster."

    local answer
    while IFS=$'\t' read -r id name type value marker <&3; do
        answer=""
        if [[ "${GENTIAN_NONINTERACTIVE:-0}" != "1" ]]; then
            read -rp "  Delete ${name} ${type} ${value}? [y/N] " answer || answer=""
        fi
        if [[ "${answer}" != [yY] && "${answer}" != [yY][eE][sS] ]]; then
            left=$(( left + 1 ))
            continue
        fi
        if case "${provider}" in
            cloudflare) _dns_delete_cloudflare "${zone_id}" "${token}" "${id}" ;;
            infomaniak) _dns_delete_infomaniak "${zone}" "${token}" "${id}" ;;
            rfc2136)    _dns_delete_rfc2136 "${ns}" "${zone}" "${keyname}" "${alg}" "${secret}" "${name}" "${type}" "${id}" ;;
        esac; then
            success "  Deleted ${name} ${type} ${value}"
        else
            error "  Could not delete ${name} ${type} ${value}"
            left=$(( left + 1 ))
        fi
    done 3<<<"${foreign}"

    if (( left > 0 )); then
        error "${left} record(s) at names this cluster publishes stay in ${zone}."
        error "  Delete them at the DNS provider and re-run the installer."
        return 1
    fi
    return 0
}
