#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-dns-names.sh
# =============================================================================
# Records that keep external-dns off a name this cluster publishes
# (scripts/lib/dns-names.sh). Held here, with no cluster and no network:
#
#   - which records count: a managed type at a published name that no marker
#     of this cluster's owns; a marker, another name or an NS record does not;
#   - each provider that runs external-dns reads its zone and deletes the
#     record asked about, against a stand-in for its API or server;
#   - nothing is deleted without a yes, and a record that stays stops the
#     install, with or without a terminal;
#   - a record that already points at this cluster's tunnel or NODE_IP is
#     reported and does not stop it.
# =============================================================================
# Checks are strings handed to eval; child shells expand their own variables.
# shellcheck disable=SC2016,SC2034
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

for tool in jq awk; do
    command -v "${tool}" >/dev/null || { echo "${tool} required"; exit 1; }
done

echo ""
echo "DNS names: records external-dns does not own at the names this cluster publishes"
echo ""

SB="$(mktemp -d)"
trap 'rm -rf "${SB}"' EXIT
mkdir -p "${SB}/home" "${SB}/bin"

run() { # [VAR=value ...] -- <script>
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    env -i HOME="${SB}/home" PATH="${SB}/bin:${PATH}" SCRIPT_DIR="${REPO}" STATE="${SB}" \
        KERNEL_DOMAIN=example.org GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1 \
        ${envs[@]+"${envs[@]}"} \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; '"$1" 2>&1 \
        | sed 's/\x1b\[[0-9;]*m//g'
}

# --- which records count ---------------------------------------------------------
names="$(run -- 'dns_published_names example.org')"
check "the published names are the bare domain and the kernel's hosts under it" \
    '[[ "$(tr "\n" " " <<<"${names}")" == "example.org www.example.org desktop.example.org platform.example.org id.example.org argocd.example.org turn.example.org " ]]' "${names}"

T=$'\t'
zone="1${T}example.org${T}TXT${T}v=spf1 -all
2${T}example.org.${T}NS${T}ns1.example.net.
3${T}id.example.org${T}A${T}192.0.2.1
4${T}_extdns-a.id.example.org${T}TXT${T}heritage=external-dns,external-dns/owner=c1,external-dns/resource=crd/x
5${T}WWW.example.org${T}CNAME${T}example.org
6${T}_extdns-cname.www.example.org${T}TXT${T}heritage=external-dns,external-dns/owner=old-cluster
7${T}shop.example.org${T}A${T}192.0.2.9
8${T}platform.example.org${T}MX${T}10 mx.example.net."
printf '%s\n' "${zone}" > "${SB}/zone.tsv"
out="$(run -- 'dns_foreign_records c1 "$(dns_published_names example.org)" < "${STATE}/zone.tsv"')"
check "the apex TXT with no marker is foreign, its owner empty" \
    '[[ "${out}" == *"1${T}example.org${T}TXT${T}v=spf1 -all${T}"$'"'"'\n'"'"'* ]]' "${out}"
check "a record another cluster owns is foreign, and that cluster is named" \
    '[[ "${out}" == *"5${T}www.example.org${T}CNAME${T}example.org${T}old-cluster"* ]]' "${out}"
check "an MX with no marker at a published name is foreign" \
    '[[ "${out}" == *"8${T}platform.example.org${T}MX"* ]]' "${out}"
check "and nothing else: not this cluster's own record, its markers, an NS, nor a name it does not publish" \
    '[[ "$(wc -l <<<"${out}")" == 3 && "${out}" != *"192.0.2.1"* && "${out}" != *"shop"* && "${out}" != *"NS"* && "${out}" != *"heritage"* ]]' "${out}"
out="$(run -- 'dns_foreign_records c1 "$(dns_published_names example.org)" < /dev/null')"
check "an empty zone has nothing in the way" '[[ -z "${out}" ]]' "${out}"

# --- records that already point at this cluster ----------------------------------
# kubectl plays the cluster: the tunnel's Secret holds TEST_TUNNEL_ID when it is set.
cat > "${SB}/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
[[ -n "${TEST_TUNNEL_ID:-}" && " $* " == *" cf-tunnel "* ]] || exit 1
printf '{"a":"acct","t":"%s","s":"x"}' "${TEST_TUNNEL_ID}" | base64 -w0 | base64 -w0
STUB
chmod +x "${SB}/bin/kubectl"
out="$(run TEST_TUNNEL_ID=t1 -- 'dns_cluster_targets')"
check "a tunnel cluster's target is the tunnel's cfargotunnel.com name, read from its Secret" '[[ "${out}" == "t1.cfargotunnel.com" ]]' "${out}"
out="$(run -- 'dns_cluster_targets')"
check "without the tunnel's Secret there is no target yet" '[[ -z "${out}" ]]' "${out}"
out="$(run NETWORK_MODE=static-ip NODE_IP=192.0.2.50 TEST_TUNNEL_ID=t1 -- 'dns_cluster_targets')"
check "a static-ip cluster's target is NODE_IP, and no tunnel" '[[ "${out}" == "192.0.2.50" ]]' "${out}"

foreign="1${T}example.org${T}CNAME${T}T1.cfargotunnel.com.${T}
2${T}www.example.org${T}CNAME${T}t1.cfargotunnel.com${T}old-id
3${T}id.example.org${T}CNAME${T}t2.cfargotunnel.com${T}
4${T}example.org${T}TXT${T}t1.cfargotunnel.com${T}
5${T}platform.example.org${T}A${T}192.0.2.50${T}"
printf '%s\n' "${foreign}" > "${SB}/foreign.tsv"
here="$(run -- 'dns_records_at_targets "t1.cfargotunnel.com" < "${STATE}/foreign.tsv" | cut -f1 | tr "\n" " "')"
rest="$(run -- 'dns_records_at_targets "t1.cfargotunnel.com" --not < "${STATE}/foreign.tsv" | cut -f1 | tr "\n" " "')"
check "a CNAME to the target is at it, whatever its case, trailing dot or old owner" '[[ "${here}" == "1 2 " ]]' "${here}"
check "another tunnel, a TXT with the same text and an address are not" '[[ "${rest}" == "3 4 5 " ]]' "${rest}"
here="$(run -- 'dns_records_at_targets "192.0.2.50" < "${STATE}/foreign.tsv" | cut -f1')"
check "an A record at NODE_IP is at the target" '[[ "${here}" == "5" ]]' "${here}"
here="$(run -- 'dns_records_at_targets "" < "${STATE}/foreign.tsv"')"
check "with no target known, no record is at it" '[[ -z "${here}" ]]' "${here}"

# --- infomaniak --------------------------------------------------------------------
# curl plays the API: example.org is the account's zone, with Infomaniak's
# apex TXT and one record of this cluster's. Every call is recorded.
cat > "${SB}/bin/curl" <<'STUB'
#!/usr/bin/env bash
method=GET; url=""; auth=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -X) method="$2"; shift ;;
        -H) [[ "$2" == @* ]] && auth="$(cat "${2#@}" 2>/dev/null)"; shift ;;
        -w|--max-time|--data) shift ;;
        http*) url="$1" ;;
    esac
    shift
done
[[ "${auth}" == "Authorization: Bearer tok" ]] || { printf '{}\n401'; exit 0; }
case "${url}" in
    https://api.infomaniak.com*) path="${url#https://api.infomaniak.com}"
        echo "${method} ${path}" >> "${STATE}/calls"
        case "${method} ${path}" in
            "GET /2/zones/example.org/exists") printf '{"result":"success","data":true}\n200' ;;
            "GET /2/zones/example.org/records")
                printf '%s\n200' '{"result":"success","data":[
                    {"id":33809210,"source":".","type":"TXT","target":"\"v=spf1 -all\""},
                    {"id":11,"source":".","type":"NS","target":"ns11.infomaniak.ch."},
                    {"id":12,"source":"id","type":"A","target":"192.0.2.1"},
                    {"id":13,"source":"_extdns-a.id","type":"TXT","target":"\"heritage=external-dns,external-dns/owner=c1\""}]}' ;;
            "DELETE /2/zones/example.org/records/33809210") printf '{"result":"success","data":true}\n200' ;;
            *) printf '{"result":"error","error":{"code":"unexpected"}}\n500' ;;
        esac ;;
    https://api.cloudflare.com*) path="${url#https://api.cloudflare.com/client/v4}"
        echo "${method} ${path}" >> "${STATE}/calls"
        case "${method} ${path}" in
            "GET /zones?name=example.org") printf '{"success":true,"result":[{"id":"z1"}]}\n200' ;;
            "GET /zones?name="*) printf '{"success":true,"result":[]}\n200' ;;
            "GET /zones/z1/dns_records?per_page=1000&page=1")
                printf '%s\n200' '{"success":true,"result_info":{"total_pages":1},"result":[
                    {"id":"r1","name":"www.example.org","type":"CNAME","content":"'"${CF_WWW_TARGET:-old.example.net}"'"},
                    {"id":"r2","name":"_extdns-cname.www.example.org","type":"TXT","content":"\"heritage=external-dns,external-dns/owner=old-cluster\""},
                    {"id":"r3","name":"blog.example.org","type":"A","content":"192.0.2.7"}]}' ;;
            "DELETE /zones/z1/dns_records/r1") printf '{"success":true,"result":{"id":"r1"}}\n200' ;;
            *) printf '{"success":false}\n500' ;;
        esac ;;
esac
STUB
chmod +x "${SB}/bin/curl"

checked() { # <stdin for the prompts> [VAR=value ...] — the check's output, status and calls
    local answers="$1"; shift
    : > "${SB}/calls"
    run "$@" -- 'check_dns_names_free; echo "rc=$?"' <<<"${answers}"
    echo "calls=$(tr '\n' ',' < "${SB}/calls")"
}

out="$(checked "" DNS_PROVIDER=infomaniak GENTIAN_DNS_API_TOKEN=tok GENTIAN_NONINTERACTIVE=1)"
check "infomaniak: the unowned apex TXT is reported before the install goes on" \
    '[[ "${out}" == *"Records in example.org at names this cluster publishes"* && "${out}" == *"example.org  TXT  v=spf1 -all"* ]]' "${out}"
check "without a terminal it is not deleted, and the install stops" \
    '[[ "${out}" == *"rc=1"* && "${out}" != *"DELETE"* && "${out}" == *"Delete them at the DNS provider and re-run"* ]]' "${out}"
out="$(checked "n" DNS_PROVIDER=infomaniak GENTIAN_DNS_API_TOKEN=tok)"
check "answered no, it stays and the install stops" '[[ "${out}" == *"rc=1"* && "${out}" != *"DELETE"* ]]' "${out}"
out="$(checked "y" DNS_PROVIDER=infomaniak GENTIAN_DNS_API_TOKEN=tok)"
check "answered yes, that record is deleted, and only that one, and the install goes on" \
    '[[ "${out}" == *"rc=0"* && "${out}" == *"Deleted example.org TXT v=spf1 -all"* &&
        "${out}" == *"calls=GET /2/zones/example.org/exists,GET /2/zones/example.org/records,DELETE /2/zones/example.org/records/33809210,"* ]]' "${out}"

# --- cloudflare --------------------------------------------------------------------
out="$(checked "" DNS_PROVIDER=cloudflare CF_API_TOKEN=tok KERNEL_DOMAIN=k.example.org GENTIAN_NONINTERACTIVE=1)"
check "cloudflare: names are the kernel domain's: www of the zone above a deeper kernel domain is not in the way" \
    '[[ "${out}" != *"www.k."* && "${out}" == *"rc=0"* ]]' "${out}"
out="$(checked "" DNS_PROVIDER=cloudflare CF_API_TOKEN=tok GENTIAN_NONINTERACTIVE=1)"
check "cloudflare: a record of another cluster at www is reported with its owner, and stops the install" \
    '[[ "${out}" == *"www.example.org  CNAME  old.example.net   (owned by external-dns of cluster '"'"'old-cluster'"'"')"* && "${out}" == *"rc=1"* && "${out}" != *"blog"* ]]' "${out}"
out="$(checked "yes" DNS_PROVIDER=cloudflare CF_API_TOKEN=tok)"
check "cloudflare: answered yes, it is deleted by its id" \
    '[[ "${out}" == *"rc=0"* && "${out}" == *"DELETE /zones/z1/dns_records/r1,"* ]]' "${out}"
out="$(checked "" DNS_PROVIDER=cloudflare CF_API_TOKEN=tok TEST_TUNNEL_ID=t1 CF_WWW_TARGET=t1.cfargotunnel.com GENTIAN_NONINTERACTIVE=1)"
check "cloudflare: another cluster id's record that points at this cluster's tunnel is reported, not asked about, and the install goes on" \
    '[[ "${out}" == *"point at this cluster, not owned by its external-dns"* && "${out}" == *"www.example.org  CNAME  t1.cfargotunnel.com   (owned by external-dns of cluster '"'"'old-cluster'"'"')"* &&
        "${out}" == *"rc=0"* && "${out}" != *"Delete www"* && "${out}" != *"DELETE"* && "${out}" != *"No record in"* ]]' "${out}"
out="$(checked "" DNS_PROVIDER=cloudflare CF_API_TOKEN=tok TEST_TUNNEL_ID=t2 CF_WWW_TARGET=t1.cfargotunnel.com GENTIAN_NONINTERACTIVE=1)"
check "cloudflare: one that points at another tunnel still stops it" \
    '[[ "${out}" == *"rc=1"* && "${out}" != *"point at this cluster"* ]]' "${out}"

# --- rfc2136 -----------------------------------------------------------------------
# dig answers the zone transfer, nsupdate records the update it is sent, and
# both are handed the key in a file.
cat > "${SB}/bin/dig" <<'STUB'
#!/usr/bin/env bash
for a in "$@"; do [[ "$a" == -k ]] && key=1; done
[[ -n "${key:-}" ]] || exit 9
cat <<'ZONE'
example.org.		3600	IN	SOA	ns1.example.org. h.example.org. 1 2 3 4 5
example.org.		3600	IN	NS	ns1.example.org.
example.org.		300	IN	TXT	"v=spf1 " "-all"
id.example.org.		300	IN	A	192.0.2.1
_extdns-a.id.example.org. 300	IN	TXT	"heritage=external-dns,external-dns/owner=c1"
example.org.		3600	IN	SOA	ns1.example.org. h.example.org. 1 2 3 4 5
ZONE
STUB
cat > "${SB}/bin/nsupdate" <<'STUB'
#!/usr/bin/env bash
cat >> "${STATE}/nsupdate"
STUB
chmod +x "${SB}/bin/dig" "${SB}/bin/nsupdate"
rfc=(DNS_PROVIDER=rfc2136 GENTIAN_DNS_TSIG_SECRET=c2VjcmV0c2VjcmV0c2VjcmV0
    "DNS_PARAMS=nameserver=192.0.2.53:5353,zone=example.org,tsigKeyName=gentian,tsigAlgorithm=HMACSHA512")
out="$(checked "" "${rfc[@]}" GENTIAN_NONINTERACTIVE=1)"
check "rfc2136: the zone is read by transfer, and the apex TXT, its strings joined, is reported" \
    '[[ "${out}" == *"example.org  TXT  v=spf1 -all"* && "${out}" == *"rc=1"* && "${out}" != *"192.0.2.1"* ]]' "${out}"
rm -f "${SB}/nsupdate"
out="$(checked "y" "${rfc[@]}")"
sent="$(cat "${SB}/nsupdate" 2>/dev/null)"
check "rfc2136: answered yes, a dynamic update deletes that one record at the server" \
    '[[ "${out}" == *"rc=0"* && "${sent}" == *"server 192.0.2.53 5353"* && "${sent}" == *"update delete example.org. TXT \"v=spf1 \" \"-all\""* ]]' "${out}${sent}"
out="$(checked "" "${rfc[@]}" GENTIAN_TSIG_PROBE=0)"
check "rfc2136: where this machine may not read the zone, it says so and goes on" \
    '[[ "${out}" == *"not looked for"* && "${out}" == *"rc=0"* ]]' "${out}"

# --- no external-dns -------------------------------------------------------------
out="$(checked "" DNS_PROVIDER=none)"
check "a provider without external-dns asks nothing" '[[ "${out}" == "rc=0"$'"'"'\n'"'"'"calls=" ]]' "${out}"

finish
