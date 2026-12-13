#!/bin/bash
set -euo pipefail

# =============================================================================
# Seed Initial Secrets into OpenBao
# =============================================================================
#
# Derives all application passwords with _derived (scripts/lib/derive.sh), then
# writes them directly to OpenBao via the HTTP API.  No plaintext passwords are
# stored in Git or Terraform state.
#
# Inputs come from the environment, none as arguments:
#   BAO_ADDR, BAO_TOKEN          the vault and a root or admin token
#   MASTER_PASSWORD              unless the vault already holds one
#   DERIVATION_SALT              likewise; a new one is drawn when neither has it
#   SMTP_RELAY_USERNAME, SMTP_RELAY_PASSWORD
#                                the relay credentials (mail/postfix), optional
#
# Typical local run (port-forward first):
#   kubectl port-forward svc/openbao 8200:8200 -n openbao &
#   export BAO_ADDR=http://localhost:8200
#   export BAO_TOKEN="$(cat /path/to/root-token)"
#   export MASTER_PASSWORD SMTP_RELAY_USERNAME SMTP_RELAY_PASSWORD
#   ./scripts/bootstrap/seed-openbao.sh
#
# Secret paths written (under secret/gentian-os/kernel/):
#   database/postgresql
#   database/mariadb
#   cache/redis
#   storage/s3
#   identity/keycloak-bootstrap
#   authz/openfga
#   mail/postfix                  (with SMTP_RELAY_USERNAME/SMTP_RELAY_PASSWORD)
#   mail/dovecot
# =============================================================================

MASTER_PASSWORD="${MASTER_PASSWORD:-}"
SMTP_RELAY_USER="${SMTP_RELAY_USERNAME:-}"
SMTP_RELAY_PASS="${SMTP_RELAY_PASSWORD:-}"

BAO_ADDR="${BAO_ADDR:-http://localhost:8200}"
BAO_TOKEN="${BAO_TOKEN:-}"
MAIL_SERVICE_MODE="${MAIL_SERVICE_MODE:-relay}"
EXTERNAL_SMTP_HOST="${EXTERNAL_SMTP_HOST:-}"
EXTERNAL_SMTP_PORT="${EXTERNAL_SMTP_PORT:-587}"
EXTERNAL_SMTP_SSL="${EXTERNAL_SMTP_SSL:-false}"
EXTERNAL_SMTP_STARTTLS="${EXTERNAL_SMTP_STARTTLS:-true}"
SECRET_MODE="${SECRET_MODE:-derived}"
# The installer's seed_secrets hands over the vault's CA as BAO_CACERT and
# BAO_TLS_SERVER_NAME (openbao_cli_trust), and bao_curl verifies with them.
# shellcheck source=scripts/lib/openbao-curl.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib/openbao-curl.sh"
# shellcheck source=scripts/lib/derive.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib/derive.sh"
# ns_kernel: the identity provider's namespace, for its address inside the
# cluster.
# shellcheck source=scripts/lib/namespaces.sh
source "$(dirname "${BASH_SOURCE[0]}")/../lib/namespaces.sh"

if [ -z "$BAO_TOKEN" ]; then
    echo "Error: BAO_TOKEN environment variable is not set."
    echo "Set it to a root or admin token before running this script."
    exit 1
fi

# Check prerequisites
for cmd in openssl python3 sha1sum curl jq; do
    if ! command -v "$cmd" &> /dev/null; then
        echo "Error: $cmd is not installed."
        exit 1
    fi
done

# Try to read existing master-password and salt from OpenBao
existing_secret=$(bao_curl -sf -H @<(printf 'X-Vault-Token: %s\n' "${BAO_TOKEN}") "${BAO_ADDR}/v1/secret/data/gentian-os/kernel/internal/master-password" 2>/dev/null || true)
existing_master=$(echo "${existing_secret}" | jq -r '.data.data.value // empty' 2>/dev/null || true)
existing_salt=$(echo "${existing_secret}" | jq -r '.data.data.salt // empty' 2>/dev/null || true)

gentian_settle_derivation "${existing_master}" "${existing_salt}" || exit 1

if [ -z "${MASTER_PASSWORD}" ]; then
    echo "Error: MASTER_PASSWORD is empty. A master password must be provided as MASTER_PASSWORD or pre-seeded in OpenBao." >&2
    exit 1
fi

validate_master_password_entropy() {
    local mp="$1"
    if [ ${#mp} -lt 16 ]; then
        echo "Error: MASTER_PASSWORD is too weak. It must be at least 16 characters long." >&2
        exit 1
    fi
}
validate_master_password_entropy "${MASTER_PASSWORD}"

echo "=========================================="
echo "Seeding OpenBao Secrets"
echo "  OpenBao:     ${BAO_ADDR}"
echo "  Path prefix: secret/gentian-os/kernel/"
echo "  Mode:        ${SECRET_MODE}"
echo "=========================================="

# =============================================================================
# Password derivation: _derived, or a random value under SECRET_MODE=random.
# =============================================================================
derive_password() {
    if [ "${SECRET_MODE:-derived}" = "random" ]; then
        openssl rand -hex 32
    else
        _derived "$1" "$2"
    fi
}


echo ""
echo "Deriving passwords..."

# --- PostgreSQL ---
PG_POSTGRES_PW=$(derive_password "postgres" "postgres_user")
PG_KEYCLOAK_PW=$(derive_password "postgres" "keycloak_user")
PG_KC_EXT_PW=$(derive_password "postgres" "keycloak_extensions_user")
PG_OPENFGA_PW=$(derive_password "postgres" "openfga_user")
# --- MariaDB ---
MARIA_ROOT_PW=$(derive_password "mariadb" "root_password")

# --- Cache (vault path cache/redis) ---
REDIS_PW=$(derive_password "redis" "password")

# --- The object store's administrator ---
# Derived under "s3", the store's own name, as its path is: a new install's
# value, which differs from what a cluster seeded under the old name holds.
S3_ADMIN_PW=$(derive_password "s3" "root_password")

# --- Keycloak ---
KC_ADMIN_PW=$(derive_password "keycloak" "adminPassword")

# --- Dovecot ---
DOVECOT_DOVEADM_PW=$(derive_password "dovecot" "doveadm_password")


echo "  All passwords derived."

# =============================================================================
# Write to OpenBao via HTTP API (KV v2)
# POST /v1/secret/data/gentian-os/kernel/<category>/<component>
# Body: {"data": {"key": "value", ...}}
# =============================================================================

kv_put() {
    local path="$1"
    local json_data="$2"
    local full_path="secret/data/gentian-os/kernel/${path}"
    echo "  Writing ${full_path}..."
    local result http_code body
    result=$(bao_curl -s -w "\n%{http_code}" \
        -H @<(printf 'X-Vault-Token: %s\n' "${BAO_TOKEN}") \
        -H "Content-Type: application/json" \
        -X POST \
        --data-binary @<(printf '{"data": %s}' "${json_data}") \
        "${BAO_ADDR}/v1/${full_path}")
    http_code=$(echo "$result" | tail -1)
    body=$(echo "$result" | sed '$d')
    if [[ "$http_code" -lt 200 || "$http_code" -ge 300 ]]; then
        echo "    ERROR (HTTP $http_code): $body" >&2
        return 1
    fi
    if echo "$body" | grep -q '"errors"'; then
        echo "    ERROR: $body" >&2
        return 1
    fi
    echo "    OK (version: $(echo "$body" | grep -o '"version":[0-9]*' | head -1))"
}

# kv_put_once writes a secret only if the path does not already exist.
# Use this for all HMAC-derived credentials so that re-running seed-openbao.sh
# with a different MASTER_PASSWORD cannot overwrite live credentials and create
# drift between Vault and an already-deployed cluster.
# To intentionally rotate: use 'bao kv patch' or 'bao kv put' directly, then
# force-reconcile the affected ArgoCD Application or Terraform CR.
kv_put_once() {
    local path="$1"
    local json_data="$2"
    local check_path="secret/data/gentian-os/kernel/${path}"
    local existing
    existing=$(bao_curl -sf \
        -H @<(printf 'X-Vault-Token: %s\n' "${BAO_TOKEN}") \
        "${BAO_ADDR}/v1/${check_path}" 2>/dev/null || true)
    if echo "${existing}" | grep -q '"data":{'; then
        echo "  Skipping gentian-os/kernel/${path} (already exists — use 'bao kv patch' to update)"
        return 0
    fi
    kv_put "${path}" "${json_data}"
}

echo ""
echo "Writing secrets to OpenBao..."

# --- Master password (consumed by gentian-os operator at startup) -----------
# The operator reads MASTER_PASSWORD from this canonical path and feeds it
# into its HKDF-SHA256 deriver to produce per-tenant per-app credentials
# deterministically. Path matches secrets.MasterPasswordPath in
# internal/kernel/secrets/paths.go.
kv_put_once "internal/master-password" "$(jq -n --rawfile v <(printf '%s' "${MASTER_PASSWORD}") --rawfile s <(printf '%s' "${DERIVATION_SALT}") '{value: $v, salt: $s}')"

# --- PostgreSQL ---
# --- CNPG superuser (shared CloudNativePG Cluster in platform-kernel) ------
CNPG_SUPERUSER_PW=$(derive_password "cnpg" "superuser")

kv_put_once "database/cnpg" "$(cat <<EOF
{
  "superuser_username": "postgres",
  "superuser_password": "${CNPG_SUPERUSER_PW}"
}
EOF
)"

# --- Portal shell database ---------------------------------------------------
# The console keeps per-user state — preferences, notifications, audit events —
# in a database per tenant, resolved from a portal-shell-<tenant> Secret.
#
# A platform operator has no tenant. extract_tenant_from_claims deliberately
# refuses to treat the kernel domain as one, so resolve_user_context falls back
# to the kernel domain itself as the storage key, and the console then looks for
# portal-shell-<kernelDomain>. Nothing created it: the operator provisions these
# from the Tenant reconciler, and the kernel is not a Tenant.
#
# The effect is that every kernel-realm sign-in — the only kind that exists on a
# new cluster — takes a 500 on /api/v1/prefs.
PORTAL_SHELL_PW=$(derive_password "portal-shell" "role")

kv_put_once "database/portal-shell" "$(cat <<EOF
{
  "username": "portal_shell",
  "password": "${PORTAL_SHELL_PW}"
}
EOF
)"

# --- Bitnami PostgreSQL (kernel platform services) ---------------------------
kv_put_once "database/postgresql" "$(cat <<EOF
{
  "postgres_password":              "${PG_POSTGRES_PW}",
  "keycloak_user_password":         "${PG_KEYCLOAK_PW}",
  "keycloak_extensions_user_password": "${PG_KC_EXT_PW}",
  "openfga_user_password":           "${PG_OPENFGA_PW}"
}
EOF
)"

# --- OpenFGA (Stage 1 ReBAC PDP) --------------------------------------------
OPENFGA_PRESHARED=$(derive_password "openfga" "preshared_key")
kv_put_once "authz/openfga" "$(cat <<EOF
{
  "preshared_key": "${OPENFGA_PRESHARED}",
  "director_key": "$(derive_password "openfga" "director_key")",
  "bouncer_key": "$(derive_password "openfga" "bouncer_key")",
  "usher_key": "$(derive_password "openfga" "usher_key")",
  "registrar_key": "$(derive_password "openfga" "registrar_key")",
  "custodian_key": "$(derive_password "openfga" "custodian_key")"
}
EOF
)"

# --- MariaDB ---
kv_put_once "database/mariadb" "$(cat <<EOF
{
  "root_password": "${MARIA_ROOT_PW}"
}
EOF
)"

# --- Cache (vault path cache/redis) ---
kv_put_once "cache/redis" "$(cat <<EOF
{
  "auth_password": "${REDIS_PW}"
}
EOF
)"

# --- The object store's administrator ---
kv_put_once "storage/s3" "$(cat <<EOF
{
  "root_user":     "s3-admin",
  "root_password": "${S3_ADMIN_PW}"
}
EOF
)"

# --- Keycloak Bootstrap (Keycloak admin) ---
kv_put_once "identity/keycloak-bootstrap" "$(cat <<EOF
{
  "admin_password": "${KC_ADMIN_PW}",
  "operator_client_secret": "$(derive_password "keycloak" "operatorClientSecret")",
  "provisioner_client_secret": "$(derive_password "keycloak" "provisionerClientSecret")",
  "provider_client_secret": "$(derive_password "keycloak" "providerClientSecret")"
}
EOF
)"

# --- Dovecot ---
# doveadm_password: HMAC-derived for reproducibility
# oidc_client_secret: generated on first seed when absent.
_DOVECOT_EXISTING=$(bao_curl -sf -H @<(printf 'X-Vault-Token: %s\n' "${BAO_TOKEN}") \
  "${BAO_ADDR}/v1/secret/data/gentian-os/kernel/mail/dovecot" 2>/dev/null || true)
if echo "${_DOVECOT_EXISTING}" | grep -q '"doveadm_password"'; then
  echo "  Skipping gentian-os/kernel/mail/dovecot (doveadm_password already exists)"
elif echo "${_DOVECOT_EXISTING}" | grep -q '"data":{'; then
  # Secret exists but missing doveadm_password — patch it
  echo "  Patching gentian-os/kernel/mail/dovecot (adding doveadm_password)..."
  EXISTING_OIDC=$(echo "${_DOVECOT_EXISTING}" | python3 -c "import sys,json; print(json.loads(sys.stdin.read())['data']['data']['oidc_client_secret'])" 2>/dev/null || echo "")
  if [ -n "${EXISTING_OIDC}" ]; then
    kv_put "mail/dovecot" "$(cat <<EOF
{
  "doveadm_password":   "${DOVECOT_DOVEADM_PW}",
  "oidc_client_secret": "${EXISTING_OIDC}"
}
EOF
)"
  else
    echo "    ERROR: Could not read existing oidc_client_secret. Patch manually."
  fi
else
  # Secret does not exist at all — write both keys
  DOVECOT_OIDC_SECRET=$(openssl rand -hex 20)
  kv_put "mail/dovecot" "$(cat <<EOF
{
  "doveadm_password":   "${DOVECOT_DOVEADM_PW}",
  "oidc_client_secret": "${DOVECOT_OIDC_SECRET}"
}
EOF
)"
fi

# --- Postfix (SMTP relay credentials) ---
if [ -n "$SMTP_RELAY_USER" ] && [ -n "$SMTP_RELAY_PASS" ]; then
    kv_put_once "mail/postfix" "$(jq -n \
        --rawfile relay_username <(printf '%s' "${SMTP_RELAY_USER}") \
        --rawfile relay_password <(printf '%s' "${SMTP_RELAY_PASS}") \
        '{"relay_username": $relay_username, "relay_password": $relay_password}')"
else
    echo ""
    echo "  Skipping postfix credentials (not provided)."
    echo "  To add them later: bao kv put gentian-os/kernel/mail/postfix relay_username=<u> relay_password=<p>"
fi

# --- Mail transport settings ---
# This path is operational config (not a derived password), so we intentionally
# overwrite it on each run to reflect install.env changes.
case "${MAIL_SERVICE_MODE}" in
  relay|external|internal) ;;
  *)
    echo "  Invalid MAIL_SERVICE_MODE='${MAIL_SERVICE_MODE}' (expected relay|external|internal); defaulting to relay"
    MAIL_SERVICE_MODE="relay"
    ;;
esac

if [ "${MAIL_SERVICE_MODE}" != "internal" ] && [ "${MAIL_LAST_HOP:-}" != "direct" ] && [ -z "${EXTERNAL_SMTP_HOST}" ]; then
  echo "  MAIL_SERVICE_MODE=${MAIL_SERVICE_MODE} but EXTERNAL_SMTP_HOST is empty; Postfix holds outbound mail until the claim names the provider (mail.host)."
fi

kv_put "mail/smtp" "$(jq -n \
  --arg mode "${MAIL_SERVICE_MODE}" \
  --arg host "${EXTERNAL_SMTP_HOST}" \
  --arg port "${EXTERNAL_SMTP_PORT}" \
  --arg ssl "${EXTERNAL_SMTP_SSL}" \
  --arg starttls "${EXTERNAL_SMTP_STARTTLS}" \
  --rawfile username <(printf '%s' "${SMTP_RELAY_USER}") \
  '{
    "mode": $mode,
    "host": $host,
    "port": $port,
    "ssl": $ssl,
    "starttls": $starttls,
    "username": $username
  }')"

# --- The platform's own sender ---
# gentian-system@<kernel domain> is the login the kernel realm submits to the
# cluster's Postfix with (D-03, _keycloak_smtp_settings), and what else of the
# platform sends mail logs in as: Alertmanager reads it from here. On every
# cluster: Postfix runs on every cluster, and only Postfix holds the
# provider's login. Derived, under secretMode random too, because D-03 asks
# for the same value in the same run and both must hold one. Written on every
# run, for the same reason: it is that value or it is wrong.
if [ -n "${KERNEL_DOMAIN:-}" ]; then
  kv_put "mail/system-submission" "$(jq -n \
    --arg username "gentian-system@${KERNEL_DOMAIN}" \
    --rawfile password <(printf '%s' "$(_derived smtp password)") \
    '{"username": $username, "password": $password}')"
fi

# --- Provider credentials (DNS zone host, edge ingress) ---
# Each under the path its provider owns in kernel/platforms.yaml.
#
# The DNS one is only required when the cluster solves DNS-01 — a wildcard
# certificate is the only thing that needs it.
DNS_PROVIDER="${DNS_PROVIDER:-cloudflare}"

# Cloudflare's DNS credential carries two extra fields no other provider has:
# the zone id and tunnel CNAME the operator's edge INGRESS reads to address the
# tunnel. They are written alongside the token rather than at a path of their
# own, because they are the same account's configuration. The token itself is
# external-dns's and cert-manager's; the operator no longer writes DNS records.
if [ "${DNS_PROVIDER}" = "cloudflare" ] && [ -n "${CF_API_TOKEN:-}" ]; then
    kv_put "dns/cloudflare" "$(jq -n \
        --rawfile api_token <(printf '%s' "${CF_API_TOKEN}") \
        --arg zone_id "${CF_ZONE_ID:-}" \
        --arg tunnel_cname "${CF_TUNNEL_CNAME:-}" \
        '{"api-token": $api_token, "zone-id": $zone_id, "tunnel-cname": $tunnel_cname}')"
fi

# Every other provider credential, from every provider table, as
# "<path><TAB><json>" lines the installer assembled from the catalog.
#
# One loop rather than a block per provider. The installer already knows which
# fields each provider declares and which ones it collected, so a second list
# here would be the place the two stop matching — which is exactly how the
# edge-ingress credential came to have a requirement, a validator and a vault
# path with nothing ever writing to it.
if [ -n "${GENTIAN_PROVIDER_SEED_PAIRS:-}" ]; then
    printf '%s\n' "${GENTIAN_PROVIDER_SEED_PAIRS}" | while IFS="$(printf '\t')" read -r _path _json; do
        [ -n "${_path}" ] || continue
        [ -n "${_json}" ] || continue
        # Cloudflare's DNS entry is written above with its extra fields.
        [ "${_path}" = "dns/cloudflare" ] && continue
        kv_put "${_path}" "${_json}"
    done
fi

# --- LLM serving (LiteLLM / vLLM credentials) ---
KERNEL_REALM="${KERNEL_REALM:-kernel}"
LITELLM_UI_USERNAME="admin@${KERNEL_DOMAIN}"
# LiteLLM's own fallback login, beside its Keycloak SSO. Its own derivation:
# it was the platform administrator's derived password, which no longer
# exists -- that account is activated by link and its password is its holder's.
LITELLM_UI_PASSWORD=$(derive_password "llm" "ui_password")
VLLM_API_KEY=$(derive_password "llm" "vllm_api_key")
# sk- prefixed, because LiteLLM requires it of a master key and refuses
# anything else outright: "LiteLLM Virtual Key expected. Received=a364****5827,
# expected to start with 'sk-'", HTTP 401, on every authenticated call. The
# proxy came up with a key it would not accept from itself, and E-02's model
# sync could not register a single model.
#
# The prefix goes here rather than at the callers because it is part of the
# credential, not of any one use of it: the proxy reads this value, the sync
# job authenticates with it, and both must see the same string. Derivation is
# unchanged, so the same master password and salt still reproduce the same key
# — it simply carries the prefix the consumer demands.
LITELLM_MASTER_KEY="sk-$(derive_password "llm" "litellm_master_key")"
LITELLM_DB_PW=$(derive_password "llm" "litellm_db_password")
LITELLM_REDIS_PW=$(derive_password "llm" "litellm_redis_password")
# With SECRET_MODE=random the five values above are drawn anew on every run,
# and the write below replaces the whole path on every run -- it has to, the
# addresses beside them follow install.env. So what the path already holds
# stands, and a drawn value is used only for a field the path does not have.
# Without this a second run handed the proxy a master key and a database
# password that nothing else had been given.
#
# Derived values need none of it: they come out the same each time.
#
# A path that cannot be read is not the same as a path that is not there, and
# only the second may be filled with new values.
if [ "${SECRET_MODE}" = "random" ]; then
    _llm_read=$(bao_curl -s -w "\n%{http_code}" -H @<(printf 'X-Vault-Token: %s\n' "${BAO_TOKEN}") \
        "${BAO_ADDR}/v1/secret/data/gentian-os/kernel/llm" 2>/dev/null || true)
    _llm_code=$(echo "${_llm_read}" | tail -1)
    case "${_llm_code}" in
        200) _llm_have=$(echo "${_llm_read}" | sed '$d' | jq -c '.data.data // {}') ;;
        404) _llm_have='{}' ;;
        *)
            echo "Error: gentian-os/kernel/llm could not be read (HTTP ${_llm_code:-none})." >&2
            echo "  With SECRET_MODE=random its keys cannot be made again, so they are not replaced unread." >&2
            exit 1
            ;;
    esac
    _llm_kept() { echo "${_llm_have}" | jq -r --arg f "$1" '.[$f] // empty'; }
    _kept=$(_llm_kept vllm_api_key);           [ -n "${_kept}" ] && VLLM_API_KEY="${_kept}"
    _kept=$(_llm_kept litellm_master_key);     [ -n "${_kept}" ] && LITELLM_MASTER_KEY="${_kept}"
    _kept=$(_llm_kept litellm_db_password);    [ -n "${_kept}" ] && LITELLM_DB_PW="${_kept}"
    _kept=$(_llm_kept litellm_redis_password); [ -n "${_kept}" ] && LITELLM_REDIS_PW="${_kept}"
    _kept=$(_llm_kept litellm_ui_password);    [ -n "${_kept}" ] && LITELLM_UI_PASSWORD="${_kept}"
    unset _llm_read _llm_have _kept
fi
# Admin console SSO (platform-admin only; see docs/concepts/llms.md and the
# litellm-dashboard Keycloak client provisioned by portal-login-bootstrap.sh).
LITELLM_PROXY_BASE_URL="https://llm.${KERNEL_DOMAIN}"
#
# The browser is sent to the authorization endpoint, so that one is the public
# name. The gateway itself calls the token and userinfo endpoints, so those
# are Keycloak's Service inside the cluster.
LITELLM_SSO_INTERNAL_BASE="http://${GENTIAN_IDP_KEYCLOAK_RELEASE:-gentian-idp-keycloak}-keycloakx-http.$(ns_kernel authentication).svc.cluster.local:8080/auth"
LITELLM_SSO_AUTH_ENDPOINT="https://id.${KERNEL_DOMAIN}/auth/realms/${KERNEL_REALM}/protocol/openid-connect/auth"
LITELLM_SSO_TOKEN_ENDPOINT="${LITELLM_SSO_INTERNAL_BASE}/realms/${KERNEL_REALM}/protocol/openid-connect/token"
LITELLM_SSO_USERINFO_ENDPOINT="${LITELLM_SSO_INTERNAL_BASE}/realms/${KERNEL_REALM}/protocol/openid-connect/userinfo"

kv_put "llm" "$(cat <<EOF
{
  "vllm_api_key": "${VLLM_API_KEY}",
  "litellm_master_key": "${LITELLM_MASTER_KEY}",
  "litellm_db_password": "${LITELLM_DB_PW}",
  "litellm_redis_password": "${LITELLM_REDIS_PW}",
  "litellm_ui_username": "${LITELLM_UI_USERNAME}",
  "litellm_ui_password": "${LITELLM_UI_PASSWORD}",
  "litellm_proxy_base_url": "${LITELLM_PROXY_BASE_URL}",
  "litellm_sso_authorization_endpoint": "${LITELLM_SSO_AUTH_ENDPOINT}",
  "litellm_sso_token_endpoint": "${LITELLM_SSO_TOKEN_ENDPOINT}",
  "litellm_sso_userinfo_endpoint": "${LITELLM_SSO_USERINFO_ENDPOINT}"
}
EOF
)"

echo ""
echo "=========================================="
echo "✅ All secrets seeded into OpenBao!"
echo ""
echo "Verify with:"
echo "  bao kv list gentian-os/kernel"
echo "  bao kv get secret/gentian-os/kernel/database/postgresql"
echo "=========================================="
