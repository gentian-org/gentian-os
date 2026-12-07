#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-service-identity-signin-lab.sh
# =============================================================================
# Nobody signs in as a service identity, even one that has been given a
# password: the tenant realm's browser flow denies access to an account
# marked gentianAccount: service once the form has named it, and its password
# grant flow once the username has.
#
# The flows are built in a real Keycloak, the version the chart pins, from
# what the composition renders for a tenant (the tenant-default render
# fixture): every Subflow, Execution and ExecutionConfig of gentian-browser
# and gentian-direct-grant, in their priorities. So this tests the flows that
# ship, not a copy of them.
#
# The registrar never lets a service identity hold a password; the lab gives
# one anyway, since the flows' refusal is what is under test. Beside it a
# person signs in through the same flows, and the same account with the mark
# taken off signs in too, so a refusal is the mark's and nothing else's.
#
# Needs docker, curl, jq and python3 with PyYAML. Not part of verify: it pulls
# and boots Keycloak.
# =============================================================================
# The checks are handed to eval as text, and cleanup runs from the trap, so
# what they read is set here without a visible use.
# shellcheck disable=SC2016,SC2034,SC2329
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

for tool in docker curl jq python3; do
    command -v "${tool}" >/dev/null 2>&1 || { echo "SKIP: ${tool} is not installed"; exit 0; }
done
python3 -c 'import yaml' 2>/dev/null || { echo "SKIP: PyYAML is not installed"; exit 0; }

VERSION="$(awk '/^keycloakx:/{kc=1; next} kc && /^[^ #]/{kc=0} kc && /^  image:/{img=1; next} img && /^  [^ ]/{img=0} img && /^    tag:/{gsub(/"/, "", $2); print $2; exit}' kernel/services/keycloak-idp/manifests/values.yaml)"
[[ -n "${VERSION}" ]] || { echo "No keycloakx.image.tag in kernel/services/keycloak-idp/manifests/values.yaml" >&2; exit 1; }
RENDERED="crossplane/tests/unit/render/tenant-default/expected.yaml"
PORT="${SERVICE_SIGNIN_LAB_PORT:-28082}"
KC="http://127.0.0.1:${PORT}/auth"
REALM="lab"
ADMIN="${KC}/admin/realms/${REALM}"
CALLBACK="http://127.0.0.1/callback"
FLOWS=(gentian-browser gentian-direct-grant)
ADMIN_PW="$(openssl rand -hex 12)"
PERSON_PW="$(openssl rand -hex 12)"
SERVICE_PW="$(openssl rand -hex 12)"
WORK="$(mktemp -d)"

cleanup() {
    docker rm -f sis-keycloak >/dev/null 2>&1
    rm -rf "${WORK}"
}
trap cleanup EXIT
docker rm -f sis-keycloak >/dev/null 2>&1

# The planner: one step per line, parents before their children and siblings
# in their priority, for the flow named.
cat >"${WORK}/plan.py" <<'PLAN'
import json, sys, yaml

docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
flow = sys.argv[2]
by_kind = {}
for d in docs:
    by_kind.setdefault(d.get("kind"), []).append(d)
configs = {}
for d in by_kind.get("ExecutionConfig", []):
    p = d["spec"]["forProvider"]
    configs[p["executionIdRef"]["name"]] = {"alias": p["alias"], "config": p["config"]}
children = {}
for kind in ("Subflow", "Execution"):
    for d in by_kind.get(kind, []):
        p = d["spec"]["forProvider"]
        children.setdefault(p["parentFlowAlias"], []).append((kind, d["metadata"]["name"], p))
if not [d for d in by_kind.get("Flow", []) if d["spec"]["forProvider"]["alias"] == flow]:
    sys.exit("no %s flow rendered" % flow)

def walk(parent):
    for kind, name, p in sorted(children.get(parent, []), key=lambda c: c[2]["priority"]):
        step = {"parent": parent, "requirement": p["requirement"]}
        if kind == "Subflow":
            step.update(kind="flow", alias=p["alias"])
        else:
            step.update(kind="execution", authenticator=p["authenticator"], config=configs.get(name))
        print(json.dumps(step))
        if kind == "Subflow":
            walk(p["alias"])

walk(flow)
PLAN
for flow in "${FLOWS[@]}"; do
    python3 "${WORK}/plan.py" "${RENDERED}" "${flow}" >"${WORK}/plan-${flow}" ||
        { echo "could not read ${flow} from ${RENDERED}" >&2; exit 1; }
    check "the composition renders ${flow} with the service identity's refusal" \
        'jq -se --arg p "${flow}-service" "map(select(.authenticator == \"deny-access-authenticator\" and .parent == \$p)) | length == 1" "${WORK}/plan-${flow}" >/dev/null' \
        "$(cat "${WORK}/plan-${flow}")"
done

docker run -d --name sis-keycloak -p "127.0.0.1:${PORT}:8080" \
    -e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e "KC_BOOTSTRAP_ADMIN_PASSWORD=${ADMIN_PW}" \
    "quay.io/keycloak/keycloak:${VERSION}" \
    start-dev --http-relative-path=/auth --cache=local >/dev/null
started=false
for _ in $(seq 1 120); do
    curl -sf "${KC}/realms/master" >/dev/null 2>&1 && { started=true; break; }
    sleep 2
done
${started} || { docker logs --tail 30 sis-keycloak; bad "Keycloak ${VERSION} did not start"; finish; }

token() {
    curl -sf -X POST "${KC}/realms/master/protocol/openid-connect/token" -d client_id=admin-cli \
        -d username=admin --data-urlencode "password=${ADMIN_PW}" -d grant_type=password | jq -r .access_token
}
api() { # <method> <path under the realm> [json]
    curl -sf -X "$1" -H "Authorization: Bearer $(token)" -H 'Content-Type: application/json' \
        "${ADMIN}$2" ${3:+--data "$3"}
}

# The realm, the account kind in its user profile, and an app to sign in to,
# in the browser and with a password grant.
curl -sf -X POST -H "Authorization: Bearer $(token)" -H 'Content-Type: application/json' \
    "${KC}/admin/realms" --data "{\"realm\":\"${REALM}\",\"enabled\":true}" >/dev/null ||
    { bad "could not make the realm"; finish; }
profile="$(api GET /users/profile | jq '.attributes += [{"name":"gentianAccount","displayName":"Account kind","multivalued":false,"permissions":{"view":["admin"],"edit":["admin"]}}]')"
api PUT /users/profile "${profile}" >/dev/null || bad "could not declare gentianAccount"
api PUT /authentication/required-actions/VERIFY_PROFILE '{"alias":"VERIFY_PROFILE","name":"Verify Profile","enabled":false,"defaultAction":false,"priority":90}' >/dev/null
api POST /clients "{\"clientId\":\"lab-app\",\"publicClient\":true,\"standardFlowEnabled\":true,\"directAccessGrantsEnabled\":true,\"redirectUris\":[\"${CALLBACK}\"]}" >/dev/null ||
    bad "could not make the app"

# build <flow> — the flow, step by step, as planned.
build() {
    local step parent added built=true
    api POST /authentication/flows "{\"alias\":\"$1\",\"providerId\":\"basic-flow\",\"topLevel\":true,\"builtIn\":false}" >/dev/null ||
        return 1
    while IFS= read -r step; do
        parent="$(jq -r .parent <<<"${step}")"
        if [[ "$(jq -r .kind <<<"${step}")" == flow ]]; then
            api POST "/authentication/flows/${parent}/executions/flow" \
                "$(jq -c '{alias, type: "basic-flow", provider: "registration-page-form", description: ""}' <<<"${step}")" >/dev/null || built=false
        else
            api POST "/authentication/flows/${parent}/executions/execution" \
                "$(jq -c '{provider: .authenticator}' <<<"${step}")" >/dev/null || built=false
        fi
        # What was just added is the last of the parent's own executions.
        added="$(api GET "/authentication/flows/${parent}/executions" | jq -c '[.[] | select(.level == 0)] | last')"
        api PUT "/authentication/flows/${parent}/executions" \
            "$(jq -c --arg r "$(jq -r .requirement <<<"${step}")" '.requirement = $r' <<<"${added}")" >/dev/null || built=false
        if [[ "$(jq -r '.config // empty' <<<"${step}")" != "" ]]; then
            api POST "/authentication/executions/$(jq -r .id <<<"${added}")/config" \
                "$(jq -c '.config' <<<"${step}")" >/dev/null || built=false
        fi
    done <"${WORK}/plan-$1"
    ${built}
}
for flow in "${FLOWS[@]}"; do
    check "the rendered ${flow} is built in Keycloak ${VERSION}" 'build "${flow}"'
done
api PUT "" '{"browserFlow":"gentian-browser","directGrantFlow":"gentian-direct-grant"}' >/dev/null ||
    bad "could not make the two flows the realm's"

user() { # <username> <password> <attributes json>
    api POST /users "{\"username\":\"$1\",\"enabled\":true,\"email\":\"$1@example.org\",\"emailVerified\":true,\"firstName\":\"Lab\",\"lastName\":\"$1\",\"attributes\":$3,\"credentials\":[{\"type\":\"password\",\"value\":\"$2\",\"temporary\":false}]}" >/dev/null
}
user anna "${PERSON_PW}" '{}' || bad "could not make the person"
user service-judge "${SERVICE_PW}" '{"gentianAccount":["service"]}' || bad "could not make the service identity"

# sign_in <username> <password> — what the browser ends on: "code" when the
# app is handed one, else the page's text.
sign_in() {
    local jar="${WORK}/jar-$1" page action where
    rm -f "${jar}"
    page="$(curl -s -c "${jar}" -b "${jar}" \
        "${KC}/realms/${REALM}/protocol/openid-connect/auth?client_id=lab-app&response_type=code&scope=openid&redirect_uri=${CALLBACK}")"
    action="$(grep -o 'action="[^"]*"' <<<"${page}" | head -n 1 | sed -e 's/^action="//' -e 's/"$//' -e 's/&amp;/\&/g')"
    [[ -n "${action}" ]] || { echo "no sign-in form"; return; }
    where="$(curl -s -c "${jar}" -b "${jar}" -o "${WORK}/page-$1" -w '%{redirect_url}' \
        --data-urlencode "username=$1" --data-urlencode "password=$2" "${action}")"
    if [[ "${where}" == "${CALLBACK}"*"code="* ]]; then
        echo code
    else
        # The page's own words: its title and its message, without markup.
        grep -oiE '<title>[^<]*</title>|kc-feedback-text">[^<]*|instruction">[^<]*' "${WORK}/page-$1" |
            sed -e 's/<[^>]*>//g' -e 's/^[^>]*>//' | tr '\n' ' '
    fi
}

# grant <username> <password> — what the password grant answers: "token"
# when it hands one, else its error.
grant() {
    local status
    status="$(curl -s -o "${WORK}/grant-$1" -w '%{http_code}' -X POST \
        "${KC}/realms/${REALM}/protocol/openid-connect/token" -d client_id=lab-app \
        -d grant_type=password --data-urlencode "username=$1" --data-urlencode "password=$2")"
    if jq -e .access_token "${WORK}/grant-$1" >/dev/null 2>&1; then
        echo token
    else
        # Keycloak answers some refusals as JSON and some as a page.
        echo "${status}: $(jq -r '"\(.error): \(.error_description)"' "${WORK}/grant-$1" 2>/dev/null ||
            grep -oiE '<title>[^<]*</title>|kc-feedback-text">[^<]*|instruction">[^<]*' "${WORK}/grant-$1" |
                sed -e 's/<[^>]*>//g' -e 's/^[^>]*>//' | tr '\n' ' ')"
    fi
}

echo ""
echo "Signing in through gentian-browser"
echo ""
said="$(sign_in anna "${PERSON_PW}")"
check "a person signs in" '[[ "${said}" == code ]]' "  ${said}"
said="$(sign_in service-judge "${SERVICE_PW}")"
check "a service identity with the right password does not" '[[ "${said}" != code ]]' "  ${said}"
check "and is told access is denied" 'grep -qi "access denied" <<<"${said}"' "  ${said}"

echo ""
echo "A password grant through gentian-direct-grant"
echo ""
said="$(grant anna "${PERSON_PW}")"
check "a person is granted a token for their password" '[[ "${said}" == token ]]' "  ${said}"
said="$(grant service-judge "${SERVICE_PW}")"
check "a service identity with the right password is not" '[[ "${said}" != token ]]' "  ${said}"
check "and is told access is denied" 'grep -qiE "access.denied" <<<"${said}"' "  ${said}"

echo ""
echo "The same account without the mark"
echo ""
id="$(api GET "/users?username=service-judge&exact=true" | jq -r '.[0].id')"
unmarked="$(api GET "/users/${id}" | jq -c '.attributes = {}')"
api PUT "/users/${id}" "${unmarked}" >/dev/null || bad "could not take the mark off"
said="$(sign_in service-judge "${SERVICE_PW}")"
check "signs in: the browser's refusal is the mark's" '[[ "${said}" == code ]]' "  ${said}"
said="$(grant service-judge "${SERVICE_PW}")"
check "and is granted a token: the password grant's refusal is the mark's" '[[ "${said}" == token ]]' "  ${said}"

finish
