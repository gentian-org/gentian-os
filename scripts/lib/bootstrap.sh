#!/usr/bin/env bash
# =============================================================================
# scripts/lib/bootstrap.sh — bootstrap step bodies
# =============================================================================
# The bodies of the install steps. They lived in install.sh until install.sh became a driver;
# moving them here rather than into each step file keeps Phase 0a a pure restructure, and lets
# Phase 4b delete the ones that go declarative without touching the steps that stay.
# =============================================================================

[[ -n "${GENTIAN_BOOTSTRAP_LOADED:-}" ]] && return 0
GENTIAN_BOOTSTRAP_LOADED=1

# =============================================================================
# =============================================================================
# The vault provider's sign-in
# =============================================================================
# Crossplane's provider-vault holds no token of its own. Its pod runs as the
# ServiceAccount below and signs in at the vault's Kubernetes auth with the
# role of the same purpose (ProviderConfig openbao, credentials.source:
# Kubernetes), which answers with a token that lives an hour.
#
# The ServiceAccount is made here and not by Crossplane, which names a
# provider's account after its package revision: a role bound to that name
# stops matching at the next provider upgrade. The provider's runtime config
# (providers.yaml, vault-config) names this one, and Crossplane leaves an
# account it did not make alone.
#
# The names are also in crossplane/providers/ and in the Cluster composition
# (vault-auth-role-crossplane); scripts/tests/test-vault-provider-signin.sh
# holds them together.
VAULT_PROVIDER_SA="crossplane-provider-vault"
VAULT_PROVIDER_ROLE="crossplane-provider"
VAULT_PROVIDER_AUTH_MOUNT="kubernetes"

# vault_provider_in_sync — is the provider signing in, by its own account?
#
# Read off the cluster alone, for a step's check(): the account is there, and
# a role the provider keeps in the vault is in sync, which it is only while
# the provider can sign in. No such role yet, on a cluster the composition
# has not reached, is "not known" and answers no.
vault_provider_in_sync() {
    local ns synced
    ns="${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}"
    kubectl get serviceaccount "${VAULT_PROVIDER_SA}" -n "${ns}" >/dev/null 2>&1 || return 1
    synced="$(kubectl get authbackendroles.kubernetes.vault.upbound.io \
        -o jsonpath='{.items[*].status.conditions[?(@.type=="Synced")].status}' 2>/dev/null)" || return 1
    [[ " ${synced} " == *" True "* ]]
}

# vault_provider_signs_in — does the vault accept the provider's account?
#
# Asked the way the provider asks: a token of the ServiceAccount, presented at
# the Kubernetes auth. Needs no vault token, so it answers on a cluster whose
# root token is long gone. It has the API server issue a token that lives ten
# minutes and signs in with it, so it is for apply(), not for a check().
vault_provider_signs_in() {
    local ns addr jwt body
    ns="${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}"
    kubectl get serviceaccount "${VAULT_PROVIDER_SA}" -n "${ns}" >/dev/null 2>&1 || return 1
    jwt="$(kubectl create token "${VAULT_PROVIDER_SA}" -n "${ns}" --duration=10m 2>/dev/null)" || return 1
    [[ -n "${jwt}" ]] || return 1
    addr="$(gentian_service_addr openbao "${OPENBAO_NAMESPACE:-$(ns_kernel secrets)}" 8200 https 2>/dev/null)" || return 1
    body="$(jq -cn --arg role "${VAULT_PROVIDER_ROLE}" --arg jwt "${jwt}" '{role: $role, jwt: $jwt}')"
    [[ "$(bao_curl -s -o /dev/null -w '%{http_code}' --max-time 10 -X POST \
        -d @<(printf '%s' "${body}") \
        "${addr}/v1/auth/${VAULT_PROVIDER_AUTH_MOUNT}/login")" == "200" ]]
}

# =============================================================================
# bootstrap_openbao_for_crossplane — the minimum that must precede Crossplane
# =============================================================================
# Everything this writes is something Crossplane needs in order to manage
# OpenBao at all:
#
#   the KV mount          — where its SecretV2 resources write
#   crossplane-write      — the policy its sign-in carries
#   the Kubernetes auth   — the backend, its config and the provider's own
#                           role, which is how provider-vault signs in
#
# The Cluster composition declares the backend, its config and that role too,
# and adopts what is here; this only has to come first, because a provider that
# cannot sign in composes nothing. Every other policy and role is the
# composition's alone and deliberately absent here.
#
# On a cluster where the provider's account already signs in, nothing needs a
# vault token and none is asked for: that is every re-run after handover.
# =============================================================================
bootstrap_openbao_for_crossplane() {
    banner "OpenBao bootstrap for Crossplane (mount, policy, sign-in)"

    local _sa_ns="${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}"
    printf '%s\n' \
        "apiVersion: v1" \
        "kind: ServiceAccount" \
        "metadata:" \
        "  name: ${VAULT_PROVIDER_SA}" \
        "  namespace: ${_sa_ns}" \
        | _kubectl_retry apply -f - >/dev/null
    success "ServiceAccount ${VAULT_PROVIDER_SA} present in ${_sa_ns}."

    if vault_provider_signs_in; then
        success "The vault accepts ${VAULT_PROVIDER_SA} as ${VAULT_PROVIDER_ROLE} — nothing to write."
        return 0
    fi

    if ! VAULT_ADDR=$(gentian_service_addr openbao "${OPENBAO_NAMESPACE:-$(ns_kernel secrets)}" 8200 https); then
        error "Could not reach the openbao Service on :8200."
        error "  Neither the ClusterIP nor a kubectl port-forward responded."
        exit 1
    fi
    export VAULT_ADDR
    # bao (unlike a plain curl call) reads its own BAO_ADDR before VAULT_ADDR,
    # so a stale BAO_ADDR left exported in the operator's shell from an
    # earlier manual session — e.g. a pre-purge cluster's address — silently
    # wins here even though VAULT_ADDR just resolved correctly. Found live:
    # this function is the first one in the install to call bao directly, so
    # it is the first to hit that, well before seed_secrets() (later in the
    # run) does its own fresh `export BAO_ADDR=...` and masks the problem for
    # everything after it. Keeping both in sync removes the shell's freedom
    # to disagree with what was just resolved.
    export BAO_ADDR="${VAULT_ADDR}"
    openbao_cli_trust

    if ! _resolve_bao_token; then
        error "Cannot configure the vault without an OpenBao token."
        exit 1
    fi
    export VAULT_TOKEN="${BAO_TOKEN}"

    # ── 1. KV v2 mount — use KV_MOUNT from install.env (default: secret) ─────
    # Must match spec.openbao.kvMount in the cluster claim and the
    # cluster-default Composition, which also uses this env var.
    local _kv_mount="${KV_MOUNT:-secret}"
    if bao secrets list -format=json 2>/dev/null | jq -e --arg m "${_kv_mount}/" '.[($m)]' >/dev/null 2>&1; then
        success "KV v2 mount at '${_kv_mount}/' already present."
    else
        _bao_retry secrets enable -path="${_kv_mount}" kv-v2
        success "KV v2 mount at '${_kv_mount}/' enabled."
    fi

    # ── 2. crossplane-write policy (broad — provider-vault needs sys/* access) ─
    # vault-migrator keeps this policy in sync from here on: a Job of the
    # kernel chart, because no root token survives handover.
    #
    # Captured into a variable, not piped straight into _bao_retry, because
    # stdin is consumed once: a retry inside _bao_retry would send bao an empty
    # body on the second attempt. _BAO_RETRY_STDIN makes it re-feed this same
    # content fresh on every attempt.
    local _crossplane_write_policy
    _crossplane_write_policy=$(sed "s/__KV_MOUNT__/${_kv_mount}/g" "${SCRIPT_DIR}/internal/vaultmigrate/crossplane-write.hcl")
    _BAO_RETRY_STDIN="${_crossplane_write_policy}" _bao_retry policy write crossplane-write -
    success "crossplane-write policy written."

    # ── 3. Kubernetes auth: the backend, its config, the provider's role ─────
    # With kubernetes_host alone the vault reviews a presented token with its
    # own pod's account and the cluster's CA, which is what the composition's
    # AuthBackendConfig says too.
    if bao auth list -format=json 2>/dev/null | jq -e --arg m "${VAULT_PROVIDER_AUTH_MOUNT}/" '.[($m)]' >/dev/null 2>&1; then
        success "Kubernetes auth at '${VAULT_PROVIDER_AUTH_MOUNT}/' already present."
    else
        _bao_retry auth enable -path="${VAULT_PROVIDER_AUTH_MOUNT}" kubernetes
        _bao_retry write "auth/${VAULT_PROVIDER_AUTH_MOUNT}/config" \
            kubernetes_host="https://kubernetes.default.svc"
        success "Kubernetes auth at '${VAULT_PROVIDER_AUTH_MOUNT}/' enabled."
    fi
    _bao_retry write "auth/${VAULT_PROVIDER_AUTH_MOUNT}/role/${VAULT_PROVIDER_ROLE}" \
        bound_service_account_names="${VAULT_PROVIDER_SA}" \
        bound_service_account_namespaces="${_sa_ns}" \
        token_policies=crossplane-write \
        token_ttl=3600
    success "Role ${VAULT_PROVIDER_ROLE} written for ${_sa_ns}/${VAULT_PROVIDER_SA}."

    # Scrub the root token from the process environment so it does not remain
    # visible in /proc/<pid>/environ or child-process env for the rest of
    # the install run.  VAULT_ADDR is kept (harmless; it is a plain URL).
    unset VAULT_TOKEN

    local _waited=0
    until vault_provider_signs_in; do
        if (( _waited >= 60 )); then
            error "The vault does not accept ${_sa_ns}/${VAULT_PROVIDER_SA} as ${VAULT_PROVIDER_ROLE}."
            error "  bao read auth/${VAULT_PROVIDER_AUTH_MOUNT}/role/${VAULT_PROVIDER_ROLE}   shows what the role binds."
            exit 1
        fi
        sleep 5; _waited=$((_waited + 5))
    done
    success "The vault accepts ${VAULT_PROVIDER_SA} as ${VAULT_PROVIDER_ROLE}."
}

# =============================================================================
# _derive <context> <purpose> — the derived-credential function, at file scope.
#
# The derivation itself is _derived (scripts/lib/derive.sh), the one the
# portal login bootstrap and scripts/bootstrap/seed-openbao.sh use as well.
#
# File scope because it has callers outside the step that first needed it.
# Nested inside create_crossplane_secrets it existed only while B-06 ran, and
# `declare -F _derive` — which _keycloak_smtp_settings tested before deriving the
# Postfix password, as it now tests _derived — was therefore false
# everywhere else. On every
# MAIL_SERVICE_MODE=internal cluster that test failed, so Keycloak realm SMTP was
# skipped with "SMTP credentials incomplete" and the realm could not send an
# invitation or a password reset, while the credentials it needed existed.
# =============================================================================
_derive() {
    if [[ "${SECRET_MODE:-derived}" == "random" ]]; then
        openssl rand -hex 32
    else
        _derived "${1}" "${2}"
    fi
}

# _derive answers a different value on every call under secretMode random, so
# it only suits a caller that offers the value to a path created once and
# keeps what the path already held. A caller that hands the value straight to
# its users, and is called more than once, needs the same answer each time:
# the kernel realm's own mail login is asked for twice in one run, and under
# random the realm was configured with one password while the Secret the mail
# server learns it from held another. That one is derived in both modes, by
# calling _derived directly.

create_crossplane_secrets() {
    banner "Create derived-credential Secrets for Cluster XR"

    # Enforce minimum-entropy on MASTER_PASSWORD
    if [[ ${#MASTER_PASSWORD} -lt 16 ]]; then
        error "MASTER_PASSWORD is too weak. It must be at least 16 characters long."
        exit 1
    fi

    # What OpenBao already holds wins over this shell's.
    local existing_secret m_val="" s_val=""
    existing_secret=$(bao kv get -mount=secret -format=json gentian-os/kernel/internal/master-password 2>/dev/null || true)
    if [[ -n "${existing_secret}" ]]; then
        m_val=$(echo "${existing_secret}" | jq -r '.data.data.value // empty' 2>/dev/null || true)
        s_val=$(echo "${existing_secret}" | jq -r '.data.data.salt // empty' 2>/dev/null || true)
    fi
    gentian_settle_derivation "${m_val}" "${s_val}" || exit 1

    # Helper: upsert a K8s Secret in crossplane-system with data.json key.
    #
    # The Secret is what the composition creates the vault path FROM, and it
    # creates it once: an existing path is observed, never overwritten, so a
    # rotated password is never clobbered by a re-run. The cost is that a key
    # added to this file later never arrives on a cluster that already has the
    # path -- which is how a new database's password came to be missing from a
    # path whose Secret carried it, with the failure surfacing as an
    # ExternalSecret that "could not get secret data from provider".
    #
    # So the missing keys are patched in directly, and only the missing ones.
    # Adding what is absent cannot overwrite what somebody rotated.
    _kv_secret() {
        local name="$1" json="$2" path="${3:-}"
        kubectl create secret generic "${name}" \
            -n "${CROSSPLANE_NAMESPACE}" \
            --from-file=data.json=<(printf '%s' "${json}") \
            --dry-run=client -o yaml | kubectl apply --server-side --force-conflicts -f -
        [[ -n "${path}" ]] && _kv_add_missing "${path}" "${json}"
        success "  ${name}"
    }

    # _kv_add_missing <kv path> <json> — add the keys the path does not have.
    # Silent when the vault is unreachable: the path may not exist yet, which
    # is the ordinary case on a first install, and the composition creates it.
    _kv_add_missing() {
        local path="$1" json="$2" have missing
        if ! command -v bao >/dev/null 2>&1; then
            warn "  ${path}: no bao on PATH, so missing keys were not added"
            return 0
        fi
        # The token and the address are both by-products of initializing the
        # vault, and they do not always travel together: a step that has the
        # token from its own init may still have no address, and then every
        # read fails with nothing to say for itself. Both are required.
        if [[ -z "${BAO_TOKEN:-}" || -z "${BAO_ADDR:-}" ]]; then
            OPENBAO_NAMESPACE="${OPENBAO_NAMESPACE:-$(ns_kernel secrets)}" \
                resolve_openbao_access >/dev/null 2>&1 || true
        fi
        if [[ -z "${BAO_TOKEN:-}" ]]; then
            warn "  ${path}: no vault token, so missing keys were not added"
            return 0
        fi
        have=$(bao kv get -mount="${KV_MOUNT:-secret}" -format=json "${path}" 2>/dev/null \
            | jq -c '.data.data // {}' 2>/dev/null) || true
        if [[ -z "${have}" ]]; then
            warn "  ${path}: could not be read, so missing keys were not added"
            return 0
        fi
        missing=$(jq -nc --rawfile have <(printf '%s' "${have}") --rawfile want <(printf '%s' "${json}") \
            '($have | fromjson) as $have | $want | fromjson | with_entries(select(.key as $k | $have | has($k) | not))')
        [[ "${missing}" == "{}" ]] && return 0
        info "  ${path}: adding $(jq -r 'keys | join(", ")' <<<"${missing}")"
        # The keys reach the vault as a JSON object on stdin.
        printf '%s' "${missing}" | bao kv patch -mount="${KV_MOUNT:-secret}" "${path}" - >/dev/null 2>&1 \
            || warn "  ${path}: could not add the missing keys"
    }

    # _kv_held <kv path> <key> — the value the vault holds there, or nothing:
    # no bao, no token, no such path and no such key all answer nothing. It
    # looks for no access of its own: _kv_add_missing has resolved the token
    # and the address by the time this is asked, where they can be had.
    _kv_held() {
        command -v bao >/dev/null 2>&1 || return 0
        [[ -n "${BAO_TOKEN:-}" && -n "${BAO_ADDR:-}" ]] || return 0
        bao kv get -mount="${KV_MOUNT:-secret}" -format=json "$1" 2>/dev/null \
            | jq -r --arg k "$2" '.data.data[$k] // empty' 2>/dev/null || true
    }

    # master-password Secret (referenced by spec.masterPasswordSecretRef in the Cluster claim)
    kubectl create secret generic gentian-os-master-password \
        -n "${CROSSPLANE_NAMESPACE}" \
        --from-file=password=<(printf '%s' "${MASTER_PASSWORD}") \
        --from-file=salt=<(printf '%s' "${DERIVATION_SALT}") \
        --dry-run=client -o yaml | kubectl apply --server-side --force-conflicts -f -
    success "  gentian-os-master-password"

    # ── database/postgresql ───────────────────────────────────────────────────
    _kv_secret "gentian-os-kernel-database-postgresql" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive postgres postgres_user)") \
            --rawfile b <(printf '%s' "$(_derive postgres keycloak_user)") \
            --rawfile c <(printf '%s' "$(_derive postgres keycloak_extensions_user)") \
            --rawfile h <(printf '%s' "$(_derive postgres openfga_user)") \
            --rawfile d <(printf '%s' "$(_derive postgres registrar_user)") \
            '{postgres_password:$a,keycloak_user_password:$b,keycloak_extensions_user_password:$c,openfga_user_password:$h,registrar_user_password:$d}')" \
        "gentian-os/kernel/database/postgresql"

    # ── the platform tenant's desktop database ────────────────────────────────
    # A role of its own on the kernel's PostgreSQL, owning the one database
    # the desktop uses. Its credential is the platform tenant's and is kept
    # under that tenant's paths, laid out as any tenant's desktop database
    # credential is, so the desktop reads it through its tenant's own store
    # and needs no kernel path (kernel/data/kernel-postgres reads the same
    # path for the role's password).
    #
    # The password was a property of the kernel's database path before. A
    # cluster that has it there keeps that value: the role is set to it, and
    # under secretMode random nothing else could reproduce it.
    local desktop_db_password
    desktop_db_password="$(_kv_held "gentian-os/kernel/database/postgresql" portal_shell_user_password)"
    [[ -n "${desktop_db_password}" ]] || desktop_db_password="$(_derive postgres portal_shell_user)"
    _kv_secret "gentian-os-tenants-platform-apps-shell-database" \
        "$(jq -nc \
            --arg h "kernel-postgres-rw.$(ns_kernel data).svc.cluster.local" \
            --rawfile p <(printf '%s' "${desktop_db_password}") \
            '{host:$h,port:"5432",name:"portal_shell",user:"portal_shell_user",password:$p}')" \
        "gentian-os/tenants/platform/apps/shell/database"

    # ── database/mariadb ──────────────────────────────────────────────────────
    _kv_secret "gentian-os-kernel-database-mariadb" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive mariadb root_password)") \
            '{root_password:$a}')"

    # ── cache/redis ───────────────────────────────────────────────────────────
    _kv_secret "gentian-os-kernel-cache-redis" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive redis password)") \
            '{auth_password:$a}')"

    # ── storage/s3 (the object store's administrator) ─────────────────────────
    # Derived under "s3", the store's own name, as its path is; the
    # administrator's access key id is s3-admin, as in seed-openbao.sh.
    _kv_secret "gentian-os-kernel-storage-s3" \
        "$(jq -nc \
            --arg a "s3-admin" \
            --rawfile b <(printf '%s' "$(_derive s3 root_password)") \
            '{root_user:$a,root_password:$b}')"

    # ── identity/keycloak-bootstrap (Keycloak admin, its service accounts) ─────
    _kv_secret "gentian-os-kernel-identity-keycloak-bootstrap" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive keycloak adminPassword)") \
            --rawfile b <(printf '%s' "$(_derive keycloak operatorClientSecret)") \
            --rawfile c <(printf '%s' "$(_derive keycloak provisionerClientSecret)") \
            --rawfile d <(printf '%s' "$(_derive keycloak providerClientSecret)") \
            '{admin_password:$a,operator_client_secret:$b,provisioner_client_secret:$c,provider_client_secret:$d}')" \
        "gentian-os/kernel/identity/keycloak-bootstrap"

    # ── authz/openfga ─────────────────────────────────────────────────────────
    _kv_secret "gentian-os-kernel-authz-openfga" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive openfga preshared_key)") \
            --rawfile director <(printf '%s' "$(_derive openfga director_key)") \
            --rawfile bouncer <(printf '%s' "$(_derive openfga bouncer_key)") \
            --rawfile usher <(printf '%s' "$(_derive openfga usher_key)") \
            --rawfile registrar <(printf '%s' "$(_derive openfga registrar_key)") \
            --rawfile custodian <(printf '%s' "$(_derive openfga custodian_key)") \
            '{preshared_key:$a,director_key:$director,bouncer_key:$bouncer,usher_key:$usher,registrar_key:$registrar,custodian_key:$custodian}')" \
        "gentian-os/kernel/authz/openfga"

    # ── mail/postfix (HMAC-derived fields + operator-supplied relay credentials) ─
    # relay_username and relay_password are omitted when unset rather than written
    # as empty strings. An empty string is a value: it made the path complete, the
    # satisfaction probe Ready, and check-credentials report a credential nobody
    # had supplied as satisfied — while Postfix relayed unauthenticated.
    _kv_secret "gentian-os-kernel-mail-postfix" \
        "$(jq -nc \
            --arg host "${EXTERNAL_SMTP_HOST:-}" \
            --arg port "${EXTERNAL_SMTP_PORT:-587}" \
            --rawfile user <(printf '%s' "${SMTP_RELAY_USERNAME:-}") \
            --rawfile pass <(printf '%s' "${SMTP_RELAY_PASSWORD:-}") \
            '{relay_host:$host,relay_port:$port}
             + (if $user != "" then {relay_username:$user} else {} end)
             + (if $pass != "" then {relay_password:$pass} else {} end)')"

    # ── mail/dovecot (HMAC-derived; used only where mailboxes are hosted) ──────
    # The Cluster XR creates a SecretV2 MR for this path and will seed OpenBao
    # on first apply. The doveadm_password shares its derivation namespace with
    # the object store's secret for cross-service derivation consistency.
    _kv_secret "gentian-os-kernel-mail-dovecot" \
        "$(jq -nc \
            --rawfile doveadm <(printf '%s' "$(_derive dovecot doveadm_password)") \
            --rawfile oidc <(printf '%s' "$(_derive dovecot oidcClientSecret)") \
            '{doveadm_password:$doveadm,oidc_client_secret:$oidc}')"

    # ── mail/system-submission (the platform's own sender) ───────────────────
    # gentian-system@<kernel domain>, the login the kernel realm submits to
    # the cluster's Postfix with (D-03, _keycloak_smtp_settings), for what else
    # of the platform sends mail: a monitoring stack's Alertmanager reads it
    # from the vault. On every cluster, as Postfix is. Derived under
    # secretMode random too, as D-03 derives it: both hold one value. Seeded
    # through the composition like the paths above, so that a cluster whose
    # bootstrap token is gone still gets the path.
    if [[ -n "${KERNEL_DOMAIN:-}" ]]; then
        _kv_secret "gentian-os-kernel-mail-system-submission" \
            "$(jq -nc \
                --arg user "gentian-system@${KERNEL_DOMAIN}" \
                --rawfile pass <(printf '%s' "$(_derived smtp password)") \
                '{username:$user,password:$pass}')" \
            "gentian-os/kernel/mail/system-submission"
    fi

    # ── oidc/openbao (the Keycloak client secret OpenBao authenticates with) ──
    # Derived rather than operator-supplied: it is shared between two machines,
    # never typed by a human, and so belongs to the generated class. Both ends
    # read it from the same path, so they cannot drift.
    _kv_secret "gentian-os-kernel-oidc-openbao" \
        "$(jq -nc \
            --rawfile a <(printf '%s' "$(_derive openbao oidcClientSecret)") \
            '{client_secret:$a}')"

    success "The input Secrets are applied to ${CROSSPLANE_NAMESPACE}."
}

# =============================================================================
# derived_kv_paths — the vault paths create_crossplane_secrets adds missing
# keys to: the third argument of its _kv_secret calls, read out of the
# function itself so that a path added there is covered here without being
# listed twice.
# =============================================================================
derived_kv_paths() {
    sed -n '/^create_crossplane_secrets() {/,/^}/p' "${BASH_SOURCE[0]}" |
        sed -nE 's/^[[:space:]]+"(gentian-os\/[^"]+)"[[:space:]]*$/\1/p'
}

# =============================================================================
# external_secrets_missing_derived_keys — "<namespace>/<name>" of every
# ExternalSecret that reads one of derived_kv_paths and is not Ready.
#
# A release that adds a key to one of those paths ships the ExternalSecret
# that reads it, and Argo CD applies that on its own. The vault learns the key
# only from create_crossplane_secrets, which B-07 runs -- and B-07 was
# satisfied by the master-password Secret alone, so on an installed cluster
# the key never arrived and the ExternalSecret failed until someone forced
# the step. Not Ready is the signal rather than the reason given: the
# condition says only "could not get secret data from provider", and the
# event naming the missing key expires.
# =============================================================================
external_secrets_missing_derived_keys() {
    local paths
    paths="$(derived_kv_paths | jq -R . | jq -sc .)" || return 0
    kubectl get externalsecrets.external-secrets.io -A -o json 2>/dev/null |
        jq -r --argjson paths "${paths}" '.items[]
               | select([(.status.conditions // [])[]
                         | select(.type == "Ready" and .status == "True")] | length == 0)
               | select([(.spec.data // [])[].remoteRef.key, (.spec.dataFrom // [])[].extract.key]
                        | any(. as $k | $paths | index($k)))
               | "\(.metadata.namespace)/\(.metadata.name)"' 2>/dev/null || true
}

# =============================================================================
# kv_seeds_without_input — the name of every input Secret a vault seed of the
# Cluster composition reads and the provisioning namespace does not hold.
#
# The composition seeds a vault path from a Secret create_crossplane_secrets
# writes. A release that adds a seed ships the composed resource, and Argo CD
# applies it on its own; the Secret it reads comes only from B-07. Until then
# the seed cannot create its path, and nothing that reads the path need say
# so: an ExternalSecret whose path is absent may report itself Ready with no
# Secret made.
# =============================================================================
kv_seeds_without_input() {
    local ns name
    ns="$(ns_kernel provisioning)"
    kubectl get secretv2.kv.vault.upbound.io -o json 2>/dev/null |
        jq -r '.items[].spec.forProvider.dataJsonSecretRef.name // empty
               | select(startswith("gentian-os-kernel-"))' 2>/dev/null | sort -u |
        while IFS= read -r name; do
            kubectl get secret "${name}" -n "${ns}" >/dev/null 2>&1 || printf '%s\n' "${name}"
        done
}

# =============================================================================
# report_unready_composed <xr-name> — which composed resources are holding it up
#
# Prints the kind, name and the provider's own message for anything not Ready
# and Synced. The messages are the diagnosis: "path is already in use at oidc/"
# and "ProviderConfig openbao not found" each name their cause exactly.
# =============================================================================
report_unready_composed() {
    local xr_name="$1"
    kubectl get managed -l "crossplane.io/composite=${xr_name}" -o json 2>/dev/null |
        python3 -c '
import json, sys
try:
    doc = json.load(sys.stdin)
except Exception:
    sys.exit(0)
for x in doc.get("items", []):
    conds = {c["type"]: c for c in (x.get("status", {}).get("conditions") or [])}
    ready = conds.get("Ready", {}).get("status")
    synced = conds.get("Synced", {}).get("status")
    if ready == "True" and synced == "True":
        continue
    kind = x.get("kind", "?")
    name = x.get("metadata", {}).get("name", "?")
    pols = x.get("spec", {}).get("managementPolicies") or []
    if "keycloak.crossplane.io" in x.get("apiVersion", ""):
        later = "  (later phase — not blocking this step)"
    elif pols == ["Observe"]:
        later = "  (observe-only — not blocking this step)"
    else:
        later = ""
    print(f"    {kind}/{name}  Ready={ready} Synced={synced}{later}")
    msg = (conds.get("Synced", {}).get("message")
           or conds.get("Ready", {}).get("message") or "").strip()
    if msg:
        first = " ".join(msg.split())[:220]
        print(f"      {first}")
'
}

# =============================================================================
# xcluster_structural_ready <xr-name> — is everything this STEP owes ready?
#
# Not the XR's own Ready condition, which function-auto-ready aggregates over
# every composed resource without exception. The Cluster composition also
# renders the Keycloak objects the kernel realm needs — an OIDC Client and its
# two mappers — and those cannot become Ready here by construction: they need
# ProviderConfig.keycloak.crossplane.io, which the root ApplicationSet
# delivers at sync-wave 16, behind Keycloak itself at wave 9. Both are applied
# by C-02, which runs after this step. So waiting on the XR's own Ready
# condition is waiting for a later phase to have already happened, and on a
# genuinely fresh cluster it can only ever time out.
#
# The observe-only resources are excluded for a second, independent reason.
# The composition's jwt AuthBackend is managementPolicies: ["Observe"] — it
# never creates anything, it reads the oidc mount so the tenant-admin policy
# can template the mount accessor. provider-vault reads that backend through
# auth/oidc/config, and at this point in the install there is nothing there to
# read: B-07 enables the mount, but the config is written by
# D-07-openbao-oidc-config, which is four phases later because it needs both
# the Keycloak client secret ESO materializes from a KV path THIS step creates
# and a Keycloak actually serving its discovery document. Waiting here for an
# observe-only resource to reflect a write that a later phase makes is waiting
# for this run to have already finished.
#
# Observe-only is the general form of both cases, and the honest test: a
# resource this composition does not create is a resource this step cannot
# make ready, so it cannot be a gate on this step's own work. Selected by
# managementPolicies rather than by kind or API group, so anything added to
# the composition later under the same contract is covered without editing
# this.
#
# What B-08 owes the steps after it is its `provides:` line — the KV mount and
# its seeded paths, the policies, the auth backends and roles it creates, the
# AppProject and the ClusterSecretStore. All of those are ready in the first
# pass. Nothing here abandons the rest: the Keycloak objects reconcile when
# wave 16 lands, and D-07 writes the oidc config later in this same run.
# =============================================================================
xcluster_structural_ready() {
    local xr_name="$1"
    kubectl get managed -l "crossplane.io/composite=${xr_name}" -o json 2>/dev/null |
        python3 -c '
import json, sys
try:
    doc = json.load(sys.stdin)
except Exception:
    sys.exit(1)
items = doc.get("items", [])
if not items:
    sys.exit(1)
for x in items:
    # Depends on a phase this step precedes (Keycloak, wave 9/16).
    if "keycloak.crossplane.io" in x.get("apiVersion", ""):
        continue
    # The vault OIDC roles need the auth/oidc backend, which is configured
    # once Keycloak answers (D-04): as Keycloak-dependent as the above.
    if "jwt.vault.upbound.io" in x.get("apiVersion", ""):
        continue
    # The system-tier engines. Their Helm values are ConfigMaps and a Secret
    # that the 08-data-plane ApplicationSet syncs, and that ApplicationSet is
    # created by C-02 -- the step after this one. So a Release cannot be Ready
    # here by construction, for exactly the reason the Keycloak objects above
    # cannot: it is waiting on a phase this step precedes. Gating on it is
    # waiting for a later phase to have already happened, and on a fresh
    # cluster it can only ever time out.
    #
    # C-02 waits for them instead, once it has synced what they read.
    if "helm.crossplane.io" in x.get("apiVersion", ""):
        continue
    # Observe-only: reflects state this composition does not create.
    if [p for p in (x.get("spec", {}).get("managementPolicies") or []) if p == "Observe"] \
       and len(x.get("spec", {}).get("managementPolicies") or []) == 1:
        continue
    conds = {c["type"]: c for c in (x.get("status", {}).get("conditions") or [])}
    if conds.get("Ready", {}).get("status") != "True":
        sys.exit(1)
sys.exit(0)
'
}

# =============================================================================
# composed_permission_errors <xr-name> — composed resources the provider may not touch
#
# Prints one line per composed resource whose provider was refused by the API
# server, and nothing at all otherwise. Used to end a wait early: a permission
# error is not a slow resource, it is a resource that will never arrive.
#
# The distinction matters because both look identical from the XR. An XCluster
# blocked on a missing RBAC rule reports "Unready resources" and stays there for
# the whole timeout, and the sentence naming the missing verb sits on a composed
# object nobody thought to read. Fifteen minutes of waiting, then a message that
# was true in the first thirty seconds.
# =============================================================================
composed_permission_errors() {
    local xr_name="$1"
    kubectl get managed -l "crossplane.io/composite=${xr_name}" -o json 2>/dev/null |
        python3 -c '
import json, sys
try:
    doc = json.load(sys.stdin)
except Exception:
    sys.exit(0)
for x in doc.get("items", []):
    conds = {c["type"]: c for c in (x.get("status", {}).get("conditions") or [])}
    msg = " ".join(((conds.get("Synced", {}).get("message") or "")
                    + " " + (conds.get("Ready", {}).get("message") or "")).split())
    # The API server phrases every RBAC denial this way, whatever the verb:
    #   ... is forbidden: User "system:serviceaccount:..." cannot get resource ...
    if "is forbidden" in msg or "cannot list resource" in msg or "cannot get resource" in msg:
        kind = x.get("kind", "?")
        name = x.get("metadata", {}).get("name", "?")
        print(f"    {kind}/{name}")
        print(f"      {msg[:260]}")
'
}

# =============================================================================
# wait_for_xcluster_ready <xr-name> <timeout> — wait, and say what is blocking
#
# A silent wait on a composite is the wrong shape: the XR is not Ready because
# some composed resource is not, and that resource already knows why. Reporting
# only after the deadline means the operator watches a still cursor for fifteen
# minutes and then reads a message that was available in the first thirty
# seconds.
#
# So the not-Ready set is printed periodically. The deadline still ends the
# wait; it just stops being the first moment anything is said.
# =============================================================================
wait_for_xcluster_ready() {
    local xr_name="$1" timeout="$2"
    local secs="${timeout%s}"; secs="${secs%m}"
    case "${timeout}" in *m) secs=$(( secs * 60 )) ;; esac

    local waited=0 interval=15 report_every=60 since_report=0 perm_seen=0
    while (( waited < secs )); do
        # The XR's own Ready first: when everything including the Keycloak
        # objects has reconciled — a re-run on an established cluster — that is
        # the honest answer and the cheapest check.
        if kubectl get "xcluster.gentianos.io/${xr_name}" \
            -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null | grep -q True; then
            return 0
        fi
        # Otherwise: is everything this step actually owes ready? On a fresh
        # cluster the Keycloak objects cannot be, and never will be until a
        # later phase this step precedes. See xcluster_structural_ready.
        if xcluster_structural_ready "${xr_name}"; then
            success "Cluster XR ${xr_name}: everything this step provides is Ready."
            info "  Its Keycloak objects reconcile once the root ApplicationSet"
            info "  brings up Keycloak (wave 9) and its ProviderConfig (wave 16)."
            return 0
        fi
        sleep "${interval}"
        waited=$(( waited + interval ))
        since_report=$(( since_report + interval ))
        if (( since_report >= report_every )); then
            since_report=0
            info "  still waiting (${waited}s of ${secs}s) — not Ready:"
            report_unready_composed "${xr_name}"
        fi

        # A permission error does not resolve by waiting. Checked on every poll
        # and required twice in a row, because RBAC that was applied moments ago
        # takes a beat to reach the API server's caches and a single reading
        # would turn that into a false verdict.
        local perm
        perm="$(composed_permission_errors "${xr_name}")"
        if [[ -n "${perm}" ]]; then
            if (( ${perm_seen:-0} )); then
                echo ""
                error "The provider is not permitted to manage these, so waiting cannot help:"
                echo "${perm}" >&2
                error "This is RBAC, not a slow resource. The provider's ServiceAccount is"
                error "  missing a rule for the resource named above."
                error "  Roles: crossplane/providers/provider-rbac.yaml"
                return 1
            fi
            perm_seen=1
        else
            perm_seen=0
        fi
    done

    error "XCluster ${xr_name} did not become Ready within ${timeout}."
    error "Still not Ready:"
    report_unready_composed "${xr_name}"
    error "Diagnose with:"
    error "  kubectl describe xcluster.gentianos.io ${xr_name}"
    error "  kubectl get managed -l crossplane.io/composite=${xr_name}"
    return 1
}

apply_cluster_xr() {
    banner "Apply Cluster XR (kernel structural provisioning)"

    local claims_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel/claims"
    [[ -f "${claims_dir}/cluster.yaml" ]] || {
        error "No Cluster claim at ${claims_dir}/cluster.yaml — run install.sh's cluster scaffolding step first."
        exit 1
    }

    info "Applying Cluster claim from ${claims_dir}/cluster.yaml..."
    kubectl apply -f "${claims_dir}/cluster.yaml"

    # Crossplane generates a unique name for the XCluster composite (e.g.
    # ifk-l2-prod-k4d2m). Read it from the Claim's resourceRef once populated.
    local claim_name
    claim_name="$(gentian_cluster_claim_name)"
    info "Waiting for Claim ${claim_name} to be bound to a composite (up to 60s)..."
    local xr_name=""
    local deadline=$((SECONDS + 60))
    until [[ -n "${xr_name}" ]]; do
        xr_name=$(kubectl get cluster.gentianos.io "${claim_name}" -n "${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}" \
            -o jsonpath='{.spec.resourceRef.name}' 2>/dev/null || true)
        if (( SECONDS > deadline )); then
            error "Claim ${claim_name} was never bound to a composite after 60s."
            error "  kubectl describe cluster.gentianos.io ${claim_name} -n ${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}"
            exit 1
        fi
        [[ -n "${xr_name}" ]] || sleep 3
    done
    info "  Composite name: ${xr_name}"

    info "Waiting for XCluster ${xr_name} to be Ready (timeout: ${CLUSTER_XR_TIMEOUT})..."
    wait_for_xcluster_ready "${xr_name}" "${CLUSTER_XR_TIMEOUT}" || exit 1

    success "Cluster XR ${xr_name} is Ready — kernel structural resources provisioned."

    local mr_count
    mr_count=$(kubectl get managed -l "crossplane.io/composite=${xr_name}" --no-headers 2>/dev/null | wc -l | tr -d ' ')
    info "  ${mr_count} managed resource(s) reconciled."
}

# =============================================================================
# seed_secrets_remaining — Seed the KV paths that the Cluster XR does not
# manage: internal/master-password, dns/cloudflare,
# database/cnpg, and other kernel paths.
# Delegates to the existing seed-openbao.sh (uses kv_put_once for safety).
# =============================================================================
seed_secrets_remaining() {
    # seed_secrets() is defined in scripts/lib/openbao.sh (sources
    # seed-openbao.sh). The Cluster XR already wrote the HMAC-derived paths (or
    # observed them if they pre-existed). seed_secrets skips those via
    # kv_put_once and writes only the paths the Cluster XR does not cover.
    seed_secrets
    seed_repository_credentials
    seed_usage_statistics_key
    seed_bundle_signing_key
    seed_internal_ca
    seed_object_store_signing_keys
}

# _seed_once <kv path> — write the JSON object on stdin to the path, only if
# the path has never been written. `kv put -cas=0` is that test, made by the
# vault itself, so a path this run merely failed to read is not replaced.
# The values travel on stdin, never as arguments a process listing shows.
_seed_once() {
    bao kv put -mount=secret -cas=0 "$1" - >/dev/null 2>&1
}

# =============================================================================
# seed_internal_ca — the cluster's internal CA, gentian-ca, in the vault
# =============================================================================
# OpenBao's PKI engine at pki-internal holds the CA, and its key never leaves
# it: the root is generated inside the vault (root/generate/internal), and
# cert-manager asks the vault to sign (kernel/manifests/cert-manager/
# internal-ca.yaml). Made once and never replaced: every certificate the
# cluster issues in-cluster chains to it, and a new one would be an anchor
# nothing trusts yet. The recovery kit, which opens the vault, reaches it with
# everything else the vault holds.
#
# The role gentian-ca says what may be signed: the object store's, Argo CD's
# and the shared MariaDB's names, and
# on a self-signed cluster, where gentian-ca is the anchor of the public
# names too, the kernel domain and the names under it. Rewritten on every
# run, so it follows the issuer mode. Certificates live at most 90 days,
# cert-manager's default; cert-manager renews them at two thirds of that, so
# a sealed vault leaves about 30 days before the first one expires.
#
# The CA's certificate is written to gentian-root-ca-tls in cert-manager's
# namespace, ca.crt and tls.crt and no key: the anchor a self-signed cluster
# hands to its clients (certificates.trustAnchorSecret).
#
# A private-ca cluster seeds nothing: gentian-ca is the person's own CA.
# =============================================================================
INTERNAL_CA_MOUNT="pki-internal"

# _internal_ca_role — write the role gentian-ca for this cluster's issuer mode.
_internal_ca_role() {
    local s3; s3="$(ns_system s3)"
    local svc="seaweedfs-all-in-one"
    local names="seaweedfs-server,seaweedfs-shell,${svc},${svc}.${s3},${svc}.${s3}.svc,${svc}.${s3}.svc.cluster.local"
    # The Gateway checks Argo CD's server against this name.
    local gitops; gitops="$(ns_kernel gitops)"
    names="${names},argocd-server.${gitops}.svc,argocd-server.${gitops}.svc.cluster.local"
    # The shared MariaDB's server certificate.
    local mariadb; mariadb="$(ns_system mariadb)"
    names="${names},mariadb.${mariadb}.svc,mariadb.${mariadb}.svc.cluster.local"
    local subdomains=false wildcard=false
    if [[ "$(gentian_issuer_mode)" == "self-signed" && -n "${KERNEL_DOMAIN:-}" ]]; then
        names="${names},${KERNEL_DOMAIN}"
        subdomains=true
        wildcard=true
    fi
    bao write "${INTERNAL_CA_MOUNT}/roles/gentian-ca" \
        allowed_domains="${names}" allow_bare_domains=true \
        allow_subdomains="${subdomains}" allow_wildcard_certificates="${wildcard}" \
        allow_glob_domains=false allow_localhost=false allow_any_name=false \
        allow_ip_sans=false allowed_uri_sans="" allowed_other_sans="" \
        enforce_hostnames=true server_flag=true client_flag=true \
        key_type=ec key_bits=256 ttl=2160h max_ttl=2160h \
        no_store=true require_cn=false >/dev/null
}

# _internal_ca_publish <ns> — the CA's certificate, without a key, as
# gentian-root-ca-tls. Only over a Secret that is this one's; a Secret of that
# name somebody else made is left.
_internal_ca_publish() {
    local ns="$1" cur crt
    crt="$(bao read -field=certificate "${INTERNAL_CA_MOUNT}/cert/ca" 2>/dev/null)" || return 1
    [[ -n "${crt}" ]] || return 1
    cur="$(kubectl get secret gentian-root-ca-tls -n "${ns}" -o json 2>/dev/null || true)"
    if [[ -n "${cur}" ]] && ! jq -e '.metadata.labels["gentianos.io/issuer-role"] == "internal-ca"' \
        <<< "${cur}" >/dev/null 2>&1; then
        warn "${ns}/gentian-root-ca-tls is not the internal CA's; left as it is."
        return 0
    fi
    jq -n --arg c "${crt}" --arg ns "${ns}" '{
        apiVersion: "v1", kind: "Secret", type: "Opaque",
        metadata: {name: "gentian-root-ca-tls", namespace: $ns,
                   labels: {"app.kubernetes.io/managed-by": "gentian-install",
                            "app.kubernetes.io/part-of": "gentian-os",
                            "gentianos.io/issuer-role": "internal-ca"}},
        stringData: {"ca.crt": ($c + "\n"), "tls.crt": ($c + "\n")}}' |
        kubectl apply --server-side --force-conflicts -f - >/dev/null
}

seed_internal_ca() {
    local mount="${INTERNAL_CA_MOUNT}" default ns
    if [[ "$(gentian_issuer_mode)" == "private-ca" ]]; then
        info "issuerMode is private-ca: gentian-ca is your own CA, and the vault holds none."
        return 0
    fi
    if ! bao secrets list -format=json 2>/dev/null | jq -e --arg m "${mount}/" '.[$m]' >/dev/null 2>&1; then
        if ! bao secrets enable -path="${mount}" -max-lease-ttl=87600h \
            -description="gentian-ca, the cluster's internal CA" pki >/dev/null; then
            error "The vault's PKI engine could not be enabled at ${mount}/."
            return 1
        fi
    fi
    bao secrets tune -max-lease-ttl=87600h "${mount}" >/dev/null || return 1

    # Only an answer that there is no CA is a reason to make one: a vault
    # that is sealed, unreachable or refuses fails here instead.
    if ! default="$(bao read -format=json "${mount}/config/issuers" 2>/dev/null | jq -er '.data.default')"; then
        error "Could not read the internal CA from the vault at ${mount}/; nothing was changed."
        return 1
    fi
    ns="$(gentian_cert_manager_namespace 2>/dev/null || echo "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}")"
    if [[ -n "${default}" ]]; then
        info "Internal CA already in the vault; left as it is."
    else
        if ! bao write "${mount}/root/generate/internal" \
            common_name=gentian-root-ca organization=gentian-os \
            key_type=ec key_bits=256 ttl=87600h max_path_length=0 \
            issuer_name=gentian-root-ca key_name=gentian-root-ca >/dev/null; then
            error "The vault could not generate the internal CA at ${mount}/."
            return 1
        fi
        success "Internal CA generated in the vault, at ${mount}/."
    fi
    if ! _internal_ca_role; then
        error "The internal CA's role ${mount}/roles/gentian-ca could not be written."
        return 1
    fi
    _internal_ca_publish "${ns}" ||
        warn "The internal CA's certificate could not be written to ${ns}/gentian-root-ca-tls."
}

# =============================================================================
# seed_object_store_signing_keys — the keys the object store signs tokens with
# =============================================================================
# Random, written once, beside the store's administrator
# (kernel/services/infra-seaweedfs/manifests/templates/externalsecret.yaml
# says what each one signs). Not derived from the master password: nothing
# else the cluster holds should reproduce them. Rotating one is writing a new
# value here and restarting the store (docs/concepts/operations.md).
# =============================================================================
seed_object_store_signing_keys() {
    local path="gentian-os/kernel/storage/s3/jwt" dir key ok=1
    if [[ -n "$(bao kv get -mount=secret -field=signing_key "${path}" 2>/dev/null || true)" ]]; then
        info "Object store signing keys already in the vault; left as they are."
        return 0
    fi
    # Through files, not arguments: a value in an argument list is in the
    # process table for as long as the command runs.
    dir="$(mktemp -d)" || return 1
    chmod 700 "${dir}"
    for key in signing_key signing_read_key filer_signing_key filer_signing_read_key; do
        (umask 077; openssl rand -hex 32 | tr -d '\n' > "${dir}/${key}") || ok=0
    done
    if (( ok == 0 )) || ! jq -n --rawfile a "${dir}/signing_key" --rawfile b "${dir}/signing_read_key" \
        --rawfile c "${dir}/filer_signing_key" --rawfile d "${dir}/filer_signing_read_key" \
        '{signing_key: $a, signing_read_key: $b, filer_signing_key: $c, filer_signing_read_key: $d}' |
        _seed_once "${path}"; then
        rm -rf "${dir}"
        error "The object store's signing keys could not be written to the vault at ${path}."
        return 1
    fi
    rm -rf "${dir}"
    success "Object store signing keys stored at ${path}."
}

# =============================================================================
# seed_usage_statistics_key — the key this cluster signs its usage statistics reports with
# =============================================================================
# 32 random bytes, as hex, under their own path. The operator derives an
# Ed25519 key pair from them (internal/usagestatistics): the private half signs
# each report and the public half travels in it, so the address the reports go
# to can tell one cluster's reports from anybody else's without having been
# given anything first.
#
# Random and not derived from the master password, because it must not be
# reproducible from anything else the cluster holds. Written once and never
# again: a new seed is a new identity, and every report after it would look
# like another cluster's. So an existing value is left alone, including by a
# run that cannot read it.
#
# Not written at all where the report is turned off: a cluster that sends
# nothing is given no key to send it with. Turning the report on later means
# running this step again while the installer can still write to the vault.
#
# The path sits under gentian-os/kernel/ for the reason the repository
# credentials do: it is the one prefix ESO may read.
# =============================================================================
seed_usage_statistics_key() {
    local path="gentian-os/kernel/usage-statistics" have
    if [[ "$(gentian_usage_statistics_enabled)" != "true" ]]; then
        info "Usage statistics report is off: no signing key is seeded."
        return 0
    fi
    have="$(bao kv get -mount=secret -field=signing_seed "${path}" 2>/dev/null || true)"
    if [[ -n "${have}" ]]; then
        info "Usage statistics report signing key already present; left as it is."
        return 0
    fi
    # Absent, or unreadable. `kv put` with check-and-set 0 writes only when
    # the path has never been written, so a path this run merely failed to
    # read is not replaced.
    if ! jq -n --rawfile s <(openssl rand -hex 32 | tr -d '\n') '{signing_seed: $s}' | _seed_once "${path}"; then
        warn "The usage statistics report signing key could not be written to OpenBao."
        warn "  No report is sent without it; the operator records that it has no key."
        return 0
    fi
    success "Usage statistics report signing key stored."
}

# =============================================================================
# seed_bundle_signing_key — the key this cluster signs its bundles with
# =============================================================================
# 32 random bytes, as hex, at gentian-os/kernel/backup/signing. The operator
# derives an Ed25519 key pair from them (internal/backup/signature.go), signs
# every bundle's manifest with it, and checks a bundle it restores with it:
# only a bundle this cluster signed, of a tenant of the same name, brings back
# the rights granted in the tenant (docs/security/design.md).
#
# Its own key, not the director's git signing key: that one signs commits to
# the deployments repository and is the director's, and a key that signs two
# kinds of thing is a key whose signature on one can be passed off as the
# other.
#
# Written once and never replaced: a new key makes every earlier bundle read
# as another cluster's. An existing value is left alone, including by a run
# that cannot read it (kv put -cas=0). A run from a recovery kit brings the
# kit's key (BUNDLE_SIGNING_SEED), so a cluster rebuilt from the kit keeps it
# and its bundles still hold. The value travels on stdin, never as an
# argument.
# =============================================================================
seed_bundle_signing_key() {
    local path="gentian-os/kernel/backup/signing" have dir from="at random"
    have="$(bao kv get -mount=secret -field=signing_seed "${path}" 2>/dev/null || true)"
    if [[ -n "${have}" ]]; then
        if [[ -n "${BUNDLE_SIGNING_SEED:-}" && "${have}" != "${BUNDLE_SIGNING_SEED}" ]]; then
            warn "The vault holds a bundle signing key other than the recovery kit's; the vault's is kept."
            warn "  Bundles the kit's cluster signed read as another cluster's here."
        fi
        info "Bundle signing key already in the vault; left as it is."
        return 0
    fi
    dir="$(mktemp -d)" || return 1
    chmod 700 "${dir}"
    if [[ "${BUNDLE_SIGNING_SEED:-}" =~ ^[0-9a-f]{64}$ ]]; then
        (umask 077; printf '%s' "${BUNDLE_SIGNING_SEED}" > "${dir}/seed")
        from="from the recovery kit"
    else
        [[ -n "${BUNDLE_SIGNING_SEED:-}" ]] && warn "The recovery kit's bundle signing key is not 64 hex characters; a new one is made."
        (umask 077; openssl rand -hex 32 | tr -d '\n' > "${dir}/seed")
    fi
    if [[ ! -s "${dir}/seed" ]] || ! jq -n --rawfile s "${dir}/seed" '{signing_seed: $s}' | _seed_once "${path}"; then
        rm -rf "${dir}"
        warn "The bundle signing key could not be written to the vault at ${path}."
        warn "  Bundles are written unsigned until it is, and a restore of one brings"
        warn "  back no right that was granted in the tenant. Run this step again."
        return 0
    fi
    rm -rf "${dir}"
    success "Bundle signing key stored at ${path} (${from})."
}

# =============================================================================
# seed_repository_credentials — persist the tier-0 deployments token
# =============================================================================
# The installer collects this token at the credential prompt, and until now the
# only thing it did with it was create a Secret imperatively. Nothing wrote it
# to OpenBao, so the Repository claim in step 16b would gate on a path that
# never gets a value: its ExternalSecrets would never sync, the ArgoCD
# repository credential would never appear, and the gentian-claims
# ApplicationSet would never be able to read the deployments repo.
#
# The path sits under gentian-os/kernel/ because the eso-read policy grants read
# on that prefix and nothing else — a credential stored anywhere else is
# unreadable by ESO no matter who wrote it.
# =============================================================================
seed_repository_credentials() {
    local row req name user_var token_var
    for row in "${GENTIAN_REPO_CREDENTIALS[@]}"; do
        IFS='|' read -r req name _ _ <<<"${row}"
        user_var="$(_repo_credential "${req}" username)"
        token_var="$(_repo_credential "${req}" token)"

        # The platform's own repositories are public unless install.env says
        # they authenticate, and then they have no path to seed. Their
        # Repository claims gate on the same paths as the deployments one, so
        # where they do authenticate they need the value here just as much.
        if [[ "${req}" != "deployments-repository" && "$(_repo_credential_mode "${req}")" == "none" ]]; then
            continue
        fi
        if [[ -z "${!token_var:-}" ]]; then
            if [[ "${req}" == "deployments-repository" ]]; then
                info "No deployments repository token supplied; skipping its OpenBao path."
            fi
            continue
        fi

        info "Seeding gentian-os/kernel/repositories/${name}..."
        # Written every time, not once: a rotated token has to replace the
        # one that is there.
        if ! jq -n --rawfile u <(printf '%s' "${!user_var:-x-access-token}") \
            --rawfile p <(printf '%s' "${!token_var}") '{username: $u, password: $p}' \
            | bao kv put -mount=secret "gentian-os/kernel/repositories/${name}" - >/dev/null 2>&1; then
            error "Could not write the ${name} repository credential to OpenBao."
            error "  Its Repository claim will not become satisfied without it."
            return 1
        fi
        success "Repository credential stored: ${name}."
    done
}

# =============================================================================
# resync_credential_consumers — release the consumers that latched while the
# credentials they read did not exist yet.
#
# The DNS credential is seeded HERE, at B-10, but the two things that read it
# are created well before: the external-dns ExternalSecret arrives with the
# bootstrap chart at B-03, and the DNS-01 ClusterIssuer at A-06. Neither can
# simply be moved later — the ClusterIssuer has to exist before anything
# requests a certificate against it — and the credential cannot be seeded
# earlier, because the KV mount it goes into is B-04's and the policy that
# makes it readable is B-05's. So both consumers necessarily spend several
# steps pointed at a path that answers 403, and both record that failure.
#
# What turns that from a slow install into a stuck one is that neither retries
# on a schedule the install can wait out, once the value does arrive:
#
#   ESO backs off exponentially, per ExternalSecret. Observed on a fresh
#   cluster: retries 128s and then 256s apart, against a refreshInterval of 1h.
#   An ExternalSecret that failed through the B-03 → B-10 window can sit
#   unsynced for a quarter of an hour after its path became readable.
#
#   cert-manager does not re-reconcile an Issuer when the Secret its solver
#   names finally appears. Same cluster, same run: the ClusterIssuer latched
#   `failed to get secret "cloudflare-api-token": not found` at 17:13:15 and
#   was still reporting it at 17:44:03 — seventeen minutes after ESO had
#   materialized that exact Secret in that exact namespace at 17:27:21.
#
# The second one does not clear on its own within any patience the installer
# has, and everything downstream of it fails while naming something else. No
# ready issuer means the kernel wildcard Certificate never issues; the gateway
# goes on serving whatever it already had; and D-07 dies on OpenBao refusing
# the discovery document's TLS — three layers away from the credential that was
# late, and describing a certificate problem rather than a seeding one.
#
# A nudge, not a repair. An annotation is exactly what both controllers watch
# for, neither is asked to do anything it would not eventually have done by
# itself, and a cluster where nothing latched sees no change at all.
# =============================================================================

# The ExternalSecrets that have no Ready=True condition — failed, or never yet
# synced. Both want the same nudge, and distinguishing them here would only
# narrow what the fix covers.
_not_ready_external_secrets() {
    kubectl get externalsecrets.external-secrets.io -A -o json 2>/dev/null |
        jq -r '.items[]
               | select([(.status.conditions // [])[]
                         | select(.type == "Ready" and .status == "True")] | length == 0)
               | "\(.metadata.namespace) \(.metadata.name)"' 2>/dev/null || true
}

# ClusterIssuers only. A-06 creates no namespaced Issuers, and the failure this
# exists for is specifically a cluster-scoped solver reading a Secret out of
# cert-manager's own namespace.
_not_ready_cluster_issuers() {
    kubectl get clusterissuers.cert-manager.io -o json 2>/dev/null |
        jq -r '.items[]
               | select([(.status.conditions // [])[]
                         | select(.type == "Ready" and .status == "True")] | length == 0)
               | .metadata.name' 2>/dev/null || true
}

resync_credential_consumers() {
    local stamp ns name count=0
    stamp="$(date +%s)"

    # ExternalSecrets first, and then a wait: these PRODUCE the Secrets the
    # issuers read, so nudging an issuer before its Secret exists would only
    # latch it a second time — the same ordering fault this function is here to
    # undo, reproduced inside the undoing.
    while read -r ns name; do
        [[ -n "${ns}" && -n "${name}" ]] || continue
        # force-sync is ESO's own trigger: any changed value makes it reconcile
        # now rather than at the end of its backoff.
        if kubectl annotate externalsecret "${name}" -n "${ns}" \
            force-sync="${stamp}" --overwrite >/dev/null 2>&1; then
            count=$(( count + 1 ))
        fi
    done <<< "$(_not_ready_external_secrets)"

    if (( count > 0 )); then
        info "Re-syncing ${count} ExternalSecret(s) that failed before their paths were seeded..."
        # Waited out by PROGRESS, not by emptiness. Emptiness never arrives: the
        # credential catalog declares a CredentialRequirement for every DNS
        # provider it supports, so a cluster on Cloudflare carries permanently
        # unsynced ExternalSecrets for the providers it does not use.
        # They are not failures, they are providers this cluster does not use,
        # and a wait for "all Ready" would burn its whole budget on every
        # install and then report a timeout for the normal state of affairs.
        #
        # So: stop as soon as a poll produces no further change. What this
        # waits for is the ones that CAN come good doing so, which is all the
        # ClusterIssuer nudge below needs.
        local deadline=$(( SECONDS + 120 )) prev="" now=""
        prev="$(_not_ready_external_secrets)"
        while (( SECONDS < deadline )); do
            sleep 5
            now="$(_not_ready_external_secrets)"
            # `if` for legibility, not for safety: `[[ ... ]] && break` is
            # also correct under `set -e`, because a failing command before the
            # final && of a list is exempt from errexit. The form that does bite
            # is one as the LAST statement of a function, where the function
            # then returns non-zero to a bare caller.
            if [[ "${now}" == "${prev}" ]]; then
                break
            fi
            prev="${now}"
        done
    fi

    # Before C-01 there is no openbao ClusterSecretStore, so no ExternalSecret
    # can produce the Secrets the issuers read: waiting here only spent three
    # and a half minutes of every install before the same warning. C-01 runs
    # this function again once the store is Ready.
    if [[ "$(kubectl get clustersecretstore openbao \
        -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)" != "True" ]]; then
        if [[ -n "$(_not_ready_cluster_issuers)" ]]; then
            info "ClusterIssuers wait for the secret store, which C-01 composes; re-synced there."
        fi
        return 0
    fi

    # The Secrets the not-ready issuers name, waited for before the nudge.
    # The re-sync above stops at the first quiet poll, which can come before
    # External Secrets has written the Secret -- the store having only just
    # become Ready. A nudge then re-latches the issuer on the same absence,
    # and cert-manager does not watch a solver's Secret, so nothing retries:
    # the DNS-01 issuer stayed failed after a finished install.
    local cm_ns secret deadline
    cm_ns="$(gentian_cert_manager_namespace 2>/dev/null || echo "${CERT_MANAGER_NAMESPACE:-$(ns_kernel edge)}")"
    deadline=$(( SECONDS + 90 ))
    while read -r secret; do
        [[ -n "${secret}" ]] || continue
        until kubectl get secret "${secret}" -n "${cm_ns}" >/dev/null 2>&1; do
            (( SECONDS < deadline )) || break
            sleep 3
        done
    done <<< "$(kubectl get clusterissuers.cert-manager.io -o json 2>/dev/null | jq -r '
        .items[]
        | select([(.status.conditions // [])[] | select(.type == "Ready" and .status == "True")] | length == 0)
        | ([.spec.acme.solvers[]? | .. | objects | to_entries[] | select(.key | test("SecretRef$")) | .value.name // empty]
           + [.spec.ca.secretName // empty]) | .[]' 2>/dev/null | sort -u || true)"

    count=0
    while read -r name; do
        [[ -n "${name}" ]] || continue
        # cert-manager has no documented force annotation; it watches the
        # Issuer, so any metadata change is the trigger. The annotation is
        # namespaced under gentianos.io rather than cert-manager.io so it can
        # never be mistaken for something the controller itself set.
        if kubectl annotate clusterissuer "${name}" \
            gentianos.io/resynced-at="${stamp}" --overwrite >/dev/null 2>&1; then
            count=$(( count + 1 ))
        fi
    done <<< "$(_not_ready_cluster_issuers)"

    if (( count > 0 )); then
        info "Re-reconciling ${count} ClusterIssuer(s) that latched on an absent credential..."
        # Worth waiting for by name: a ClusterIssuer that is not Ready issues
        # nothing, and the certificate that does not get issued is the kernel
        # wildcard every later step's TLS depends on.
        local deadline=$(( SECONDS + 120 )) stuck
        while (( SECONDS < deadline )); do
            stuck="$(_not_ready_cluster_issuers)"
            if [[ -z "${stuck}" ]]; then
                break
            fi
            sleep 5
        done
        stuck="$(_not_ready_cluster_issuers)"
        if [[ -n "${stuck}" ]]; then
            warn "ClusterIssuer(s) still not Ready after the nudge:"
            printf '%s\n' "${stuck}" | sed 's/^/    /' >&2
            warn "  Certificates naming them stay Pending until they are, and the"
            warn "  gateway keeps serving whatever it already had."
        else
            success "Credential consumers re-synced."
        fi
    fi
}

# =============================================================================
# Print Crossplane-aware installation summary
# =============================================================================
print_summary_cp() {
    local xr_name xr_ready mr_count infra_pg_ready infra_mdb_ready infra_cache_ready infra_s3_ready argocd_url

    # Around a dozen cluster queries, and on a remote API server they add up to
    # the better part of a minute. Announce it: the last thing printed before
    # this was "Bootstrap complete", so silence here reads as a hang at exactly
    # the moment the operator is waiting for their prompt back.
    info "Collecting cluster status for the summary (a dozen queries; this takes a moment)..."

    # Whether this install is actually finished, decided once and used by every
    # claim below.
    #
    # The banner used to read "Bootstrap Complete" unconditionally, directly
    # above a section explaining that handover was NOT finished, under a line
    # claiming phases A–E including handover were done. Three statements on one
    # screen, two of them false, and the false ones in the largest type.
    # Revocation is the last step of the install, so until it has happened the
    # install has not completed and nothing here should say otherwise.
    _gentian_handover_done=""
    if [[ "$(kubectl get configmap gentian-handover \
                -n "${GENTIAN_SYSTEM_NAMESPACE:-$(ns_kernel control)}" \
                -o jsonpath='{.data.bootstrapCredentialRevoked}' 2>/dev/null)" == "true" ]]; then
        _gentian_handover_done=1
    fi

    local claim_name
    claim_name="$(gentian_cluster_claim_name)"
    xr_name=$(kubectl get cluster.gentianos.io "${claim_name}" -n "${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}" \
        -o jsonpath='{.spec.resourceRef.name}' 2>/dev/null || true)
    xr_name="${xr_name:-${claim_name}}"

    xr_ready=$(kubectl get "xcluster.gentianos.io/${xr_name}" \
        -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || echo "unknown")
    # `managed` is a category the providers register; before any provider is
    # installed the query itself fails, and under pipefail that failed the
    # whole summary.
    mr_count=$({ kubectl get managed -l "crossplane.io/composite=${xr_name}" \
        --no-headers 2>/dev/null || true; } | wc -l | tr -d ' ')
    # The system-tier engines. They are composed by the CLUSTER composite, not
    # by a kind of their own: this asked an InfraData claim for them, and after
    # that kind went the four lines read "unknown" on every install -- which
    # looks exactly like four engines that failed to come up.
    #
    # Named <composite>-<chart>, and the composite carries Crossplane's random
    # suffix, so the composite has to be resolved first (xr_name above).
    _release_ready() {
        kubectl get "release.helm.crossplane.io/${xr_name}-$1" \
            -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || echo "unknown"
    }
    infra_pg_ready=$(_release_ready postgresql)
    infra_mdb_ready=$(_release_ready mariadb)
    infra_cache_ready=$(_release_ready cache)
    infra_s3_ready=$(_release_ready seaweedfs)
    # Keycloak and OpenFGA are Argo CD Applications of the identity
    # ApplicationSet (kernel/appsets/raw/09-identity.yaml), not composed:
    # their state is the Application's sync and health.
    _identity_app_state() {
        kubectl get application "$1-${GENTIAN_DEPLOYMENTS_STAGE:-dev}" -n "$(ns_kernel gitops)" \
            -o jsonpath='{.status.sync.status}/{.status.health.status}' 2>/dev/null || echo "unknown"
    }
    local openfga_state keycloak_state
    keycloak_state=$(_identity_app_state keycloak-idp)
    openfga_state=$(_identity_app_state openfga)

    # Resolve these BEFORE the banner to avoid warnings mid-output.
    argocd_url=$(resolve_argocd_url 2>/dev/null)

    echo ""
    echo -e "${CYAN}╔══════════════════════════════════════════════════════════╗${NC}"
    if [[ -n "${_gentian_handover_done:-}" ]]; then
        echo -e "${CYAN}║     Gentian OS — Install Complete                         ║${NC}"
    else
        echo -e "${YELLOW}║     Gentian OS — Almost There: 1 step left                ║${NC}"
    fi
    echo -e "${CYAN}╚══════════════════════════════════════════════════════════╝${NC}"
    echo ""
    echo -e "${GREEN}  Kernel domain  : ${KERNEL_DOMAIN:-not set}${NC}"
    echo -e "${GREEN}  Tenancy mode   : ${TENANCY_MODE:-multi}${NC}"
    echo -e "${GREEN}  Kernel realm   : ${KERNEL_REALM:-kernel}${NC}"
    echo -e "${GREEN}  Cluster XR     : ${xr_name} (Ready=${xr_ready}, MRs=${mr_count})${NC}"
    echo -e "${GREEN}  System PG      : ${xr_name}-postgresql (Ready=${infra_pg_ready})${NC}"
    echo -e "${GREEN}  System MDB     : ${xr_name}-mariadb (Ready=${infra_mdb_ready})${NC}"
    echo -e "${GREEN}  System cache   : ${xr_name}-cache (Ready=${infra_cache_ready})${NC}"
    echo -e "${GREEN}  System S3      : ${xr_name}-seaweedfs (Ready=${infra_s3_ready})${NC}"
    echo -e "${GREEN}  Keycloak       : keycloak-idp-${GENTIAN_DEPLOYMENTS_STAGE:-dev} (${keycloak_state})${NC}"
    echo -e "${GREEN}  OpenFGA        : openfga-${GENTIAN_DEPLOYMENTS_STAGE:-dev} (${openfga_state})${NC}"
    echo ""
    if [[ -n "${_gentian_handover_done:-}" ]]; then
        echo -e "${GREEN}  Completed      : phases A–E (control-plane, secrets, platform, applications, handover)${NC}"
    else
        echo -e "${GREEN}  Completed      : phases A–D (control-plane, secrets, platform, applications)${NC}"
        echo -e "${YELLOW}  Remaining      : handover — see the end of this summary${NC}"
    fi
    # Portal credentials (MASTER_PASSWORD-derived; same as keycloak-portal-bootstrap Job).
    if [[ -f "${SCRIPT_DIR}/scripts/lib/portal-login-bootstrap.sh" ]]; then
        # shellcheck source=scripts/lib/portal-login-bootstrap.sh
        source "${SCRIPT_DIR}/scripts/lib/portal-login-bootstrap.sh"
        print_portal_login_summary
    fi
    echo ""
    # Who is in charge of what, and where. On a single-tenancy cluster there
    # are two administrators and two addresses, and this is the screen that
    # has to say which is which; on a multi-tenancy one, tenants come next.
    print_roles_summary
    echo ""
    echo -e "${GREEN}  Inspect the identity services:${NC}"
    echo -e "${GREEN}    kubectl get application keycloak-idp-${GENTIAN_DEPLOYMENTS_STAGE:-dev} openfga-${GENTIAN_DEPLOYMENTS_STAGE:-dev} -n $(ns_kernel gitops)${NC}"
    echo ""
    echo -e "${GREEN}  Inspect Crossplane managed resources:${NC}"
    echo -e "${GREEN}    kubectl get managed -l crossplane.io/composite=${xr_name}${NC}"
    echo -e "${GREEN}    kubectl get release.helm.crossplane.io | grep ${xr_name}${NC}"
    echo ""
    echo -e "${GREEN}  ArgoCD:${NC}"
    echo -e "${GREEN}    URL  : ${argocd_url}${NC}"
    # No password: Argo CD's local admin is off (D-03), and it is signed in
    # to through the kernel realm like every other kernel UI.
    echo -e "${GREEN}    Sign in with Keycloak, as an administrator of the cluster${NC}"
    # Only while it exists. E-03 deletes it, so naming it afterwards sends the
    # operator to a path that is gone — and on a finished install the answer to
    # "where are the OpenBao tokens" is the recovery kit, not a file in /tmp.
    if [[ -f "${OPENBAO_INIT_FILE}" ]]; then
        echo ""
        echo -e "${GREEN}  OpenBao tokens saved to: ${OPENBAO_INIT_FILE}${NC}"
    fi
    echo ""
    print_handover_summary
    # Before the closing line, not after it: on a finished install this is the
    # only thing still asked of the operator, and "Install Complete" reads as
    # nothing-left-to-do if the ask comes after it.
    report_recovery_kit_left_behind
    if [[ -n "${_gentian_handover_done:-}" ]]; then
        echo -e "${GREEN}  Gentian OS infra bootstrap complete.${NC}"
    else
        echo -e "${YELLOW}  The install is not finished until the steps above are done.${NC}"
    fi
    echo ""
}

# =============================================================================
# print_handover_summary — say that the install is not finished.
#
# The last line of a successful run used to be "bootstrap complete", and an
# operator reasonably stopped reading there. But the cluster still holds a
# bootstrap credential that can write every secret it has, and nothing has yet
# demonstrated that anyone else can — so the remaining work is the part with the
# irreversible step in it, announced at the point where attention still exists.
# =============================================================================
# report_recovery_kit_left_behind — is the kit still where the installer put it?
#
# E-03 writes it beside the checkout because the installer cannot know where
# this operator keeps break-glass material, and says at length that it has to
# be moved. Whether it WAS moved is a fact about the filesystem, so it can be
# checked rather than hoped for — and a kit sitting in a working directory is
# the failure mode the location was a compromise against: it grants every
# derived credential in the cluster to anyone who reads it.
#
# Reported, never acted on. Deleting a file that might be the operator's only
# copy is exactly the wrong reflex, and "moved" is indistinguishable from
# "copied and left" from here.
report_recovery_kit_left_behind() {
    local ns="${GENTIAN_SYSTEM_NAMESPACE:-$(ns_kernel control)}"
    local path found=""

    path="$(kubectl get configmap gentian-handover -n "${ns}" \
        -o jsonpath='{.data.recoveryKitPath}' 2>/dev/null || true)"
    if [[ -n "${path}" && -e "${path}" ]]; then
        found="${path}"
    else
        # A cluster whose handover record predates the path being written, or a
        # kit exported by hand under any name. Any .age or .enc in the checkout
        # is treated as one: those are the two extensions --export-recovery-kit
        # produces, they are what .gitignore covers as kits, and nothing else
        # in this repository has either. Only the checkout is looked at —
        # anywhere else is the operator's own filing and none of this
        # function's business.
        local f
        for f in "${SCRIPT_DIR}"/*.age "${SCRIPT_DIR}"/*.enc; do
            [[ -e "${f}" ]] && { found="${f}"; break; }
        done
    fi
    [[ -n "${found}" ]] || return 0

    echo ""
    warn "  RECOVERY KIT IS STILL IN THE WORKING DIRECTORY"
    warn "    ${found}"
    warn "    It grants every derived credential in this cluster to anyone who"
    warn "    can decrypt it. Move it to where your break-glass material lives"
    warn "    — a password manager, a sealed vault, offline media — and delete"
    warn "    this copy once you have checked the moved one opens:"
    warn "      age -d <the-moved-kit> | head -1"
    echo ""
}

print_handover_summary() {
    local ns="${GENTIAN_SYSTEM_NAMESPACE:-$(ns_kernel control)}"
    local proven revoked kit
    proven="$(kubectl get configmap gentian-handover -n "${ns}" \
        -o jsonpath='{.data.writePathProven}' 2>/dev/null || true)"
    revoked="$(kubectl get configmap gentian-handover -n "${ns}" \
        -o jsonpath='{.data.bootstrapCredentialRevoked}' 2>/dev/null || true)"
    # E-03 gates on BOTH, so this has to name both. It listed only the OIDC
    # sign-in, which is the half an operator can discover by trying it: run
    # E-03 without a kit and it says so. The other half is silent until then,
    # and it is the one with no second chance — the recovery key exists in
    # the init file and nowhere else until a kit is exported.
    kit="$(kubectl get configmap gentian-handover -n "${ns}" \
        -o jsonpath='{.data.recoveryKitExported}' 2>/dev/null || true)"

    if [[ "${revoked}" == "true" ]]; then
        echo -e "${GREEN}  Handover complete — the bootstrap credential is revoked.${NC}"
        echo ""
        return 0
    fi

    # Reached only when the wait in E-03 did not end in a revocation: the
    # operator interrupted it, it timed out, or the run was unattended. So this
    # is short by design — the long explanation was printed while it waited.
    echo -e "${YELLOW}  HANDOVER IS NOT FINISHED${NC}"
    echo -e "${YELLOW}    The installer's credential can still write every secret in this${NC}"
    echo -e "${YELLOW}    cluster, and creating tenants stays held back until it cannot.${NC}"
    echo ""
    if [[ "${kit}" != "true" ]]; then
        # E-02 writes the kit, so this means that step did not run or failed.
        echo -e "${YELLOW}      1. ./install.sh --only E-02      (write the recovery kit)${NC}"
        echo -e "${YELLOW}      2. move the kit somewhere safe${NC}"
        echo -e "${YELLOW}      3. sign in as the platform admin at https://platform.${KERNEL_DOMAIN:-<kernel-domain>}/${NC}"
        echo -e "${YELLOW}      4. ./install.sh --only E-03      (revoke and finish)${NC}"
    elif [[ "${proven}" != "true" ]]; then
        echo -e "${YELLOW}      1. move the recovery kit somewhere safe${NC}"
        echo -e "${YELLOW}      2. sign in as the platform admin at https://platform.${KERNEL_DOMAIN:-<kernel-domain>}/${NC}"
        echo -e "${YELLOW}      3. ./install.sh --only E-03      (revoke and finish)${NC}"
    else
        echo -e "${YELLOW}    Someone has signed in and a kit exists, so only the revocation${NC}"
        echo -e "${YELLOW}    is left:${NC}"
        echo -e "${YELLOW}      ./install.sh --only E-03${NC}"
    fi
    echo ""
}

# =============================================================================
# scaffold_cluster_deployment — write this cluster's kernel/ directory in
# gentian-deployments: claims/cluster.yaml, claims/deployments-repository.yaml and values.yaml,
# generated from KERNEL_DOMAIN and GENTIAN_DEPLOYMENTS_STAGE. Reached through
# step 0 of `install.sh`.
#
# Per-file checks, not a directory-level one: an existing file is never
# overwritten, so re-running converges a partially-written directory and
# preserves every hand edit made to one that is already complete.
#
# Writing is all it does. The files are left in the working tree for the
# operator to read, edit and commit, because this directory is what the cluster
# is — a generated claim pushed unread is a cluster configured by whoever ran
# the installer rather than by anyone who reviewed it, and the repository is
# shared with every other cluster.
#
# The gentian-os/gentian-portal Applications and the ImageUpdater CR are
# NOT scaffolded here — they're rendered from kernel/bootstrap/chart by
# install_gentian_os_operator()/install_portal_login() (catalogue.sh /
# portal-login-bootstrap.sh) and applied straight to the cluster, never
# committed to gentian-deployments. Their content varies only by the cluster
# and stage the chart is rendered with, so there's nothing cluster-specific
# worth persisting as a file — see docs/guides/deployment.md §3.1.
# =============================================================================
# The cluster's settings, written into the claim explicitly.
#
# Every field the installer later reads is emitted, even where it equals the
# XRD's default. A complete claim means the default path is a fallback for old
# clusters rather than the norm — and it means a reviewer can see what a cluster
# is from the claim alone, instead of inferring it from what is absent.
#
# Empty values are omitted rather than written blank: an empty string is a value
# in YAML and would override the XRD default with nothing.
_claim_cluster_fields() {
    # Emits the whole spec below kernelDomain, and emits EVERY field that
    # decides how the cluster behaves — set, or commented with its default and
    # the reason it is not set.
    #
    # The alternative, writing only what the environment happened to carry,
    # produced a claim that was correct and unreadable: a reader could not tell
    # a deliberate default from a forgotten setting without opening the XRD, and
    # a field that does nothing in this configuration looked the same as one
    # that does. Both questions are answered here, in the file the operator
    # actually edits.
    local nm="${NETWORK_MODE:-tunnel}"
    local mm
    mm="$(gentian_mail_service_mode)"
    local im="${CERT_ISSUER_MODE:-acme-dns01}"
    local pf="${PLATFORM:-}"
    local dp="${DNS_PROVIDER:-cloudflare}"

    printf '\n'
    printf '  # Where this cluster runs. Selects the edge load-balancer settings\n'
    printf '  # its provider needs; see kernel/platforms.yaml for the full list.\n'
    printf '  #   self-hosted  bare metal or a VM you own, addressed by MetalLB\n'
    printf '  #   openstack / infomaniak / hetzner / aws / gcp / azure\n'
    printf '  #   none         no load-balancer integration at all\n'
    printf '  # Left unset it is detected from the nodes providerID.\n'
    if [[ -n "${pf}" ]]; then
        printf '  platform: %s\n' "${pf}"
    else
        printf '  # platform:                    detected from the nodes\n'
    fi
    if [[ -n "${PLATFORM_PARAMS:-}" ]]; then
        printf '  platformParams:\n'
        printf '%s\n' "${PLATFORM_PARAMS}" | tr ',' '\n' | while IFS= read -r _p; do
            [[ -n "${_p}" && "${_p}" == *=* ]] || continue
            printf '    %s: "%s"\n' "${_p%%=*}" "${_p#*=}"
        done
    else
        printf '  # platformParams:              hetzner needs location; azure a\n'
        printf '  #                              publicIpResourceGroup\n'
    fi

    printf '\n'
    printf '  # Whether Kubernetes Secrets are encrypted at rest in etcd. On a managed\n'
    printf '  # control plane nothing in the cluster can see this, so the claim records\n'
    printf '  # it: provider (the provider states it; say where under evidence),\n'
    printf '  # cluster (your own API server runs --encryption-provider-config) or\n'
    printf '  # none. Pre-flight reads it and warns until it is provider or cluster.\n'
    if [[ -n "${SECRETS_AT_REST:-}" ]]; then
        printf '  controlPlane:\n'
        printf '    secretsAtRest: %s\n' "${SECRETS_AT_REST}"
        if [[ -n "${SECRETS_AT_REST_EVIDENCE:-}" ]]; then
            printf '    evidence: "%s"\n' "${SECRETS_AT_REST_EVIDENCE//\"/\\\"}"
        else
            printf '    # evidence: where the provider states it, and when it was read\n'
        fi
    else
        printf '  # controlPlane:\n'
        printf '  #   secretsAtRest: provider | cluster | none\n'
        printf '  #   evidence: where the provider states it, and when it was read\n'
    fi

    printf '\n'
    printf '  # How traffic reaches this cluster.\n'
    printf '  #   tunnel     behind a reverse proxy or tunnel; nodeIp is not used\n'
    printf '  #   static-ip  DNS points straight at nodeIp, the edge'"'"'s public address, which is then required\n'
    printf '  networkMode: %s\n' "${nm}"
    if [[ "${nm}" == "static-ip" ]]; then
        printf '  nodeIp: %s\n' "${NODE_IP:-}"
    else
        printf '  # nodeIp:                      not used while networkMode is tunnel\n'
    fi
    if [[ -n "${EDGE_ADDRESS_REF:-}" ]]; then
        printf '  addressRef: %s\n' "${EDGE_ADDRESS_REF}"
    else
        printf '  # addressRef:                  AWS eipalloc ids or an Azure public\n'
        printf '  #                              IP name; neither takes an address\n'
    fi

    printf '\n'
    printf '  # metrics-server, where the installer puts one in. true stops it\n'
    printf '  # verifying the kubelets certificates. Unset, step A-07 does that by\n'
    printf '  # itself, with a warning, only where they name no IP address and node\n'
    printf '  # names do not resolve from a pod (Infomaniak); false never does.\n'
    if [[ -n "${METRICS_SERVER_KUBELET_INSECURE_TLS:-}" ]]; then
        printf '  metricsServer:\n'
        printf '    kubeletInsecureTLS: %s\n' "${METRICS_SERVER_KUBELET_INSECURE_TLS}"
    else
        printf '  # metricsServer:\n'
        printf '  #   kubeletInsecureTLS: false  never give up verification\n'
    fi

    printf '\n'
    # The platform exposes metrics and brings no monitoring stack: a cluster
    # names the chart that does. With the store's enterprise services it is
    # the store's; without them, whatever MONITORING_CHART_* name, or none.
    if [[ "$(gentian_enterprise_services_enabled)" == "true" && "${MONITORING_ENABLED:-}" != "false" && -z "${MONITORING_CHART_REPOSITORY:-}" ]]; then
        # Without an answer from the registry the section is left out here,
        # and the claim is given it by a later run (_claim_record_monitoring_chart).
        local monitoring_version=""
        if gentian_monitoring_chart_version monitoring_version; then
            _claim_monitoring_lines "${monitoring_version}"
        else
            warn "claims/cluster.yaml: no monitoring chart named yet: ${GENTIAN_MONITORING_CHART_ERROR}." >&2
        fi
    elif [[ "${MONITORING_ENABLED:-}" == "true" ]]; then
        printf '  # The monitoring stack beside the platform: the chart named here is\n'
        printf '  # installed into the observability namespace. webhook is one address\n'
        printf '  # every alert is posted to.\n'
        printf '  monitoring:\n'
        printf '    enabled: true\n'
        if [[ -n "${MONITORING_CHART_REPOSITORY:-}" && -n "${MONITORING_CHART_NAME:-}" && -n "${MONITORING_CHART_VERSION:-}" ]]; then
            printf '    chart:\n'
            printf '      repository: %s\n' "${MONITORING_CHART_REPOSITORY}"
            printf '      name: %s\n' "${MONITORING_CHART_NAME}"
            printf '      version: "%s"\n' "${MONITORING_CHART_VERSION}"
        fi
        if [[ -n "${MONITORING_ALERTS_WEBHOOK:-}" ]]; then
            printf '    alerts:\n'
            printf '      webhook: "%s"\n' "${MONITORING_ALERTS_WEBHOOK}"
        fi
    else
        printf '  # The monitoring stack beside the platform: none unless a chart is\n'
        printf '  # named. The platform exposes metrics and brings no Prometheus.\n'
        printf '  # monitoring:\n'
        printf '  #   enabled: false\n'
        printf '  #   chart:\n'
        printf '  #     repository: ""\n'
        printf '  #     name: ""\n'
        printf '  #     version: ""\n'
        printf '  #   alerts:\n'
        printf '  #     webhook: ""\n'
    fi

    printf '\n'
    printf '  # Where the platform'"'"'s logs go: an HTTPS endpoint taking NDJSON, with\n'
    printf '  # the log-destination credential as its bearer. Unset: no forwarder.\n'
    if [[ -n "${LOG_FORWARDING_ENDPOINT:-}" ]]; then
        printf '  logForwarding:\n'
        printf '    destination:\n'
        printf '      endpoint: "%s"\n' "${LOG_FORWARDING_ENDPOINT}"
        # The streams, where the claim names some: the director may have set
        # them, and a claim written again must not lose them.
        if [[ -n "${LOG_FORWARDING_STREAMS:-}" ]]; then
            printf '      streams: [%s]\n' "${LOG_FORWARDING_STREAMS//,/, }"
        fi
    else
        printf '  # logForwarding:\n'
        printf '  #   destination:\n'
        printf '  #     endpoint: https://evidence.example.org/ingest\n'
        printf '  #     streams: [audit, operations]\n'
    fi

    printf '\n'
    printf '  # Who issues TLS certificates, and who hosts the zone. Two questions:\n'
    printf '  # how control is proved, and by whom.\n'
    printf '  #   acme-dns01   Lets Encrypt over DNS-01; the only path to a wildcard\n'
    printf '  #   acme-http01  Lets Encrypt over HTTP-01; needs port 80 reachable\n'
    printf '  #   private-ca   your own CA, supplied as certificates.caBundleSecretRef\n'
    printf '  #   self-signed  no public DNS and no ACME reachability; browsers warn\n'
    printf '  certificates:\n'
    printf '    issuerMode: %s\n' "${im}"
    if [[ "${im}" == acme-* ]]; then
        # Asked by prompt_cluster_settings; production unless answered
        # otherwise, on every stage. Staging used to be the dev default, for
        # its rate limits, but the kernel's own sign-in fetches Keycloak's
        # discovery document through the in-cluster gateway, which serves
        # this certificate: Envoy Gateway refuses a staging chain, so a dev
        # install stopped at D-03 with every SecurityPolicy Invalid. The rate
        # limits are met instead by keeping the issued wildcard across purges
        # (save_kernel_wildcard).
        local ae="${ACME_ENV:-production}"
        printf '    # production. staging is not needed for rebuilds: the installer\n'
        printf '    # keeps the issued wildcard across purges, so a reinstall orders\n'
        printf '    # no new certificate. It also breaks the kernel sign-in, which does\n'
        printf '    # not trust its chain. The option may be removed.\n'
        printf '    acmeEnv: %s\n' "${ae}"
    fi
    if [[ "${im}" == "acme-dns01" ]]; then
        printf '    # cloudflare, infomaniak, rfc2136 — independent of platform above.\n'
        printf '    dnsProvider: %s\n' "${dp}"
        if [[ -n "${DNS_PARAMS:-}" ]]; then
            printf '    dnsParams:\n'
            printf '%s\n' "${DNS_PARAMS}" | tr ',' '\n' | while IFS= read -r _p; do
                [[ -n "${_p}" && "${_p}" == *=* ]] || continue
                printf '      %s: "%s"\n' "${_p%%=*}" "${_p#*=}"
            done
        else
            printf '    # dnsParams:                rfc2136 needs nameserver, zone\n'
            printf '    #                           and tsigKeyName\n'
        fi
        # No setting for it: external-dns is installed with the DNS provider
        # and writes every record of this zone, in both network modes. With a
        # fixed address the records point at the Gateway's address; behind a
        # tunnel the operator writes DNSEndpoints that point every hostname
        # at the tunnel's name.
        printf '    # external-dns is installed with this provider and writes every record\n'
        if [[ "${nm}" == "static-ip" ]]; then
            printf '    # of the zone, pointing at the address of the Gateway. dnsProvider:\n'
        else
            printf '    # of the zone, pointing at the tunnel. dnsProvider:\n'
        fi
        printf '    # none is the one setting that leaves the records to somebody else.\n'
        if [[ -n "${DNS_ZONES:-}" ]]; then
            printf '    # Zones external-dns may write besides this one: tenants served on\n'
            printf '    # a domain of their own. The DNS credential has to cover them.\n'
            printf '    dnsZones:\n'
            printf '%s\n' "${DNS_ZONES}" | tr ',' '\n' | while IFS= read -r _z; do
                if [[ -n "${_z}" ]]; then printf '      - %s\n' "${_z}"; fi
            done
        else
            printf '    # dnsZones:                 zones external-dns may write besides\n'
            printf '    #                           this one: tenants served on a domain of\n'
            printf '    #                           their own; the credential must cover them\n'
        fi
        printf '    # dnsRecords:               records with nothing on the cluster behind\n'
        printf '    #                           them: "docs.example.org CNAME x.example.net"\n'
    elif [[ "${im}" == "acme-http01" ]]; then
        # Written, never left to the default: the claim's default is
        # cloudflare, which would install external-dns and a DNS-01 issuer
        # for a zone this cluster was never given a credential for.
        printf '    # Who publishes the cluster'"'"'s names, with no DNS-01:\n'
        printf '    #   gardener  the Gardener shoot'"'"'s DNS service, from annotations on\n'
        printf '    #             the edge'"'"'s Service: the domain and *.<domain>\n'
        printf '    #   none      nobody: keep <domain> and *.<domain> in the zone yourself\n'
        printf '    dnsProvider: %s\n' "${DNS_PROVIDER:-none}"
    else
        printf '    # dnsProvider:              only read when issuerMode is acme-dns01\n'
        printf '    #                           or acme-http01\n'
    fi
    if [[ "${im}" == "private-ca" ]]; then
        printf '    caBundleSecretRef:\n'
        printf '      name: %s\n' "${CA_BUNDLE_SECRET_NAME:-gentian-root-ca-tls}"
        printf '      namespace: %s\n' "${CA_BUNDLE_SECRET_NAMESPACE:-$(ns_kernel edge)}"
    else
        printf '    # caBundleSecretRef:         only read when issuerMode is private-ca\n'
    fi

    printf '\n'
    printf '  # Where mail is.\n'
    printf '  #   relay     send through an SMTP provider, no mailboxes; supply the\n'
    printf '  #             smtp-relay credential to the custodian after install\n'
    printf '  #   external  a mail server outside the cluster holds the mailboxes:\n'
    printf '  #             host is where mail is submitted, imap.host where it is\n'
    printf '  #             read; the same credential, for the login it sends with\n'
    printf '  #   internal  in-cluster Postfix/Dovecot; requires networkMode static-ip\n'
    printf '  mail:\n'
    printf '    serviceMode: %s\n' "${mm}"
    if mail_mode_sends_through_login "${mm}"; then
        if [[ -n "${EXTERNAL_SMTP_HOST:-}" ]]; then
            printf '    host: %s\n' "${EXTERNAL_SMTP_HOST}"
        else
            printf '    # host:                    where mail is submitted; set before mail will send\n'
        fi
        printf '    # port: 587                 defaults to 587\n'
        printf '    # starttls: true            defaults to true\n'
        if [[ "${mm}" == "external" ]]; then
            printf '    imap:\n'
            printf '      host: %s\n' "${MAIL_IMAP_HOST:-}"
            if [[ -n "${MAIL_IMAP_PORT:-}" && "${MAIL_IMAP_PORT}" != "993" ]]; then
                printf '      port: %s\n' "${MAIL_IMAP_PORT}"
            else
                printf '      # port: 993               defaults to 993, TLS from the first byte\n'
            fi
        fi
    else
        printf '    # host:                     not used while serviceMode is internal\n'
        # 587 is served: it is where every authenticated sender hands mail
        # in, the realms and apps of this cluster among them, at the public
        # name the certificate covers. 993 stays closed until the claim says
        # otherwise: true is the approval to serve it, and the signed commit
        # its record.
        printf '    listeners:\n'
        printf '      submission: true          # 587, where mail is handed in; this cluster'"'"'s own senders use it\n'
        printf '      imaps: false              # 993, where mail clients read\n'
    fi

    # egressHost, in both modes, because load_deployments_cluster_settings reads
    # it back (claim_setting MAIL_EGRESS_HOST mail.egressHost) and nothing else
    # writes it. Omitting it entirely is what made this worth emitting: a
    # kernel-mail cluster scaffolded without it gets the operator's fallback SPF
    # record, "v=spf1 mx ~all", which names the INBOUND load balancer — an
    # address that never sends — so SPF fails by construction while reading as
    # plausible. mail_reconciler.go says so; the record only becomes correct
    # once this names the address outbound mail actually leaves from.
    #
    # Commented rather than guessed when unset: it has to agree with a floating
    # IP, a PTR record and an A record that are not in this repo, so a value the
    # scaffold invented would be wrong in a way that looks configured.
    if [[ -n "${MAIL_EGRESS_HOST:-}" ]]; then
        printf '    egressHost: %s\n' "${MAIL_EGRESS_HOST}"
    elif [[ "${mm}" == "internal" ]]; then
        printf '    # egressHost:               the name outbound mail leaves from, e.g.\n'
        printf '    #                           mail-egress.%s — required for SPF to pass.\n' "${KERNEL_DOMAIN:-example.com}"
        printf '    #                           Needs a floating IP on one node whose\n'
        printf '    #                           reverse DNS is this name (docs/concepts/mail.md\n'
        printf '    #                           9c); without it the SPF record names the\n'
        printf '    #                           inbound load balancer and fails.\n'
    else
        printf '    # egressHost:               only for a cluster that sends from its own\n'
        printf '    #                           address rather than through the relay above\n'
    fi

    printf '\n'
    printf '  # Defaults below are in effect. Uncomment a line to change it.\n'
    _claim_default_line tenancyMode  "${TENANCY_MODE:-}"  multi   'any number of user tenants, each on its own subdomain; single = exactly one user tenant, named user, on the cluster domain itself'
    _claim_default_line size         "${CLUSTER_SIZE:-}"  small   'what the shared components request, by the cluster'"'"'s whole load: small, medium or large (kernel/sizes.yaml)'
    printf '  # mainAddress:                the tenant whose website may hold the bare domain,\n'
    printf '  #   tenant: <name>            under either mode. Unset: the user tenant on a\n'
    printf '  #                             single-tenancy cluster; the sign-in form on a\n'
    printf '  #                             multi-tenancy one. Its scripts reach every tenant.\n'
    _claim_default_line secretMode   "${SECRET_MODE:-}"   derived 'every kernel secret reproducible from the master password; random = independent'
    _claim_default_line storageClass "${STORAGE_CLASS:-}" ''      'empty means the clusters default StorageClass'

    # What this run's environment says about the platform's own
    # NetworkPolicies, the kernel realm's name and the report's address is
    # written down: the claim is what the cluster is rendered from.
    printf '\n'
    printf '  # The NetworkPolicies on the platform'"'"'s own namespaces. Both on by default:\n'
    printf '  # kernel = the kernel namespaces refuse an ingress their policies do not list;\n'
    printf '  # stores = the shared stores, the kernel database, the mail servers and the\n'
    printf '  # model gateway admit their declared clients only.\n'
    if [[ "${KERNEL_NETWORK_POLICIES:-true}" != "true" || "${STORE_NETWORK_POLICIES:-true}" == "false" ]]; then
        printf '  networkPolicies:\n'
        [[ "${KERNEL_NETWORK_POLICIES:-true}" != "true" ]] && printf '    kernel: false\n'
        [[ "${STORE_NETWORK_POLICIES:-true}" == "false" ]] && printf '    stores: false\n'
    else
        printf '  # networkPolicies:\n'
        printf '  #   kernel: true\n'
        printf '  #   stores: true\n'
    fi
    if [[ -n "${KERNEL_REALM:-}" && "${KERNEL_REALM}" != "kernel" ]]; then
        printf '\n'
        printf '  # The realm the kernel signs people in against.\n'
        printf '  identity:\n'
        printf '    kernelRealm: %s\n' "${KERNEL_REALM}"
    fi
    if [[ -n "${GENTIAN_USAGE_STATISTICS_URL:-}" ]]; then
        printf '\n'
        printf '  # Where the usage statistics report goes, in place of the address the\n'
        printf '  # release names.\n'
        printf '  usageStatistics:\n'
        printf '    url: %s\n' "${GENTIAN_USAGE_STATISTICS_URL}"
    fi

    printf '\n'
    printf '  # Where the backup private key lives. On by default: it goes to OpenBao as\n'
    printf '  # well as the recovery kit, so a platform admin can restore without\n'
    printf '  # the kit -- and anyone who reaches OpenBao as one can read every bundle.\n'
    printf '  # Set false to keep it in the kit alone: nothing the cluster holds can then\n'
    printf '  # open a bundle, and losing every copy of the kit loses every backup.\n'
    if [[ "${BACKUP_ESCROW_IDENTITY:-true}" == "false" ]]; then
        printf '  backup:\n'
        printf '    escrowIdentity: false\n'
    else
        printf '  # backup:\n'
        printf '  #   escrowIdentity: true\n'
    fi

    # Stated, because the XRD's default is file: a claim written before the
    # field existed must keep the backend its vault's data is in. A new
    # cluster starts on Raft, which the platform snapshots every day.
    printf '\n'
    printf '  # Where the vault keeps its data. raft is snapshotted every day,\n'
    printf '  # encrypted to the backup key (docs/guides/recovery.md 4). Do not\n'
    printf '  # change it on a running cluster: moving the data is section 5 there.\n'
    printf '  openbao:\n'
    printf '    storage: %s\n' "${OPENBAO_STORAGE:-raft}"

    if [[ "${LLM_SUPPORT:-false}" == "true" ]]; then
        printf '  llm:\n'
        printf '    enabled: true\n'
        printf '    gpuAcceleration: %s\n' "${GPU_ACCELERATION:-false}"
        printf '    # The console of the gateway (models, keys, spend) at llm.<kernelDomain>,\n'
        printf '    # for platform administrators. Off by default: nothing the platform\n'
        printf '    # does needs it, and off means no route and no way in from the edge.\n'
        if [[ "${LLM_CONSOLE:-false}" == "true" ]]; then
            printf '    console:\n'
            printf '      enabled: true\n'
        else
            printf '    # console:\n'
            printf '    #   enabled: true\n'
        fi
        printf '    # The models this cluster serves on its own GPUs: one vLLM instance\n'
        printf '    # and one model of the gateway per entry.\n'
        printf '    instances: []\n'
        printf '    #  - name: qwen\n'
        printf '    #    modelId: Qwen/Qwen2.5-7B-Instruct\n'
        printf '    #    gpuMemoryUtilization: "0.85"   fraction of GPU memory\n'
        printf '    #    maxModelLen: "8192"            context window, tokens\n'
        printf '    #    modelCacheSize: 60Gi           PVC for the weights\n'
        printf '    #    memoryLimit: 20Gi              memory, loading the weights is the peak\n'
        printf '    #    imageTag: v0.32.0-cu129        another vLLM release than the pinned one\n'
        printf '    #    toolCallParser: hermes         empty disables tool calling\n'
        printf '    # What one person may spend at the gateway; absent, no limit per person.\n'
        printf '    # personBudget:\n'
        printf '    #   maxBudget: 10        US dollars per period\n'
        printf '    #   budgetDuration: 30d  the period\n'
        printf '    #   rpmLimit: 20         requests per minute\n'
        printf '    # External OpenAI-compatible providers, routed through the same\n'
        printf '    # gateway. Independent of gpuAcceleration -- a cluster with no GPU\n'
        printf '    # and no instances serves these and nothing else. Adding an entry\n'
        printf '    # adds its models to the gateway; removing one removes them.\n'
        printf '    providers: []\n'
        printf '    #  - name: infomaniak\n'
        printf '    #    displayName: Infomaniak AI Services\n'
        printf '    #    # Up to and including the version segment. The number is the\n'
        printf '    #    # AI product id (GET /1/ai returns it), not an account id.\n'
        printf '    #    apiBase: https://api.infomaniak.com/2/ai/<product-id>/openai/v1\n'
        printf '    #    # A property of the llm-provider-<name> credential, supplied\n'
        printf '    #    # in the Admin Console. Never the token itself.\n'
        printf '    #    apiKeyProperty: infomaniak_api_key\n'
        printf '    #    models:\n'
        printf '    #      - name: gemma-4-31b              offered as infomaniak/gemma-4-31b\n'
        printf '    #        model: google/gemma-4-31B-it   the id the provider expects\n'
        printf '    #        maxTokens: 8192                omitted leaves LiteLLM guessing\n'
        printf '    #        mode: chat                     embedding models must say so\n'
    else
        printf '  # llm:\n'
        printf '  #   enabled: false            set true on a cluster that serves models\n'
        printf '  #   gpuAcceleration: false    set true when the cluster has GPUs\n'
        printf '  #   console:\n'
        printf '  #     enabled: false          set true to serve the console of the gateway at llm.<kernelDomain>\n'
        printf '  #   instances: []             the models to serve; see the XRD for fields\n'
    fi

    # Human write access to OpenBao, set rather than left to the operator.
    #
    # Its presence is what creates the auth backend: the composition gates the
    # Keycloak client, the client Secret and the OpenBao policies on
    # oidc.discoveryUrl, B-07 enables the mount, D-07 writes the config. Leave it
    # out and none of that exists — which the XRD describes exactly, and which
    # ends with "no day-2 writes at all".
    #
    # That is not a configuration a cluster should reach by default. The install
    # revokes its own bootstrap token at E-03, and refuses to when nothing else
    # can write — so a claim without this block produces an install that cannot
    # finish its last step. Observed: the operator was asked to sign in, did, and
    # waited on a record that nothing existed to write.
    #
    # The URL is derived rather than asked for, because every part of it is
    # already known: Keycloak is at id.<kernelDomain>/auth and the realm is the
    # oidc.realm default. Anyone who needs a different issuer edits one line.
    printf '\n'
    printf '  # Human write access to OpenBao, federated from Keycloak.\n'
    printf '  # discoveryUrl is what creates the backend; without it the only\n'
    printf '  # write path is the installer bootstrap token, which E-03 revokes.\n'
    printf '  oidc:\n'
    printf '    discoveryUrl: https://id.%s/auth/realms/kernel\n' "${KERNEL_DOMAIN:-<kernel-domain>}"
    printf '    # clientId:          openbao\n'
    printf '    # clientSecretRef:   openbao-oidc-client   Secret in the OpenBao namespace\n'
    printf '    # externalUrl:                             OpenBao UI callback, if exposed\n'

    # Where software may enter this cluster (AD-14).
    #
    # The App Store and its catalog are set, because a vanilla installation
    # comes with them: the store is where people are sent for apps, and the
    # Gentian source is where the Operations Console's entries come from. Changing a source is an edit to this file
    # rather than an environment variable on the director -- opening a
    # catalog to a tenant is then a commit with an author and a date, and
    # "what may this cluster install from" is answerable without cluster
    # access. A cluster with no source still works: it materializes nothing on
    # reference, and its profiles arrive with the kernel.
    _claim_catalogue_section
    _claim_release_section
    if [[ "$(gentian_extra_services_enabled)" == "true" ]]; then
        _claim_partners_section
    fi
    # The API extensions of add-ons. Recorded here even while nothing reads
    # it, so the choice an installer made is in git beside everything else it
    # chose; the grant and the service entries follow when the catalog
    # serves them.
    if [[ "${GENTIAN_DISABLE_API_EXTENSIONS:-0}" == "1" ]]; then
        printf '  # apiExtensions: disabled (--disable-api-extensions): no Operations Console\n'
    else
        printf '  # apiExtensions: enabled: the Operations Console installs by default\n'
    fi
    return 0
}

# ensure_platform_concierge_exposure <platform tenant directory>
#
# The one surface an installation publishes by itself: the concierge, on the
# cluster's bare domain. It is the page anybody typing the cluster's address
# meets before they have a session, so it cannot be behind one, and a cluster
# nobody can find the sign-in of is not installed.
#
# It is published the way every perimeter surface is, and in the same place:
# exposures.yaml beside the tenant, which is the registry the director reads
# and writes. Written anywhere else it would not show in that registry, and
# the next surface published through the director would replace the list it
# was in. So this writes the file the director would have written, with an
# owner and a review date a year out, and lists it as a patch.
#
# The owner is the installer because nobody has an account yet. Once the file
# exists it is the director's and is left alone, an empty list included:
# withdrawing the concierge is a decision this must not undo. Succeeds only
# when it wrote.
ensure_platform_concierge_exposure() {
    local dir="$1"
    local file="${dir}/exposures.yaml" manifest="${dir}/tenant.yaml" kustomization="${dir}/kustomization.yaml"
    [[ -f "${manifest}" ]] || return 1

    local wrote=1
    if [[ ! -f "${file}" ]]; then
        local now review
        now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
        # A year from now. GNU date takes -d, BSD date takes -v; one of the
        # two is what this host has.
        review="$(date -u -d '+365 days' +%Y-%m-%dT00:00:00Z 2>/dev/null || date -u -v+365d +%Y-%m-%dT00:00:00Z)"
        cat > "${file}" <<EXPOSURES
# Managed by the director: what this tenant publishes to the internet.
#
# The concierge is the page on the bare domain of the cluster, which sends a
# person to the sign-in of their workspace. The installer published it; from
# here on this file is the director's, and withdrawing or reviewing the entry
# is done there.
apiVersion: gentianos.io/v1alpha1
kind: Tenant
metadata:
  name: platform
spec:
  exposures:
    - install: concierge
      exposureName: front
      owner: installer
      reviewAt: ${review}
      reason: The sign-in page on the bare domain of the cluster, published at install.
      publishedAt: ${now}
      lastReviewedBy: installer
      lastReviewedAt: ${now}
EXPOSURES
        info "tenants/platform/exposures.yaml: the concierge is published on the bare domain."
        wrote=0
    fi

    # Listed as a patch, or kustomize never reads it.
    if [[ -f "${file}" && -f "${kustomization}" ]] && ! grep -qx -- '- path: exposures.yaml' "${kustomization}"; then
        if grep -qx 'patches:' "${kustomization}"; then
            local listed
            listed="$(awk '{ print } $0 == "patches:" { print "- path: exposures.yaml" }' "${kustomization}")"
            printf '%s\n' "${listed}" > "${kustomization}"
        else
            [[ -z "$(tail -c 1 "${kustomization}")" ]] || printf '\n' >> "${kustomization}"
            printf 'patches:\n- path: exposures.yaml\n' >> "${kustomization}"
        fi
        wrote=0
    fi
    return "${wrote}"
}

# The profiles whose privileges the initial install approves, and the
# cluster roles it permits them: the store's add-ons that only break-glass
# approves after it.
_INITIAL_INSTALL_APPROVED_PROFILES="backup-scheduler-ee"
_INITIAL_INSTALL_PERMITTED_ROLES="backup-scheduler-ee:tenant-exports"

# _initial_install_approves -- whether this initial install places them:
# with API extensions and the store's enterprise services.
_initial_install_approves() {
    [[ "${GENTIAN_DISABLE_API_EXTENSIONS:-0}" != "1" ]] || return 1
    [[ "$(gentian_enterprise_services_enabled "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel/claims/cluster.yaml")" == "true" ]]
}

# _initial_install_allowlist -- the cluster's values block that permits the
# add-ons' cluster roles. The director starts the cluster's allowlist from
# the values once; after that the allowlist is the claims' file, changed by
# break-glass.
_initial_install_allowlist() {
    local entry
    printf '\n# The cluster roles the initial install permitted, for the add-ons it\n'
    printf '# approved. After the install the allowlist is the claims'"'"'\n'
    printf '# platform-security-policy.yaml, changed by break-glass.\n'
    printf 'platformSecurityPolicy:\n  allowedClusterRoles:\n'
    for entry in ${_INITIAL_INSTALL_PERMITTED_ROLES}; do
        printf '    - profile: %s\n      role: %s\n' "${entry%%:*}" "${entry#*:}"
    done
}

# _initial_install_approvals <cluster> <platform tenant directory>
#
# At a cluster's initial install, the approvals of the add-ons it placed: every
# apiExtensions and clusterRoles request of each profile in
# _INITIAL_INSTALL_APPROVED_PROFILES that step 0 put in the catalog, written
# where the director writes an approval (the platform tenant's
# privileges.yaml), with the installer as approver. An API extension's
# approval is pinned to the definitions approved by the digest the operator
# computes (security.APIExtensionDigest): the request as JSON with sorted
# keys, which is what `jq -cjS` writes. A later version of the profile that
# changes them waits for break-glass.
#
# Called only from the run that wrote the Cluster claim. A profile that was
# not placed then -- the catalog did not list it yet -- is approved by nobody
# but break-glass when a later run places it.
_initial_install_approvals() {
    local cluster="$1" dir="$2" profile placed json request digest name now file kustomization line install privilege
    local -a lines=()
    _initial_install_approves || return 0
    file="${dir}/privileges.yaml"
    kustomization="${dir}/kustomization.yaml"
    [[ ! -f "${file}" ]] || return 0
    for profile in ${_INITIAL_INSTALL_APPROVED_PROFILES}; do
        placed="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/catalogue/${profile}.yaml"
        [[ -f "${placed}" ]] || continue
        json="$(yq_json "${placed}" | jq -c 'select(.kind == "ComponentProfile")' | head -1)"
        if [[ -z "${json}" ]]; then
            error "${placed} holds no ComponentProfile to approve."
            return 1
        fi
        while IFS= read -r request; do
            [[ -n "${request}" ]] || continue
            digest="sha256:$(jq -cjS '{group, serviceAccount, definitions}' <<< "${request}" | sha256sum | cut -d' ' -f1)"
            lines+=("${profile}|apiExtensions/$(jq -r .name <<< "${request}")|${digest}")
        done < <(jq -c '.spec.requires.privileges.apiExtensions[]?' <<< "${json}")
        while IFS= read -r name; do
            [[ -n "${name}" ]] && lines+=("${profile}|clusterRoles/${name}|")
        done < <(jq -r '.spec.requires.privileges.clusterRoles[]?.name' <<< "${json}")
    done
    (( ${#lines[@]} )) || return 0
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    {
        printf '# Managed by the director: the privilege requests somebody approved for\n'
        printf '# this tenant. The entries below were approved by the initial install of\n'
        printf '# this cluster, which is break-glass authority; every later approval is\n'
        printf '# break-glass'"'"'s, through the director.\n'
        printf '#\n'
        printf '# Removing an entry withdraws the privilege. The component then holds\n'
        printf '# again, which is where it was before the approval.\n'
        printf 'apiVersion: gentianos.io/v1alpha1\nkind: Tenant\nmetadata:\n  name: platform\nspec:\n  privileges:\n'
        while IFS='|' read -r install privilege digest; do
            printf '    - install: %s\n      privilege: %s\n      approver: installer\n      approvedAt: %s\n' "${install}" "${privilege}" "${now}"
            printf '      reason: "Approved by the initial install of this cluster, as one of its default add-ons."\n'
            [[ -z "${digest}" ]] || printf '      digest: %s\n' "${digest}"
        done < <(printf '%s\n' "${lines[@]}" | sort)
    } > "${file}"
    if ! grep -qx -- '- path: privileges.yaml' "${kustomization}"; then
        if grep -qx 'patches:' "${kustomization}"; then
            line="$(awk '{ print } $0 == "patches:" { print "- path: privileges.yaml" }' "${kustomization}")"
            printf '%s\n' "${line}" > "${kustomization}"
        else
            [[ -z "$(tail -c 1 "${kustomization}")" ]] || printf '\n' >> "${kustomization}"
            printf 'patches:\n- path: privileges.yaml\n' >> "${kustomization}"
        fi
    fi
    info "tenants/platform/privileges.yaml: the initial install approved ${#lines[@]} privilege(s) of its default add-ons."
    return 0
}

# gentian_catalogue_url
#
# The address a new Cluster claim names for the default catalog, `gentian`.
#
# gentian-apps publishes two: the released catalog, built from its main, and
# the development one, built from its develop. Which a cluster reads follows
# from which gentian-os it is installed from, the ref in GENTIAN_OS_BRANCH (or,
# unset, this checkout's branch -- gentian_os_ref): a release tag or
# main is released software and reads the released catalog; any other branch
# is software under development and reads the catalog under development,
# whose profiles may need what only that platform has. A ref that cannot be
# read gets the released one. GENTIAN_CATALOGUE_URL, set, is the answer
# whatever the ref.
#
# Asked when a claim is written and at no other time: an existing claim's
# source is somebody's decision and is not rewritten.
gentian_catalogue_url() {
    if [[ -n "${GENTIAN_CATALOGUE_URL:-}" ]]; then
        printf '%s\n' "${GENTIAN_CATALOGUE_URL}"
        return 0
    fi
    case "$(gentian_os_ref)" in
        v[0-9]*.[0-9]*.[0-9]* | main | "")
            printf '%s\n' "https://gentian-org.github.io/gentian-apps" ;;
        *)
            printf '%s\n' "https://gentian-org.github.io/gentian-apps/develop" ;;
    esac
}

# gentian_catalogue_reason
#
# One line saying why gentian_catalogue_url answers as it does: the comment
# above the address in the claim, and what step 0 prints.
gentian_catalogue_reason() {
    local ref
    if [[ -n "${GENTIAN_CATALOGUE_URL:-}" ]]; then
        printf '%s\n' "Set by GENTIAN_CATALOGUE_URL when this claim was written."
        return 0
    fi
    ref="$(gentian_os_ref)"
    case "${ref}" in
        v[0-9]*.[0-9]*.[0-9]* | main)
            printf '%s\n' "The released catalogue: this cluster was installed from gentian-os ${ref}." ;;
        "")
            printf '%s\n' "The released catalogue: the gentian-os ref installed from could not be read." ;;
        *)
            printf '%s\n' "The development catalogue: this cluster was installed from the gentian-os branch ${ref}, not from a release." ;;
    esac
}

# _claim_catalogue_section
#
# The claim's catalog section: the App Store people are sent to, and the
# source its entries are fetched from. One function, because it is written in
# two places that must agree: a new claim's scaffold, and an existing claim
# that has none (ensure_claim_catalogue_section).
_claim_catalogue_section() {
    printf '\n'
    printf '  # Catalogues this cluster may fetch profiles from. A tenant installing\n'
    printf '  # "gentian/nextcloud-base-ce" gets the bundle from the source named\n'
    printf '  # gentian, at the digest the install asks for -- the source itself is\n'
    printf '  # not trusted.\n'
    printf '  #\n'
    printf '  # A source named here is offered to every tenant: the cluster lists its\n'
    printf '  # entries to them as installable from here, without the App Store.\n'
    printf '  # This is not a license: whether an app arrives is decided by whether\n'
    printf '  # the tenant holds a credential for the repository it is pulled from.\n'
    printf '  catalogue:\n'
    printf '    # The base address of the App Store API: where the App Store app on\n'
    printf '    # this cluster reads what is on offer and what a tenant has acquired.\n'
    if [[ "$(gentian_usage_statistics_enabled)" == "true" ]]; then
        printf '    storeUrl: %s\n' "${GENTIAN_STORE_URL:-https://store-service.aluvian.io}"
    else
        printf '    #\n'
        printf '    # Not named here: the App Store needs usage statistics, which is\n'
        printf '    # turned off on this cluster (--no-usage-statistics).\n'
        printf '    # storeUrl: %s\n' "${GENTIAN_STORE_URL:-https://store-service.aluvian.io}"
    fi
    # Recorded either way, so a later run keeps what this one said.
    _claim_extra_services_lines "$(gentian_extra_services_enabled)"
    if [[ "$(gentian_extra_services_enabled)" == "true" ]]; then
        _claim_enterprise_services_lines "$(gentian_enterprise_services_enabled)"
    fi
    printf '    sources:\n'
    printf '      - name: gentian\n'
    # The public catalog of the gentian-apps repository, which is where the
    # ce and me profiles are published: the released one or the development
    # one, by what is being installed (gentian_catalogue_url).
    printf '        # %s\n' "$(gentian_catalogue_reason)"
    printf '        url: %s\n' "$(gentian_catalogue_url)"
    printf '      # - name: in-house\n'
    printf '      #   url: https://git.example.com/profiles\n'
}

# _claim_release_section -- spec.release: the platform release this cluster
# runs (docs/concepts/versioning.md §2), from the ref this install renders. A
# tag is a version the cluster runs exactly; a branch is a track it follows
# build by build. A new cluster on a version takes its line's patches by
# itself (autoUpgrade: patch). Written once by the scaffold; from then on the
# claim is where the release is declared, the director writes it (kubectl
# gentian release set) and the operator applies it. With "existing", for a
# claim that was there before the section, no mode is written: a cluster
# that exists takes releases by itself only once its administrator says so.
_claim_release_section() {
    local ref existing="${1:-}"
    ref="$(gentian_os_ref)"
    printf '\n'
    printf '  # The platform release this cluster runs. version: a release tag the\n'
    printf '  # cluster runs exactly, moved by a person (kubectl gentian release set)\n'
    printf '  # or, inside the maintenance window, by autoUpgrade: patch takes the\n'
    printf '  # next patch of the line, minor the next minor too where the release\n'
    printf '  # index says it is applied in place; none, or absent, takes nothing.\n'
    printf '  # A release is taken delayDays after its date (absent, 3), and one\n'
    printf '  # that needs a person waits for them; confirmed is the release up to\n'
    printf '  # which their steps are done (kubectl gentian release confirm). track:\n'
    printf '  # a gentian-os branch the cluster follows build by build (a\n'
    printf '  # development cluster).\n'
    printf '  release:\n'
    case "${ref}" in
        v[0-9]*.[0-9]*.[0-9]*)
            printf '    version: %s\n' "${ref}"
            if [[ "${existing}" == existing ]]; then
                printf '    # autoUpgrade: patch\n'
            else
                # A cluster installed from a release takes its line's patches
                # by itself, and has nothing left to do by hand for the
                # release it was installed from.
                printf '    autoUpgrade: patch\n'
                printf '    confirmed: %s\n' "${ref}"
            fi
            ;;
        "")
            printf '    # version: v0.5.1\n'
            printf '    track: develop\n'
            ;;
        *)
            printf '    track: %s\n' "${ref}"
            ;;
    esac
}

# ensure_claim_release_section <claim file>
# A claim written before spec.release existed gets the section, naming the
# ref this run renders; a claim that has it is left alone -- from then on
# the claim says what the cluster runs, not install.env.
ensure_claim_release_section() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 0
    if claim_release_ref >/dev/null 2>&1 || grep -qE '^  release:' "${claim}"; then
        return 0
    fi
    local last
    last="$(grep -E '^[A-Za-z]' "${claim}" | tail -n 1)"
    if [[ "${last}" != "spec:" ]]; then
        warn "claims/cluster.yaml names no release (spec.release), and spec is not its last"
        warn "  section, so it is not added. Declare it: kubectl gentian release set <vX.Y.Z>"
        return 0
    fi
    [[ -z "$(tail -c 1 "${claim}")" ]] || printf '\n' >> "${claim}"
    _claim_release_section existing >> "${claim}"
    info "claims/cluster.yaml: spec.release added, naming $(gentian_os_ref); the claim declares the cluster's release from here on."
}

# ensure_claim_follows_no_release_branch <claim file>
# A claim that follows main (spec.release.track: main) is made to name the
# release it runs: main holds releases only, the operator refuses it as a
# track, and no chart is published per commit of it. The version is the one
# this run renders, the newest the release index of this checkout lists.
ensure_claim_follows_no_release_branch() {
    local claim="$1" version tmp
    [[ -f "${claim}" ]] || return 0
    grep -qE "^    track:[[:space:]]*[\"']?${GENTIAN_OS_RELEASE_BRANCH}[\"']?[[:space:]]*(#.*)?\$" "${claim}" || return 0
    version="$(gentian_newest_release)"
    if [[ -z "${version}" ]]; then
        warn "claims/cluster.yaml follows ${GENTIAN_OS_RELEASE_BRANCH}, which is no track, and this checkout's release index names no release to put in its place."
        return 0
    fi
    tmp="$(mktemp)"
    sed -E "s/^    track:[[:space:]]*[\"']?${GENTIAN_OS_RELEASE_BRANCH}[\"']?[[:space:]]*(#.*)?\$/    version: ${version}/" "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: spec.release.track ${GENTIAN_OS_RELEASE_BRANCH} is now version ${version}; ${GENTIAN_OS_RELEASE_BRANCH} holds releases and is not followed build by build."
}

# ensure_claim_own_mail_serves_submission <claim file>
# A cluster with its own mail hands every realm and app the public name
# mail.<kernelDomain>, port 587, to send through: the name Postfix's
# certificate covers. That name is the mail edge's load balancer, inside the
# cluster too, so a claim that keeps 587 closed is a cluster nothing can send
# mail from -- no invitation, no password reset. Installers wrote such claims
# (mail.listeners.submission: false); they are made to serve the port.
_claim_own_mail_keeps_submission_closed() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 1
    [[ "$(yq_get '.spec.mail.serviceMode' "${claim}" 2>/dev/null || true)" == "internal" ]] || return 1
    [[ "$(yq_get '.spec.mail.listeners.submission' "${claim}" 2>/dev/null || true)" == "false" ]]
}

ensure_claim_own_mail_serves_submission() {
    local claim="$1" tmp
    _claim_own_mail_keeps_submission_closed "${claim}" || return 0
    tmp="$(mktemp)"
    sed -E "s/^(      submission:[[:space:]]*)false([[:space:]]*(#.*)?)\$/\\1true/" "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    if _claim_own_mail_keeps_submission_closed "${claim}"; then
        warn "claims/cluster.yaml keeps mail.listeners.submission false on a cluster with its own mail, and it is not"
        warn "  written the way the installer writes it, so it is left alone. Nothing in this cluster can send mail"
        warn "  until it says true: its realms and apps send through mail.<kernelDomain>, port 587."
        return 0
    fi
    info "claims/cluster.yaml: mail.listeners.submission is now true. A cluster with its own mail serves port 587:"
    info "  its realms and apps send through mail.<kernelDomain> there, with STARTTLS and a login."
}

# preview_claim_own_mail_serves_submission <claim file> -- what
# ensure_claim_own_mail_serves_submission would do, without doing it.
preview_claim_own_mail_serves_submission() {
    local claim="$1"
    _claim_own_mail_keeps_submission_closed "${claim}" || return 0
    info "would set mail.listeners.submission to true in claims/cluster.yaml: a cluster with its own mail serves port 587"
}

# preview_claim_follows_no_release_branch <claim file> -- what
# ensure_claim_follows_no_release_branch would do, without doing it.
preview_claim_follows_no_release_branch() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 0
    grep -qE "^    track:[[:space:]]*[\"']?${GENTIAN_OS_RELEASE_BRANCH}[\"']?[[:space:]]*(#.*)?\$" "${claim}" || return 0
    info "would turn spec.release.track ${GENTIAN_OS_RELEASE_BRANCH} in claims/cluster.yaml into version $(gentian_newest_release)"
}

# ensure_claim_names_no_role_group <claim file>
# A claim that still says which Keycloak group holds a cluster role
# (spec.platformRoles) has the section taken out, with the comment the
# scaffold wrote above it: the claim's schema has no such field, so a claim
# carrying it is refused. Cluster roles are held by name
# (spec.platformAccess.roleHolders); while nobody is named administrator,
# the install's account administers.
ensure_claim_names_no_role_group() {
    local claim="$1" tmp
    [[ -f "${claim}" ]] || return 0
    grep -qE '^  platformRoles: *$' "${claim}" || return 0
    tmp="$(mktemp)"
    awk '
        # The comment block directly above the section, held back until the
        # line after it shows what it belongs to.
        /^  #/ { held = held $0 "\n"; next }
        /^  platformRoles: *$/ { held = ""; skipping = 1; next }
        skipping && /^    / { next }
        { skipping = 0; printf "%s", held; held = ""; print }
        END { printf "%s", held }
    ' "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: spec.platformRoles removed; cluster roles are held by name (spec.platformAccess.roleHolders)."
}

# preview_claim_names_no_role_group <claim file> -- what
# ensure_claim_names_no_role_group would do, without doing it.
preview_claim_names_no_role_group() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 0
    grep -qE '^  platformRoles: *$' "${claim}" || return 0
    info "would remove spec.platformRoles from claims/cluster.yaml"
}

# preview_claim_release_section <claim file> -- what ensure_claim_release_section
# would do, without doing it.
preview_claim_release_section() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 0
    if claim_release_ref >/dev/null 2>&1 || grep -qE '^  release:' "${claim}"; then
        return 0
    fi
    info "would add spec.release to claims/cluster.yaml, naming $(gentian_os_ref)"
}

# _claim_extra_services_lines <true|false> -- the claim's record of the
# extra services, two lines under spec.catalogue.
_claim_extra_services_lines() {
    if [[ "${1:-false}" == "true" ]]; then
        printf '    # The store'"'"'s extra services from its catalogue: the Operations Console
'
        printf '    # and what comes with it, the App Store app, the Aluvian Center.
'
        printf '    extraServices: true
'
    else
        printf '    # No Operations Console, App Store app or Aluvian Center from the
'
        printf '    # store'"'"'s catalogue (--no-extra-services). Remove to have them again.
'
        printf '    extraServices: false
'
    fi
}

# _claim_enterprise_services_lines <true|false> -- the claim's record of the
# enterprise services among the extra services, two lines under
# spec.catalogue.
_claim_enterprise_services_lines() {
    if [[ "${1:-false}" == "true" ]]; then
        printf '    # The enterprise services: the Operations Console with what comes with it,
'
        printf '    # and the monitoring chart.
'
        printf '    enterpriseServices: true
'
    else
        printf '    # No Operations Console or monitoring chart from the store (--no-enterprise-services);
'
        printf '    # the App Store app and the Aluvian Center stay. Remove to have them again.
'
        printf '    enterpriseServices: false
'
    fi
}

# _claim_record_enterprise_services <claim file> -- writes what the run said
# about the enterprise services (--enterprise-services,
# --no-enterprise-services) into a claim that has a catalog section. A run
# that said nothing leaves the claim as it is.
_claim_record_enterprise_services() {
    local claim="$1" tmp lines want=""
    case "${GENTIAN_NO_ENTERPRISE_SERVICES:-}" in
        1) want=false ;;
        0) want=true ;;
        *) return 0 ;;
    esac
    grep -qE "^    enterpriseServices: *${want} *(#.*)?\$" "${claim}" && return 0
    grep -qE '^  catalogue: *$' "${claim}" || return 0
    lines="$(_claim_enterprise_services_lines "${want}")"
    tmp="$(mktemp)"
    # Through the environment: macOS awk refuses a -v value with a newline.
    CLAIM_LINES="${lines}" awk '
        BEGIN { lines = ENVIRON["CLAIM_LINES"] }
        /^    # The enterprise services: the Operations Console with what comes with it,$/ { next }
        /^    # and the monitoring chart\.$/ { next }
        /^    # No Operations Console or monitoring chart from the store \(--no-enterprise-services\);$/ { next }
        /^    # the App Store app and the Aluvian Center stay\. Remove to have them again\.$/ { next }
        /^    enterpriseServices: *(true|false) *(#.*)?$/ { next }
        { print }
        !done && /^  catalogue: *$/ { print lines; done = 1 }
    ' "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: recorded enterpriseServices: ${want}."
    return 0
}

# _claim_record_extra_services <claim file> -- writes what the run said
# about the extra services (--extra-services, --no-extra-services) into a
# claim that has a catalog section. A run that said nothing leaves the claim
# as it is: a claim that records nothing has them.
_claim_record_extra_services() {
    local claim="$1" tmp lines want="" said="${GENTIAN_NO_EXTRA_SERVICES:-}"
    # --no-usage-statistics says no extra services as well.
    [[ "${GENTIAN_NO_USAGE_STATISTICS:-}" == "1" ]] && said=1
    case "${said}" in
        1) want=false ;;
        0) want=true ;;
        *) return 0 ;;
    esac
    grep -qE "^    extraServices: *${want} *(#.*)?\$" "${claim}" && return 0
    grep -qE '^  catalogue: *$' "${claim}" || return 0
    lines="$(_claim_extra_services_lines "${want}")"
    tmp="$(mktemp)"
    # Through the environment: macOS awk refuses a -v value with a newline.
    CLAIM_LINES="${lines}" awk '
        BEGIN { lines = ENVIRON["CLAIM_LINES"] }
        /^    # No Operations Console, App Store app or (Aluvian|Subscription) Center from the$/ { next }
        /^    # store.s catalogue \(--no-extra-services\)\. Remove to have them again\.$/ { next }
        /^    # The store.s extra services from its catalogue: the Operations Console$/ { next }
        /^    # and what comes with it, the App Store app, the Aluvian Center\.$/ { next }
        /^    extraServices: *(true|false) *(#.*)?$/ { next }
        { print }
        !done && /^  catalogue: *$/ { print lines; done = 1 }
    ' "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: recorded extraServices: ${want}."
    return 0
}

# _claim_record_usage_statistics <claim file> -- writes whether the cluster
# reports what it runs into the claim (spec.usageStatistics.enabled): what
# the run said (--no-usage-statistics, GENTIAN_NO_USAGE_STATISTICS=0), and
# for a run that said nothing an "off" the claim does not record yet, which
# is then the cluster's own (gentian_usage_statistics_enabled). The claim is
# what the bootstrap chart reads, so an "off" has to stand in it. A claim
# that records nothing reports.
_claim_record_usage_statistics() {
    local claim="$1" tmp want=""
    [[ -f "${claim}" ]] || return 0
    case "${GENTIAN_NO_USAGE_STATISTICS:-}" in
        1) want=false ;;
        0) want=true ;;
        *) [[ "$(gentian_usage_statistics_enabled)" == "false" ]] && want=false ;;
    esac
    [[ -n "${want}" ]] || return 0
    [[ "$(gentian_usage_statistics_recorded "${claim}")" == "${want}" ]] && return 0
    # "on" is the default: it is written only over an "off".
    [[ "${want}" == "true" && -z "$(gentian_usage_statistics_recorded "${claim}")" ]] && return 0
    grep -qE '^spec: *$' "${claim}" || return 0
    tmp="$(mktemp)"
    CLAIM_WANT="${want}" awk '
        function record() {
            if (ENVIRON["CLAIM_WANT"] == "false") {
                print "    # No usage statistics report from this cluster (--no-usage-statistics),"
                print "    # and so no App Store. true sends it again."
            } else {
                print "    # The usage statistics report: once a day, what this cluster runs."
            }
            print "    enabled: " ENVIRON["CLAIM_WANT"]
        }
        FNR == NR { if ($0 ~ /^  usageStatistics: *$/) has = 1; next }
        /^  usageStatistics: *$/ { print; record(); inside = 1; next }
        inside && /^    # No usage statistics report from this cluster \(--no-usage-statistics\),$/ { next }
        inside && /^    # and so no App Store\. true sends it again\.$/ { next }
        inside && /^    # The usage statistics report: once a day, what this cluster runs\.$/ { next }
        inside && /^    enabled: *(true|false) *(#.*)?$/ { next }
        inside && !/^    / && !/^ *$/ { inside = 0 }
        { print }
        !has && /^spec: *$/ { print "  usageStatistics:"; record() }
    ' "${claim}" "${claim}" > "${tmp}" && cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: recorded usageStatistics.enabled: ${want}."
    return 0
}

# gentian_monitoring_chart_version <variable> -- into the variable, the
# version of the store's monitoring chart a claim names: GENTIAN_MONITORING_CHART_VERSION where it is set, and
# otherwise the current one on the store's released branch, read off the
# registry's list of the chart's versions.
#
# The store publishes the chart of its released branch as X.Y.Z-main and
# raises X.Y.Z with every change of the chart (its CI refuses a change that
# does not), so the highest X.Y.Z-main is the current one, and a version
# never names other content than it did -- which matters, because Argo CD
# fetches a chart version once and keeps it. X.Y.Z-main.<commit> are the
# same builds by commit, for pinning one.
#
# Returns 1 when the registry does not answer, or lists no such version,
# with the reason in GENTIAN_MONITORING_CHART_ERROR.
GENTIAN_MONITORING_CHART_ERROR=""
gentian_monitoring_chart_version() {
    # Locals named so no caller's variable is hidden from printf -v below.
    local _gmcv_out="$1" _gmcv_repo _gmcv_tags="" _gmcv_current
    GENTIAN_MONITORING_CHART_ERROR=""
    if [[ -n "${GENTIAN_MONITORING_CHART_VERSION:-}" ]]; then
        printf -v "${_gmcv_out}" '%s' "${GENTIAN_MONITORING_CHART_VERSION}"
        return 0
    fi
    _gmcv_repo="${GENTIAN_MONITORING_CHART_REPOSITORY}/${GENTIAN_MONITORING_CHART_NAME}"
    if [[ "${_gmcv_repo}" != ghcr.io/* ]]; then
        GENTIAN_MONITORING_CHART_ERROR="only a chart on ghcr.io is asked for its current version; set GENTIAN_MONITORING_CHART_VERSION for ${_gmcv_repo}"
        return 1
    fi
    if ! ghcr_tags "${_gmcv_repo#ghcr.io/}" _gmcv_tags; then
        GENTIAN_MONITORING_CHART_ERROR="${GHCR_TAGS_ERROR}"
        return 1
    fi
    _gmcv_current="$(_monitoring_chart_current <<<"${_gmcv_tags}")"
    if [[ -z "${_gmcv_current}" ]]; then
        GENTIAN_MONITORING_CHART_ERROR="${_gmcv_repo} lists no version of the form X.Y.Z-main"
        return 1
    fi
    printf -v "${_gmcv_out}" '%s' "${_gmcv_current}"
}

# _monitoring_chart_current -- of the versions on stdin, one a line, the
# highest X.Y.Z-main, each part compared as a number.
_monitoring_chart_current() {
    awk '
        /^[0-9]+\.[0-9]+\.[0-9]+-main$/ {
            split($0, p, /[.-]/); x = p[1]+0; y = p[2]+0; z = p[3]+0
            if (!seen || x > a || (x == a && (y > b || (y == b && z > c)))) {
                a = x; b = y; c = z; seen = 1
            }
        }
        END { if (seen) printf "%d.%d.%d-main\n", a, b, c }'
}

# _claim_monitoring_lines <version> -- spec.monitoring naming the store's
# monitoring chart at the version, as a claim is given it with the extra
# services.
_claim_monitoring_lines() {
    printf '  # The monitoring stack, with the store'"'"'s extra services: Prometheus,\n'
    printf '  # Alertmanager and Grafana with the alert rules, from the store'"'"'s chart.\n'
    printf '  monitoring:\n'
    printf '    enabled: true\n'
    printf '    chart:\n'
    printf '      repository: %s\n' "${GENTIAN_MONITORING_CHART_REPOSITORY}"
    printf '      name: %s\n' "${GENTIAN_MONITORING_CHART_NAME}"
    printf '      version: "%s"\n' "$1"
}

# _claim_monitoring_section <claim> find|set|remove [version] -- the
# monitoring section as _claim_monitoring_lines wrote it, at a version of the
# released branch (X.Y.Z-main), and nothing else changed. find prints that
# version; set names the given one instead; remove takes the section out.
# Returns 1, changing nothing, when the claim has no such section.
_claim_monitoring_section() {
    local claim="$1" mode="$2" version="${3:-}" lines
    lines="$(_claim_monitoring_lines VERSION)"
    python3 - "${claim}" "${mode}" "${version}" "${lines}" <<'PY'
import re, sys
claim, mode, version, lines = sys.argv[1:5]
text = open(claim).read()
head, tail = lines.split('VERSION')
pattern = re.compile(re.escape('\n' + head) + r'([0-9]+\.[0-9]+\.[0-9]+-main)' + re.escape(tail + '\n'))
m = pattern.search(text)
if not m:
    sys.exit(1)
if mode == 'find':
    print(m.group(1))
    sys.exit(0)
new = '' if mode == 'remove' else '\n' + head + version + tail + '\n'
open(claim, 'w').write(text[:m.start()] + new + text[m.end():])
PY
}

# _claim_record_monitoring_chart <claim file> -- with the enterprise services,
# a claim that says nothing about monitoring is given the store's chart at its
# current version, and a section this wrote, which nobody changed but its
# version, is moved to the current one; never back. A section somebody
# changed otherwise, or pinned to a build (X.Y.Z-main.<commit>) or to
# another version, stays as it is. Without the enterprise services a section
# this wrote is taken out again. When the registry does not answer, the claim
# stays as it is, with a warning.
_claim_record_monitoring_chart() {
    local claim="$1" written version=""
    if [[ "$(gentian_enterprise_services_enabled "${claim}")" != "true" ]]; then
        if _claim_monitoring_section "${claim}" remove; then
            info "claims/cluster.yaml: took the store's monitoring chart out again (no enterprise services)."
        fi
        return 0
    fi
    if grep -qE '^  monitoring: *$' "${claim}"; then
        written="$(_claim_monitoring_section "${claim}" find)" || return 0
        if ! gentian_monitoring_chart_version version; then
            warn "claims/cluster.yaml: the monitoring chart stays at ${written}: ${GENTIAN_MONITORING_CHART_ERROR}."
            return 0
        fi
        [[ "${version}" != "${written}" ]] || return 0
        # A version the registry calls current that is older than the claim's
        # is the registry's mistake, not a reason to go back.
        if [[ -z "${GENTIAN_MONITORING_CHART_VERSION:-}" ]] \
            && [[ "$(printf '%s\n%s\n' "${written}" "${version}" | _monitoring_chart_current)" != "${version}" ]]; then
            return 0
        fi
        _claim_monitoring_section "${claim}" set "${version}" || return 0
        info "claims/cluster.yaml: the store's monitoring chart moves from ${written} to ${version}."
        return 0
    fi
    # Appended to spec, which has to be the claim's last section for that.
    if [[ "$(grep -E '^[A-Za-z]' "${claim}" | tail -1)" != "spec:" ]]; then
        warn "claims/cluster.yaml: spec is not its last section; spec.monitoring.chart was not added."
        warn "  Name the monitoring chart there by hand, or with the director's settings."
        return 0
    fi
    if ! gentian_monitoring_chart_version version; then
        warn "claims/cluster.yaml: spec.monitoring.chart was not added: ${GENTIAN_MONITORING_CHART_ERROR}."
        warn "  The next run tries again; GENTIAN_MONITORING_CHART_VERSION names a version."
        return 0
    fi
    [[ -z "$(tail -c 1 "${claim}")" ]] || printf '\n' >> "${claim}"
    printf '\n%s\n' "$(_claim_monitoring_lines "${version}")" >> "${claim}"
    info "claims/cluster.yaml: named the store's monitoring chart at ${version} (spec.monitoring.chart)."
    return 0
}

# gentian_store_partner_issuer -- the store's vendor's realm, the partner
# every tenant has with the store's extra services (AD-17).
gentian_store_partner_issuer() {
    printf '%s\n' "${GENTIAN_STORE_PARTNER_ISSUER:-https://id.aluvian.io/auth/realms/customers}"
}

# _claim_partners_section -- the claim's partners: the store's vendor as a
# partner of every tenant, and its issuer allowed. Written with the store's
# extra services, and removed by --no-extra-services while it is still what
# this wrote (_claim_record_partners).
_claim_partners_section() {
    local issuer
    issuer="$(gentian_store_partner_issuer)"
    printf '  # The store'"'"'s vendor is a partner of every tenant (AD-17), with the\n'
    printf '  # store'"'"'s extra services: the App Store app and the Aluvian Center\n'
    printf '  # act for the person signed in there, with a pairwise subject only.\n'
    printf '  # --no-extra-services leaves it out.\n'
    printf '  partners:\n'
    printf '    allowedIssuers:\n'
    printf '      - %s\n' "${issuer}"
    printf '    defaults:\n'
    printf '      - name: aluvian\n'
    printf '        issuer: %s\n' "${issuer}"
}

# _claim_record_partners <claim file> -- with the extra services, a claim
# that names a store and no partners is given the store's vendor (appended while spec is
# its last top-level key); with --no-extra-services, the section this wrote
# is taken out again. A partners section somebody changed is theirs.
_claim_record_partners() {
    local claim="$1" tmp section
    [[ -f "${claim}" ]] || return 0
    section="$(_claim_partners_section)"
    if [[ "$(gentian_extra_services_enabled "${claim}")" == "true" ]]; then
        grep -qE '^  partners:' "${claim}" && return 0
        # Only where the claim names a store: a cluster without one has no
        # use for its vendor as a partner.
        grep -qE '^    storeUrl: *https://' "${claim}" || return 0
        [[ "$(grep -E '^[A-Za-z]' "${claim}" | tail -n 1)" == "spec:" ]] || return 0
        [[ -z "$(tail -c 1 "${claim}")" ]] || printf '\n' >> "${claim}"
        printf '%s\n' "${section}" >> "${claim}"
        info "claims/cluster.yaml: the store's vendor is every tenant's partner ($(gentian_store_partner_issuer))."
        return 0
    fi
    # The block as this wrote it, and only that: the whole file read as one
    # string, so a section somebody changed does not match.
    tmp="$(mktemp)"
    # Through the environment: macOS awk refuses a -v value with a newline.
    if ! CLAIM_BLOCK="${section}" awk '
        BEGIN { block = ENVIRON["CLAIM_BLOCK"] }
        { s = s $0 "\n" }
        END {
            i = index(s, block "\n")
            if (!i) exit 1
            printf "%s", substr(s, 1, i - 1) substr(s, i + length(block) + 1)
        }' "${claim}" > "${tmp}"; then
        rm -f "${tmp}"
        return 0
    fi
    cat "${tmp}" > "${claim}"
    rm -f "${tmp}"
    info "claims/cluster.yaml: removed the store's vendor as every tenant's partner (--no-extra-services)."
    return 0
}

# ensure_claim_catalogue_section <claim file>
#
# An installation loads the App Store by default, and that has to hold for a
# claim written before the default existed as well as for a new one: such a
# claim carries the section as a comment, the director reads no store from it,
# and the desktop then has no App Store tile for anybody.
#
# So a claim with no spec.catalogue is given the default one. A claim that
# says anything at all there is left alone, and that is how a cluster goes
# without a store: `catalogue: {}` is a decision somebody wrote down, where an
# absent key is only a key nobody wrote.
ensure_claim_catalogue_section() {
    local claim="$1"
    [[ -f "${claim}" ]] || return 0
    # Whether the cluster reports, first: the section below is written by it.
    _claim_record_usage_statistics "${claim}"
    if yq_get '.spec.catalogue' "${claim}" >/dev/null 2>&1; then
        _claim_record_extra_services "${claim}"
        _claim_record_enterprise_services "${claim}"
        _claim_record_partners "${claim}"
        _claim_record_monitoring_chart "${claim}"
        # A store somebody named stays named: the claim is theirs. The desktop
        # is told the store is unavailable all the same, by the usher.
        if [[ "$(gentian_usage_statistics_enabled)" != "true" ]] \
            && yq_get '.spec.catalogue.storeUrl' "${claim}" >/dev/null 2>&1; then
            warn "claims/cluster.yaml names an App Store, and usage statistics are off:"
            warn "  the App Store is not offered on this cluster. Remove spec.catalogue.storeUrl"
            warn "  to say so in the claim as well."
        fi
        return 0
    fi
    # Appended to the file, which is only inside spec while spec is the last
    # top-level key. A claim somebody has reordered is theirs to edit.
    local last
    last="$(grep -E '^[A-Za-z]' "${claim}" | tail -n 1)"
    if [[ "${last}" != "spec:" ]]; then
        warn "claims/cluster.yaml names no catalog, and spec is not its last section,"
        warn "  so the App Store default is not added. Add spec.catalogue by hand, or"
        warn "  write 'catalogue: {}' there to say this cluster has no store."
        return 0
    fi
    # A file that does not end in a newline would have the section glued to
    # its last line.
    [[ -z "$(tail -c 1 "${claim}")" ]] || printf '\n' >> "${claim}"
    _claim_catalogue_section >> "${claim}"
    _claim_record_partners "${claim}"
    info "claims/cluster.yaml named no catalogue: the App Store default was added."
    info "  Catalogue: $(gentian_catalogue_url)"
    info "  $(gentian_catalogue_reason)"
    info "  To run without a store, set 'catalogue: {}' under spec."
}

# gentian_new_cluster_uid — a cluster's random id: 32 hex characters.
gentian_new_cluster_uid() {
    openssl rand -hex 16
}

# preview_claim_catalogue_section <claim file> — what
# ensure_claim_catalogue_section would do to the claim, without doing it.
#
# For --dry-run and --validate. The edit is made to a copy outside the
# checkout, so the claim is judged by exactly the code an install runs and is
# not touched by it; whatever that code says is printed under a line saying
# none of it happened.
preview_claim_catalogue_section() {
    local claim="$1" copy said
    [[ -f "${claim}" ]] || return 0
    copy="$(mktemp)"
    cat "${claim}" > "${copy}"
    said="$(ensure_claim_catalogue_section "${copy}" 2>&1 || true)"
    said="${said//${copy}/${claim}}"
    if ! cmp -s "${claim}" "${copy}"; then
        gentian_would "edit claims/cluster.yaml, then commit and push the edit signed"
        info "  What an install would report having done to it:"
        printf '%s\n' "${said}" | sed 's/^/    /'
    elif [[ -n "${said}" ]]; then
        # Nothing to edit: only what it has to say about the claim as it is.
        printf '%s\n' "${said}"
    fi
    rm -f "${copy}"
}

# _claim_default_line <field> <value> <default> <explanation>
#
# Sets the field when the operator chose something, and otherwise records the
# default that is active. Either way the field appears, so the file lists the
# cluster's whole configuration rather than the part someone happened to set.
_claim_default_line() {
    local field="$1" value="$2" default="$3" why="$4"
    if [[ -n "${value}" && "${value}" != "${default}" ]]; then
        printf '  %s: %s\n' "${field}" "${value}"
    else
        printf '  # %-13s %-10s %s\n' "${field}:" "${default:-\"\"}" "${why}"
    fi
}

# gentian_sync_deployments_checkout [check] — bring the checkout up to origin.
#
# Step 0 reads the checkout to decide whether this cluster has a definition,
# and commits into it. A checkout behind its remote answers both wrongly: a
# definition deleted on origin still "exists" here, so the interview is
# skipped, and the push that follows is refused with "fetch first". Observed
# on the first fresh install after a cluster was removed through GitHub.
#
# Fast-forwards when that is all it takes. When it is not -- local commits
# origin does not have, or uncommitted changes -- it refuses and says exactly
# what to run, because either choice (keep or discard) is the operator's.
#
# With `check`, it only reports: --validate and --dry-run promise to change
# nothing, and that includes the checkout's own .git. So origin is ASKED where
# its branch is (ls-remote) rather than fetched from: a fetch stores origin's
# objects in the checkout and moves its origin/<branch>, which is a write even
# though no file anybody edits changes. The price is that a checkout which is
# behind cannot be told by how many commits, only that it is.
gentian_sync_deployments_checkout() {
    resolve_deployments_path
    local mode="${1:-sync}" path="${GENTIAN_DEPLOYMENTS_PATH}" branch behind ahead dirty
    if [[ ! -d "${path}/.git" ]]; then
        _deployments_checkout_clone "${mode}" "${path}"
        return
    fi
    git -C "${path}" remote get-url origin >/dev/null 2>&1 || return 0
    branch="$(git -C "${path}" branch --show-current 2>/dev/null || true)"
    branch="${branch:-${GENTIAN_DEPLOYMENTS_BRANCH:-main}}"

    if [[ "${mode}" == "check" ]]; then
        _deployments_checkout_report "${path}" "${branch}"
        return
    fi

    if ! git -C "${path}" fetch -q origin "${branch}" 2>/dev/null; then
        warn "Could not fetch origin/${branch} of the deployments repository; using the checkout as it is."
        return 0
    fi
    # An empty remote -- a repository created a minute ago -- has no branch to
    # compare against, and nothing to be behind.
    git -C "${path}" rev-parse --verify -q "origin/${branch}" >/dev/null 2>&1 || return 0
    behind="$(git -C "${path}" rev-list --count "HEAD..origin/${branch}" 2>/dev/null || echo 0)"
    ahead="$(git -C "${path}" rev-list --count "origin/${branch}..HEAD" 2>/dev/null || echo 0)"
    (( behind > 0 )) || return 0
    dirty="$(git -C "${path}" status --porcelain 2>/dev/null || true)"
    if (( ahead == 0 )) && [[ -z "${dirty}" ]]; then
        git -C "${path}" merge -q --ff-only "origin/${branch}" >/dev/null 2>&1 || {
            error "Could not fast-forward ${path} to origin/${branch}."
            return 1
        }
        info "Deployments checkout fast-forwarded to origin/${branch} (${behind} commit(s))."
        return 0
    fi
    _deployments_checkout_refuse "${path}" "${branch}" "${behind} commit(s) behind" "${ahead}" "${dirty}"
}

# _deployments_checkout_report <path> <branch> — the same verdict, read-only.
#
# Returns what the sync would: 0 where an install would go on (up to date, or
# behind and able to fast-forward), 1 where it would refuse.
_deployments_checkout_report() {
    local path="$1" branch="$2" theirs ours ahead=0 dirty
    if ! theirs="$(git -C "${path}" ls-remote origin "refs/heads/${branch}" 2>/dev/null)"; then
        warn "Could not reach origin of the deployments repository; using the checkout as it is."
        return 0
    fi
    theirs="${theirs%%[[:space:]]*}"
    # An empty remote, or one without the branch: nothing to be behind.
    [[ -n "${theirs}" ]] || return 0
    ours="$(git -C "${path}" rev-parse -q --verify HEAD 2>/dev/null || true)"
    [[ "${theirs}" != "${ours}" ]] || return 0
    # origin's head is a commit this checkout already has in its own history:
    # the checkout is ahead of origin, not behind it.
    if git -C "${path}" merge-base --is-ancestor "${theirs}" HEAD 2>/dev/null; then
        return 0
    fi
    # Local commits origin does not have, by the last origin/<branch> this
    # checkout fetched. --no-optional-locks: without it `git status` rewrites
    # the index to refresh it, which is a write to the checkout.
    if git -C "${path}" rev-parse --verify -q "origin/${branch}" >/dev/null 2>&1; then
        ahead="$(git -C "${path}" rev-list --count "origin/${branch}..HEAD" 2>/dev/null || echo 0)"
    fi
    dirty="$(git -C "${path}" --no-optional-locks status --porcelain 2>/dev/null || true)"
    if (( ahead == 0 )) && [[ -z "${dirty}" ]]; then
        warn "The deployments checkout is behind origin/${branch} (origin is at ${theirs:0:12}); an install fast-forwards it."
        warn "  This run reads the checkout as it is, so what it reports is the definition before that."
        return 0
    fi
    _deployments_checkout_refuse "${path}" "${branch}" "behind" "${ahead}" "${dirty}"
}

# _deployments_checkout_clone <mode> <path> — make the checkout that is not there.
#
# Clones GENTIAN_DEPLOYMENTS_REPO into the path when the path does not exist
# or is an empty directory, with the same git and the same credentials the
# sync's fetch and step 0's push use. Anything else is left to
# scaffold_cluster_deployment to report: a directory that holds files is not
# a checkout and may be someone's, and with no repository named there is
# nothing to clone. `check` only says what an install would clone.
#
# A branch origin does not have yet is started from the repository's default
# branch, here in the checkout: step 0 pushes its signed commit to
# HEAD:<branch>, and that push creates it on origin. Only a definite "no such
# branch" from origin starts one. Where origin cannot be asked, the clone asks
# for the branch as before and git says what went wrong.
_deployments_checkout_clone() {
    local mode="$1" path="$2" repo="${GENTIAN_DEPLOYMENTS_REPO:-}" branch="${GENTIAN_DEPLOYMENTS_BRANCH:-}"
    [[ -n "${repo}" ]] || return 0
    if [[ -e "${path}" ]]; then
        [[ -d "${path}" && -z "$(ls -A "${path}" 2>/dev/null)" ]] || return 0
    fi
    local shown start="" rc=0
    shown="$(_gentian_url_redact "${repo}")"
    if [[ -n "${branch}" ]]; then
        # --exit-code: 2 is "asked, and no such branch"; anything else but 0
        # is a question that was not answered.
        git ls-remote --exit-code --heads "${repo}" "refs/heads/${branch}" >/dev/null 2>&1 || rc=$?
        (( rc == 2 )) && start="${branch}"
    fi
    if [[ "${mode}" == "check" ]]; then
        if [[ -n "${start}" ]]; then
            gentian_would "clone ${shown} into ${path} and start branch ${start} from its default branch"
        else
            gentian_would "clone ${shown}${branch:+ (branch ${branch})} into ${path}"
        fi
        return 0
    fi
    if [[ -n "${start}" ]]; then
        info "No deployments checkout at ${path}; cloning ${shown}."
        info "  It has no branch ${start} yet: it is started from the default branch, and step 0's push creates it."
        if mkdir -p "$(dirname "${path}")" &&
           git clone -q "${repo}" "${path}" &&
           git -C "${path}" switch -q -c "${start}"; then
            return 0
        fi
        error "Could not clone the deployments repository into ${path} and start branch ${start}."
        error "  Do it by hand and run again:"
        error "    git clone ${shown} ${path} && git -C ${path} switch -c ${start}"
        return 1
    fi
    info "No deployments checkout at ${path}; cloning ${shown}${branch:+ (branch ${branch})}."
    if ! mkdir -p "$(dirname "${path}")" ||
       ! git clone -q ${branch:+--branch "${branch}"} "${repo}" "${path}"; then
        error "Could not clone the deployments repository into ${path}."
        error "  Clone it by hand and run again:"
        error "    git clone ${branch:+--branch ${branch} }${shown} ${path}"
        return 1
    fi
}

# _deployments_checkout_refuse <path> <branch> <how far behind> <ahead> <dirty>
_deployments_checkout_refuse() {
    local path="$1" branch="$2" behind="$3" ahead="$4" dirty="$5"
    error "The deployments checkout is ${behind} origin/${branch} and cannot be fast-forwarded:"
    if (( ahead > 0 )); then
        error "  it has ${ahead} local commit(s) origin does not:"
        git -C "${path}" log --oneline "origin/${branch}..HEAD" 2>/dev/null | while IFS= read -r line; do
            error "    ${line}"
        done
    fi
    [[ -n "${dirty}" ]] && error "  it has uncommitted changes."
    error "  Step 0 would read a stale definition and its push would be refused. Reconcile first:"
    error "    git -C ${path} pull --rebase origin ${branch}     # keep the local work"
    error "    git -C ${path} reset --hard origin/${branch}      # or discard it"
    return 1
}

scaffold_cluster_deployment() {
    # Step 0 writes the cluster's definition, publishes its keys and pushes.
    # prepare_run does not call it under --dry-run or --validate; this is for
    # the caller that one day forgets.
    if gentian_read_only; then
        gentian_would "write whatever clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-<cluster>} still lacks, and commit and push it signed"
        return 0
    fi
    # The files are only useful inside the checkout they get committed from.
    # Writing them into a bare directory produces a tree nothing tracks, which
    # looks like success and installs nothing.
    # The sync clones into a path that is missing or empty; what is left here
    # is a directory that holds files, or no repository named to clone.
    if [[ ! -d "${GENTIAN_DEPLOYMENTS_PATH}/.git" ]]; then
        error "${GENTIAN_DEPLOYMENTS_PATH} is not a git checkout of gentian-deployments."
        if [[ -z "${GENTIAN_DEPLOYMENTS_REPO:-}" ]]; then
            error "  GENTIAN_DEPLOYMENTS_REPO names no repository to clone there."
        else
            error "  It holds files, so it was not cloned into. Move them away and run again."
        fi
        error "  Or point GENTIAN_DEPLOYMENTS_PATH at an existing checkout."
        return 1
    fi

    local kernel_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel"
    local stage="${GENTIAN_DEPLOYMENTS_STAGE:-dev}"
    local cluster="${GENTIAN_DEPLOYMENTS_CLUSTER_ID}"
    local domain="${KERNEL_DOMAIN:?KERNEL_DOMAIN must be resolved before scaffold_cluster_deployment}"
    local generated=0
    # The initial install: the run that writes the Cluster claim. Running it
    # is break-glass authority, so its defaults may approve what only
    # break-glass approves later (_initial_install_approvals). Every later
    # run is an update, and approves nothing.
    local initial_install=0

    # Before anything is written: the gentian-os Repository claim names the
    # ref this cluster follows, and a detached checkout with no
    # GENTIAN_OS_BRANCH has none to name. This wrote "main" there.
    if [[ ! -f "${kernel_dir}/claims/gentian-os-repository.yaml" && -z "$(gentian_os_ref)" ]]; then
        error "GENTIAN_OS_BRANCH is not set and this checkout has no branch to read,"
        error "  so the gentian-os Repository claim cannot name the ref this cluster follows."
        error "  Set GENTIAN_OS_BRANCH in install.env (a branch, or a release tag such as v0.4.0)."
        return 1
    fi

    # The two values files Argo CD layers under the platform's own chart. It
    # renders nothing while one is missing, so a new repository gets both.
    _scaffold_stage_values "${stage}"

    mkdir -p "${kernel_dir}/claims"

    if [[ ! -f "${kernel_dir}/claims/cluster.yaml" ]]; then
        # The claim is named GENTIAN_DEPLOYMENTS_CLUSTER_ID + _STAGE. This file
        # is written only when absent, and gentian_cluster_claim_name() reads
        # the name back from it, so a cluster keeps whatever name it was
        # scaffolded with.
        cat > "${kernel_dir}/claims/cluster.yaml" <<EOF
apiVersion: gentianos.io/v1alpha1
kind: Cluster
metadata:
  name: ${cluster}-${stage}
  namespace: ${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}
spec:
  kernelDomain: ${domain}
  # This cluster's random id, made once and never changed. A restore brings
  # back the rights granted in a tenant only from a bundle this cluster
  # signed and took; changing it makes every earlier bundle another cluster's.
  clusterUID: $(gentian_new_cluster_uid)
  # Who holds which cluster role, by name: people of the platform
  # tenant and administrators of this cluster's other tenants, each with its
  # role (securityOfficer, auditor, serviceAdmin, sharedAppsAdmin or
  # perimeterApprover), a reason and, if it ends, expiresAt; held only with a
  # token of that tenant's realm. Written by the director (kubectl gentian
  # platform-roles holders add <role> <tenant> <login> [--reason <why>], or the
  # platform console).
  # platformAccess:
  #   roleHolders: []
$(_claim_cluster_fields)
EOF
        info "Scaffolded ${kernel_dir}/claims/cluster.yaml"
        initial_install=1
        info "  Catalogue: $(gentian_catalogue_url)"
        info "  $(gentian_catalogue_reason)"
        generated=1
    fi

    # The deployments repository's own credential.
    #
    # Without this claim nothing composes the Secret the operator and the
    # director mount to PUSH. Both can clone a public repository without it,
    # so everything looks installed until the first write: a tenant created
    # in the console commits locally and then fails with "could not read
    # Username for https://github.com", which names neither this claim nor
    # the token it wants.
    #
    # The claim is scaffolded whether or not a token has been supplied. It
    # emits a CredentialRequirement, so `make check-credentials` can say the
    # push credential is missing -- which is the whole point of declaring a
    # requirement rather than discovering it.
    if [[ ! -f "${kernel_dir}/claims/deployments-repository.yaml" ]]; then
        cat > "${kernel_dir}/claims/deployments-repository.yaml" <<EOF
# The repository this cluster is described by, and the credential that writes
# to it. The name matters: the composition emits \`<name>-git-credentials\`,
# which is what kernel/values.yaml names as appLifecycle.deployments.
#
# Supply the token with GENTIAN_DEPLOYMENTS_GIT_TOKEN in install.env and run
# B-08; it is stored at the vault path below and materialised from there.
apiVersion: gentianos.io/v1alpha1
kind: Repository
metadata:
  name: deployments
  namespace: ${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}
spec:
  type: git
  role: deployments
  # Writable: this is the one repository the platform commits to. Every
  # change the console makes lands here as a commit by the person who asked.
  writable: true
  branch: ${GENTIAN_DEPLOYMENTS_BRANCH:-main}
  endpoints:
    inCluster: ${GENTIAN_DEPLOYMENTS_REPO:-https://github.com/gentian-org/gentian-deployments}
  credential:
    vaultPath: gentian-os/kernel/repositories/deployments
    displayName: "Deployments repository write access"
    phase: bootstrap
    authType: ${GENTIAN_DEPLOYMENTS_AUTH:-basic}
    validate:
      type: git-https
EOF
        info "Scaffolded ${kernel_dir}/claims/deployments-repository.yaml"
        generated=1
    fi

    # The other two repositories the platform reads: its own charts and the
    # desktop. Without a claim each one has no AppProject source, so Argo CD
    # refuses to deploy from it.
    #
    # Public by default, and that is a real shape rather than a degenerate
    # one: spec.credential is optional precisely so a public repository does
    # not have to name a vault path for a secret that does not exist, which
    # would then sit in the custodian as a requirement nobody can
    # satisfy. A mirror sets the matching AUTH and gets the credential block.

    local _repo_role _repo_url _repo_branch _repo_auth _repo_file _repo_auth_var
    for _repo_role in gentian-os gentian-ui; do
        _repo_file="${kernel_dir}/claims/${_repo_role}-repository.yaml"
        [[ -f "${_repo_file}" ]] && continue
        case "${_repo_role}" in
            gentian-os)
                _repo_url="${GENTIAN_OS_REPO:-https://github.com/gentian-org/gentian-os}"
                _repo_branch="$(gentian_os_ref)"
                _repo_auth="${GENTIAN_OS_AUTH:-none}"
                _repo_auth_var=GENTIAN_OS_AUTH ;;
            gentian-ui)
                _repo_url="${GENTIAN_UI_REPO:-https://github.com/gentian-org/gentian-ui}"
                _repo_branch="$(gentian_ui_branch)"
                _repo_auth="${GENTIAN_UI_AUTH:-none}"
                _repo_auth_var=GENTIAN_UI_AUTH ;;
        esac
        cat > "${_repo_file}" <<EOF
# ${_repo_role}, as this cluster reads it. The claim is what gives Argo CD an
# AppProject source for the repository; without one it refuses to deploy from
# it whatever the Application says.
#
# No credential block: this repository is public. Naming a vault path for a
# secret that does not exist puts an unsatisfiable requirement in front of
# whoever runs \`make check-credentials\`. A mirror sets ${_repo_auth_var}
# and re-runs this scaffold to get one.
apiVersion: gentianos.io/v1alpha1
kind: Repository
metadata:
  name: ${_repo_role}
  namespace: ${CROSSPLANE_NAMESPACE:-$(ns_kernel provisioning)}
spec:
  type: git
  role: ${_repo_role}
  writable: false
  branch: ${_repo_branch}
  endpoints:
    inCluster: ${_repo_url}
EOF
        if [[ "${_repo_auth}" != "none" ]]; then
            cat >> "${_repo_file}" <<EOF
  credential:
    vaultPath: gentian-os/kernel/repositories/${_repo_role}
    displayName: "${_repo_role} repository read access"
    phase: bootstrap
    authType: ${_repo_auth}
    validate:
      type: git-https
EOF
        fi
        info "Scaffolded ${_repo_file}"
        generated=1
    done

    if [[ ! -f "${kernel_dir}/values.yaml" ]]; then
        cat > "${kernel_dir}/values.yaml" <<EOF
# Cluster overlay — only what's unique to THIS cluster. Tier-wide policy
# lives in gentian-deployments/profiles/${stage}.yaml (Layer 2); chart
# defaults live in gentian-os/charts/gentian-os/values.yaml (Layer 1).
kernelDomain: ${domain}
stage: ${stage}
llmSupport: ${LLM_SUPPORT:-false}

appLifecycle:
  deployments:
    cluster: ${cluster}
    repo: ${GENTIAN_DEPLOYMENTS_REPO:-https://github.com/gentian-org/gentian-deployments.git}
    # Named from the CLAIM, not the composite and not the repo. The Composition
    # emits <claimName>-git-credentials and B-09 names the claim "deployments",
    # so this is deployments-git-credentials: the Secret the director clones
    # and pushes with.
    gitCredentialsSecret: deployments-git-credentials
EOF
        if (( initial_install )) && _initial_install_approves; then
            # Permitted at the initial install, which approves the add-ons'
            # requests (_initial_install_approvals); the director starts the
            # cluster's allowlist from it once.
            _initial_install_allowlist >> "${kernel_dir}/values.yaml"
        fi
        info "Scaffolded ${kernel_dir}/values.yaml"
        generated=1
    fi

    # Tenant/platform: the platform is a tenant whose realm is the kernel
    # realm (AD-10). Its desktop is the platform-admin console and its members
    # are the platform's administrators, so it exists from the first install,
    # scaffolded here beside the claim rather than deployed later like a
    # customer tenant. The operator adopts the realm it names and refuses to
    # delete the tenant; both follow from isolation.keycloakRealm being the
    # kernel realm, which is the one line below that must not change.
    local platform_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/tenants/platform"
    if [[ ! -f "${platform_dir}/tenant.yaml" ]]; then
        mkdir -p "${platform_dir}"
        cat > "${platform_dir}/tenant.yaml" <<EOF
# The platform tenant. Its realm is the kernel realm: the operator adopts
# that realm rather than creating one, and this tenant cannot be deleted --
# a realm-disable against the kernel realm would lock every administrator
# out at once. Everything else about it is what any tenant gets.
apiVersion: gentianos.io/v1alpha1
kind: Tenant
metadata:
  name: platform
  annotations:
    argocd.argoproj.io/sync-wave: "2"
spec:
  displayName: Platform
  # The cluster administrator (admin@<kernel>) has no password until its
  # holder sets one through a single-use link the handover issues. Whether
  # activating it also enrols a second factor:
  admin:
    requireMFA: ${CLUSTER_ADMIN_REQUIRE_MFA:-true}
  isolation:
    mode: namespace
    keycloakRealm: ${KERNEL_REALM:-kernel}
    databasePrefix: platform_
    s3Prefix: platform-
  deletionPolicy: Retain
  # The base plan's capacity, the same ceiling every deployed tenant starts
  # on (see the tenant-defaults component the deploy command writes).
  quotas:
    requestsCpu: "4"
    requestsMemory: 16Gi
    cpu: "16"
    memory: 32Gi
    storage: 50Gi
  # No apps: the platform desktop's tiles are the kernel consoles the
  # director answers from this account's relations, not catalogue apps.
  apps: []
EOF
        cat > "${platform_dir}/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- tenant.yaml
EOF
        info "Scaffolded clusters/${cluster}/tenants/platform"
        generated=1
    fi
    # The concierge's publication, for the tenant just written.
    if ensure_platform_concierge_exposure "${platform_dir}"; then
        generated=1
    fi

    # The user tenant of a single-tenancy cluster: beside the platform
    # tenant, committed with it, admitted after the handover.
    if scaffold_user_tenant "${cluster}"; then
        generated=1
    fi

    # No cluster-settings.env is written. Everything it carried that describes
    # the cluster is a field on claims/cluster.yaml, emitted above by
    # _claim_cluster_fields and read back by claim_setting before Crossplane
    # exists. Writing both would recreate the second surface this removed.

    if (( generated )); then
        echo ""
        success "Wrote clusters/${cluster}/kernel in ${GENTIAN_DEPLOYMENTS_PATH}."
    else
        info "clusters/${cluster}/kernel is already complete — nothing written."
    fi

    # Committed and pushed here, not left as an instruction.
    #
    # It used to say "commit and push them" and stop. Argo CD syncs claims/
    # from the repository, so a claim left in the working copy is applied by
    # nothing -- and the one that matters most, deployments-repository.yaml,
    # is what gives the director its push credential. Forgetting it produced
    # an install that finished, screens that read, and a first write that
    # answered 503 with nothing pointing back here.
    #
    # The keys this cluster's commits are signed by, published where a
    # reviewer and the cluster both read them from (AD-2).
    gentian_publish_signing_material "${kernel_dir}" || true

    # The profiles every tenant gets without asking (AD-14, the installer's
    # default profile): materialized into the same directory the director
    # materializes an installed entry into, so the operator sees them like
    # any other.
    #
    # Not `|| true` any more: a catalog that cannot be reached returns 0 and
    # the install goes on, and what returns 1 -- a profile that is not the
    # build its digest names -- is a reason to stop before anything of this
    # run is committed.
    _scaffold_default_profiles "${cluster}" || return 1
    if (( initial_install )); then
        _initial_install_approvals "${cluster}" "${platform_dir}" || return 1
    fi

    # The cluster's resource plans: the directory the director writes them
    # into, which the gentian-resource-plans Application syncs.
    _scaffold_resource_plans "${cluster}"

    # Nothing is APPLIED: this still contacts no cluster.
    gentian_commit_cluster_deployment "${kernel_dir}" "${cluster}"
    gentian_sign_unsigned_head "${kernel_dir}" "${cluster}" || true

    echo ""
    info "clusters/${cluster}/kernel is what this cluster becomes. To change a"
    info "  setting later, edit it there and run ./install.sh: step 0 commits the"
    info "  edit signed and the cluster reconciles."
}

# =============================================================================
# require_cluster_deployment — the forward pass's precondition.
#
# Installing reads this cluster's claims and values from gentian-deployments, so
# an absent file is not something to fill in silently: the generated default
# would decide the cluster's domain, tenancy and exposure model without anyone
# having read it. Name what is missing and stop.
# =============================================================================
# A scaffolded file the cluster never sees.
#
# clusters/<id>/kernel/claims is synced by the gentian-claims ApplicationSet,
# straight from the deployments repository -- so a claim that exists only in
# the working copy is applied by nothing. The install still finishes: every
# step's check() passes, because none of them looks for a claim that Argo was
# supposed to bring. What fails is the first write, long afterwards and with
# nothing connecting it back to here.
#
# So this warns rather than refuses: a working copy mid-review is a legitimate
# state, and an installer that stopped on it would be wrong. Naming what will
# happen is enough, and it is what nobody was told.
# _claims_this_checkout_cannot_apply <kernel-dir> — stale claims, named.
#
# A claim names a kind, and a kind exists here only if crossplane/xrds/ or the
# operator chart's CRDs (charts/gentian-os/crds/) define it -- the director
# seeds the cluster's PlatformSecurityPolicy there. One that names anything else is a file Argo CD will sync and the API
# server will refuse -- and because the refusal happens three layers away, on
# a resource nothing else mentions, it reads as an unrelated Argo error days
# later.
#
# This exists because a leftover claims/infra-data.yaml survived the layout
# that removed the InfraData kind, and step 0 -- which commits whatever is
# dirty under the cluster's kernel directory -- committed and pushed it. The
# file was UNTRACKED, so it had never been reviewed, never been in a diff,
# and the first thing that ever touched it was an installer being helpful.
#
# Names them rather than deleting them. A file somebody put there on purpose
# is not the installer's to remove, and a kind this checkout does not define
# may be one a newer checkout does.
_claims_this_checkout_cannot_apply() {
    local kernel_dir="$1" claim kind
    local -a known=()
    while IFS= read -r kind; do
        [[ -n "${kind}" ]] && known+=("${kind}")
    done < <(grep -h '^    kind:' "${SCRIPT_DIR}"/crossplane/xrds/*.yaml \
            "${SCRIPT_DIR}"/charts/gentian-os/crds/*.yaml 2>/dev/null |
        awk '{print $2}' | sort -u)
    (( ${#known[@]} > 0 )) || return 0   # no XRDs to compare against: say nothing

    for claim in "${kernel_dir}"/claims/*.yaml; do
        [[ -f "${claim}" ]] || continue
        kind="$(awk '/^kind:/ {print $2; exit}' "${claim}" 2>/dev/null)"
        [[ -n "${kind}" ]] || continue
        local found=0 k
        for k in "${known[@]}"; do [[ "${k}" == "${kind}" ]] && found=1 && break; done
        (( found )) || printf '%s\t%s\n' "$(basename "${claim}")" "${kind}"
    done
}

# gentian_commit_cluster_deployment <kernel-dir> <cluster> — close the loop.
#
# The scaffolder used to write the files and warn that they were uncommitted,
# which left the most important step of bringing a cluster up as something the
# operator had to remember. Argo CD syncs claims/ from the REPOSITORY, so an
# uncommitted deployments-repository.yaml is a director with no push
# credential: the install finishes, every screen reads, and the first write
# answers 503. Nothing in the output said why.
#
# So this commits and pushes, signed with the break-glass key (AD-2). A human
# writing directly to the deployments repository is exactly the break-glass
# case, and giving that act its own key means `git log --show-signature`
# afterwards says which commits a person made and which the director made.
#
# A checkout that is not a repository, or has nothing to commit, is fine and
# returns 0. A commit or a push that FAILS returns 1, and step 0 stops the
# install on it: Argo CD syncs the definition from the repository, so an
# install that went on from here would build a cluster whose own claims never
# reach it -- and the one that matters most, deployments-repository.yaml, is
# the director's push credential. That failure used to be a warning that
# scrolled past, and the install that followed looked fine until its first
# write answered 503.
# _cluster_scaffold_paths <cluster> — what step 0 scaffolds, and so commits:
# the kernel directory and Tenant/platform beside it. Committing only kernel/
# left the platform tenant on the install host's disk, the tenants
# ApplicationSet generated nothing, and D-03 waited for a Tenant that could
# never arrive.
_cluster_scaffold_paths() {
    printf '%s\n' "clusters/$1/kernel" "clusters/$1/tenants/platform" "clusters/$1/catalogue"
    # And the directory of the resource plans, once step 0 scaffolded it.
    if [[ -d "${GENTIAN_DEPLOYMENTS_PATH}/clusters/$1/resource-plans" ]]; then
        printf '%s\n' "clusters/$1/resource-plans"
    fi
    # And the user tenant of a single-tenancy cluster, when its manifest is
    # there. Only then: a path that does not exist fails `git add` for all of
    # them.
    if [[ -n "$(gentian_user_tenant)" ]]; then
        printf '%s\n' "clusters/$1/tenants/${USER_TENANT_NAME}"
    fi
    # And the two values files of the stage, on the same condition.
    local _f
    for _f in "profiles/_base.yaml" "profiles/${GENTIAN_DEPLOYMENTS_STAGE:-dev}.yaml"; do
        if [[ -f "${GENTIAN_DEPLOYMENTS_PATH}/${_f}" ]]; then
            printf '%s\n' "${_f}"
        fi
    done
}

# _scaffold_stage_values <stage> — profiles/_base.yaml and profiles/<stage>.yaml,
# written when absent and never otherwise.
#
# Argo CD reads both as values files of the platform's own chart
# (kernel/bootstrap/chart/templates/gentian-os.yaml), _base first and the
# stage over it, and cannot render the chart while one is missing: the
# install then stops at D-01 with no operator. Neither has to set anything,
# so each is written as a commented template with an empty map, the way the
# cluster's own definition is: there to be edited, valid as it stands.
_scaffold_stage_values() {
    local stage="$1" dir="${GENTIAN_DEPLOYMENTS_PATH}/profiles"
    mkdir -p "${dir}"
    if [[ ! -f "${dir}/_base.yaml" ]]; then
        cat > "${dir}/_base.yaml" <<'EOF'
# profiles/_base.yaml -- values of the platform's own chart that every stage
# of this repository shares. Read before profiles/<stage>.yaml, which is read
# before clusters/<cluster>/kernel/values.yaml; the later file wins.
#
# Empty is valid: the chart's defaults then apply. Put here what is the same
# on every cluster this repository describes and belongs to this deployment
# rather than to the chart -- for example the pod-security waivers the apps
# its tenants install need. The director writes them into a cluster's claims
# (platform-security-policy.yaml) once, while the claims hold no allowlist;
# after that the claims file is the allowlist, edited under Platform security
# in the kernel Admin Console:
#
# platformSecurityPolicy:
#   allowedMacWaivers:
#     - profile: nextcloud-base-ce
#       policy: gentian-restrict-capabilities
#       scope: collabora
#
# Commit a change and run ./install.sh: step 0 signs it and the cluster
# reconciles.
{}
EOF
        info "Wrote profiles/_base.yaml (empty: the chart's defaults apply)."
    fi
    if [[ ! -f "${dir}/${stage}.yaml" ]]; then
        cat > "${dir}/${stage}.yaml" <<EOF
# profiles/${stage}.yaml -- values of the platform's own chart for every
# cluster of this repository at stage "${stage}". Read after
# profiles/_base.yaml and before clusters/<cluster>/kernel/values.yaml; the
# later file wins.
#
# Empty is valid: the chart's defaults then apply. Put here what differs
# between stages and not between clusters of one stage.
#
# Commit a change and run ./install.sh: step 0 signs it and the cluster
# reconciles.
{}
EOF
        info "Wrote profiles/${stage}.yaml (empty: the chart's defaults apply)."
    fi
}

# =============================================================================
# The user tenant of a single-tenancy cluster.
#
# A cluster has one of two tenancy modes (docs/concepts/multi-tenancy.md §3).
# multi: the platform tenant plus any number of user tenants, each created
# through the director after the install. single: the platform tenant plus
# exactly one user tenant, always named "user", which lives on the cluster's
# own addresses -- desktop.<domain>, admin.<domain>, <app>.<domain>.
#
# Only under single does the install create a tenant, and it is that one.
# Step 0 writes its manifest beside the platform tenant's and commits both,
# signed, like the rest of the cluster's definition. Nothing admits it early:
# the cluster holds every tenant but the platform's back until the platform
# admin has signed in once (the handover gate, internal/webhook), and this
# manifest carries no override. So it sits in git, refused, through the whole
# install; the handover (E-03) ends as on any cluster; and E-04 then asks
# Argo CD to try the manifest again, waits for the tenant, and hands its
# administrator account over. No credential is needed for that which the
# handover takes away: E-04 uses the kubeconfig and nothing else.
# =============================================================================

# The name is fixed: the operator, its admission webhook and the director all
# refuse any other user tenant under tenancyMode single (internal/tenancy).
USER_TENANT_NAME="user"

# gentian_tenancy_mode — this cluster's tenancy mode, single or multi.
#
# The claim's, once there is a claim: it is what the cluster is built from and
# what the operator reads, and a claim that does not name the mode means the
# default, multi -- whatever this run's environment says. A TENANCY_MODE in
# install.env that disagrees with an existing claim would otherwise have the
# install scaffold and wait for a user tenant on a cluster that is not a
# single-tenancy one. Before there is a claim, the mode is what the run was
# told (step 0's answer, or TENANCY_MODE), which is what the claim is then
# written from.
gentian_tenancy_mode() {
    local claim="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/kernel/claims/cluster.yaml"
    local mode=""
    if [[ -f "${claim}" ]]; then
        mode="$(yq_get '.spec.tenancyMode' "${claim}" 2>/dev/null || true)"
    else
        mode="${TENANCY_MODE:-}"
    fi
    if [[ "${mode}" != "single" ]]; then
        mode="multi"
    fi
    printf '%s\n' "${mode}"
}

# gentian_user_tenant — "user" when this is a single-tenancy cluster whose
# definition holds the user tenant's manifest, and nothing otherwise.
#
# Nothing under multi, where a tenant of that name is an ordinary one the
# install has no part in. Nothing when the manifest is absent, either: there
# is then no tenant for the install to wait for or hand over, and saying
# otherwise would have a step wait fifteen minutes for a tenant nobody
# declared.
gentian_user_tenant() {
    local file="${GENTIAN_DEPLOYMENTS_PATH:-}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-}/tenants/${USER_TENANT_NAME}/tenant.yaml"
    if [[ "$(gentian_tenancy_mode)" == "single" && -f "${file}" ]]; then
        printf '%s\n' "${USER_TENANT_NAME}"
    fi
    return 0
}

# scaffold_user_tenant <cluster> — write the user tenant's manifest on a
# single-tenancy cluster. Returns 0 when it wrote something.
#
# The manifest is the one the director writes for a new tenant (tenantManifest
# in internal/director/gitops/tenants.go), and nothing more: no annotation
# admits it ahead of the handover. Under multi nothing is written. Under
# single, three cases write nothing as well, and each says why:
#
#   - The tenant has a manifest already. Never rewritten: a second run finds
#     the first one's work.
#   - The cluster's definition holds another tenant for users. A
#     single-tenancy cluster carries exactly one, and the operator would
#     refuse them; which of them stays is a person's decision, not a
#     scaffold's.
#   - The tenant was in this cluster's definition before and was removed. A
#     retired tenant keeps its data unless it was purged, and an install run
#     must not quietly attach a new tenant to it.
scaffold_user_tenant() {
    local cluster="$1" name="${USER_TENANT_NAME}"
    if [[ "$(gentian_tenancy_mode)" != "single" ]]; then
        return 1
    fi
    local tenants_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/tenants"
    local dir="${tenants_dir}/${name}" rel="clusters/${cluster}/tenants/${name}/tenant.yaml"
    local f other others=""

    if [[ -f "${dir}/tenant.yaml" ]]; then
        return 1
    fi
    for f in "${tenants_dir}"/*/tenant.yaml; do
        [[ -f "${f}" ]] || continue
        other="$(basename "$(dirname "${f}")")"
        [[ "${other}" == "platform" ]] && continue
        others="${others:+${others}, }${other}"
    done
    if [[ -n "${others}" ]]; then
        warn "tenancyMode is single and the user tenant was not written: this cluster's"
        warn "  definition already holds ${others}. A single-tenancy cluster carries the"
        warn "  platform tenant and exactly one user tenant, named ${name}, and refuses"
        warn "  every other. Retire ${others} first, or set tenancyMode: multi."
        return 1
    fi
    if [[ -n "$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" log -1 --format=%H -- "${rel}" 2>/dev/null || true)" ]]; then
        warn "The user tenant was not written: clusters/${cluster}/tenants/${name}"
        warn "  was part of this cluster's definition before and was removed. A retired"
        warn "  tenant keeps its data unless it was purged, so the install does not bring"
        warn "  it back by itself. As the platform admin, once the cluster is up:"
        warn "    kubectl gentian tenants create ${name}"
        return 1
    fi

    local now
    now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
    mkdir -p "${dir}"
    cat > "${dir}/tenant.yaml" <<EOF
# Tenant ${name}: the user tenant of this single-tenancy cluster, written by
# the install.
#
# The cluster's users live here, in a realm of their own, on the cluster's
# own addresses: the desktop at desktop.<domain> (the bare domain leads there),
# the administration console at admin.<domain>, each app at <app>.<domain>.
# The platform tenant beside it holds the platform admin and takes no apps;
# its desktop is at platform.<domain>.
#
# It has no administrator account of its own. The platform admin administers
# it, signing in on its page with the button "Sign in as the administrator",
# and gives the position Tenant administrator to a person of the tenant when
# somebody else should.
#
# The cluster admits no tenant but the platform's until the platform admin
# has signed in once, and nothing here asks for an exception: this file waits
# in git, and the install brings the tenant up after the handover.
apiVersion: gentianos.io/v1alpha1
kind: Tenant
metadata:
  name: ${name}
  annotations:
    argocd.argoproj.io/sync-wave: "2"
spec:
  displayName: "User"
  # No account of its own: its administrators are the cluster's.
  admin:
    account: false
  # The cluster's administrators enter it, through the identity provider
  # "kernel" of its realm, and hold the position Tenant administrator there.
  platformAccess:
    adminsEnter: true
    setAt: "${now}"
    setAtCreation: true
  isolation:
    # A namespace and a realm of its own. The realm is what keeps this
    # tenant's people apart from the platform admin's.
    mode: namespace
    keycloakRealm: ${name}
    databasePrefix: ${name}_
    s3Prefix: ${name}-
  # Retain, so retiring the tenant does not take its data with it. Changing
  # this to Delete is a deliberate, reviewable edit.
  deletionPolicy: Retain
  # The base plan's capacity, which is what every tenant starts on.
  quotas:
    requestsCpu: "4"
    requestsMemory: 16Gi
    cpu: "16"
    memory: 32Gi
    storage: 50Gi
  # Apps are installed through the director, which appends to this list.
  apps: []
EOF
    cat > "${dir}/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- tenant.yaml
EOF
    info "Scaffolded clusters/${cluster}/tenants/${name} (the user tenant; admitted after the handover)"
    return 0
}

# print_roles_summary — who is in charge of what on this cluster, and where
# each signs in. The closing words of an install, in the terms the docs use:
# platform admin; tenant admin (multi-tenancy). On a single-tenancy cluster the
# platform admin administers the user tenant too, and is told what to do next.
print_roles_summary() {
    local domain="${KERNEL_DOMAIN:-<kernel-domain>}"
    echo -e "${GREEN}  Who is in charge of what:${NC}"
    echo -e "${GREEN}    platform admin — in charge of the platform:${NC}"
    echo -e "${GREEN}      https://platform.${domain}/     admin@${domain}${NC}"
    echo -e "${GREEN}      A new activation link: ./install.sh --activate-admin${NC}"
    if [[ "$(gentian_tenancy_mode)" == "single" ]]; then
        echo -e "${GREEN}    This is a single-tenancy cluster: the user tenant is its one tenant for${NC}"
        echo -e "${GREEN}    users, and the platform admin administers it too. No second account.${NC}"
        if [[ -z "$(gentian_user_tenant)" ]]; then
            echo -e "${YELLOW}    The user tenant is not in this cluster's definition. As the platform admin:${NC}"
            echo -e "${YELLOW}      kubectl gentian login && kubectl gentian tenants create ${USER_TENANT_NAME}${NC}"
        fi
        echo ""
        echo -e "${GREEN}  What to do next:${NC}"
        echo -e "${GREEN}    1. Open https://${domain}/ and choose \"Sign in as the administrator\".${NC}"
        echo -e "${GREEN}       That is your workspace's desktop; https://platform.${domain}/ is${NC}"
        echo -e "${GREEN}       needed only for work on the platform itself.${NC}"
        echo -e "${GREEN}    2. Invite the people who work there:${NC}"
        echo -e "${GREEN}       https://docs.gentian.org/invite-people${NC}"
        echo -e "${GREEN}    3. Install apps from the App Store on the desktop:${NC}"
        echo -e "${GREEN}       https://docs.gentian.org/install-apps${NC}"
    else
        echo -e "${GREEN}    tenant admin — in charge of one tenant and its users; one per tenant.${NC}"
        echo -e "${GREEN}    This is a multi-tenancy cluster, and the install creates no tenant for users.${NC}"
        echo -e "${GREEN}    The platform admin creates them in the admin console (Tenants), or with the CLI:${NC}"
        if ! command -v kubectl-gentian >/dev/null 2>&1; then
            echo -e "${GREEN}      make -C ${SCRIPT_DIR} install-plugin${NC}"
        fi
        echo -e "${GREEN}      kubectl gentian login${NC}"
        echo -e "${GREEN}      kubectl gentian tenants create <name>${NC}"
        echo -e "${GREEN}      kubectl gentian tenants activate-admin <name> [--recovery-email <address>]${NC}"
        echo -e "${GREEN}    A tenant's desktop is https://desktop.<name>.${domain}/, and https://${domain}/${NC}"
        echo -e "${GREEN}    asks for an e-mail address and sends each person to theirs.${NC}"
    fi
}

# _scaffold_resource_plans <cluster> -- the directory of the cluster's
# resource plans, with an empty kustomization when it has none. The
# gentian-resource-plans Application syncs this path from the first install,
# and a path that does not exist is a sync error. The plans themselves are the
# director's: it writes the deployment's usage.plans.catalogue here once,
# while the directory holds no plan, and the cluster's administrators change
# them through it from then on.
_scaffold_resource_plans() {
    local dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/$1/resource-plans"
    mkdir -p "${dir}"
    if [[ ! -f "${dir}/kustomization.yaml" ]]; then
        printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: []\n' > "${dir}/kustomization.yaml"
    fi
}

# _scaffold_default_profiles <cluster> -- the store's entries a vanilla
# installation comes with, written as materialized profiles.
#
# GENTIAN_DEFAULT_PROFILES lists them, comma separated: each the https address
# of a profile in a catalog (<catalogue>/profiles/<name>.yaml), optionally
# pinned with @sha256:<digest>. The default is the store's extra services from
# its catalogue: the Operations Console, the operations sync, the App Store
# app and the Aluvian Center. --no-extra-services leaves those out, and takes them
# away again if an earlier run placed them; --disable-api-extensions writes
# none.
#
# Each is held to a digest before a byte of it is written -- the pin, or else
# what the catalog's index lists -- and written as the director writes an
# install of the same bundle, with its origin and its bundle recorded
# (scripts/lib/catalogue.sh; AD-14).
#
# A catalog that cannot be reached is a warning and not a failed install:
# the OS needs none of these, and the Admin Console promotes what is missing.
# Everything else that keeps a profile from being placed stops step 0 -- bytes
# that do not hash to the digest above all -- because the alternative is a
# cluster that came up without saying which build it was given.
_scaffold_default_profiles() {
    local cluster="$1" dir list entry
    local -a entries=()
    dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/catalogue"
    # The directory and its kustomization exist whatever goes in them: the
    # gentian-catalogue Application syncs this path from the first install,
    # and a path that does not exist is a sync error, not an empty catalog.
    mkdir -p "${dir}"
    if [[ ! -f "${dir}/kustomization.yaml" ]]; then
        printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: []\n' > "${dir}/kustomization.yaml"
    fi
    if [[ "${GENTIAN_DISABLE_API_EXTENSIONS:-0}" == "1" ]]; then
        info "Default profiles skipped (--disable-api-extensions)."
        return 0
    fi
    if [[ "$(gentian_extra_services_enabled "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/kernel/claims/cluster.yaml")" != "true" ]]; then
        _default_extra_services_remove "${dir}"
    elif [[ "$(gentian_enterprise_services_enabled "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/kernel/claims/cluster.yaml")" != "true" ]]; then
        _default_extra_services_remove "${dir}" "${_ENTERPRISE_SERVICE_PROFILES}" --no-enterprise-services
    fi
    list="$(_default_profiles_configured "${cluster}")"
    [[ -n "${list}" ]] || return 0
    IFS=',' read -r -a entries <<< "${list}"
    for entry in ${entries[@]+"${entries[@]}"}; do
        entry="$(printf '%s' "${entry}" | sed 's/^[[:space:]]*//; s/[[:space:]]*$//')"
        [[ -n "${entry}" ]] || continue
        _default_profile_place "${cluster}" "${dir}" "${entry}" || return 1
    done
    return 0
}

gentian_commit_cluster_deployment() {
    local kernel_dir="$1" cluster="$2" dirty sign_args branch
    local -a paths
    local _p
    # Whoever calls it: a run that changes nothing does not commit.
    if gentian_read_only; then
        report_uncommitted_cluster_deployment "${kernel_dir}" "${cluster}"
        return 0
    fi
    paths=()
    while IFS= read -r _p; do paths+=("${_p}"); done < <(_cluster_scaffold_paths "${cluster}")
    command -v git >/dev/null 2>&1 || return 0
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" rev-parse --git-dir >/dev/null 2>&1 || {
        warn "${GENTIAN_DEPLOYMENTS_PATH} is not a git repository, so nothing was committed."
        warn "  Argo CD syncs claims/ from the repository; these files reach the cluster"
        warn "  only from a checkout that has a remote."
        return 0
    }

    dirty="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" status --porcelain -- \
        "${paths[@]}" 2>/dev/null || true)"
    [[ -n "${dirty}" ]] || return 0

    # Refuse to commit a claim nothing here can apply.
    #
    # Committing is the act that makes a file the cluster's problem, so this
    # is the last moment it is still only a file on somebody's disk.
    local stale
    stale="$(_claims_this_checkout_cannot_apply "${kernel_dir}")"
    if [[ -n "${stale}" ]]; then
        error "clusters/${cluster}/kernel has claims this checkout cannot apply:"
        while IFS=$'\t' read -r f k; do
            [[ -n "${f}" ]] && error "    ${f} declares kind ${k}, which neither crossplane/xrds/ nor charts/gentian-os/crds/ defines"
        done <<< "${stale}"
        error ""
        error "  Argo CD would sync them and the API server would refuse them, days"
        error "  from here and with nothing pointing back. Nothing was committed."
        error ""
        error "  Delete the file if its kind is gone, or update this checkout if it"
        error "  is a kind a newer release defines:"
        error "    rm ${kernel_dir}/claims/<file>"
        return 1
    fi

    if ! sign_args="$(gentian_git_sign_args break-glass 2>/dev/null)"; then
        gentian_ensure_signing_key break-glass >/dev/null || {
            _warn_uncommitted_cluster_deployment "${kernel_dir}" "${cluster}"
            return 0
        }
        sign_args="$(gentian_git_sign_args break-glass)"
    fi

    info "Committing clusters/${cluster} (kernel/, tenants/platform/):"
    while IFS= read -r line; do
        [[ -n "${line}" ]] && info "    ${line}"
    done <<< "${dirty}"

    local -a SIGN
    read -r -a SIGN <<< "${sign_args}"
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" add -- "${paths[@]}" || {
        _warn_uncommitted_cluster_deployment "${kernel_dir}" "${cluster}"
        return 0
    }
    if ! git -C "${GENTIAN_DEPLOYMENTS_PATH}" \
        -c "user.name=${GENTIAN_COMMITTER_NAME:-Gentian installer}" \
        -c "user.email=${GENTIAN_COMMITTER_EMAIL:-installer@${KERNEL_DOMAIN:-cluster.invalid}}" \
        "${SIGN[@]}" commit -q -m "chore(${cluster}): scaffold the kernel deployment

Written by install.sh (step 0) and signed with this cluster's
break-glass key: before the cluster exists there is no director to write it,
and AD-2 names that case.${_GENTIAN_DEFAULT_PROFILE_NOTES:+

${_GENTIAN_DEFAULT_PROFILE_NOTES}}${_GENTIAN_STORE_CATALOGUE_NOTES:+

${_GENTIAN_STORE_CATALOGUE_NOTES}}" 2>&1; then
        error "The commit failed; clusters/${cluster} is still uncommitted."
        _warn_uncommitted_cluster_deployment "${kernel_dir}" "${cluster}"
        return 1
    fi

    # Explicitly to the branch of the same name, not a bare `git push`. A
    # checkout whose local branch and upstream are named differently -- which
    # a clone of an empty repository produces -- makes a bare push refuse with
    # "the upstream branch of your current branch does not match", and that is
    # a confusing thing to hit while bringing up a cluster.
    branch="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" branch --show-current 2>/dev/null || true)"
    branch="${branch:-${GENTIAN_DEPLOYMENTS_BRANCH:-main}}"
    if ! git -C "${GENTIAN_DEPLOYMENTS_PATH}" push -q origin "HEAD:${branch}" 2>&1; then
        error "Committed, but the push failed. The cluster reads the repository, not"
        error "  this checkout, so nothing committed here reaches it until this succeeds:"
        error "    git -C ${GENTIAN_DEPLOYMENTS_PATH} push origin HEAD:${branch}"
        error "  Then run ./install.sh again."
        return 1
    fi
    success "Committed and pushed clusters/${cluster} (signed, break-glass)."
}

# gentian_sign_unsigned_head -- a break-glass commit on top of a head Argo CD
# would refuse.
#
# Argo CD verifies the newest commit of the deployments repository (AD-2,
# gpg mode head), so one unsigned commit there stops the cluster syncing all
# of it. A director that had no key yet made exactly that, and a purge does
# not touch the repository: the next install then came up blind, with every
# tenant ApplicationSet refusing the repository. When the head is not signed
# by a key this cluster trusts, an empty commit signed with the break-glass
# key puts a trusted one on top -- the case AD-2 names, recorded as such.
gentian_sign_unsigned_head() {
    local kernel_dir="$1" cluster="$2" ids head_key head_sig branch sign_args
    # It fetches, merges, commits and pushes: none of it in a read-only run.
    gentian_read_only && return 0
    [[ -f "${kernel_dir}/signing/keys.env" ]] || return 0
    command -v git >/dev/null 2>&1 || return 0
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" fetch -q origin 2>/dev/null || return 0
    branch="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" branch --show-current 2>/dev/null || true)"
    branch="${branch:-${GENTIAN_DEPLOYMENTS_BRANCH:-main}}"
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" merge -q --ff-only "origin/${branch}" 2>/dev/null || true
    ids="$(gentian_signing_keys_from_deployment "${kernel_dir}" 2>/dev/null || true)"
    sign_args="$(gentian_git_sign_args break-glass 2>/dev/null)" || return 0
    local -a SIGN
    read -r -a SIGN <<< "${sign_args}"
    head_sig="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" "${SIGN[@]}" log -1 --format='%G?' "origin/${branch}" 2>/dev/null || true)"
    head_key="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" "${SIGN[@]}" log -1 --format='%GK' "origin/${branch}" 2>/dev/null || true)"
    if [[ "${head_sig}" == "G" || "${head_sig}" == "U" ]] && [[ -n "${head_key}" ]] && grep -qi "${head_key}" <<< "${ids}"; then
        return 0
    fi
    warn "The newest commit of the deployments repository is not signed by a key"
    warn "  this cluster trusts, so Argo CD would refuse the whole repository."
    warn "  Adding an empty commit signed with the break-glass key on top."
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" \
        -c "user.name=${GENTIAN_COMMITTER_NAME:-Gentian installer}" \
        -c "user.email=${GENTIAN_COMMITTER_EMAIL:-installer@${KERNEL_DOMAIN:-cluster.invalid}}" \
        "${SIGN[@]}" commit -q --allow-empty -m "chore(${cluster}): sign the head of the deployments repository

The newest commit was not signed by a key this cluster trusts, so Argo CD
refused the repository (AD-2). This empty commit, signed with the
break-glass key, puts a trusted head on top; nothing else changes." 2>&1 || {
        error "The break-glass commit failed; Argo CD will keep refusing the repository."
        return 1
    }
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" push -q origin "HEAD:${branch}" 2>&1 || {
        error "Committed, but the push failed:  git -C ${GENTIAN_DEPLOYMENTS_PATH} push origin HEAD:${branch}"
        return 1
    }
    success "Signed the head of the deployments repository (break-glass)."
}

# report_uncommitted_cluster_deployment <kernel-dir> <cluster> — what an
# install would commit and push from the checkout, for a run that does not.
#
# The same paths and the same question gentian_commit_cluster_deployment
# asks, with --no-optional-locks: without it `git status` rewrites the index
# to refresh it, and the checkout is one of the things this run leaves alone.
report_uncommitted_cluster_deployment() {
    local kernel_dir="$1" cluster="$2" dirty line _p
    local -a paths
    paths=()
    while IFS= read -r _p; do paths+=("${_p}"); done < <(_cluster_scaffold_paths "${cluster}")
    command -v git >/dev/null 2>&1 || return 0
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" rev-parse --git-dir >/dev/null 2>&1 || return 0
    dirty="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" --no-optional-locks status --porcelain -- \
        "${paths[@]}" 2>/dev/null || true)"
    if [[ -z "${dirty}" ]]; then
        info "clusters/${cluster} has no uncommitted change; an install would commit nothing from it."
        return 0
    fi
    gentian_would "commit these changes in clusters/${cluster}, signed with the break-glass key, and push them"
    while IFS= read -r line; do
        [[ -n "${line}" ]] && info "    ${line}"
    done <<< "${dirty}"
    return 0
}

_warn_uncommitted_cluster_deployment() {
    local kernel_dir="$1" cluster="$2" dirty
    command -v git >/dev/null 2>&1 || return 0
    git -C "${GENTIAN_DEPLOYMENTS_PATH}" rev-parse --git-dir >/dev/null 2>&1 || return 0

    # Untracked or modified, under what step 0 scaffolds only: any other
    # tenant being edited in the repository is not this step's business.
    local -a paths
    local _p
    paths=()
    while IFS= read -r _p; do paths+=("${_p}"); done < <(_cluster_scaffold_paths "${cluster}")
    dirty="$(git -C "${GENTIAN_DEPLOYMENTS_PATH}" status --porcelain -- \
        "${paths[@]}" 2>/dev/null)" || return 0
    [[ -n "${dirty}" ]] || return 0

    warn "clusters/${cluster} has uncommitted changes:"
    while IFS= read -r line; do
        [[ -n "${line}" ]] && warn "    ${line}"
    done <<< "${dirty}"
    warn "  Argo CD syncs claims/ from the repository, not from this checkout,"
    warn "  so anything above reaches the cluster only once it is pushed."
    if grep -q "deployments-repository.yaml" <<< "${dirty}"; then
        warn "  deployments-repository.yaml is among them. Until it is pushed the"
        warn "  director has no push credential: every write answers 503, so no"
        warn "  tenant can be created and no user invited."
    fi
}

# cluster_deployment_missing — the files this cluster's definition still lacks.
#
# Empty output means complete. Split out of require_cluster_deployment so that
# the forward run can ASK rather than refuse: step 0 of an install is now
# "make the definition if it is not there", and that needs the question
# answered before it decides whether to interview anybody.
cluster_deployment_missing() {
    local kernel_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${GENTIAN_DEPLOYMENTS_CLUSTER_ID}/kernel"
    local f
    for f in claims/cluster.yaml claims/deployments-repository.yaml values.yaml; do
        [[ -f "${kernel_dir}/${f}" ]] || printf '%s\n' "${f}"
    done
}

require_cluster_deployment() {
    local cluster="${GENTIAN_DEPLOYMENTS_CLUSTER_ID}"
    local kernel_dir="${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/kernel"
    local missing=() f

    # cluster-settings.env is NOT required. The exposure and mail model it used
    # to carry are fields on the claim now, read by claim_setting before the
    # cluster exists, so demanding the file rejected a cluster whose
    # configuration is complete — this one, immediately after migrating it.
    # v5 has no InfraData claim (see scaffold_cluster_deployment).
    #
    # claims/deployments-repository.yaml is required on v5 and was required by
    # nothing before. Its composition emits deployments-git-credentials, which
    # is the Secret the director mounts to push -- so without it the install
    # completes, every screen reads, and the FIRST WRITE answers 503. A tenant
    # cannot be created and a user cannot be invited, which is M2 and M3, and
    # nothing in the install output says why. The claims/ directory is synced
    # from git by the gentian-claims ApplicationSet, so scaffolding the file is
    # only half of it: it has to be committed to reach the cluster.
    while IFS= read -r f; do
        [[ -n "${f}" ]] && missing+=("${f}")
    done < <(cluster_deployment_missing)

    # What the file used to guarantee, checked where it now lives. networkMode
    # decides whether the edge is a LoadBalancer, and static-ip without nodeIp
    # produces a Service whose address nothing pins — the failure the old
    # requirement existed to prevent, now stated against the claim.
    local claim="${kernel_dir}/claims/cluster.yaml"
    # The store's catalogs are asked for on every run, after the section
    # exists: the store may list one it did not list last time
    # (ensure_claim_store_catalogues, catalogue.sh).
    if gentian_read_only; then
        preview_claim_catalogue_section "${claim}"
        preview_claim_release_section "${claim}"
        preview_claim_follows_no_release_branch "${claim}"
        preview_claim_own_mail_serves_submission "${claim}"
        preview_claim_names_no_role_group "${claim}"
        preview_claim_store_catalogues "${claim}" "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/tenants"
        preview_default_profiles "${cluster}"
    else
        ensure_claim_catalogue_section "${claim}"
        ensure_claim_release_section "${claim}"
        ensure_claim_follows_no_release_branch "${claim}"
        ensure_claim_own_mail_serves_submission "${claim}"
        ensure_claim_names_no_role_group "${claim}"
        ensure_claim_store_catalogues "${claim}" "${GENTIAN_DEPLOYMENTS_PATH}/clusters/${cluster}/tenants"
    fi
    if [[ -f "${claim}" ]]; then
        local net
        net="$(yq_get '.spec.networkMode' "${claim}" 2>/dev/null || true)"
        if [[ "${net}" == "static-ip" ]] && ! yq_get '.spec.nodeIp' "${claim}" >/dev/null 2>&1; then
            error "claims/cluster.yaml sets networkMode: static-ip without nodeIp."
            error "  DNS would point at an address the load balancer does not claim."
            return 1
        fi
    fi

    if (( ${#missing[@]} == 0 )); then
        # Not a warning any more. An edit sitting in the working copy at
        # install time is an edit the cluster will not get, and the operator
        # has already said what they want by making it.
        #
        # Under --dry-run and --validate it is reported and left where it is.
        # This call is what committed and pushed a cluster's definition from a
        # dry run: the guard in prepare_run covered the step that WRITES the
        # definition and not this one, which was thought of as a check.
        if gentian_read_only; then
            report_uncommitted_cluster_deployment "${kernel_dir}" "${cluster}"
            return 0
        fi
        gentian_commit_cluster_deployment "${kernel_dir}" "${cluster}"
        return 0
    fi

    error "clusters/${cluster}/kernel is incomplete in gentian-deployments."
    error "  Missing: ${missing[*]}"
    error "  Path:    ${kernel_dir}"
    error ""
    error "  An install writes them first, asking for each setting:"
    error "    ./install.sh"
    error ""
    error "  If this cluster's configuration lives elsewhere, check"
    error "  GENTIAN_DEPLOYMENTS_CLUSTER_ID and GENTIAN_DEPLOYMENTS_PATH."
    return 1
}
