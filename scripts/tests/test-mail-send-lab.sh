#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-mail-send-lab.sh — the Postfix of a cluster that hosts no
# mailboxes, with its login check, in front of a provider, in local containers
# =============================================================================
# Every cluster runs Postfix; where no mailboxes are hosted there is no
# Dovecot, and the logins of apps and realms are checked by Dovecot's
# authentication service alone, in a container of Postfix's pod. Postfix holds
# the provider's login, and nobody else does. This shows, against the real
# image and the chart's own configuration:
#
#   - a workspace's login submits, and the provider sees Postfix's login;
#   - the provider's login is not a login Postfix accepts;
#   - a refused recipient comes back as a bounce, which is counted on :9154,
#     and a deferred one shows in the queue metrics.
#
# The Postfix chart is rendered as the mail ApplicationSet has Argo CD render
# it for mailboxes none and last hop provider, the upstream chart with the
# values the Release hands it, and the containers run THOSE. The provider is a
# small SMTP server (mail_send_lab_provider.py) that demands STARTTLS and a
# login.
#
#   172.32.0.60 an app ---> 172.32.0.21 Postfix + login check ---> 172.32.0.30 provider
#
# Needs docker, helm, openssl and network access (images, the upstream chart,
# the provider's Python package, and DNS for the recipient domains Postfix
# looks up). Run by CI's job Mail labs (make test-mail-labs), not by
# `make verify`.
#
# Usage:
#   scripts/tests/test-mail-send-lab.sh          run every check, then clean up
#   scripts/tests/test-mail-send-lab.sh --keep   leave the containers running
# =============================================================================
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

KEEP=0
[[ "${1:-}" == "--keep" ]] && KEEP=1
NET_CIDR=172.32.0.0/24
POSTFIX=172.32.0.21
W="$(mktemp -d)"
# Made up for this run and gone with it.
RELAY_PW="$(openssl rand -hex 16)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

lab_down() {
    docker rm -f slab-policy slab-login-check slab-postfix slab-provider slab-app >/dev/null 2>&1 || true
    docker network rm slab >/dev/null 2>&1 || true
}

# shellcheck disable=SC2317,SC2329 # called by the EXIT trap
cleanup() {
    if [[ ${KEEP} -eq 0 ]]; then
        lab_down
        rm -rf "${W}"
    else
        echo "left running; files in ${W}"
    fi
}
trap cleanup EXIT

# The chart as deployed on a cluster that hosts no mailboxes and hands its
# mail to a provider, and the upstream chart with the Release's values,
# the provider's address and login among them.
render() {
    local version repo
    version="$(bash scripts/lib/versions.sh postfix chart)"
    repo="$(bash scripts/lib/versions.sh postfix repo)"
    mkdir -p "${W}/render"
    helm template postfix-dev kernel/services/postfix/manifests -n system-mail \
        --set servicesNamespace=system-mail --set env=dev --set kernelDomain=lab.test \
        --set mailServiceMode=relay --set mailboxes=none \
        --set spec.mail.host=provider.lab.test --set spec.mail.port=587 \
        --set-string "versions.postfix.chart=${version}" --set-string "versions.postfix.repo=${repo}" \
        > "${W}/render/postfix.yaml"
    helm pull mail --repo "${repo}" --version "${version}" --untar --untardir "${W}/chart" >/dev/null
    python3 - "${W}/render" "${RELAY_PW}" <<'PY'
import sys, yaml
d, pw = sys.argv[1], sys.argv[2]
for doc in yaml.safe_load_all(open(d + "/postfix.yaml")):
    if not doc:
        continue
    if doc["kind"] == "ConfigMap" and doc["metadata"]["name"] in ("postfix-base-values", "postfix-dev-values"):
        open(d + "/" + doc["metadata"]["name"] + ".yaml", "w").write(doc["data"]["values.yaml"])
    if doc["kind"] == "ExternalSecret" and doc["metadata"]["name"] == "postfix-sensitive-values":
        # What ESO renders from the vault's gentian-os/kernel/mail/postfix.
        tpl = doc["spec"]["target"]["template"]["data"]["sensitive-values.yaml"]
        tpl = tpl.replace('{{ index . "relay_username" | default "" | quote }}', '"relay-user"')
        tpl = tpl.replace('{{ index . "relay_password" | default "" | quote }}', '"%s"' % pw)
        assert "{{" not in tpl, tpl
        open(d + "/postfix-sensitive-values.yaml", "w").write(tpl)
PY
    helm template postfix-dev "${W}/chart/mail" -n system-mail \
        -f "${W}/render/postfix-base-values.yaml" -f "${W}/render/postfix-dev-values.yaml" \
        -f "${W}/render/postfix-sensitive-values.yaml" > "${W}/render/upstream.yaml"
}

lab_up() {
    lab_down
    python3 scripts/tests/mail_send_lab_build.py "${W}/render" "${W}/work"
    mkdir -p "${W}/work/tls"
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=*.lab.test" \
        -addext "subjectAltName=DNS:*.lab.test,DNS:lab.test" \
        -keyout "${W}/work/tls/tls.key" -out "${W}/work/tls/tls.crt" >/dev/null 2>&1
    chmod 644 "${W}/work/tls/tls.key"
    chmod -R a+rX "${W}"
    docker network create --subnet "${NET_CIDR}" slab >/dev/null

    local work="${W}/work" args
    docker run -d --name slab-provider --network slab --ip 172.32.0.30 --network-alias provider.lab.test \
        -v "${PWD}/scripts/tests/mail_send_lab_provider.py:/provider.py:ro" -v "${work}/tls:/tls:ro" \
        --entrypoint sh python:3.12-alpine -c \
        "pip install -q --root-user-action=ignore aiosmtpd==1.4.6 && exec python -u /provider.py relay-user ${RELAY_PW} /tls/tls.crt /tls/tls.key" >/dev/null

    docker run -d --name slab-postfix --network slab --ip "${POSTFIX}" \
        --env-file "${work}/postfix.env" \
        -v "${work}/tls:/var/run/certs:ro" \
        -v "${work}/postfix/init/_enable_tls.sh:/docker-init.d/_enable_tls.sh:ro" \
        -v "${work}/postfix/init/gentian-edge-listeners.sh:/docker-init.d/gentian-edge-listeners.sh:ro" \
        -v "${work}/postfix/init/gentian-maps-reload.sh:/docker-init.d/gentian-maps-reload.sh:ro" \
        -v "${work}/postfix/init/gentian-observe.sh:/docker-init.d/gentian-observe.sh:ro" \
        -v "${work}/postfix/maps-reload.sh:/usr/local/sbin/gentian-maps-reload:ro" \
        -v "${work}/postfix/observe:/etc/gentian-observe:ro" \
        -v "${work}/postfix/gentian:/etc/postfix/gentian:ro" -v "${work}/postfix/kernel-maps:/etc/postfix/kernel-maps:ro" \
        -v "${work}/postfix/tenant-keys:/etc/opendkim/tenant-keys:ro" --tmpfs /etc/opendkim/keys \
        "$(cat "${work}/postfix.image")" >/dev/null

    # The login check and the sending limit, in Postfix's network as in its
    # pod, and as they run there: an ordinary user that cannot gain a
    # capability, a read-only root filesystem, and the capabilities the
    # chart states.
    read -r -a args < "${work}/login-check.args"
    read -r -a caps < "${work}/login-check.caps" || true
    docker run -d --name slab-login-check --network container:slab-postfix \
        --user 1000:1000 --read-only "${caps[@]}" --security-opt no-new-privileges \
        -v "${work}/login-check/config:/etc/dovecot/gentian:ro" -v "${work}/login-check/apppw:/etc/dovecot/apppw:ro" \
        --tmpfs /run/gentian-login-check:uid=1000,gid=1000,mode=0700 --tmpfs /tmp:uid=1000,gid=1000,mode=0700 \
        --entrypoint "" "$(cat "${work}/login-check.image")" "${args[@]}" >/dev/null
    docker build -q -t "$(cat "${work}/policy.image")" kernel/images/mail-policy >/dev/null
    read -r -a args < "${work}/policy.args"
    docker run -d --name slab-policy --network container:slab-postfix \
        --user 65532:65532 --read-only --cap-drop ALL --security-opt no-new-privileges \
        --env-file "${work}/policy.env" -v "${work}/postfix/kernel-maps:/etc/mail-policy:ro" \
        "$(cat "${work}/policy.image")" "${args[@]}" >/dev/null

    docker run -d --name slab-app --network slab --ip 172.32.0.60 \
        -v "${PWD}/scripts/tests/mail_edge_lab_client.py:/client.py:ro" python:3.12-alpine sleep 3600 >/dev/null

    for _ in $(seq 1 90); do
        if docker exec slab-postfix postfix status >/dev/null 2>&1 \
            && docker logs slab-provider 2>&1 | grep -q 'provider: listening'; then break; fi
        sleep 1
    done
    sleep 5
    if [[ "$(docker inspect -f '{{.State.Running}}' slab-login-check)" != "true" ]]; then
        echo "the login check did not start as an ordinary user on a read-only filesystem:"; docker logs slab-login-check 2>&1 | tail -5
        exit 1
    fi
}

app() { docker exec slab-app python /client.py "$@" 2>&1 || true; }
submit() { app smtp "${POSTFIX}" 587 "$@"; }
metrics() {
    docker exec slab-app python -c 'import urllib.request,sys; print(urllib.request.urlopen(sys.argv[1], timeout=10).read().decode())' \
        "http://${POSTFIX}:9154/metrics" 2>&1 || true
}
postfix_log() { docker logs slab-postfix 2>&1; }
# shellcheck disable=SC2329 # called through wait_for
provider_log() { docker logs slab-provider 2>&1; }

# check <what> <text> <pattern> — the text has a line matching the pattern.
check() {
    local what="$1" text="$2" pattern="$3"
    if grep -Eq -- "${pattern}" <<<"${text}"; then
        ok "${what}"
    else
        bad "${what}"
        printf '        wanted: %s\n' "${pattern}"
        printf '%s\n' "${text}" | tail -6 | sed 's/^/        | /'
    fi
}

# refuse <what> <text> <pattern> — no line of the text matches the pattern.
refuse() {
    local what="$1" text="$2" pattern="$3"
    if grep -Eq -- "${pattern}" <<<"${text}"; then
        bad "${what}"
        grep -E -- "${pattern}" <<<"${text}" | sed 's/^/        | /' | tail -4
    else
        ok "${what}"
    fi
}

# wait_for <seconds> <command...> — until the command's output matches the
# last argument, or the time is up; prints the last output.
wait_for() {
    local n="$1" pattern="${*: -1}" got=""
    shift
    set -- "${@:1:$#-1}"
    for _ in $(seq 1 "${n}"); do
        got="$("$@")"
        grep -Eq -- "${pattern}" <<<"${got}" && break
        sleep 1
    done
    printf '%s\n' "${got}"
}

echo ""
echo "A cluster with no mailboxes: Postfix and its login check, in front of a provider"
echo ""
render
lab_up

echo "(a) the rendered chart"
refuse "no virtual mailbox domain: Postfix delivers nothing itself" "$(cat "${W}/render/postfix-base-values.yaml")" '^\s*virtual_mailbox_(domains|maps):'
check "Postfix asks the login check in its own pod" "$(cat "${W}/render/postfix-base-values.yaml")" 'smtpd_sasl_path: "inet:127\.0\.0\.1:12345"'
check "and hands mail to the provider" "$(cat "${W}/work/postfix.env")" '^RELAYHOST=\[provider\.lab\.test\]:587$'
refuse "an upgrade that changes nothing does not restart Postfix" "$(cat "${W}/render/upstream.yaml")" 'date/deploy-date:'
check "a change of the values still does" "$(cat "${W}/render/upstream.yaml")" 'checksum/configmap:'

echo "(b) a workspace's login submits; the provider sees Postfix's"
got="$(submit app@tenant.lab.test someone@outlook.com smtp-tenant smtp-secret)"
check "the tenant's apps sign in with their own login" "${got}" '^auth: ok as smtp-tenant$'
check "and the message is accepted" "${got}" '^accepted: app@tenant.lab.test -> someone@outlook.com$'
got="$(submit noreply@lab.test someone@outlook.com noreply@tenant.lab.test realm-secret)"
check "a realm signs in with its own login" "${got}" '^accepted: noreply@lab.test -> someone@outlook.com$'
log="$(wait_for 30 provider_log 'delivered: .*from=<noreply@lab\.test>')"
check "the provider receives the app's message, sent under Postfix's login" "${log}" '^delivered: login=relay-user from=<app@tenant\.lab\.test> to=someone@outlook\.com$'
check "and the realm's" "${log}" '^delivered: login=relay-user from=<noreply@lab\.test> to=someone@outlook\.com$'
refuse "the provider sees no other login" "${log}" '^auth: .* (smtp-tenant|noreply@tenant\.lab\.test) '
check "Postfix logs it as sent through the provider" "$(postfix_log)" 'postfix/smtp\[[0-9]+\]: .*to=<someone@outlook\.com>, relay=provider\.lab\.test\[172\.32\.0\.30\]:587.*status=sent'

echo "(c) what is refused"
got="$(submit app@tenant.lab.test someone@outlook.com smtp-tenant wrong-password)"
check "a wrong password" "${got}" 'SMTPAuthenticationError'
got="$(submit app@tenant.lab.test someone@outlook.com relay-user "${RELAY_PW}")"
check "the provider's login: it is Postfix's, not a login of Postfix" "${got}" 'SMTPAuthenticationError'
# A sender in a domain the cluster's DNS knows: one it does not know is
# refused before the relay is asked about.
got="$(submit someone@gmail.com someone@outlook.com)"
check "a client that does not sign in may not relay" "${got}" 'Relay access denied'
got="$(submit noreply@lab.test someone@outlook.com smtp-tenant smtp-secret)"
check "a login sends only as an address it owns" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <noreply@lab\\.test>: Sender address rejected: not owned by user smtp-tenant'"

echo "(d) the queue and the bounces, on :9154"
m="$(metrics)"
check "postqueue answers" "${m}" '^postfix_queue_up 1$'
check "no bounce yet" "${m}" '^postfix_bounces_total 0$'
got="$(submit app@tenant.lab.test bounce-me@outlook.com smtp-tenant smtp-secret)"
check "a message the provider will refuse is accepted from the app" "${got}" '^accepted: app@tenant.lab.test -> bounce-me@outlook.com$'
m="$(wait_for 60 metrics '^postfix_bounces_total 1$')"
check "the provider's 550 is counted as one bounce" "${m}" '^postfix_bounces_total 1$'
check "Postfix logs the bounce" "$(postfix_log)" 'to=<bounce-me@outlook\.com>.*status=bounced'
log="$(wait_for 30 provider_log 'from=<> to=app@tenant\.lab\.test')"
check "the sender gets the bounce, through the provider" "${log}" '^delivered: login=relay-user from=<> to=app@tenant\.lab\.test$'
refuse "the copy that is counted does not leave the cluster" "${log}" 'gentian-bounces\.invalid'
got="$(submit app@tenant.lab.test defer-me@outlook.com smtp-tenant smtp-secret)"
check "a message the provider defers is accepted from the app" "${got}" '^accepted: app@tenant.lab.test -> defer-me@outlook.com$'
m="$(wait_for 60 metrics '^postfix_queue_messages\{queue="deferred"\} 1$')"
check "and waits in the deferred queue" "${m}" '^postfix_queue_messages\{queue="deferred"\} 1$'
check "with its age" "${m}" '^postfix_queue_oldest_seconds\{queue="deferred"\} [0-9]+$'
check "the bounce counter is unchanged by it" "${m}" '^postfix_bounces_total 1$'

finish
