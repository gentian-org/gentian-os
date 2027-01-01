#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-mail-listeners.sh
# =============================================================================
# Which ports the mail edge's load balancer serves, rendered with helm and no
# cluster: the mail ApplicationSet as the wrapper writes it, then the edge's
# chart with the parameters Argo CD passes it (scripts/tests/mail_listeners.py).
# =============================================================================
# Every check is a string handed to eval, so what it names is expanded there.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

echo ""
echo "mail edge: the ports its load balancer serves"
echo ""

ports() { python3 scripts/tests/mail_listeners.py ports --set mailServiceMode=internal "$@" 2>&1; }

out="$(ports --set mailServiceMode=internal)"
check "a claim that names no listeners: 25, 587 and 993, as before the setting" '[[ "${out}" == "25 587 993" ]]' "${out}"

out="$(ports --set-string mailSubmission= --set-string mailImaps=)"
check "the installer passes empty for a claim that names neither: 25, 587 and 993" '[[ "${out}" == "25 587 993" ]]' "${out}"

out="$(ports --set-string mailSubmission=false --set-string mailImaps=false)"
check "both false: 25 only" '[[ "${out}" == "25" ]]' "${out}"

out="$(ports --set mailSubmission=false --set mailImaps=false)"
check "a boolean false is false, not empty: 25 only" '[[ "${out}" == "25" ]]' "${out}"

out="$(ports --set-string mailSubmission=true --set-string mailImaps=false)"
check "a claim the installer writes (submission, no imaps): 25 and 587" '[[ "${out}" == "25 587" ]]' "${out}"

out="$(ports --set-string mailSubmission=false --set-string mailImaps=true)"
check "imaps approved, submission not: 25 and 993" '[[ "${out}" == "25 993" ]]' "${out}"

out="$(ports --set-string mailSubmission=yes)"
check "a value other than true or false is refused" 'grep -q "mailSubmission must be true or false" <<<"${out}"' "${out}"

# The bootstrap chart hands the claim's value on as the installer passes it,
# --set-string; empty stays empty.
boot() {
    helm template boot kernel/bootstrap/chart -f kernel/platforms.yaml \
        --set-string appsets.enabled=true --set-string operator.enabled=false \
        --set-string headlamp.oidc.enabled=false --set-string spec.kernelDomain=k.example \
        --set-string cluster=c "$@" 2> >(grep -v 'found symbolic link in path')
}
out="$(boot --set-string spec.mail.listeners.submission=false --set-string spec.mail.listeners.imaps=true)"
check "the bootstrap chart hands the claim's values to the wrapper" \
    'grep -q "mailSubmission: \"false\"" <<<"${out}" && grep -q "mailImaps: \"true\"" <<<"${out}"' "${out}"
out="$(boot)"
check "the bootstrap chart hands on empty when the installer passes nothing" \
    'grep -q "mailSubmission: \"\"" <<<"${out}" && grep -q "mailImaps: \"\"" <<<"${out}"' "${out}"

# The PROXY protocol, switched by the platform's entry in kernel/platforms.yaml:
# the bootstrap chart reads the entry, the wrapper hands it to the edge's
# chart, and that chart sets the load balancer and the proxy together.
out="$(boot --set-string platform=infomaniak)"
check "a platform whose load balancers send the header: the bootstrap chart says so" 'grep -q "mailProxyProtocol: \"true\"" <<<"${out}"' "${out}"
out="$(boot --set-string platform=openstack)"
check "openstack likewise" 'grep -q "mailProxyProtocol: \"true\"" <<<"${out}"' "${out}"
out="$(boot --set-string platform=hetzner --set-string platformParams.location=fsn1)"
check "a platform whose load balancers do not: false" 'grep -q "mailProxyProtocol: \"false\"" <<<"${out}"' "${out}"
out="$(boot)"
check "no platform: false" 'grep -q "mailProxyProtocol: \"false\"" <<<"${out}"' "${out}"

proxy() { python3 scripts/tests/mail_listeners.py proxy --set mailServiceMode=internal "$@" 2>&1; }
out="$(proxy --set-string mailProxyProtocol=true)"
check "switched on: the load balancer is asked for the header and every listener requires it" \
    '[[ "${out}" == "load balancer true, 3 of 3 listeners expect the header" ]]' "${out}"
out="$(proxy --set-string mailProxyProtocol=false)"
check "switched off: neither" '[[ "${out}" == "load balancer absent, 0 of 3 listeners expect the header" ]]' "${out}"
out="$(proxy)"
check "a cluster bootstrapped before the setting: neither" '[[ "${out}" == "load balancer absent, 0 of 3 listeners expect the header" ]]' "${out}"
out="$(proxy --set-string mailProxyProtocol=yes)"
check "a value other than true or false is refused" 'grep -q "mailProxyProtocol must be true or false" <<<"${out}"' "${out}"

# A claim the installer writes for a cluster that runs its own mail states
# both client ports closed; one for a cluster that relays names none.
SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT
fields() {
    env -i HOME="${SANDBOX}" PATH="${PATH}" SCRIPT_DIR="$(pwd)" "$@" \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; _claim_cluster_fields' 2>&1
}
out="$(fields MAIL_SERVICE_MODE=internal NETWORK_MODE=static-ip)"
check "a new claim with its own mail serves 587, where its own senders hand mail in, and not 993" \
    'grep -A2 "^    listeners:$" <<<"${out}" | grep -q "^      submission: true" && grep -A2 "^    listeners:$" <<<"${out}" | grep -q "^      imaps: false"' "${out}"
out="$(fields MAIL_SERVICE_MODE=relay)"
check "a new claim that relays names no listeners" '! grep -q "listeners:" <<<"${out}"' "${out}"

finish
