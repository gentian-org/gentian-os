#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-mail-edge-lab.sh — the mail edge in front of the real
# Postfix and Dovecot, in local containers
# =============================================================================
# What no rendered manifest can show: that a mail server behind the proxy of
# the mail DMZ still sees who the client is. If it did not, every sender on
# the internet would arrive from the proxy's own address, and the servers'
# limits, checks and logs would be about the proxy. And that no address,
# whichever one a client arrives from, lets it relay without a login.
#
# The three charts are rendered as the mail ApplicationSet has Argo CD render
# them, the upstream Postfix chart the Release installs is rendered with the
# values the Release hands it, and the containers run THOSE: the chart's
# haproxy.cfg and command, the chart's dovecot.conf, the upstream chart's
# environment and start scripts, the images each manifest names. What is
# supplied here is what the operator and cert-manager supply on a cluster --
# the maps, the passwd-files, a certificate.
#
# Two docker networks stand for the pod network and the internet. Postfix and
# Dovecot are on the first, the proxy on both, and there is a client on each:
#
#   172.31.0.50  a host on the internet            172.30.0.60  a pod
#        |                                               |
#   172.31.0.10  [ proxy ]  172.30.0.10 ---- 172.30.0.21 Postfix, .20 Dovecot
#
# Postfix's mynetworks is the pod network, as the operator derives it.
#
# Needs docker, helm and network access (images, the upstream chart, and DNS
# for the sender domains Postfix looks up). Run by CI's job Mail labs
# (make test-mail-labs), not by `make verify`.
#
# Usage:
#   scripts/tests/test-mail-edge-lab.sh          run every check, then clean up
#   scripts/tests/test-mail-edge-lab.sh --keep   leave the containers running
# =============================================================================
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

KEEP=0
[[ "${1:-}" == "--keep" ]] && KEEP=1
PODS_CIDR=172.30.0.0/24
INET_CIDR=172.31.0.0/24
EDGE_OUT=172.31.0.10   # the proxy, as the internet reaches it
EDGE_IN=172.30.0.10    # the proxy, as a pod reaches it
SVC=system-mail.svc.cluster.local
W="$(mktemp -d)"
# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

lab_down() {
    docker rm -f mlab-policy mlab-dovecot mlab-postfix mlab-edge mlab-out mlab-in >/dev/null 2>&1 || true
    docker network rm mlab-pods mlab-inet >/dev/null 2>&1 || true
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

# render [extra helm arguments for the edge...] — the charts, as deployed.
render() {
    # Mailboxes hosted here and mail handed on directly: mail.mailboxes as
    # the mail ApplicationSet resolves it for internal, mail.lastHop as the
    # claim it hands the charts says.
    local common=(--set env=dev --set kernelDomain=lab.test --set mailServiceMode=internal
                  --set mailboxes=hosted --set spec.mail.lastHop=direct
                  --set edge.namespace=system-mail-dmz --set mailNamespace=system-mail)
    mkdir -p "${W}/render"
    helm template postfix-dev kernel/services/postfix/manifests -n system-mail \
        --set servicesNamespace=system-mail "${common[@]}" \
        --set-string "versions.postfix.chart=$(bash scripts/lib/versions.sh postfix chart)" \
        --set-string "versions.postfix.repo=$(bash scripts/lib/versions.sh postfix repo)" > "${W}/render/postfix.yaml"
    helm template dovecot-dev kernel/services/dovecot/manifests -n system-mail \
        --set servicesNamespace=system-mail "${common[@]}" > "${W}/render/dovecot.yaml"
    helm template mail-edge-dev kernel/services/mail-edge/manifests -n system-mail-dmz \
        --set servicesNamespace=system-mail-dmz "${common[@]}" "$@" > "${W}/render/edge.yaml"
}

# The upstream chart at the version versions.yaml pins, with the Release's values.
render_upstream() {
    local version repo
    version="$(bash scripts/lib/versions.sh postfix chart)"
    repo="$(bash scripts/lib/versions.sh postfix repo)"
    helm pull mail --repo "${repo}" --version "${version}" --untar --untardir "${W}/chart" >/dev/null
    python3 - "${W}/render" <<'PY'
import sys, yaml
d = sys.argv[1]
for doc in yaml.safe_load_all(open(d + "/postfix.yaml")):
    if doc and doc["kind"] == "ConfigMap" and doc["metadata"]["name"] in ("postfix-base-values", "postfix-dev-values"):
        open(d + "/" + doc["metadata"]["name"] + ".yaml", "w").write(doc["data"]["values.yaml"])
PY
    helm template postfix-dev "${W}/chart/mail" -n system-mail \
        -f "${W}/render/postfix-base-values.yaml" -f "${W}/render/postfix-dev-values.yaml" > "${W}/render/upstream.yaml"
}

# The container Postfix asks about a login's sending limit, in Postfix's own
# network as in its Pod, and as its pod runs: an ordinary user, no capability,
# a read-only root filesystem. The image is built here from this checkout,
# under the name the chart gives it.
policy_up() {
    local work="${W}/work" args
    read -r -a args < "${work}/policy.args"
    docker run -d --name mlab-policy --network container:mlab-postfix \
        --user 65532:65532 --read-only --cap-drop ALL --security-opt no-new-privileges \
        --env-file "${work}/policy.env" -v "${work}/postfix/kernel-maps:/etc/mail-policy:ro" \
        "$(cat "${work}/policy.image")" "${args[@]}" >/dev/null
}

lab_up() {
    lab_down
    PODS_CIDR="${PODS_CIDR}" python3 scripts/tests/mail_edge_lab_build.py "${W}/render" "${W}/work"
    # A certificate for the names clients dial, as the cluster's wildcard is.
    mkdir -p "${W}/work/tls"
    openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=*.lab.test" \
        -addext "subjectAltName=DNS:*.lab.test,DNS:lab.test" \
        -keyout "${W}/work/tls/tls.key" -out "${W}/work/tls/tls.crt" >/dev/null 2>&1
    chmod 644 "${W}/work/tls/tls.key"
    chmod -R a+rX "${W}"
    docker network create --subnet "${PODS_CIDR}" mlab-pods >/dev/null
    docker network create --subnet "${INET_CIDR}" mlab-inet >/dev/null

    docker build -q -t "$(cat "${W}/work/policy.image")" kernel/images/mail-policy >/dev/null
    local work="${W}/work" args
    read -r -a args < "${work}/dovecot.args"
    docker run -d --name mlab-dovecot --network mlab-pods --ip 172.30.0.20 \
        --network-alias "dovecot-dev.${SVC}" --network-alias "dovecot-dev-edge.${SVC}" \
        -v "${work}/dovecot/gentian:/etc/dovecot/gentian:ro" -v "${work}/dovecot/apppw:/etc/dovecot/apppw:ro" \
        -v "${work}/dovecot/realms:/etc/dovecot/realms:ro" -v "${work}/tls:/etc/dovecot/tls:ro" \
        --tmpfs /var/mail:uid=1000,gid=1000,mode=0770 \
        --entrypoint "" "$(cat "${work}/dovecot.image")" "${args[@]}" >/dev/null

    docker run -d --name mlab-postfix --network mlab-pods --ip 172.30.0.21 \
        --network-alias "postfix-dev.${SVC}" --network-alias "postfix-dev-edge.${SVC}" \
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

    policy_up

    # The proxy as its pod runs: an ordinary user, no capability, a read-only
    # root filesystem, the chart's command and the chart's configuration.
    read -r -a args < "${work}/edge.args"
    docker create --name mlab-edge --network mlab-pods --ip "${EDGE_IN}" \
        --user 99:99 --read-only --cap-drop ALL --security-opt no-new-privileges \
        -v "${work}/edge:/etc/mail-edge:ro" \
        --entrypoint "" "$(cat "${work}/edge.image")" "${args[@]}" >/dev/null
    docker network connect --ip "${EDGE_OUT}" mlab-inet mlab-edge
    docker start mlab-edge >/dev/null

    local client="${PWD}/scripts/tests/mail_edge_lab_client.py"
    docker run -d --name mlab-out --network mlab-inet --ip 172.31.0.50 \
        -v "${client}:/client.py:ro" python:3.12-alpine sleep 3600 >/dev/null
    docker run -d --name mlab-in --network mlab-pods --ip 172.30.0.60 \
        -v "${client}:/client.py:ro" python:3.12-alpine sleep 3600 >/dev/null

    for _ in $(seq 1 90); do
        if docker exec mlab-postfix postfix status >/dev/null 2>&1; then break; fi
        sleep 1
    done
    sleep 5
    if [[ "$(docker inspect -f '{{.State.Running}}' mlab-edge)" != "true" ]]; then
        echo "the proxy did not start as an ordinary user on a read-only filesystem:"; docker logs mlab-edge 2>&1 | tail -5
        exit 1
    fi
}

out() { docker exec mlab-out python /client.py "$@" 2>&1 || true; }   # from the internet
pod() { docker exec mlab-in python /client.py "$@" 2>&1 || true; }    # from a pod
postfix_log() { docker logs mlab-postfix 2>&1; }
dovecot_log() { docker logs mlab-dovecot 2>&1; }
edge_log() { docker logs mlab-edge 2>&1; }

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

echo ""
echo "The mail edge in front of Postfix and Dovecot, as rendered"
echo ""
render
render_upstream
lab_up

echo "(a) inbound mail on the proxy's port 25"
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com ada@tenant.lab.test)"
check "STARTTLS is negotiated through the proxy, with Postfix" "${got}" '^tls: TLSv1\.[23]$'
check "mail for a hosted domain is accepted" "${got}" '^accepted: someone@gmail.com -> ada@tenant.lab.test$'
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com victim@outlook.com)"
check "the same client is refused a relay: it has not signed in" "${got}" 'Relay access denied'
sleep 3
log="$(postfix_log)"
check "Postfix logs the client's address on the edge listener" "${log}" 'postfix/edge-smtp/smtpd\[[0-9]+\]: connect from [^ ]*\[172\.31\.0\.50\]'
refuse "Postfix logs no session from the proxy's address" "${log}" 'smtpd.*(connect from|client=)[^ ]*\[172\.30\.0\.10\]'
check "the message reaches the mailbox store over LMTP" "${log}" 'postfix/lmtp.*to=<ada@tenant.lab.test>.*status=sent'

echo "(a2) a removed person's address, in a domain that accepts every other"
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com gone@tenant.lab.test)"
check "mail to it is refused at RCPT as an unknown recipient, permanently" "${got}" "^refused: \\{'gone@tenant.lab.test': \\(550, '5\\.1\\.1 <gone@tenant.lab.test>: Recipient address rejected: User unknown'\\)\\}\$"
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com Gone@Tenant.Lab.Test)"
check "in capitals too" "${got}" "^refused: .*\\(550, '5\\.1\\.1 "
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com nobody-yet@tenant.lab.test)"
check "an address nobody was removed from is accepted as before" "${got}" '^accepted: someone@gmail.com -> nobody-yet@tenant.lab.test$'
got="$(pod smtp "postfix-dev.${SVC}" 587 gone@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "the address as a sender is not what is refused" "${got}" '^accepted: gone@tenant.lab.test -> bob@tenant.lab.test$'
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test gone@tenant.lab.test smtp-tenant smtp-secret)"
check "a pod with a credential is refused the same way" "${got}" "^refused: .*\\(550, '5\\.1\\.1 <gone@tenant.lab.test>: Recipient address rejected: User unknown'"
sleep 3
log="$(postfix_log)"
check "Postfix logs the refusal" "${log}" 'NOQUEUE: reject: RCPT from [^ ]*\[172\.31\.0\.50\]: 550 5\.1\.1 <gone@tenant.lab.test>'
refuse "nothing addressed to it reaches the mailbox store" "${log}" 'to=<gone@tenant.lab.test>.*status=sent'

echo "(b) submission on the proxy's port 587"
got="$(out smtp "${EDGE_OUT}" 2587 ada@tenant.lab.test victim@outlook.com smtp-tenant smtp-secret)"
check "an authenticated client may relay" "${got}" '^accepted: ada@tenant.lab.test -> victim@outlook.com$'
check "it authenticated inside TLS" "${got}" '^auth: ok as smtp-tenant$'
got="$(out smtp "${EDGE_OUT}" 2587 ada@tenant.lab.test victim@outlook.com smtp-tenant wrong-password)"
check "a wrong password is refused" "${got}" 'SMTPAuthenticationError'
sleep 2
check "Postfix logs the client's address with the login" "$(postfix_log)" 'postfix/edge-submission/smtpd.*client=[^ ]*\[172\.31\.0\.50\], sasl_method=PLAIN, sasl_username=smtp-tenant'
check "and with the failed one" "$(postfix_log)" 'edge-submission/smtpd.*\[172\.31\.0\.50\]: SASL (PLAIN|LOGIN) authentication failed'

echo "(b2) a signed-in client sends only as an address its login owns"
sub() { pod smtp "postfix-dev.${SVC}" 587 "$@"; }
got="$(sub ada@tenant.lab.test bob@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "a person sends as their own address" "${got}" '^accepted: ada@tenant.lab.test -> bob@tenant.lab.test$'
got="$(sub Ada@Tenant.Lab.Test bob@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "in capitals too" "${got}" '^accepted: Ada@Tenant.Lab.Test -> '
got="$(sub bob@tenant.lab.test carol@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "a person cannot send as a colleague: refused while submitting, permanently" "${got}" "^refused: \\{'carol@tenant.lab.test': \\(553, '5\\.7\\.1 <bob@tenant\\.lab\\.test>: Sender address rejected: not owned by user ada@tenant\\.lab\\.test'\\)\\}\$"
got="$(sub someone@gmail.com bob@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "nor as an address of a domain the cluster does not host" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <someone@gmail\\.com>: Sender address rejected: not owned by user"
got="$(sub docmost@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "the tenant's apps send as any address of the tenant's domain" "${got}" '^accepted: docmost@tenant.lab.test -> '
got="$(sub docmost@lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "but not as one of another domain" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <docmost@lab\\.test>: Sender address rejected: not owned by user smtp-tenant'"
got="$(sub noreply@lab.test bob@tenant.lab.test noreply@tenant.lab.test realm-secret)"
check "a tenant realm sends as the kernel domain's noreply@" "${got}" '^accepted: noreply@lab.test -> '
got="$(sub admin@lab.test bob@tenant.lab.test noreply@tenant.lab.test realm-secret)"
check "and as nothing else of it" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <admin@lab\\.test>: Sender address rejected: not owned by user noreply@tenant\\.lab\\.test'"
got="$(sub '' bob@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "a bounce (empty sender) is not a sender anybody owns, and passes" "${got}" '^accepted:  -> bob@tenant.lab.test$'
got="$(pod smtp "postfix-dev.${SVC}" 25 bob@tenant.lab.test carol@tenant.lab.test)"
check "a pod that does not sign in is not asked: mail to a hosted domain is accepted as before" "${got}" '^accepted: bob@tenant.lab.test -> carol@tenant.lab.test$'
sleep 2
check "Postfix logs the refusal with the login" "$(postfix_log)" 'NOQUEUE: reject: RCPT from [^ ]*\[172\.30\.0\.60\]: 553 5\.7\.1 <bob@tenant\.lab\.test>: Sender address rejected: not owned by user ada@tenant\.lab\.test'

echo "(b3) the cluster's domain for the tenant's people (mainAddress.mailTenant)"
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com bob@lab.test)"
check "mail to a person at the cluster's domain is accepted" "${got}" '^accepted: someone@gmail.com -> bob@lab.test$'
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com admin@lab.test)"
check "and so is mail to the kernel realm's own address" "${got}" '^accepted: someone@gmail.com -> admin@lab.test$'
got="$(sub ada@lab.test bob@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "the person sends from it" "${got}" '^accepted: ada@lab.test -> '
got="$(sub bob@lab.test carol@tenant.lab.test ada@tenant.lab.test imap-secret)"
check "and not from a colleague's address there" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <bob@lab\\.test>: Sender address rejected: not owned by user ada@tenant\\.lab\\.test'"
sleep 3
log="$(postfix_log)"
check "it is delivered to the mailbox the person has" "${log}" 'postfix/lmtp.*to=<bob@tenant\.lab\.test>, orig_to=<bob@lab\.test>.*status=sent'
check "the kernel realm's address keeps its own mailbox" "${log}" 'postfix/lmtp.*to=<admin@lab\.test>.*status=sent'

echo "(b4) a changed map is used without a restart"
# As kubelet swaps a ConfigMap mount: the new files in a new directory, then
# the ..data link moved to it in one rename. The change gives the tenant
# realm's login the kernel domain's admin@ as well.
maps="${W}/work/postfix/kernel-maps"
mkdir "${maps}/..v2"
cp "${maps}"/..v1/* "${maps}/..v2/"
{ printf '/^admin@lab\\.test$/ admin@lab.test,noreply@tenant.lab.test\n'; cat "${maps}/..v1/sender_login"; } > "${maps}/..v2/sender_login"
chmod -R a+rX "${maps}/..v2"
ln -s ..v2 "${maps}/..data.new" && mv -T "${maps}/..data.new" "${maps}/..data"
sleep 20   # the watcher looks every 15 seconds
check "Postfix is reloaded once the link has moved" "$(postfix_log)" 'kernel maps changed \(\.\.v2\): postfix reloaded'
got="$(sub admin@lab.test bob@tenant.lab.test noreply@tenant.lab.test realm-secret)"
check "and the next submission is judged by the new map: refused in (b2), accepted now" "${got}" '^accepted: admin@lab.test -> '
got="$(sub carol@lab.test bob@tenant.lab.test noreply@tenant.lab.test realm-secret)"
check "an address the change did not give it is still refused" "${got}" "^refused: .*\\(553, '5\\.7\\.1 <carol@lab\\.test>: Sender address rejected"

echo "(c) IMAPS on the proxy's port 993"
got="$(out imaps "${EDGE_OUT}" 2993 ada@tenant.lab.test imap-secret)"
check "an app password logs in, TLS ending at Dovecot" "${got}" '^login: OK$'
check "and finds the message delivered in (a)" "${got}" '^message from: someone@gmail\.com$'
got="$(out imaps "${EDGE_OUT}" 2993 ada@tenant.lab.test nope)"
check "a wrong password is refused" "${got}" 'AUTHENTICATIONFAILED'
sleep 3
check "Dovecot logs the client's address with the login" "$(dovecot_log)" 'imap-login: Info: Logged in: user=<ada@tenant.lab.test>.*rip=172\.31\.0\.50,'
check "and counts the failed one against it" "$(dovecot_log)" 'auth failed.*rip=172\.31\.0\.50,'

echo "(d) the PROXY-protocol ports, reached without a PROXY header"
got="$(pod raw "postfix-dev-edge.${SVC}" 10025)"
refuse "Postfix's inbound edge port gives no SMTP greeting" "${got}" "b'220"
got="$(pod raw "postfix-dev-edge.${SVC}" 10587 'EHLO pod\r\n')"
refuse "Postfix's submission edge port gives none either, spoken to or not" "${got}" "b'2[25]0"
got="$(pod rawtls "dovecot-dev-edge.${SVC}" 10993)"
refuse "Dovecot's edge port completes no TLS handshake" "${got}" '^tls up'
sleep 6
check "Postfix says why" "$(postfix_log)" 'edge-(smtp|submission)/smtpd.*haproxy read: (timeout error|short protocol header)'
check "Dovecot says why" "$(dovecot_log)" 'haproxy: Client disconnected: Failed to read valid HAproxy data'

echo "(e) the listeners of the cluster's own pods, with no PROXY header"
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "a pod submits on 587 with its credential, as before" "${got}" '^accepted: ada@tenant.lab.test -> bob@tenant.lab.test$'
got="$(pod imaps "dovecot-dev.${SVC}" 993 ada@tenant.lab.test imap-secret)"
check "a pod reads mail on 993, as before" "${got}" '^login: OK$'
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test victim@outlook.com)"
check "a pod that does not sign in is refused a relay: its address is no login" "${got}" 'Relay access denied'
got="$(pod smtp "${EDGE_IN}" 2587 ada@tenant.lab.test victim@outlook.com)"
check "and through the proxy, where a pod that dialed the public name arrives" "${got}" 'Relay access denied'
sleep 2
check "Postfix sees the pod's own address there" "$(postfix_log)" 'postfix/smtpd.*client=[^ ]*\[172\.30\.0\.60\], sasl_method=PLAIN'

echo "(e2) the sending limit per login"
news() { pod smtp "postfix-dev.${SVC}" 587 news@tenant.lab.test "$1" news@tenant.lab.test news-secret; }
for n in 1 2 3; do got="$(news "reader${n}@tenant.lab.test")"; done
check "a login sends up to its limit of recipients in the hour" "${got}" '^accepted: news@tenant.lab.test -> reader3@tenant.lab.test$'
got="$(news reader4@tenant.lab.test)"
check "the next message is deferred at DATA, with the reason" "${got}" '^refused at DATA: 450 4\.7\.1 .*The sending limit of this login is reached'
got="$(out smtp "${EDGE_OUT}" 2587 news@tenant.lab.test reader5@tenant.lab.test news@tenant.lab.test news-secret)"
check "from another address too: the count is the login's, not the client's" "${got}" '^refused at DATA: 450 4\.7\.1 '
check "the refusal is logged with the login and its counts" "$(docker logs mlab-policy 2>&1)" 'refused: login=news@tenant.lab.test recipients=1 sent_hour=3 sent_day=3 limit_hour=3 limit_day=5'
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "another login is not held to it" "${got}" '^accepted: ada@tenant.lab.test -> bob@tenant.lab.test$'
got="$(out smtp "${EDGE_OUT}" 2525 someone@gmail.com ada@tenant.lab.test)"
check "nor is mail from outside, which signs in as nobody" "${got}" '^accepted: someone@gmail.com -> ada@tenant.lab.test$'
docker stop mlab-policy >/dev/null
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "while the policy container does not answer, a message is deferred, not let through" "${got}" '^refused at DATA: 451 4\.3\.5 '
docker start mlab-policy >/dev/null; sleep 2
got="$(pod smtp "postfix-dev.${SVC}" 587 ada@tenant.lab.test bob@tenant.lab.test smtp-tenant smtp-secret)"
check "and accepted again once it does" "${got}" '^accepted: ada@tenant.lab.test -> bob@tenant.lab.test$'

echo "(f) the limits per client address"
sleep 45   # let the connections of (a) to (e) leave the one-minute window
got="$(out flood "${EDGE_OUT}" 2525 30)"
check "of 30 connections held at once from one address, 20 are served and 10 closed by the proxy" "${got}" '20 got a 220 banner, 0 were refused by the server with an SMTP answer, 10 were closed by the proxy'
got="$(out burst "${EDGE_OUT}" 2525 80)"
check "past 60 connections in a minute the proxy closes the rest" "${got}" ' [1-9][0-9]* were closed by the proxy without a byte'
check "before that, Postfix's own limit answers in SMTP -- counted against the client's address" "${got}" ' [1-9][0-9]* were refused by the server with an SMTP answer'
sleep 2
check "the proxy logs each refusal, with the client's address and no server" "$(edge_log)" '^172\.31\.0\.50:[0-9]+ .* smtp smtp/<NOSRV> .* PR '
check "Postfix logs its own against the client's address" "$(postfix_log)" 'Connection rate limit exceeded: [0-9]+ from [^ ]*\[172\.31\.0\.50\]'

echo "(g) behind a load balancer that names the client itself (loadBalancer.proxyProtocol)"
render --set loadBalancer.proxyProtocol.enabled=true --set "loadBalancer.proxyProtocol.from={172.31.0.50}"
python3 - "${W}" <<'PY'
import sys, yaml
w = sys.argv[1]
for doc in yaml.safe_load_all(open(w + "/render/edge.yaml")):
    if doc and doc["kind"] == "ConfigMap":
        open(w + "/work/edge/haproxy.cfg", "w").write(doc["data"]["haproxy.cfg"])
PY
docker restart mlab-edge >/dev/null
sleep 65   # a fresh proxy and a fresh minute for Postfix's counters
header='PROXY TCP4 203.0.113.9 172.31.0.10 40000 25\r\n'
got="$(out raw "${EDGE_OUT}" 2525 "${header}")"
check "the load balancer's address, with a PROXY header, is served" "${got}" "b'220 "
got="$(out raw "${EDGE_OUT}" 2525)"
refuse "the load balancer's address without one is not" "${got}" "b'220 "
sleep 3
log="$(postfix_log)"
check "Postfix logs the address the load balancer named" "${log}" 'edge-smtp/smtpd\[[0-9]+\]: connect from [^ ]*\[203\.0\.113\.9\]'
# The same header from a pod, which is not the load balancer.
pod raw "${EDGE_IN}" 2525 "${header}" >/dev/null
sleep 6
named="$(postfix_log | grep -Ec 'edge-smtp/smtpd\[[0-9]+\]: connect from [^ ]*\[203\.0\.113\.9\]' || true)"
check "a header from anybody else is not believed: no second connection is logged from the address it names" "named=${named}" '^named=1$'

echo "(h) as the platform's entry switches it: every connection carries a header (no from)"
render --set loadBalancer.proxyProtocol.enabled=true
python3 - "${W}" <<'PY'
import sys, yaml
w = sys.argv[1]
for doc in yaml.safe_load_all(open(w + "/render/edge.yaml")):
    if doc and doc["kind"] == "ConfigMap":
        open(w + "/work/edge/haproxy.cfg", "w").write(doc["data"]["haproxy.cfg"])
    if doc and doc["kind"] == "Service" and doc["spec"].get("type") == "LoadBalancer":
        open(w + "/render/edge-lb-annotations", "w").write("\n".join(sorted(doc["metadata"]["annotations"])))
PY
check "the load balancer is asked for the header by the same switch" "$(cat "${W}/render/edge-lb-annotations")" '^loadbalancer\.openstack\.org/proxy-protocol$'
docker restart mlab-edge >/dev/null
sleep 65   # a fresh proxy and a fresh minute for Postfix's counters
header='PROXY TCP4 203.0.113.77 172.31.0.10 40000 25\r\n'
got="$(out raw "${EDGE_OUT}" 2525 "${header}")"
check "a connection with a PROXY header is served" "${got}" "b'220 "
got="$(out raw "${EDGE_OUT}" 2525)"
refuse "a connection without one is not" "${got}" "b'220 "
sleep 3
check "Postfix logs the address the header named" "$(postfix_log)" 'edge-smtp/smtpd\[[0-9]+\]: connect from [^ ]*\[203\.0\.113\.77\]'

finish
