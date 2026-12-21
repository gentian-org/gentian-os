#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-install-settings.sh
# =============================================================================
# Where an installer setting comes from when more than one place could say.
# Each of these was a setting two places answered differently, and none of
# them failed an install: the wrong answer was used and nothing said so.
#
#   - an exported value beats install.env, for every variable and not for a
#     list of them; a default the installer assigns itself does not count as
#     exported, so install.env can still change it; a cluster setting in
#     install.env still beats the claim, and the installer still says so;
#   - certificates.issuerMode is read back from the claim file, so a re-run
#     of a self-signed cluster is not asked for a DNS credential;
#   - GENTIAN_OS_BRANCH unset is the branch of the checkout, wherever it is
#     read, and nothing when there is no branch; main is read as the newest
#     release the checkout's index lists; GENTIAN_UI_BRANCH unset is main;
#   - GENTIAN_DEPLOYMENTS_REPO has no default: an unattended run without it
#     stops, and writes nothing first.
#
# Runs the library's own functions under set -u, the way the installer runs
# them, in a sandbox HOME against throwaway local git repositories. No
# cluster, no network.
# =============================================================================
# Every check is a string handed to the library's shell, so what it names is
# expanded there.
# shellcheck disable=SC2016
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

SANDBOX="$(mktemp -d)"
trap 'rm -rf "${SANDBOX}"' EXIT
mkdir -p "${SANDBOX}/home"
g() { git -c user.name=t -c user.email=t@t -c init.defaultBranch=main -c commit.gpgsign=false "$@" >/dev/null 2>&1; }

# run <env assignments...> -- <shell> : the library, then the shell given, in
# a fresh process with nothing inherited but HOME and PATH.
run() {
    local -a envs=()
    while [[ "$1" != "--" ]]; do envs+=("$1"); shift; done
    shift
    env -i HOME="${SANDBOX}/home" PATH="${PATH}" SCRIPT_DIR="${REPO}" \
        ${envs[@]+"${envs[@]}"} \
        bash -c 'set -u; source scripts/lib/load.sh >/dev/null 2>&1; trap - ERR; set +e; '"$1" 2>&1
}

is() { # <what> <output> <exactly>
    if [[ "$2" == "$3" ]]; then ok "$1"; else bad "$1" "    got:  $2
    want: $3"; fi
}
has() { # <what> <output> <must contain> [must not contain]
    if [[ "$2" == *"$3"* && "$2" != *"unbound variable"* && ( -z "${4:-}" || "$2" != *"$4"* ) ]]; then ok "$1"; else bad "$1" "$2"; fi
}

echo ""
echo "Installer settings: one answer, whichever place is asked"
echo ""

# --- the environment, install.env and the claim ------------------------------
ENVFILE="${SANDBOX}/install.env"
cat > "${ENVFILE}" <<'EOF'
GENTIAN_OS_BRANCH=from-file
GENTIAN_DEPLOYMENTS_STAGE=prod
GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1
GENTIAN_NO_USAGE_STATISTICS=1
GENTIAN_DISABLE_API_EXTENSIONS=1
NETWORK_MODE=static-ip
EOF
show='load_operator_config >/dev/null; echo "${GENTIAN_OS_BRANCH:-} ${GENTIAN_DEPLOYMENTS_STAGE:-} ${GENTIAN_DEPLOYMENTS_CLUSTER_ID:-} ${GENTIAN_NO_USAGE_STATISTICS:-} ${GENTIAN_DISABLE_API_EXTENSIONS:-}"'

is "nothing exported: install.env answers, also where the installer has a default of its own" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" -- "${show}")" "from-file prod c1 1 1"
is "exported values beat install.env, whichever variable it is" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_OS_BRANCH=from-env GENTIAN_DEPLOYMENTS_STAGE=dev GENTIAN_DEPLOYMENTS_CLUSTER_ID=c2 -- "${show}")" \
    "from-env dev c2 1 1"
out="$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_OS_BRANCH=from-env -- 'load_operator_config')"
has "and the run says which value was used" "${out}" "GENTIAN_OS_BRANCH is set in the environment"
has "naming only what differs" "${out}" "Loaded installer config" "PATH is set"
out="$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_OS_BRANCH=from-file -- 'load_operator_config')"
has "an exported value equal to the file's is not reported" "${out}" "Loaded installer config" "is set in the environment"
is "an exported empty value is not a value: install.env answers" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_OS_BRANCH= -- "${show}")" "from-file prod c1 1 1"
is "--no-config-files: install.env is not read" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" INSTALL_AUTO_LOAD_CONFIG=0 -- "${show}")" "    0"

CO="${SANDBOX}/co"
mkdir -p "${CO}/clusters/c1/kernel/claims"
claim() { # <spec lines...>
    { printf 'apiVersion: gentianos.io/v1alpha1\nkind: Cluster\nmetadata:\n  name: c1-dev\nspec:\n  kernelDomain: k.example\n'
      printf '%s\n' "$@"; } > "${CO}/clusters/c1/kernel/claims/cluster.yaml"
}
claim "  networkMode: tunnel"
settings='load_operator_config >/dev/null; load_deployments_cluster_settings'
out="$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" -- "${settings}"'; echo "mode=${NETWORK_MODE:-}"')"
has "a cluster setting in install.env beats the claim" "${out}" "mode=static-ip"
has "and the installer says so" "${out}" "NETWORK_MODE is set in ${ENVFILE} — it overrides claims/cluster.yaml"
out="$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" NETWORK_MODE=tunnel -- "${settings}"'; echo "mode=${NETWORK_MODE:-}"')"
has "an exported cluster setting beats both" "${out}" "mode=tunnel"

# --- the issuer mode, from the claim file ------------------------------------
printf 'GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1\n' > "${ENVFILE}"
issuer="${settings}"' >/dev/null 2>&1; echo "${CERT_ISSUER_MODE:-unset}"'
claim "  certificates:" "    issuerMode: self-signed"
is "issuerMode: self-signed on the claim is what a re-run uses" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" -- "${issuer}")" "self-signed"
is "so the DNS credential is not one this cluster is asked for" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" DNS_PROVIDER=cloudflare -- \
        "${settings}"' >/dev/null 2>&1; _requirement_applies acme-dns-cloudflare && echo asked || echo not-asked')" "not-asked"
claim "  certificates:" "    issuerMode: acme-dns01"
is "while under acme-dns01 it is" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" DNS_PROVIDER=cloudflare -- \
        "${settings}"' >/dev/null 2>&1; _requirement_applies acme-dns-cloudflare && echo asked || echo not-asked')" "asked"
claim "  certificates:" "    issuerMode: acme-http01"
is "an exported CERT_ISSUER_MODE still beats the claim" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" CERT_ISSUER_MODE=private-ca -- "${issuer}")" "private-ca"
claim "  networkMode: tunnel"
is "a claim that does not say takes the schema's default" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" -- "${issuer}")" "acme-dns01"
rm -f "${CO}/clusters/c1/kernel/claims/cluster.yaml"
is "no claim yet: nothing is assumed, and step 0 asks" \
    "$(run INSTALL_CONFIG_FILE="${ENVFILE}" GENTIAN_DEPLOYMENTS_PATH="${CO}" -- "${issuer}")" "unset"

# --- the refs ----------------------------------------------------------------
# A stand-in for the gentian-os checkout the installer is run from, and for
# the remote it is checked against: the ref has to exist there.
OS="${SANDBOX}/os"; OSREMOTE="${SANDBOX}/os.git"
g init --bare -b feature-x "${OSREMOTE}"
g clone "${OSREMOTE}" "${OS}"; g -C "${OS}" checkout -b feature-x
echo os > "${OS}/f"; g -C "${OS}" add -A; g -C "${OS}" commit -m os
g -C "${OS}" push origin feature-x; g -C "${OS}" tag v9.9.9; g -C "${OS}" push origin v9.9.9
at() { printf 'SCRIPT_DIR=%q; ' "${OS}"; }   # the libraries are loaded; now the checkout is the stand-in

is "GENTIAN_OS_BRANCH unset: the branch of the checkout" "$(run -- "$(at)gentian_os_ref")" "feature-x"
is "GENTIAN_OS_BRANCH set: that" "$(run GENTIAN_OS_BRANCH=v9.9.9 -- "$(at)gentian_os_ref")" "v9.9.9"
is "the installer resolves it to the same" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" -- "$(at)"'resolve_gentian_os_branch >/dev/null 2>&1; echo "${GENTIAN_OS_BRANCH:-unset}"')" "feature-x"
is "also when the image tag is given, which used to skip it" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" GENTIAN_OS_IMAGE_TAG=1.2.3 -- "$(at)"'resolve_gentian_os_image_tag >/dev/null 2>&1; echo "${GENTIAN_OS_BRANCH:-unset} ${GENTIAN_OS_IMAGE_TAG}"')" \
    "feature-x 1.2.3"
head="$(git -C "${OS}" rev-parse HEAD)"
is "a branch: the Applications follow the checkout's commit, not the branch tip" \
    "$(run -- "$(at)gentian_os_revision")" "${head}"
is "a release tag: they follow the tag" "$(run GENTIAN_OS_BRANCH=v9.9.9 -- "$(at)gentian_os_revision")" "v9.9.9"
is "a release tag resolves to its version" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" GENTIAN_OS_BRANCH=v9.9.9 -- "$(at)"'resolve_gentian_os_image_tag >/dev/null 2>&1; echo "${GENTIAN_OS_IMAGE_TAG}"')" "9.9.9"
is "a branch resolves to the image of the checkout's commit" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" -- "$(at)"'resolve_gentian_os_image_tag >/dev/null 2>&1; echo "${GENTIAN_OS_IMAGE_TAG}"')" \
    "feature-x-$(git -C "${OS}" rev-parse --short=7 HEAD)"
is "moving tags are told from pinned ones (what pre-flight refuses on prod)" \
    "$(run -- 'for t in develop main 0.5 0.5.0 develop-abc1234 main-0123abc; do gentian_os_image_tag_moves "$t" && printf "%s:moves " "$t" || printf "%s:pinned " "$t"; done')" \
    "develop:moves main:moves 0.5:moves 0.5.0:pinned develop-abc1234:pinned main-0123abc:pinned "
g -C "${OS}" checkout --detach
is "a detached checkout has no branch to read" "$(run -- "$(at)gentian_os_ref")" ""
out="$(run GENTIAN_OS_REPO="${OSREMOTE}" -- "$(at)"'resolve_gentian_os_branch; echo "rc=$?"')"
has "and the installer stops and asks for the ref, not guessing one" "${out}" "GENTIAN_OS_BRANCH is not set and this checkout has no branch to read" "rc=0"
# Step 0 refuses before it writes anything: the Repository claim would name it.
DEP="${SANDBOX}/dep"; g init -b main "${DEP}"
out="$(run GENTIAN_DEPLOYMENTS_PATH="${DEP}" GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1 KERNEL_DOMAIN=k.example -- "$(at)"'scaffold_cluster_deployment; echo "rc=$?"')"
has "step 0 does not write a Repository claim naming a ref nobody chose" "${out}" "the gentian-os Repository claim cannot name the ref" "rc=0"
if [[ ! -e "${DEP}/clusters" ]]; then ok "and has written nothing"; else bad "and has written nothing" "$(find "${DEP}/clusters")"; fi

# main holds releases only: it is read as the newest release the checkout's
# index lists, so nobody looks a version number up to install one.
is "main without a release index stays main" "$(run GENTIAN_OS_BRANCH=main -- "$(at)gentian_os_ref")" "main"
mkdir -p "${OS}/docs/releases"
g -C "${OS}" tag v9.10.1; g -C "${OS}" push origin v9.10.1
printf 'releases:\n  - version: v9.8.0\n    line: "9.8"\n  - version: v9.10.1\n    line: "9.10"\n  - version: v9.9.9\n    line: "9.9"\n' > "${OS}/docs/releases/index.yaml"
is "main is the newest release the index lists" "$(run GENTIAN_OS_BRANCH=main -- "$(at)gentian_os_ref")" "v9.10.1"
is "and renders as that release: revision and image" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" GENTIAN_OS_BRANCH=main -- "$(at)"'resolve_gentian_os_image_tag >/dev/null 2>&1; echo "$(gentian_os_revision) ${GENTIAN_OS_IMAGE_TAG}"')" "v9.10.1 9.10.1"
is "a branch is not touched" "$(run GENTIAN_OS_BRANCH=develop -- "$(at)gentian_os_ref")" "develop"
# A claim that names a version, beside an install.env that still says main.
REL="${SANDBOX}/rel"; mkdir -p "${REL}/clusters/c1/kernel/claims"
printf 'spec:\n  release:\n    version: v9.9.9\n' > "${REL}/clusters/c1/kernel/claims/cluster.yaml"
is "install.env may go on saying main beside a claim that names a version" \
    "$(run GENTIAN_OS_REPO="${OSREMOTE}" GENTIAN_OS_BRANCH=main GENTIAN_DEPLOYMENTS_PATH="${REL}" GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1 -- "$(at)"'resolve_gentian_os_branch >/dev/null 2>&1; echo "rc=$? ${GENTIAN_OS_BRANCH}"')" "rc=0 v9.9.9"
out="$(run GENTIAN_OS_REPO="${OSREMOTE}" GENTIAN_OS_BRANCH=develop GENTIAN_DEPLOYMENTS_PATH="${REL}" GENTIAN_DEPLOYMENTS_CLUSTER_ID=c1 -- "$(at)"'resolve_gentian_os_branch; echo "rc=$?"')"
has "a branch beside it is still a contradiction" "${out}" "spec.release names v9.9.9" "rc=0"
# A claim that follows main is made to name the release.
printf 'spec:\n  release:\n    track: main\n  other: x\n' > "${REL}/clusters/c1/kernel/claims/cluster.yaml"
out="$(run -- "$(at)"'preview_claim_follows_no_release_branch '"$(printf %q "${REL}/clusters/c1/kernel/claims/cluster.yaml")")"
has "a dry run says what it would do" "${out}" "would turn spec.release.track main in claims/cluster.yaml into version v9.10.1"
is "and writes nothing" "$(cat "${REL}/clusters/c1/kernel/claims/cluster.yaml")" "$(printf 'spec:\n  release:\n    track: main\n  other: x')"
run -- "$(at)"'ensure_claim_follows_no_release_branch '"$(printf %q "${REL}/clusters/c1/kernel/claims/cluster.yaml")" >/dev/null
is "a claim that follows main names the newest release instead" "$(cat "${REL}/clusters/c1/kernel/claims/cluster.yaml")" "$(printf 'spec:\n  release:\n    version: v9.10.1\n  other: x')"
printf 'spec:\n  release:\n    track: develop\n' > "${REL}/clusters/c1/kernel/claims/cluster.yaml"
run -- "$(at)"'ensure_claim_follows_no_release_branch '"$(printf %q "${REL}/clusters/c1/kernel/claims/cluster.yaml")" >/dev/null
is "a claim that follows a branch is left alone" "$(cat "${REL}/clusters/c1/kernel/claims/cluster.yaml")" "$(printf 'spec:\n  release:\n    track: develop')"
# A cluster with its own mail serves port 587: its realms and apps send
# through mail.<kernelDomain> there, and a claim that keeps it closed is a
# cluster nothing can send mail from.
MAILCLAIM="${REL}/clusters/c1/kernel/claims/cluster.yaml"
own_mail() { printf 'spec:\n  mail:\n    serviceMode: %s\n    listeners:\n      submission: %s\n      imaps: false              # 993, where mail clients read\n' "$1" "$2"; }
own_mail internal 'false         # 587, where mail clients send' > "${MAILCLAIM}"
out="$(run -- "$(at)"'preview_claim_own_mail_serves_submission '"$(printf %q "${MAILCLAIM}")")"
has "a dry run says it would serve 587" "${out}" "would set mail.listeners.submission to true"
is "and writes nothing" "$(grep -c 'submission: false' "${MAILCLAIM}")" "1"
out="$(run -- "$(at)"'ensure_claim_own_mail_serves_submission '"$(printf %q "${MAILCLAIM}")")"
has "the installer says what it changed" "${out}" "mail.listeners.submission is now true"
is "own mail with 587 closed is made to serve it, and 993 is left alone" "$(cat "${MAILCLAIM}")" "$(own_mail internal true)"
before="$(cat "${MAILCLAIM}")"
out="$(run -- "$(at)"'ensure_claim_own_mail_serves_submission '"$(printf %q "${MAILCLAIM}")")"
is "a claim that serves it is left alone, and nothing is said" "$(cat "${MAILCLAIM}")|${out}" "${before}|"
own_mail relay false > "${MAILCLAIM}"; before="$(cat "${MAILCLAIM}")"
run -- "$(at)"'ensure_claim_own_mail_serves_submission '"$(printf %q "${MAILCLAIM}")" >/dev/null
is "a cluster that relays is left alone" "$(cat "${MAILCLAIM}")" "${before}"
printf 'spec:\n  mail:\n    serviceMode: internal\n    listeners: {submission: false, imaps: false}\n' > "${MAILCLAIM}"; before="$(cat "${MAILCLAIM}")"
out="$(run -- "$(at)"'ensure_claim_own_mail_serves_submission '"$(printf %q "${MAILCLAIM}")" 2>&1)"
has "a claim written another way is not rewritten, and the installer says what is wrong" "${out}" "Nothing in this cluster can send mail"
is "and it is left as it was" "$(cat "${MAILCLAIM}")" "${before}"
out="$(run KERNEL_DOMAIN=k.example NETWORK_MODE=static-ip MAIL_SERVICE_MODE=internal -- "$(at)"'_claim_cluster_fields 2>/dev/null')"
has "a claim the installer writes for a cluster with its own mail serves 587 and not 993" "${out}" "      submission: true" "      submission: false"
has "and leaves 993 closed" "${out}" "      imaps: false"
# What this run's environment says about settings the cluster is rendered
# from the claim by is written into a new claim.
has "a new claim states neither network-policy switch where the run names none" "${out}" "  # networkPolicies:" "  networkPolicies:"
has "nor a kernel realm or a report address" "${out}" "  # backup:" "kernelRealm"
out="$(run KERNEL_DOMAIN=k.example KERNEL_NETWORK_POLICIES=false KERNEL_REALM=people GENTIAN_USAGE_STATISTICS_URL=https://reports.example/r -- "$(at)"'_claim_cluster_fields 2>/dev/null')"
has "KERNEL_NETWORK_POLICIES=false is written into a new claim, and the stores' switch is left to its default" "${out}" $'  networkPolicies:\n    kernel: false\n' "stores: false"
has "and so are another kernel realm" "${out}" $'  identity:\n    kernelRealm: people\n'
has "and another address for the usage statistics report" "${out}" $'  usageStatistics:\n    url: https://reports.example/r\n'
out="$(run KERNEL_DOMAIN=k.example STORE_NETWORK_POLICIES=false -- "$(at)"'_claim_cluster_fields 2>/dev/null')"
has "STORE_NETWORK_POLICIES=false likewise" "${out}" $'  networkPolicies:\n    stores: false\n' "kernel: false"
rm -rf "${OS}/docs"

is "GENTIAN_UI_BRANCH unset: main" "$(run -- gentian_ui_branch)" "main"
# One default each means no second one beside it.
second="$(grep -nE '\$\{(GENTIAN_OS_BRANCH|GENTIAN_UI_BRANCH):-[^}]' install.sh scripts/lib/*.sh scripts/steps/*.sh \
    | grep -vE 'common\.sh:[0-9]+:gentian_ui_branch\(\)|local ref="\$\{GENTIAN_OS_BRANCH:-\}"' || true)"
if [[ -z "${second}" ]]; then ok "no step or library carries a default of its own for either"; else bad "no step or library carries a default of its own for either" "${second}"; fi

# --- the deployments repository ----------------------------------------------
rm -rf "${SANDBOX:?}/home"; mkdir -p "${SANDBOX}/home"
out="$(run GENTIAN_NONINTERACTIVE=1 -- 'prompt_app_repos; echo "rc=$?"')"
has "unattended and no GENTIAN_DEPLOYMENTS_REPO: the run stops and says what to set" "${out}" "GENTIAN_DEPLOYMENTS_REPO is not set and GENTIAN_NONINTERACTIVE=1" "rc="
if [[ ! -e "${SANDBOX}/home/.gentian" ]]; then ok "and nothing was written under ~/.gentian"; else bad "and nothing was written under ~/.gentian"; fi
out="$(run GENTIAN_NONINTERACTIVE=1 GENTIAN_DEPLOYMENTS_REPO=https://git.example.test/d -- 'prompt_app_repos >/dev/null; echo "${GENTIAN_DEPLOYMENTS_REPO} ${GENTIAN_DEPLOYMENTS_BRANCH}"')"
is "with it, the run goes on with that address" "${out}" "https://git.example.test/d main"
# A repository inside the cluster has one branch to answer with. An answer
# waits on stdin: had the question been asked, it would have been read.
out="$(run GENTIAN_DEPLOYMENTS_REPO=in-cluster GENTIAN_DEPLOYMENTS_CLUSTER_ID=c GENTIAN_DEPLOYMENTS_STAGE=dev -- 'prompt_app_repos <<<"asked" >/dev/null 2>&1; echo "${GENTIAN_DEPLOYMENTS_BRANCH}"')"
is "in-cluster: the branch is main and not asked for" "${out}" "main"
out="$(run GENTIAN_DEPLOYMENTS_REPO=in-cluster GENTIAN_DEPLOYMENTS_BRANCH=cluster-a GENTIAN_DEPLOYMENTS_CLUSTER_ID=c GENTIAN_DEPLOYMENTS_STAGE=dev -- 'prompt_app_repos </dev/null >/dev/null 2>&1; echo "${GENTIAN_DEPLOYMENTS_BRANCH}"')"
is "in-cluster: a branch that is set still wins" "${out}" "cluster-a"
out="$(run GENTIAN_DEPLOYMENTS_REPO=https://git.example.test/d GENTIAN_DEPLOYMENTS_CLUSTER_ID=c GENTIAN_DEPLOYMENTS_STAGE=dev -- 'prompt_app_repos <<<"feature" >/dev/null 2>&1; echo "${GENTIAN_DEPLOYMENTS_BRANCH}"')"
is "a repository elsewhere: the branch is still asked for" "${out}" "feature"
if ! grep -q 'git\.example\.domain' scripts/lib/common.sh; then ok "the example address is no longer in the installer"; else bad "the example address is no longer in the installer"; fi

# --- the DNS provider's params -----------------------------------------------
# Read from the claim and never checked, so a provider chosen without them
# stopped the install several steps in, at the first chart that needed one.
params='check_dns_params; echo "rc=$?"'
out="$(run DNS_PROVIDER=rfc2136 DNS_PARAMS=nameserver=192.0.2.10:53,tsigKeyName=k,zone=example.org -- "${params}")"
is "rfc2136 with its nameserver, key name and zone: the run goes on" "${out}" "rc=0"
out="$(run DNS_PROVIDER=rfc2136 DNS_PARAMS=nameserver=192.0.2.10,tsigKeyName=k -- "${params}")"
has "rfc2136 without a zone: the run stops before the first step and names it" "${out}" "requires certificates.dnsParams.zone" "rc="
out="$(run DNS_PROVIDER=rfc2136 DNS_PARAMS=nameserver=ns1.example.org,tsigKeyName=k,zone=example.org -- "${params}")"
has "a nameserver by name is refused: cert-manager takes an address" "${out}" "certificates.dnsParams.nameserver is 'ns1.example.org'" "rc="
is "under another issuer mode the params are nobody's business" \
    "$(run DNS_PROVIDER=rfc2136 CERT_ISSUER_MODE=self-signed -- "${params}")" "rc=0"
is "cloudflare requires none" "$(run DNS_PROVIDER=cloudflare -- "${params}")" "rc=0"
is "unattended, a missing param is not asked for; the check reports it" \
    "$(run GENTIAN_NONINTERACTIVE=1 DNS_PROVIDER=rfc2136 -- 'prompt_dns_params; echo "[${DNS_PARAMS:-}]"')" "[]"
is "asked for, the answers join DNS_PARAMS, which the scaffold writes to the claim" \
    "$(printf '192.0.2.10\nk\nexample.org\n' | run DNS_PROVIDER=rfc2136 -- 'prompt_dns_params; echo "[${DNS_PARAMS:-}]"')" \
    "[nameserver=192.0.2.10,tsigKeyName=k,zone=example.org]"

# --- the TSIG secret ---------------------------------------------------------
# Its shape only: a signed DNS query is beyond curl and openssl.
tsig='validate_tsig_secret "$1" >/dev/null 2>&1; echo "rc=$?"'
tsig_rc() { run -- "set -- '$1'; ${tsig}"; }
is "a 64-byte key, as pdnsutil prints one, passes" \
    "$(tsig_rc "$(head -c 64 /dev/zero | openssl base64 -A)")" "rc=0"
is "the key's name is not the key" "$(tsig_rc "gentian-key.")" "rc=1"
is "a key cut short is refused" "$(tsig_rc "c2hvcnQ=")" "rc=1"
is "rfc2136's credential is collected at install, where the wildcard needs it" \
    "$(run DNS_PROVIDER=rfc2136 -- 'catalogue_names bootstrap | grep -c "^acme-dns-rfc2136$"')" "1"
is "and a malformed one fails its requirement" \
    "$(run DNS_PROVIDER=rfc2136 GENTIAN_DNS_TSIG_SECRET=not-a-key -- '_validate_requirement acme-dns-rfc2136 >/dev/null 2>&1; echo "rc=$?"')" "rc=1"

# --- the TSIG key against its nameserver -------------------------------------
# dig and nsupdate stand in for the server: each prints what a real one
# answered (recorded against PowerDNS 4.9) and the validator has to name it.
STUBS="${SANDBOX}/stubs"; mkdir -p "${STUBS}"
stub() { # <dig output file> <nsupdate output> <nsupdate rc>
    printf '#!/usr/bin/env bash\ncat "%s"\n' "$1" > "${STUBS}/dig"
    printf '#!/usr/bin/env bash\ncat >/dev/null\nprintf "%%s" "%s"\nexit %s\n' "$2" "$3" > "${STUBS}/nsupdate"
    chmod +x "${STUBS}/dig" "${STUBS}/nsupdate"
}
printf 'example.test.\t3600\tIN\tSOA\tns1. h. 1 2 3 4 5\nexample.test.\t3600\tIN\tNS\tns1.\nexample.test.\t3600\tIN\tSOA\tns1. h. 1 2 3 4 5\n' > "${SANDBOX}/axfr-ok"
printf ';; Couldn'"'"'t verify signature: expected a TSIG or SIG(0)\n; Transfer failed.\n' > "${SANDBOX}/axfr-refused"
printf ';; communications error to 192.0.2.1#53: timed out\n;; no servers could be reached\n' > "${SANDBOX}/axfr-down"
printf ';; tsig verify failure (BADKEY)\n; Transfer failed.\n' > "${SANDBOX}/axfr-badkey"
KEY="$(head -c 64 /dev/zero | openssl base64 -A)"
probe() { # <what> <want> [extra env]
    local out
    out="$(run PATH="${STUBS}:${PATH}" "${@:3}" -- "validate_tsig_secret '${KEY}' 192.0.2.1:53 example.test gentian-key HMACSHA512; echo \"rc=\$?\"" | sed 's/\x1b\[[0-9;]*m//g')"
    has "$1" "${out}" "$2"
}
stub "${SANDBOX}/axfr-ok" "" 0
probe "the server transfers the zone and takes the update: accepted" "zone transfer and dynamic update accepted"
stub "${SANDBOX}/axfr-refused" "" 0
probe "a refused transfer is named, with what to set on the zone" "zone transfer refused"
probe "and the run says it can be skipped when only the cluster is admitted" "GENTIAN_TSIG_PROBE=0"
stub "${SANDBOX}/axfr-badkey" "" 0
probe "a server that says BADKEY: the key is named as the problem" "TSIG key rejected"
stub "${SANDBOX}/axfr-down" "" 0
probe "no answer: the server is unreachable, not the key wrong" "nameserver unreachable"
stub "${SANDBOX}/axfr-ok" "update failed: REFUSED" 2
probe "transfer allowed, update refused: the update is named" "dynamic update refused"
stub "${SANDBOX}/axfr-refused" "" 0
probe "GENTIAN_TSIG_PROBE=0: the server is not asked" "rc=0" GENTIAN_TSIG_PROBE=0

echo ""
echo "--lite and --llm answer a first run's questions, and only those"
interview='apply_first_run_presets; prompt_network_mode; prompt_issuer_mode; prompt_mail_mode; prompt_cluster_settings; echo; echo "RESULT nm=${NETWORK_MODE:-} iss=${CERT_ISSUER_MODE:-} dns=${DNS_PROVIDER:-} mail=${MAIL_SERVICE_MODE:-} host=${EXTERNAL_SMTP_HOST:-} ten=${TENANCY_MODE:-} llm=${LLM_SUPPORT:-} sar=${SECRETS_AT_REST:-} sm=${SECRET_MODE:-}"'
# Nothing on standard input: a question would read nothing and leave its
# setting unset. The relay's host is not asked, so --lite starts without mail.
out="$(run GENTIAN_LITE=1 KERNEL_DOMAIN=example.com -- "${interview}" </dev/null)"
has "--lite asks nothing more once it has the domain, and answers the rest" "${out}" \
    "RESULT nm=tunnel iss=acme-dns01 dns=cloudflare mail=relay host= ten=single llm=false sar=cluster sm=derived"
out="$(run GENTIAN_LITE=1 KERNEL_DOMAIN=example.com -- 'apply_first_run_presets >/dev/null; echo "ent=${GENTIAN_NO_ENTERPRISE_SERVICES:-}"' </dev/null)"
has "--lite leaves out the enterprise services" "${out}" "ent=1"
out="$(run GENTIAN_LITE=1 GENTIAN_NO_ENTERPRISE_SERVICES=0 KERNEL_DOMAIN=example.com -- 'apply_first_run_presets >/dev/null; echo "ent=${GENTIAN_NO_ENTERPRISE_SERVICES:-}"' </dev/null)"
has "unless --enterprise-services says otherwise" "${out}" "ent=0"
out="$(run GENTIAN_LITE=1 GENTIAN_LLM=1 KERNEL_DOMAIN=example.com -- "${interview}" </dev/null)"
has "--lite --llm: the same, with the model gateway" "${out}" "ten=single llm=true sar=cluster"
out="$(run GENTIAN_LITE=1 EXTERNAL_SMTP_HOST=smtp.example.net KERNEL_DOMAIN=example.com -- "${interview}" </dev/null)"
has "a relay host exported for the run is kept under --lite" "${out}" "host=smtp.example.net"
out="$(run GENTIAN_LITE=1 TENANCY_MODE=multi KERNEL_DOMAIN=example.com -- "${interview}" </dev/null)"
has "a value exported for the run is kept under --lite" "${out}" "ten=multi llm=false"
out="$(run GENTIAN_LITE=1 CF_API_TOKEN=one-token -- '_prompt_field edge-ingress-cf-tunnel api-token >/dev/null; echo "tunnel=${CF_TUNNEL_TOKEN:-}"' </dev/null)"
has "--lite asks for the Cloudflare token once: the tunnel takes the DNS token" "${out}" "tunnel=one-token"
out="$(run CF_API_TOKEN=one-token -- '_prompt_field edge-ingress-cf-tunnel api-token >/dev/null 2>&1; echo "tunnel=[${CF_TUNNEL_TOKEN:-}]"' </dev/null)"
has "without --lite the tunnel's token is its own" "${out}" "tunnel=[]"
out="$(run GENTIAN_LLM=1 -- 'apply_first_run_presets; echo "nm=[${NETWORK_MODE:-}] ten=[${TENANCY_MODE:-}] llm=[${LLM_SUPPORT:-}]"')"
is "--llm alone answers the one question" "${out}" "nm=[] ten=[] llm=[true]"

finish
