#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-realm-smtp-lab.sh
# =============================================================================
# A realm that is asked to send mail sends it, logged in to the mail server.
#
# Keycloak stores a realm's mail server whatever it is given and answers 204:
# authentication on, a login and no password is accepted, and so is a masked
# password beside a changed login. Either is found out only when somebody is
# invited, as "failed to connect, no password specified?". So this starts the
# Keycloak the chart pins beside a mail server that refuses anyone who has not
# logged in over STARTTLS, writes the realm's mail server the way the platform
# does -- the installer's request for the kernel realm, whatever the mail
# mode, and for a tenant realm every field the Composition declares, as the
# Keycloak provider writes them -- and has Keycloak send. Every realm submits
# to the cluster's Postfix at submission.<kernel domain> with a login of its
# own; the provider's login is Postfix's alone. What counts is the message
# arriving and the login the mail server saw, not what the realm reads back.
#
# Needs docker, curl, jq and openssl; pulls and boots Keycloak. Run by CI's
# job Mail labs (make test-mail-labs), not by `make verify`.
# =============================================================================
# The installer's two functions are taken out of their library and evaluated,
# so what they read and call is set and defined here without a visible use.
# shellcheck disable=SC2030,SC2031,SC2034,SC2317,SC2329
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

for tool in docker curl jq openssl; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "SKIP: ${tool} is not installed"; exit 0; }
done

# The Keycloak the chart deploys: keycloakx.image.tag.
KC_VERSION="$(awk '/^keycloakx:/{kc=1; next} kc && /^[^ #]/{kc=0} kc && /^  image:/{img=1; next} img && /^  [^ ]/{img=0} img && /^    tag:/{gsub(/"/, "", $2); print $2; exit}' kernel/services/keycloak-idp/manifests/values.yaml)"
[[ -n "${KC_VERSION}" ]] || { echo "No keycloakx.image.tag in kernel/services/keycloak-idp/manifests/values.yaml" >&2; exit 1; }
KC_PORT="${REALM_SMTP_LAB_KC_PORT:-28080}"
MAIL_PORT="${REALM_SMTP_LAB_MAIL_PORT:-28025}"
KC="http://127.0.0.1:${KC_PORT}/auth"
MAIL="http://127.0.0.1:${MAIL_PORT}"
# Made up for this run and gone with it.
ADMIN_PW="$(openssl rand -hex 12)"
TENANT_PW="$(openssl rand -hex 16)"; KERNEL_PW="$(openssl rand -hex 16)"; RELAY_PW="$(openssl rand -hex 16)"

W="$(mktemp -d "${TMPDIR:-/tmp}/rsl.XXXXXX")"
cleanup() {
    docker rm -f rsl-keycloak rsl-mail >/dev/null 2>&1
    docker network rm rsl >/dev/null 2>&1
    rm -rf "${W}"
}
trap cleanup EXIT
cleanup 2>/dev/null; mkdir -p "${W}"

# A certificate for the name Keycloak dials, as the cluster's wildcard is, and
# trusted by Keycloak: Java checks it against that name before it will log in.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=*.example.org" \
    -addext "subjectAltName=DNS:*.example.org" \
    -keyout "${W}/tls.key" -out "${W}/tls.crt" >/dev/null 2>&1
printf '%s\n' "noreply@team.example.org:${TENANT_PW}" "gentian-system@example.org:${KERNEL_PW}" \
    "relay-user:${RELAY_PW}" > "${W}/logins"
chmod -R a+rX "${W}"

docker network create rsl >/dev/null
docker run -d --name rsl-mail --network rsl \
    --network-alias submission.example.org \
    -v "${W}:/lab:ro" -p "127.0.0.1:${MAIL_PORT}:8025" axllent/mailpit:v1.31.4 \
    --smtp 0.0.0.0:587 --smtp-auth-file /lab/logins --smtp-require-starttls \
    --smtp-tls-cert /lab/tls.crt --smtp-tls-key /lab/tls.key >/dev/null
# The chart's start arguments (keycloak-idp/manifests/templates/configmap.yaml),
# on Keycloak's own file database in place of the cluster's Postgres.
docker run -d --name rsl-keycloak --network rsl -p "127.0.0.1:${KC_PORT}:8080" \
    -v "${W}:/lab:ro" -e KC_TRUSTSTORE_PATHS=/lab/tls.crt -e KC_DB=dev-file \
    -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e "KC_BOOTSTRAP_ADMIN_PASSWORD=${ADMIN_PW}" \
    -e KC_BOOTSTRAP_ADMIN_CLIENT_ID=gentian-operator -e "KC_BOOTSTRAP_ADMIN_CLIENT_SECRET=${ADMIN_PW}" \
    --entrypoint /opt/keycloak/bin/kc.sh "quay.io/keycloak/keycloak:${KC_VERSION}" \
    start --http-enabled=true --http-relative-path=/auth --hostname-strict=false \
    --proxy-headers=xforwarded --cache=local >/dev/null

echo ""
echo "realm mail: Keycloak ${KC_VERSION} sends through a server that demands a login"
echo ""
for _ in $(seq 1 90); do
    curl -sf "${KC}/realms/master" >/dev/null 2>&1 && break
    sleep 2
done
curl -sf "${KC}/realms/master" >/dev/null 2>&1 || { bad "Keycloak ${KC_VERSION} did not start"; docker logs --tail 20 rsl-keycloak; exit 1; }

token() {
    curl -sf -X POST "${KC}/realms/master/protocol/openid-connect/token" -d client_id=admin-cli \
        -d username=admin --data-urlencode "password=${ADMIN_PW}" -d grant_type=password | jq -r .access_token
}
admin() { local m="$1" p="$2"; shift 2; curl -s -o /dev/null -w '%{http_code}' -X "${m}" -H "Authorization: Bearer $(token)" -H 'Content-Type: application/json' "${KC}/admin/realms${p}" "$@"; }
new_realm() {
    admin POST "" -d "{\"realm\":\"$1\",\"enabled\":true}" >/dev/null
    admin POST "/$1/users" -d '{"username":"probe","email":"probe@example.org","enabled":true}' >/dev/null
}
# sends <realm> — has Keycloak mail the realm's one user; prints the login the
# mail server saw, or nothing when no message arrived.
sends() {
    local uid before
    uid="$(curl -s -H "Authorization: Bearer $(token)" "${KC}/admin/realms/$1/users?username=probe&exact=true" | jq -r '.[0].id')"
    before="$(curl -s "${MAIL}/api/v1/messages" | jq .total)"
    admin PUT "/$1/users/${uid}/execute-actions-email" -d '["UPDATE_PASSWORD"]' >/dev/null
    sleep 1
    if [[ "$(curl -s "${MAIL}/api/v1/messages" | jq .total)" -gt "${before}" ]]; then
        curl -s "${MAIL}/api/v1/messages?limit=1" | jq -r '.messages[0].Username'
    fi
}
expect_login() { # <what> <realm> <login>
    local got; got="$(sends "$2")"
    if [[ "${got}" == "$3" ]]; then ok "$1: delivered, logged in as $3"; else bad "$1: wanted a message from login $3, got '${got:-no message}'"; fi
}
set_smtp() { admin PUT "/$1" -d "{\"smtpServer\":$2}" >/dev/null; }

# ── the kernel realm: the installer's settings and the installer's request ──
installer_smtp() ( # <realm> <mode>
    MAIL_SERVICE_MODE="$2"
    gentian_mail_service_mode() { printf '%s' "${MAIL_SERVICE_MODE}"; }
    _derived() { printf '%s' "${KERNEL_PW}"; }
    eval "$(sed -n '/^_keycloak_smtp_endpoint() {/,/^}/p; /^_keycloak_smtp_settings() {/,/^}/p; /^_keycloak_smtp_configure_shell() {/,/^}/p' scripts/lib/portal-login-bootstrap.sh)"
    KERNEL_DOMAIN=example.org EXTERNAL_SMTP_HOST=relay.example.org
    SMTP_RELAY_USERNAME=relay-user SMTP_RELAY_PASSWORD="${RELAY_PW}"
    _keycloak_smtp_settings || { echo "no settings for mode $2" >&2; exit 1; }
    export REALM="$1" MAIL_SERVICE_MODE SMTP_CONFIGURE=true KEYCLOAK_BASE="${KC}" AUTH
    AUTH="Authorization: Bearer $(token)"
    export SMTP_HOST="${KC_SMTP_HOST}" SMTP_PORT="${KC_SMTP_PORT}" SMTP_USER="${KC_SMTP_USER}" SMTP_PASSWORD="${KC_SMTP_PASSWORD}"
    export SMTP_SSL="${KC_SMTP_SSL}" SMTP_STARTTLS="${KC_SMTP_STARTTLS}" SMTP_FROM="${KC_SMTP_FROM}"
    _keycloak_smtp_configure_shell | sh -eu >/dev/null
)
# Whatever the mode, the kernel realm logs in to Postfix as the platform's
# sender: the provider's login, which the relay's settings still name, is
# never the realm's.
for mode in internal relay external; do
    new_realm "kernel-${mode}"; installer_smtp "kernel-${mode}" "${mode}"
    expect_login "kernel realm, mode ${mode}" "kernel-${mode}" "gentian-system@example.org"
done

# ── a tenant realm: every field the Composition declares, as the provider ──
# writes them: the realm's mail server from spec.realmMail
# (tenantRealmMail), the password from the realm's own Secret.
composition_smtp() { # <realm>
    set_smtp "$1" "$(jq -nc --arg pw "${TENANT_PW}" '{host: "submission.example.org", port: "587",
        from: "noreply@example.org", fromDisplayName: "Example Cloud", ssl: "false", starttls: "true",
        auth: "true", user: "noreply@team.example.org", password: $pw}')"
}
new_realm tenant; composition_smtp tenant
expect_login "tenant realm, its own login" tenant "noreply@team.example.org"

# ── what Keycloak does with a write that leaves the password out ───────────
# These are Keycloak's, not the platform's, and are held here because every
# writer of a realm's mail server has to be written around them: both are
# answered 204 and neither is visible until mail is sent.
smtp_of() { curl -s -H "Authorization: Bearer $(token)" "${KC}/admin/realms/$1" | jq -c "$2"; }
set_smtp tenant "$(smtp_of tenant '.smtpServer | .fromDisplayName = "Renamed"')"
expect_login "the mask written back with the login unchanged keeps the password" tenant "noreply@team.example.org"
set_smtp tenant "$(smtp_of tenant '.smtpServer | del(.password)')"
if [[ -z "$(sends tenant)" ]]; then ok "a mail server written without its password loses it: nothing is sent"
else bad "a mail server written without its password still sends: the writer no longer needs to carry it"; fi
composition_smtp tenant
expect_login "the declared write, password included, puts it back" tenant "noreply@team.example.org"
set_smtp tenant "$(smtp_of tenant '.smtpServer | .user = "gentian-system@example.org"')"
if [[ -z "$(sends tenant)" ]]; then ok "the mask beside a changed login drops the password: nothing is sent"
else bad "the mask beside a changed login still sends"; fi

finish
