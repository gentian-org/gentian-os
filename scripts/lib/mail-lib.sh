#!/usr/bin/env bash
# =============================================================================
# scripts/lib/mail-lib.sh — MAIL_SERVICE_MODE install/update helpers
# =============================================================================
# Sourced from scripts/lib/load.sh (and therefore install.sh).
#
# MAIL_SERVICE_MODE, the Cluster claim's mail.serviceMode:
#   relay    — apps and Keycloak send through a provider at EXTERNAL_SMTP_HOST;
#              no mailboxes
#   external — a mail server outside the cluster holds the mailboxes: apps and
#              Keycloak send through it at EXTERNAL_SMTP_HOST and read from it
#              at MAIL_IMAP_HOST
#   internal — deploy in-cluster Postfix + Dovecot; Keycloak uses Postfix
#
# serviceMode is a shorthand for two settings, which the claim may also state
# on their own: mail.mailboxes (none, hosted, outside) and mail.lastHop
# (provider, direct). Postfix runs on every cluster, and apps and realms
# always submit to it with their workspace's login; only Postfix holds the
# provider's (EXTERNAL_SMTP_HOST + SMTP_RELAY_*).
# =============================================================================

# Guard against double-sourcing.
[[ -n "${GENTIAN_MAIL_LIB_LOADED:-}" ]] && return 0
GENTIAN_MAIL_LIB_LOADED=1

# mail_mode_valid <mode> — one of the three the claim's schema takes.
mail_mode_valid() {
    [[ "$1" == "relay" || "$1" == "external" || "$1" == "internal" ]]
}

# mail_mode_sends_through_login <mode> — a cluster of this mail.serviceMode
# hands its mail on to a provider by default: relay and external do, with a
# login somebody supplies (the smtp-relay credential) at the address the claim
# names (mail.host). internal delivers directly unless the claim names one.
mail_mode_sends_through_login() {
    [[ "$1" == "relay" || "$1" == "external" ]]
}

# mail_last_hop_is_provider — this cluster's Postfix hands its mail on to a
# provider (mail.lastHop provider), and so needs the provider's login, which
# Postfix alone holds.
mail_last_hop_is_provider() {
    [[ "$(gentian_mail_last_hop)" == "provider" ]]
}

# gentian_mail_mailboxes — where people's mailboxes are: the claim's
# mail.mailboxes (MAIL_MAILBOXES), else what mail.serviceMode implies. The
# Cluster composition resolves it the same way.
gentian_mail_mailboxes() {
    if [[ -n "${MAIL_MAILBOXES:-}" ]]; then
        printf '%s' "${MAIL_MAILBOXES}"
        return 0
    fi
    case "$(gentian_mail_service_mode)" in
        internal) printf 'hosted' ;;
        external) printf 'outside' ;;
        *)        printf 'none' ;;
    esac
}

# gentian_mail_last_hop — how Postfix hands mail on: the claim's mail.lastHop
# (MAIL_LAST_HOP), else direct where the mailboxes are hosted and no provider
# is named, else through the provider.
gentian_mail_last_hop() {
    if [[ -n "${MAIL_LAST_HOP:-}" ]]; then
        printf '%s' "${MAIL_LAST_HOP}"
        return 0
    fi
    if [[ "$(gentian_mail_mailboxes)" == "hosted" && -z "${EXTERNAL_SMTP_HOST:-}" ]]; then
        printf 'direct'
    else
        printf 'provider'
    fi
}

# mail_mode_renamed_message <mode> — what to say about a value the claim no
# longer takes. Nothing for a value that was never one.
mail_mode_renamed_message() {
    case "$1" in
        system|kernel)
            echo "mail.serviceMode '$1' is now called 'internal'. Change it on the Cluster claim (or MAIL_SERVICE_MODE in install.env)."
            ;;
    esac
}

# Only hosted mailboxes need the mail edge, and with it a reachable port 25.
mail_network_mode_compatible() {
    local mode="${1:-$(gentian_mail_service_mode)}"
    local network="${2:-${NETWORK_MODE:-tunnel}}"
    local mailboxes
    if [[ -n "${MAIL_MAILBOXES:-}" ]]; then
        mailboxes="${MAIL_MAILBOXES}"
    elif [[ "${mode}" == "internal" ]]; then
        mailboxes=hosted
    else
        mailboxes=none
    fi
    [[ "${mailboxes}" != "hosted" || "${network}" != "tunnel" ]]
}

mail_network_mode_incompatibility_message() {
    cat <<'EOF'
MAIL_SERVICE_MODE=internal is incompatible with NETWORK_MODE=tunnel.
Cloudflare tunnel exposes HTTP/HTTPS only — it cannot receive inbound SMTP (ports 25/587) or act as a public MX endpoint.
Use MAIL_SERVICE_MODE=relay (or external, with a mail server outside the cluster) with EXTERNAL_SMTP_HOST + SMTP_RELAY_* credentials for invitation and outbound mail on tunnel clusters, or switch to NETWORK_MODE=static-ip when you have a reachable SMTP ingress.
EOF
}
