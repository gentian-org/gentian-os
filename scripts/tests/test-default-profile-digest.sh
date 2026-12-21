#!/usr/bin/env bash
# =============================================================================
# scripts/tests/test-default-profile-digest.sh
# =============================================================================
# Step 0 places one profile before there is a director to fetch it: the
# Operations Console, from the store's catalog (or what
# GENTIAN_DEFAULT_PROFILES lists). It used to write whatever the address
# served. It now writes a file only when it hashes to a digest somebody
# stated -- the catalog's index, or a pin the person installing gave -- and
# writes it the way the director writes an install (AD-14).
#
# Held here against a stand-in catalog (curl is a stand-in that serves a
# directory; no network):
#
#   - the index's digest matches: placed, with its bundle and origin recorded;
#   - the bytes do not hash to it: the step stops, and nothing was written;
#   - the catalog cannot be reached: a warning, nothing written, and the
#     install goes on;
#   - a pin (@sha256:...) is what is required, whatever the index says;
#   - an index that does not list the entry: stops, unless pinned;
#   - a definition that already holds another build is kept and reported, and
#     nothing is fetched over it;
#   - a local file or an http address is refused, with what to do instead;
#   - a bundle with companions is written whole, and one that holds a kind no
#     bundle may hold is refused;
#   - --dry-run says what an install would do and asks no catalog;
#   - the digest and where it came from are in the signed commit.
#
# That what is written is byte for byte what the director writes is held by
# internal/director/gitops/installer_profiles_test.go.
# =============================================================================
set -uo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.." || exit 1
REPO="$(pwd)"

# shellcheck source=scripts/tests/lib/harness.sh
source "$(dirname "${BASH_SOURCE[0]}")/lib/harness.sh"

# Short, for the keyring the last check makes: gpg-agent's socket path has a
# length limit.
SB="$(mktemp -d "${TMPDIR:-/tmp}/gdp.XXXXXX")"
GPGHOME="${SB}/g"
trap 'gpgconf --homedir "${GPGHOME}" --kill all >/dev/null 2>&1; rm -rf "${SB}"' EXIT
BIN="${SB}/bin"; mkdir -p "${BIN}" "${SB}/home"

# curl, as far as the catalog fetch uses it: https://cat.example.test/<path>
# is ${CATALOGUE}/<path>. A file that is not there is a 404; a catalog with
# a file named .down does not answer at all; one named .broken answers 503.
# Every address asked is logged.
cat > "${BIN}/curl" <<'STUB'
#!/usr/bin/env bash
out=""; fmt=""; url=""
while [[ $# -gt 0 ]]; do
    case "$1" in
        -o) out="$2"; shift ;;
        -w) fmt="$2"; shift ;;
        --proto|--max-time|--max-filesize) shift ;;
        -*) ;;
        *) url="$1" ;;
    esac
    shift
done
echo "${url}" >> "${CURL_LOG}"
[[ "${url}" == https://* ]] || exit 1
[[ -e "${CATALOGUE}/.down" ]] && exit 7
code=200
file="${CATALOGUE}/${url#https://cat.example.test/}"
if [[ -e "${CATALOGUE}/.broken" ]]; then code=503
elif [[ ! -f "${file}" ]]; then code=404
fi
if [[ "${code}" == "200" ]]; then cat "${file}" > "${out}"; else printf 'no\n' > "${out}"; fi
[[ "${fmt}" == *http_code* ]] && printf '%s' "${code}"
exit 0
STUB
chmod +x "${BIN}/curl"

CLUSTER="sandbox"
BASE="https://cat.example.test"
URL="${BASE}/profiles/operations-console-ee.yaml"
EMPTY_KUSTOMIZATION=$'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: []'

profile() {   # profile <name> <version>
    printf 'apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: %s\nspec:\n  classes: [app]\n  trustTier: platform\n  version: "%s"\n' "$1" "$2"
}
sha() { sha256sum "$1" | cut -d' ' -f1; }
# build_of <name> <file>: the ProfileBuild the installer writes beside a
# profile, under builds/, named by the profile and twelve hex of its digest.
build_of() { printf 'builds/%s-%s.yaml' "$1" "$(sha "$2" | cut -c1-12)"; }

# new_world -- an empty deployments checkout and an empty catalog.
new_world() {
    WORLD="$(mktemp -d "${SB}/w.XXXXXX")"
    CATALOGUE="${WORLD}/catalogue"; CHECKOUT="${WORLD}/deployments"; CURL_LOG="${WORLD}/curl.log"
    DIR="${CHECKOUT}/clusters/${CLUSTER}/catalogue"
    mkdir -p "${CATALOGUE}/profiles" "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims"
    : > "${CURL_LOG}"
}
# publish <name> <version> [digest the index states; default: the file's own]
publish() {
    profile "$1" "$2" > "${CATALOGUE}/profiles/$1.yaml"
    printf 'entries:\n- name: %s\n  version: "%s"\n  edition: pe\n  digest: sha256:%s\n' \
        "$1" "$2" "${3:-$(sha "${CATALOGUE}/profiles/$1.yaml")}" > "${CATALOGUE}/index.yaml"
}
# run <shell> [VAR=value ...] -- the library in a fresh shell, as the
# installer loads it and under the options it runs with.
# The extra services are asked for (GENTIAN_NO_EXTRA_SERVICES=0, what
# --extra-services sets) unless a case says otherwise: empty for a run that
# says nothing, 1 for --no-extra-services.
run() {
    local script="$1"; shift
    # shellcheck disable=SC2016 # the inner script is for the child shell to expand
    env -i HOME="${SB}/home" PATH="${BIN}:${PATH}" SCRIPT_DIR="${REPO}" CATALOGUE="${CATALOGUE}" CURL_LOG="${CURL_LOG}" \
        GENTIAN_DEPLOYMENTS_PATH="${CHECKOUT}" GENTIAN_DEPLOYMENTS_CLUSTER_ID="${CLUSTER}" KERNEL_DOMAIN="k.example.test" \
        GENTIAN_STORE_CATALOGUE_URL="${BASE}" SCRIPT="${script}" GENTIAN_NO_EXTRA_SERVICES=0 "$@" \
        bash -c 'source "${SCRIPT_DIR}/scripts/lib/load.sh" >/dev/null 2>&1; trap - ERR; set +e; eval "${SCRIPT}"' 2>&1 < /dev/null
}
# shellcheck disable=SC2016 # literal text, not for this shell to expand
scaffold() { run '_scaffold_default_profiles '"${CLUSTER}"'; echo "rc=$?"; printf "%s" "${_GENTIAN_DEFAULT_PROFILE_NOTES}"' "$@"; }
tree() { (cd "${CHECKOUT}" && find . -type f | sort | while IFS= read -r f; do printf '%s %s\n' "$(sha "${f}")" "${f}"; done); }
nothing_written() { [[ ! -e "${DIR}/operations-console-ee.yaml" && ! -e "${DIR}/operations-console-ee.bundle.yaml" && "$(cat "${DIR}/kustomization.yaml")" == "${EMPTY_KUSTOMIZATION}" ]]; }
fetched() { grep -qxF "$1" "${CURL_LOG}"; }
carried() { sed -n 's/^    gentianos.io\/profile-bundle: "\(.*\)"$/\1/p' "$1" | openssl base64 -d -A; }

echo ""
echo "The default profile is placed only at a digest somebody stated"
echo ""

# --- the index's digest matches ----------------------------------------------
new_world; publish operations-console-ee 1.0.0
DIGEST="sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* ]] && cmp -s "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml"; then
    ok "the file hashes to the digest the index lists: placed, byte for byte as served"
else
    bad "the file hashes to the digest the index lists: placed, byte for byte as served" "${out}"
fi
if carried "${DIR}/operations-console-ee.bundle.yaml" | cmp -s - "${CATALOGUE}/profiles/operations-console-ee.yaml" \
    && grep -qx '    gentianos.io/catalogue-origin: cluster/cat-example-test' "${DIR}/operations-console-ee.bundle.yaml"; then
    ok "beside it the bundle: the same bytes, and the catalog it came from as its origin"
else
    bad "beside it the bundle: the same bytes, and the catalogue it came from as its origin" "$(cat "${DIR}/operations-console-ee.bundle.yaml" 2>&1)"
fi
if [[ "$(cat "${DIR}/kustomization.yaml")" == "apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- operations-console-ee.yaml
- $(build_of operations-console-ee "${CATALOGUE}/profiles/operations-console-ee.yaml")
patches:
- path: operations-console-ee.bundle.yaml" && -f "${DIR}/$(build_of operations-console-ee "${CATALOGUE}/profiles/operations-console-ee.yaml")" ]]; then
    ok "the kustomization lists the profile as a resource and its bundle as a patch"
else
    bad "the kustomization lists the profile as a resource and its bundle as a patch" "$(cat "${DIR}/kustomization.yaml")"
fi
if [[ "${out}" == *"Default profile operations-console-ee: ${DIGEST}, listed by the index of ${BASE}."* && "${out}" == *"Fetched from ${URL}; recorded as cluster/cat-example-test."* ]]; then
    ok "what goes into the commit says the digest, that the index stated it, the address and the origin"
else
    bad "what goes into the commit says the digest, that the index stated it, the address and the origin" "${out}"
fi
if fetched "${BASE}/index.yaml" && fetched "${URL}" && [[ "$(wc -l < "${CURL_LOG}" | tr -d ' ')" == "7" ]] \
    && [[ "$(grep -c '/profiles/' "${CURL_LOG}")" == "1" ]]; then
    ok "the index, then the profile; for the five extra services the index does not list, the index alone"
else
    bad "the index, then the profile; for the five extra services the index does not list, the index alone" "$(cat "${CURL_LOG}")"
fi

# A second run.
before="$(tree)"; : > "${CURL_LOG}"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"unchanged"* && "$(tree)" == "${before}" ]] && ! fetched "${URL}"; then
    ok "run again: nothing changes, and the profile is not fetched a second time"
else
    bad "run again: nothing changes, and the profile is not fetched a second time" "${out}"
fi

# --- the catalog declared on the claim --------------------------------------
new_world; publish operations-console-ee 1.0.0
printf 'spec:\n  catalogue:\n    sources:\n      - name: gentian\n        url: https://elsewhere.example.test\n      - name: second\n        url: %s/\n' \
    "${BASE}" > "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims/cluster.yaml"
out="$(scaffold)"
if grep -qx '    gentianos.io/catalogue-origin: cluster/cat-example-test' "${DIR}/operations-console-ee.bundle.yaml" 2>/dev/null; then
    ok "an extra service from the store's catalog records the address's own name, whatever the claim names it"
else
    bad "an extra service from the store's catalog records the address's own name, whatever the claim names it" "${out}"
fi
# Any other default profile still takes the name the claim gives its catalog.
new_world; publish in-house-tool 1.0.0
printf 'spec:\n  catalogue:\n    sources:\n      - name: second\n        url: %s/\n' \
    "${BASE}" > "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims/cluster.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${BASE}/profiles/in-house-tool.yaml")"
if grep -qx '    gentianos.io/catalogue-origin: cluster/second' "${DIR}/in-house-tool.bundle.yaml" 2>/dev/null; then
    ok "a default profile that is not an extra service: the catalog the claim declares at that address gives the origin its name"
else
    bad "a default profile that is not an extra service: the catalog the claim declares at that address gives the origin its name" "${out}"
fi

# --- mismatch -------------------------------------------------------------------
new_world; publish operations-console-ee 1.0.0
profile operations-console-ee 6.6.6 > "${CATALOGUE}/profiles/operations-console-ee.yaml"   # the index still states 1.0.0's digest
out="$(scaffold)"
if [[ "${out}" == *"rc=1"* ]] && nothing_written; then
    ok "the file does not hash to the digest the index lists: the step stops, and nothing was written"
else
    bad "the file does not hash to the digest the index lists: the step stops, and nothing was written" "${out}$(ls "${DIR}")"
fi
if [[ "${out}" == *"is not the build listed by the index of ${BASE}"* && "${out}" == *"nothing was written"* \
      && "${out}" == *"GENTIAN_DEFAULT_PROFILES= (empty)"* && "${out}" != *"$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"* ]]; then
    ok "it says which digest was wanted and how to go on -- and not the digest of what was served"
else
    bad "it says which digest was wanted and how to go on -- and not the digest of what was served" "${out}"
fi
out="$(run 'scaffold_ok() { _scaffold_default_profiles '"${CLUSTER}"' || return 1; echo COMMITTED; }; scaffold_ok; echo "rc=$?"')"
if [[ "${out}" == *"rc=1"* && "${out}" != *"COMMITTED"* ]]; then
    ok "the caller, written as step 0 calls it, does not go on to the commit"
else
    bad "the caller, written as step 0 calls it, does not go on to the commit" "${out}"
fi
# shellcheck disable=SC2016 # literal text, not for this shell to expand
if grep -q '_scaffold_default_profiles "${cluster}" || return 1' "${REPO}/scripts/lib/bootstrap.sh"; then
    ok "step 0 calls it that way"
else
    bad "step 0 calls it that way"
fi

# --- unreachable ----------------------------------------------------------------
new_world; publish operations-console-ee 1.0.0; touch "${CATALOGUE}/.down"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"cannot be reached"* && "${out}" == *"The install goes on without it"* ]] && nothing_written; then
    ok "the catalog does not answer: a warning, nothing written, and the install goes on"
else
    bad "the catalogue does not answer: a warning, nothing written, and the install goes on" "${out}"
fi
rm "${CATALOGUE}/.down"; touch "${CATALOGUE}/.broken"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"cannot be reached"* ]] && nothing_written; then
    ok "it answers 503: the same"
else
    bad "it answers 503: the same" "${out}"
fi

# --- pinned ---------------------------------------------------------------------
new_world; publish operations-console-ee 1.0.0 "$(printf '0%.0s' {1..64})"   # an index that states another digest
ACTUAL="sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL}@${ACTUAL}")"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.yaml" && "${out}" == *"The pin is what is required"* \
      && "${out}" == *"Default profile operations-console-ee: ${ACTUAL}, pinned in GENTIAN_DEFAULT_PROFILES."* ]]; then
    ok "pinned, and the file hashes to the pin: placed, though the index states another digest, and recorded as pinned"
else
    bad "pinned, and the file hashes to the pin: placed, though the index states another digest, and recorded as pinned" "${out}"
fi
new_world; publish operations-console-ee 1.0.0   # the index agrees with the file
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL}@sha256:$(printf '1%.0s' {1..64})")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"is not the build pinned in GENTIAN_DEFAULT_PROFILES"* && "${out}" == *"move the pin"* ]] && nothing_written; then
    ok "pinned, and the file does not hash to the pin: stops, though the index would have accepted it"
else
    bad "pinned, and the file does not hash to the pin: stops, though the index would have accepted it" "${out}"
fi
: > "${CURL_LOG}"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL}@sha256:abc")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"is not sha256:<64 hex digits>"* ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "a pin that is not a sha256 digest: stops before anything is asked of the catalog"
else
    bad "a pin that is not a sha256 digest: stops before anything is asked of the catalogue" "${out}"
fi

# --- the index lacks the entry ---------------------------------------------------
new_world; publish something-else 1.0.0; profile operations-console-ee 1.0.0 > "${CATALOGUE}/profiles/operations-console-ee.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL}")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"lists no entry named operations-console-ee"* && "${out}" == *"@sha256:<digest>"* ]] && nothing_written && ! fetched "${URL}"; then
    ok "the index does not list the entry: stops, the file is not even fetched, and it says how to pin"
else
    bad "the index does not list the entry: stops, the file is not even fetched, and it says how to pin" "${out}"
fi
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL}@sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")")"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.bundle.yaml" ]]; then
    ok "the same catalog with a pin: placed at the pin"
else
    bad "the same catalogue with a pin: placed at the pin" "${out}"
fi
new_world; profile operations-console-ee 1.0.0 > "${CATALOGUE}/profiles/operations-console-ee.yaml"   # no index.yaml at all
out="$(scaffold)"
if [[ "${out}" == *"rc=1"* && "${out}" == *"answered 404"* ]] && nothing_written; then
    ok "a catalog with no index: stops"
else
    bad "a catalogue with no index: stops" "${out}"
fi
new_world; publish operations-console-ee 1.0.0; rm "${CATALOGUE}/profiles/operations-console-ee.yaml"
out="$(scaffold)"
if [[ "${out}" == *"rc=1"* && "${out}" == *"does not serve the file"* ]] && nothing_written; then
    ok "the index lists it and the catalog does not serve it: stops"
else
    bad "the index lists it and the catalogue does not serve it: stops" "${out}"
fi

# --- an existing definition -----------------------------------------------------
# An extra service this installer placed from the store's catalog follows
# the catalogue: the build its index lists now replaces the one recorded.
new_world; publish operations-console-ee 1.0.0
scaffold >/dev/null
OLD="sha256:$(sha "${DIR}/operations-console-ee.yaml")"
OLD_BUILD="$(build_of operations-console-ee "${DIR}/operations-console-ee.yaml")"
publish operations-console-ee 2.0.0   # the catalog moves on
NEW="sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* ]] && cmp -s "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml" \
    && carried "${DIR}/operations-console-ee.bundle.yaml" | cmp -s - "${CATALOGUE}/profiles/operations-console-ee.yaml" \
    && grep -qxF -- "- $(build_of operations-console-ee "${DIR}/operations-console-ee.yaml")" "${DIR}/kustomization.yaml" \
    && grep -qxF -- "- ${OLD_BUILD}" "${DIR}/kustomization.yaml"; then
    ok "an extra service placed from the store's catalog follows it: the listed build replaces the recorded one, the old build stays"
else
    bad "an extra service placed from the store's catalogue follows it: the listed build replaces the recorded one, the old build stays" "${out}"
fi
if [[ "$(grep -c "follows the store's catalogue: ${OLD:0:19} replaced by ${NEW:0:19}" <<< "${out}")" == "1" \
      && "${out}" == *"Replaces ${OLD}: an extra service follows the catalogue of the store."* && "${out}" != *"kept as it is"* ]]; then
    ok "it says so in one line, and the commit records what was replaced"
else
    bad "it says so in one line, and the commit records what was replaced" "${out}"
fi

# One recorded from anywhere else -- an install through the director from
# another catalogue -- is somebody's decision, and is kept.
new_world; publish operations-console-ee 1.0.0
scaffold >/dev/null
sed 's|gentianos.io/catalogue-origin: .*|gentianos.io/catalogue-origin: cluster/in-house|' "${DIR}/operations-console-ee.bundle.yaml" > "${WORLD}/bundle.tmp"
cat "${WORLD}/bundle.tmp" > "${DIR}/operations-console-ee.bundle.yaml"
OLD="sha256:$(sha "${DIR}/operations-console-ee.yaml")"
publish operations-console-ee 2.0.0   # the catalog moves on
NEW="sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"
before="$(tree)"; : > "${CURL_LOG}"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "$(tree)" == "${before}" ]] && ! fetched "${URL}"; then
    ok "the definition holds a build other than the index now lists: kept, byte for byte, and nothing is fetched over it"
else
    bad "the definition holds a build other than the index now lists: kept, byte for byte, and nothing is fetched over it" "${out}"
fi
if [[ "${out}" == *"recorded:  ${OLD} (cluster/in-house)"* && "${out}" == *"wanted:    ${NEW}"* && "${out}" == *"kept as it is"* \
      && "${out}" == *"kubectl gentian apps install"* && "${out}" != *"Default profile operations-console-ee: sha256"* ]]; then
    ok "it reports both digests, that it was kept, and how to move to the new build -- and records nothing for the commit"
else
    bad "it reports both digests, that it was kept, and how to move to the new build -- and records nothing for the commit" "${out}"
fi
touch "${CATALOGUE}/.down"; : > "${CURL_LOG}"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"stays as the cluster's definition has it"* && "$(tree)" == "${before}" ]]; then
    ok "and with the catalog unreachable it stays as it is"
else
    bad "and with the catalogue unreachable it stays as it is" "${out}"
fi

# Recorded by an earlier run under the name a claim source gave the store's
# catalog, or its develop channel: still the store's, and it follows.
for case in "aluvian:${BASE}/" "aluvian:${BASE}/develop" "store:${BASE}/develop/"; do
    source_name="${case%%:*}"; source_url="${case#*:}"
    new_world; publish operations-console-ee 1.0.0
    scaffold >/dev/null
    printf 'spec:\n  catalogue:\n    sources:\n      - name: %s\n        url: %s\n' \
        "${source_name}" "${source_url}" > "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims/cluster.yaml"
    sed "s|gentianos.io/catalogue-origin: .*|gentianos.io/catalogue-origin: cluster/${source_name}|" "${DIR}/operations-console-ee.bundle.yaml" > "${WORLD}/bundle.tmp"
    cat "${WORLD}/bundle.tmp" > "${DIR}/operations-console-ee.bundle.yaml"
    publish operations-console-ee 2.0.0   # the catalog moves on
    out="$(scaffold)"
    if [[ "${out}" == *"rc=0"* && "${out}" == *"follows the store's catalogue"* ]] \
        && cmp -s "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml" \
        && grep -qx '    gentianos.io/catalogue-origin: cluster/cat-example-test' "${DIR}/operations-console-ee.bundle.yaml"; then
        ok "recorded as cluster/${source_name}, a claim source at ${source_url}: follows the catalog, and is recorded under the address's name"
    else
        bad "recorded as cluster/${source_name}, a claim source at ${source_url}: follows the catalog, and is recorded under the address's name" "${out}"
    fi
done
# A source the claim no longer has, or that points at another catalog, says
# nothing about the store: kept.
for claim_sources in "" "      - name: aluvian\n        url: https://elsewhere.example.test/develop\n"; do
    new_world; publish operations-console-ee 1.0.0
    scaffold >/dev/null
    printf 'spec:\n  catalogue:\n    sources:\n%b' "${claim_sources:-      []\n}" > "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims/cluster.yaml"
    sed 's|gentianos.io/catalogue-origin: .*|gentianos.io/catalogue-origin: cluster/aluvian|' "${DIR}/operations-console-ee.bundle.yaml" > "${WORLD}/bundle.tmp"
    cat "${WORLD}/bundle.tmp" > "${DIR}/operations-console-ee.bundle.yaml"
    publish operations-console-ee 2.0.0
    what="a source the claim does not have"; [[ -n "${claim_sources}" ]] && what="a source at another catalog"
    before="$(tree)"
    out="$(scaffold)"
    if [[ "${out}" == *"rc=0"* && "${out}" == *"kept as it is"* && "$(tree)" == "${before}" ]]; then
        ok "recorded as cluster/aluvian, ${what}: kept"
    else
        bad "recorded as cluster/aluvian, ${what}: kept" "${out}"
    fi
done

# A definition from an installer that recorded nothing.
new_world; publish operations-console-ee 1.0.0
mkdir -p "${DIR}"
cp "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml"
printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- operations-console-ee.yaml\n' > "${DIR}/kustomization.yaml"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.bundle.yaml" ]] && cmp -s "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml" \
    && ! fetched "${URL}" && [[ "$(grep -c 'operations-console-ee' "${DIR}/kustomization.yaml")" == "3" ]]; then
    ok "an earlier installer's copy with no record, the same bytes as the index lists: the record is added, the profile untouched"
else
    bad "an earlier installer's copy with no record, the same bytes as the index lists: the record is added, the profile untouched" "${out}"
fi
new_world; publish operations-console-ee 2.0.0
mkdir -p "${DIR}"
profile operations-console-ee 1.0.0 > "${DIR}/operations-console-ee.yaml"
printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- operations-console-ee.yaml\n' > "${DIR}/kustomization.yaml"
STALE="sha256:$(sha "${DIR}/operations-console-ee.yaml")"
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"It replaces the copy an earlier install wrote with no digest (${STALE})"* ]] \
    && cmp -s "${CATALOGUE}/profiles/operations-console-ee.yaml" "${DIR}/operations-console-ee.yaml" && [[ -f "${DIR}/operations-console-ee.bundle.yaml" ]]; then
    ok "an earlier installer's copy that is another build, with no record: replaced by the verified build, as it always was, and said"
else
    bad "an earlier installer's copy that is another build, with no record: replaced by the verified build, as it always was, and said" "${out}"
fi
# The same copy, and a catalog whose file does not hash to its index.
new_world; publish operations-console-ee 2.0.0
mkdir -p "${DIR}"
profile operations-console-ee 1.0.0 > "${DIR}/operations-console-ee.yaml"
printf 'apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- operations-console-ee.yaml\n' > "${DIR}/kustomization.yaml"
profile operations-console-ee 6.6.6 > "${CATALOGUE}/profiles/operations-console-ee.yaml"
before="$(tree)"
out="$(scaffold)"
if [[ "${out}" == *"rc=1"* && "$(tree)" == "${before}" ]]; then
    ok "and it is not replaced by a file that does not hash to the digest: the step stops, the copy untouched"
else
    bad "and it is not replaced by a file that does not hash to the digest: the step stops, the copy untouched" "${out}"
fi

# --- under the installer's own shell options -------------------------------------
# Every check above runs the library with errexit off, to read a return code.
# The installer runs it under `set -euo pipefail`, where a command that merely
# answers "no" outside a condition ends the run without a word.
strict() {
    local script="$1"; shift
    # shellcheck disable=SC2016 # the inner script is for the child shell to expand
    env -i HOME="${SB}/home" PATH="${BIN}:${PATH}" SCRIPT_DIR="${REPO}" CATALOGUE="${CATALOGUE}" CURL_LOG="${CURL_LOG}" \
        GENTIAN_DEPLOYMENTS_PATH="${CHECKOUT}" GENTIAN_DEPLOYMENTS_CLUSTER_ID="${CLUSTER}" KERNEL_DOMAIN="k.example.test" \
        GENTIAN_STORE_CATALOGUE_URL="${BASE}" SCRIPT="${script}" GENTIAN_NO_EXTRA_SERVICES=0 "$@" \
        bash -c 'source "${SCRIPT_DIR}/scripts/lib/load.sh" >/dev/null 2>&1; trap - ERR; set -euo pipefail; eval "${SCRIPT}"' 2>&1 < /dev/null
}
new_world; publish operations-console-ee 1.0.0
out="$(strict '_scaffold_default_profiles '"${CLUSTER}"'; echo "reached the end"')"
if [[ "${out}" == *"reached the end"* && -f "${DIR}/operations-console-ee.bundle.yaml" ]]; then
    ok "under set -euo pipefail: a profile is placed and the run goes on"
else
    bad "under set -euo pipefail: a profile is placed and the run goes on" "${out}"
fi
out="$(strict '_scaffold_default_profiles '"${CLUSTER}"'; echo "reached the end"')"
if [[ "${out}" == *"unchanged"* && "${out}" == *"reached the end"* ]]; then
    ok "under set -euo pipefail: a second run finds it unchanged and goes on"
else
    bad "under set -euo pipefail: a second run finds it unchanged and goes on" "${out}"
fi
publish operations-console-ee 2.0.0
out="$(strict '_scaffold_default_profiles '"${CLUSTER}"'; echo "reached the end"')"
if [[ "${out}" == *"follows the store's catalogue"* && "${out}" == *"reached the end"* ]]; then
    ok "under set -euo pipefail: an extra service moves to the build the catalog lists and the run goes on"
else
    bad "under set -euo pipefail: an extra service moves to the build the catalogue lists and the run goes on" "${out}"
fi
touch "${CATALOGUE}/.down"
out="$(strict '_scaffold_default_profiles '"${CLUSTER}"'; echo "reached the end"')"
if [[ "${out}" == *"cannot be reached"* && "${out}" == *"reached the end"* ]]; then
    ok "under set -euo pipefail: an unreachable catalog is a warning and the run goes on"
else
    bad "under set -euo pipefail: an unreachable catalogue is a warning and the run goes on" "${out}"
fi
out="$(strict 'preview_default_profiles '"${CLUSTER}"'; echo "reached the end"' GENTIAN_DRY_RUN=1)"
if [[ "${out}" == *"Would read"* && "${out}" == *"reached the end"* ]]; then
    ok "under set -euo pipefail: the preview goes on"
else
    bad "under set -euo pipefail: the preview goes on" "${out}"
fi

# --- entries that are not a catalog address -----------------------------------
new_world; publish operations-console-ee 1.0.0
profile operations-console-ee 1.0.0 > "${WORLD}/local.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${WORLD}/local.yaml")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"is not an https address"* && "${out}" == *"remove the line from install.env"* \
      && "${out}" == *"@sha256:<digest>"* ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "a local file: refused, with the three things to do instead, and nothing is fetched or written"
else
    bad "a local file: refused, with the three things to do instead, and nothing is fetched or written" "${out}"
fi
out="$(scaffold GENTIAN_DEFAULT_PROFILES="http://cat.example.test/profiles/operations-console-ee.yaml")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"is not an https address"* ]] && nothing_written; then
    ok "an http address: refused"
else
    bad "an http address: refused" "${out}"
fi
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${BASE}/operations-console-ee.yaml")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"is not a profile in a catalogue"* ]] && nothing_written; then
    ok "an https address that is not <catalogue>/profiles/<name>.yaml: refused"
else
    bad "an https address that is not <catalogue>/profiles/<name>.yaml: refused" "${out}"
fi
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${BASE}/profiles/desktop.yaml")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"which the platform ships itself"* ]] && nothing_written; then
    ok "the name of a profile the platform ships: refused"
else
    bad "the name of a profile the platform ships: refused" "${out}"
fi
out="$(scaffold GENTIAN_DEFAULT_PROFILES=)"
if [[ "${out}" == "rc=0" ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "GENTIAN_DEFAULT_PROFILES set empty: none, and nothing is asked"
else
    bad "GENTIAN_DEFAULT_PROFILES set empty: none, and nothing is asked" "${out}"
fi
out="$(scaffold GENTIAN_DISABLE_API_EXTENSIONS=1)"
if [[ "${out}" == *"rc=0"* ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "--disable-api-extensions: none, and nothing is asked"
else
    bad "--disable-api-extensions: none, and nothing is asked" "${out}"
fi

# --- a bundle with companions -------------------------------------------------
new_world
{
    profile notes 1.0.0
    printf -- '---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: notes.files\n  labels:\n    gentianos.io/profile-name: notes\n    gentianos.io/asset: files\ndata:\n  a.txt: "a"\n'
} > "${CATALOGUE}/profiles/notes.yaml"
printf 'entries:\n- name: notes\n  digest: sha256:%s\n' "$(sha "${CATALOGUE}/profiles/notes.yaml")" > "${CATALOGUE}/index.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${BASE}/profiles/notes.yaml")"
if [[ "${out}" == *"rc=0"* ]] && cmp -s "${CATALOGUE}/profiles/notes.yaml" "${DIR}/notes.yaml" \
    && carried "${DIR}/notes.bundle.yaml" | cmp -s - "${CATALOGUE}/profiles/notes.yaml" \
    && [[ "$(grep -c '^- ' "${DIR}/kustomization.yaml")" == "3" ]]; then
    ok "a profile with a companion: the file is written whole, once, and the bundle carries all of it"
else
    bad "a profile with a companion: the file is written whole, once, and the bundle carries all of it" "${out}"
fi
new_world
{
    profile notes 1.0.0
    printf -- '---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: notes.all\nroleRef:\n  kind: ClusterRole\n  name: cluster-admin\n'
} > "${CATALOGUE}/profiles/notes.yaml"
printf 'entries:\n- name: notes\n  digest: sha256:%s\n' "$(sha "${CATALOGUE}/profiles/notes.yaml")" > "${CATALOGUE}/index.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${BASE}/profiles/notes.yaml")"
if [[ "${out}" == *"rc=1"* && "${out}" == *"ClusterRoleBinding"* && "${out}" == *"not a kind a bundle may hold"* && ! -e "${DIR}/notes.yaml" ]]; then
    ok "a file at the right digest that holds a kind no bundle may hold: refused, nothing written"
else
    bad "a file at the right digest that holds a kind no bundle may hold: refused, nothing written" "${out}"
fi

# --- two entries ------------------------------------------------------------------
new_world; publish operations-console-ee 1.0.0
profile notes 1.0.0 > "${CATALOGUE}/profiles/notes.yaml"
printf -- '- name: notes\n  digest: sha256:%s\n' "$(sha "${CATALOGUE}/profiles/notes.yaml")" >> "${CATALOGUE}/index.yaml"
out="$(scaffold GENTIAN_DEFAULT_PROFILES="${URL} , ${BASE}/profiles/notes.yaml")"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.bundle.yaml" && -f "${DIR}/notes.bundle.yaml" ]] \
    && [[ "$(cat "${DIR}/kustomization.yaml")" == "apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
- operations-console-ee.yaml
- $(build_of operations-console-ee "${CATALOGUE}/profiles/operations-console-ee.yaml")
- notes.yaml
- $(build_of notes "${CATALOGUE}/profiles/notes.yaml")
patches:
- path: operations-console-ee.bundle.yaml
- path: notes.bundle.yaml" ]]; then
    ok "two entries, comma separated: both placed, each listed once"
else
    bad "two entries, comma separated: both placed, each listed once" "${out}$(cat "${DIR}/kustomization.yaml" 2>&1)"
fi

# --- --dry-run ------------------------------------------------------------------
new_world; publish operations-console-ee 1.0.0
mkdir -p "${DIR}"; printf '%s\n' "${EMPTY_KUSTOMIZATION}" > "${DIR}/kustomization.yaml"
before="$(tree)"
out="$(run 'preview_default_profiles '"${CLUSTER}"'; echo "rc=$?"' GENTIAN_DRY_RUN=1)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"Would read ${BASE}/index.yaml and place operations-console-ee only if"*"hashes to the digest it lists"* \
      && "$(tree)" == "${before}" && ! -s "${CURL_LOG}" ]]; then
    ok "--dry-run: says what an install would do, asks no catalog and writes nothing"
else
    bad "--dry-run: says what an install would do, asks no catalogue and writes nothing" "${out}"
fi
out="$(run 'preview_default_profiles '"${CLUSTER}"'; echo "rc=$?"' GENTIAN_DRY_RUN=1 GENTIAN_DEFAULT_PROFILES="${URL}@sha256:$(printf 'a%.0s' {1..64}),${WORLD}/local.yaml")"
if [[ "${out}" == *"rc=0"* && "${out}" == *"hashes to the pinned sha256:aaaa"* && "${out}" == *"is not an https address"* \
      && "${out}" == *"Would stop at step 0"* && "$(tree)" == "${before}" && ! -s "${CURL_LOG}" ]]; then
    ok "--dry-run: a pin is named, and an entry an install would stop on is said to be one"
else
    bad "--dry-run: a pin is named, and an entry an install would stop on is said to be one" "${out}"
fi
# shellcheck disable=SC2016 # literal text, not for this shell to expand
if grep -q 'preview_default_profiles "${cluster}"' "${REPO}/scripts/lib/bootstrap.sh"; then
    ok "the read-only path of step 0 calls the preview"
else
    bad "the read-only path of step 0 calls the preview"
fi

# --- the signed commit ---------------------------------------------------------
if command -v gpg >/dev/null 2>&1; then
    new_world; publish operations-console-ee 1.0.0
    DIGEST="sha256:$(sha "${CATALOGUE}/profiles/operations-console-ee.yaml")"
    g() { git -c user.name=t -c user.email=t@t -c init.defaultBranch=main -c commit.gpgsign=false "$@" >/dev/null 2>&1; }
    rm -rf "${CHECKOUT}"
    g init --bare -b main "${WORLD}/origin.git"
    g clone "${WORLD}/origin.git" "${CHECKOUT}"
    g -C "${CHECKOUT}" checkout -b main
    mkdir -p "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims" "${CHECKOUT}/clusters/${CLUSTER}/tenants/platform" "${GPGHOME}"
    chmod 700 "${GPGHOME}"
    : > "${CHECKOUT}/clusters/${CLUSTER}/tenants/platform/kustomization.yaml"
    gpg --homedir "${GPGHOME}" --batch --yes --quiet --pinentry-mode loopback --passphrase '' \
        --quick-generate-key "Gentian break-glass (${CLUSTER}) <gentian-break-glass@k.example.test>" ed25519 sign never >/dev/null 2>&1
    out="$(run '_scaffold_default_profiles '"${CLUSTER}"' && gentian_commit_cluster_deployment "'"${CHECKOUT}/clusters/${CLUSTER}/kernel"'" '"${CLUSTER}"'; echo "rc=$?"' \
        GENTIAN_GPG_HOME="${GPGHOME}" TENANCY_MODE=multi)"
    message="$(git --git-dir "${WORLD}/origin.git" log -1 --format=%B main 2>/dev/null)"
    signer="$(git --git-dir "${WORLD}/origin.git" log -1 --format=%GK main 2>/dev/null)"
    if [[ "${out}" == *"rc=0"* && "${message}" == *"Default profile operations-console-ee: ${DIGEST}, listed by the index of ${BASE}."* \
          && "${message}" == *"Fetched from ${URL}; recorded as cluster/cat-example-test."* ]]; then
        ok "the commit that carries the profile says its digest, who stated it, the address and the origin"
    else
        bad "the commit that carries the profile says its digest, who stated it, the address and the origin" "${out}"$'\n'"${message}"
    fi
    if [[ -n "${signer}" ]] && git --git-dir "${WORLD}/origin.git" show --stat --format= main | grep -q 'catalogue/operations-console-ee.bundle.yaml'; then
        ok "and it is signed, with the bundle in it"
    else
        bad "and it is signed, with the bundle in it" "signer: ${signer}"
    fi
else
    echo "  ${YELLOW}skipped${NC}: gpg is not installed; the signed commit is not exercised."
fi

# --- the extra services ----------------------------------------------------------
echo ""
echo "The extra services: placed unless asked not to; the enterprise ones on their own switch"
CLAIM_OF() { printf '%s' "${CHECKOUT}/clusters/${CLUSTER}/kernel/claims/cluster.yaml"; }

new_world; publish something-else 1.0.0
out="$(scaffold)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"lists no app-store-pe; that extra service is not placed"* ]] && nothing_written; then
    ok "the default list, at a catalog that lists none of them: warned, nothing placed, the install goes on"
else
    bad "the default list, at a catalogue that lists none of them: warned, nothing placed, the install goes on" "${out}"
fi

new_world; publish operations-console-ee 1.0.0
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=)"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.yaml" ]]; then
    ok "a run that says nothing, on a new cluster: the extra services are placed"
else
    bad "a run that says nothing, on a new cluster: the extra services are placed" "${out}"
fi

new_world; publish operations-console-ee 1.0.0
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES= GENTIAN_NO_ENTERPRISE_SERVICES=1)"
list="$(run '_default_profiles_configured '"${CLUSTER}" GENTIAN_NO_EXTRA_SERVICES= GENTIAN_NO_ENTERPRISE_SERVICES=1)"
if [[ "${out}" == *"rc=0"* ]] && nothing_written \
    && [[ "${list}" == *app-store-pe.yaml* && "${list}" == *aluvian-center-pe.yaml* && "${list}" != *-ee.yaml* ]]; then
    ok "--no-enterprise-services: the App Store app and the Aluvian Center, none of the enterprise services"
else
    bad "--no-enterprise-services: the App Store app and the Aluvian Center, none of the enterprise services" "${out}"$'\n'"${list}"
fi
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=)"
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES= GENTIAN_NO_ENTERPRISE_SERVICES=1)"
if [[ "${out}" == *"removed operations-console-ee from the cluster's catalogue"* && ! -e "${DIR}/operations-console-ee.yaml" ]]; then
    ok "and a later run with it takes a placed enterprise service away again"
else
    bad "and a later run with it takes a placed enterprise service away again" "${out}"
fi

# A cluster that has them: a run that says nothing keeps them, and a claim
# that records nothing is left as it is.
new_world; publish operations-console-ee 1.0.0
scaffold >/dev/null
printf 'spec:\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=)"
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES= >/dev/null
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.yaml" ]] && [[ "$(cat "$(CLAIM_OF)")" == $'spec:\n  catalogue:\n    sources: []' ]]; then
    ok "a run that says nothing keeps them, and a claim that records nothing is not written"
else
    bad "a run that says nothing keeps them, and a claim that records nothing is not written" "${out}"$'\n'"$(cat "$(CLAIM_OF)")"
fi

new_world; publish operations-console-ee 1.0.0
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=1)"
if [[ "${out}" == *"rc=0"* ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "--no-extra-services: nothing placed, the catalog not asked"
else
    bad "--no-extra-services: nothing placed, the catalogue not asked" "${out}"$'\n'"$(cat "${CURL_LOG}")"
fi

new_world; publish operations-console-ee 1.0.0
printf 'spec:\n  catalogue:\n    extraServices: false\n    sources: []\n' > "$(CLAIM_OF)"
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=)"
if [[ "${out}" == *"rc=0"* ]] && nothing_written; then
    ok "a claim that records extraServices: false keeps them out on a run without the flag"
else
    bad "a claim that records extraServices: false keeps them out on a run without the flag" "${out}"
fi
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=0)"
if [[ "${out}" == *"rc=0"* && -f "${DIR}/operations-console-ee.yaml" ]]; then
    ok "--extra-services places them all the same"
else
    bad "--extra-services places them all the same" "${out}"
fi
out="$(scaffold GENTIAN_NO_EXTRA_SERVICES=1)"
if [[ "${out}" == *"rc=0"* && "${out}" == *"removed operations-console-ee from the cluster's catalogue"* ]] \
    && [[ ! -e "${DIR}/operations-console-ee.yaml" && ! -e "${DIR}/operations-console-ee.bundle.yaml" ]] \
    && ! grep -q 'operations-console-ee.yaml\|operations-console-ee.bundle.yaml' "${DIR}/kustomization.yaml" \
    && grep -q '^- builds/operations-console-ee-' "${DIR}/kustomization.yaml" \
    && grep -qx 'patches: \[\]' "${DIR}/kustomization.yaml"; then
    ok "a later run with the flag takes a placed one away again: profile, bundle and their lines; the build stays"
else
    bad "a later run with the flag takes a placed one away again: profile, bundle and their lines; the build stays" "${out}"$'\n'"$(cat "${DIR}/kustomization.yaml")"
fi

# --no-usage-statistics says no extra services as well, and is recorded the
# same way.
new_world; publish operations-console-ee 1.0.0
out="$(scaffold GENTIAN_NO_USAGE_STATISTICS=1)"
if [[ "${out}" == *"rc=0"* ]] && nothing_written && [[ ! -s "${CURL_LOG}" ]]; then
    ok "--no-usage-statistics: no extra service placed, the catalog not asked"
else
    bad "--no-usage-statistics: no extra service placed, the catalogue not asked" "${out}"$'\n'"$(cat "${CURL_LOG}")"
fi
printf 'spec:\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS=1 >/dev/null
if [[ "$(grep -c '^    extraServices: false$' "$(CLAIM_OF)")" == "1" ]]; then
    ok "--no-usage-statistics is recorded on the claim as no extra services"
else
    bad "--no-usage-statistics is recorded on the claim as no extra services" "$(cat "$(CLAIM_OF)")"
fi

# Whether the cluster reports is the claim's (spec.usageStatistics.enabled):
# the flag is written there, and a run without it reads it back.
new_world
printf 'spec:\n  kernelDomain: k.example.test\n' > "$(CLAIM_OF)"
run '_claim_record_usage_statistics "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS= >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == $'spec:\n  kernelDomain: k.example.test' && "$(run gentian_usage_statistics_enabled GENTIAN_NO_USAGE_STATISTICS=)" == "true" ]]; then
    ok "usage statistics: a run that says nothing writes nothing, and a claim that records nothing reports"
else
    bad "usage statistics: a run that says nothing writes nothing, and a claim that records nothing reports" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_usage_statistics "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS=1 >/dev/null
run '_claim_record_usage_statistics "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS=1 >/dev/null
if [[ "$(grep -c '^  usageStatistics:$' "$(CLAIM_OF)")" == "1" && "$(grep -c '^    enabled: false$' "$(CLAIM_OF)")" == "1" &&
      "$(run gentian_usage_statistics_enabled GENTIAN_NO_USAGE_STATISTICS=)" == "false" &&
      "$(run 'gentian_extra_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS= GENTIAN_NO_EXTRA_SERVICES=)" == "false" ]]; then
    ok "usage statistics: --no-usage-statistics is recorded on the claim, once, and a later run without the flag keeps it"
else
    bad "usage statistics: --no-usage-statistics is recorded on the claim, once, and a later run without the flag keeps it" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_usage_statistics "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS=0 >/dev/null
if [[ "$(grep -c '^    enabled: true$' "$(CLAIM_OF)")" == "1" && "$(grep -c 'enabled: false\|no-usage-statistics' "$(CLAIM_OF)")" == "0" &&
      "$(run gentian_usage_statistics_enabled GENTIAN_NO_USAGE_STATISTICS=)" == "true" ]]; then
    ok "usage statistics: GENTIAN_NO_USAGE_STATISTICS=0 over a recorded off is recorded as on"
else
    bad "usage statistics: GENTIAN_NO_USAGE_STATISTICS=0 over a recorded off is recorded as on" "$(cat "$(CLAIM_OF)")"
fi
# A cluster whose operator Application says off, and a claim that does not
# say: the off is written into the claim, an address of its own stays.
printf 'spec:\n  kernelDomain: k.example.test\n  usageStatistics:\n    url: https://reports.example.test/r\n  size: small\n' > "$(CLAIM_OF)"
printf '#!/usr/bin/env bash\ncase "$*" in *usageStatistics.enabled*) printf false ;; esac\n' > "${BIN}/kubectl"; chmod +x "${BIN}/kubectl"
run '_claim_record_usage_statistics "'"$(CLAIM_OF)"'"' GENTIAN_NO_USAGE_STATISTICS= >/dev/null
rm -f "${BIN}/kubectl"
if [[ "$(grep -A4 '^  usageStatistics:$' "$(CLAIM_OF)" | grep -c '^    enabled: false$\|^    url: https://reports.example.test/r$')" == "2" &&
      "$(tail -1 "$(CLAIM_OF)")" == "  size: small" ]]; then
    ok "usage statistics: an off the cluster holds and the claim does not is written into the claim, beside what the section says"
else
    bad "usage statistics: an off the cluster holds and the claim does not is written into the claim, beside what the section says" "$(cat "$(CLAIM_OF)")"
fi

# The settings the bootstrap chart reads from the claim reach the steps that
# act on them: the claim says, this run's environment may say otherwise.
new_world
printf 'spec:\n  kernelDomain: k.example.test\n  identity:\n    kernelRealm: people\n  networkPolicies:\n    kernel: false\n  usageStatistics:\n    url: https://reports.example.test/r\n' > "$(CLAIM_OF)"
# shellcheck disable=SC2016 # for the child shell to expand
show='load_deployments_cluster_settings >/dev/null 2>&1; echo "${KERNEL_REALM:-} ${KERNEL_NETWORK_POLICIES:-} ${STORE_NETWORK_POLICIES:-} ${GENTIAN_USAGE_STATISTICS_URL:-}"'
out="$(run "${show}")"
if [[ "${out}" == "people false true https://reports.example.test/r" ]]; then
    ok "claim: the kernel realm, the network-policy switches and the report address are read from it, with the XRD's defaults"
else
    bad "claim: the kernel realm, the network-policy switches and the report address are read from it, with the XRD's defaults" "${out}"
fi
out="$(run "${show}" KERNEL_NETWORK_POLICIES=true KERNEL_REALM=other)"
if [[ "${out}" == "other true true https://reports.example.test/r" ]]; then
    ok "claim: what this run's environment says for one of them counts for the run"
else
    bad "claim: what this run's environment says for one of them counts for the run" "${out}"
fi

# The claim's record of the flag.
new_world
printf 'spec:\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
if [[ "$(grep -c '^    extraServices: false$' "$(CLAIM_OF)")" == "1" && "$(run 'gentian_extra_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "false" ]]; then
    ok "--no-extra-services is recorded on the claim, once"
else
    bad "--no-extra-services is recorded on the claim, once" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES= >/dev/null
if grep -q '^    extraServices: false$' "$(CLAIM_OF)"; then
    ok "a run that says nothing leaves the record"
else
    bad "a run that says nothing leaves the record" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_extra_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=0 >/dev/null
if [[ "$(grep -c 'extraServices' "$(CLAIM_OF)")" == "1" && "$(grep -c '^    extraServices: true$' "$(CLAIM_OF)")" == "1" ]] \
    && ! grep -q 'no-extra-services' "$(CLAIM_OF)" \
    && [[ "$(run 'gentian_extra_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "true" ]]; then
    ok "--extra-services replaces the record with extraServices: true, which a later run that says nothing follows"
else
    bad "--extra-services replaces the record with extraServices: true, which a later run that says nothing follows" "$(cat "$(CLAIM_OF)")"
fi
printf 'spec:\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"
if [[ "$(run 'gentian_extra_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "true" \
    && "$(run 'gentian_enterprise_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "true" ]]; then
    ok "a claim that records nothing has the extra services, the enterprise ones included"
else
    bad "a claim that records nothing has the extra services, the enterprise ones included" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_enterprise_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_ENTERPRISE_SERVICES=1 >/dev/null
run '_claim_record_enterprise_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_ENTERPRISE_SERVICES=1 >/dev/null
if [[ "$(grep -c '^    enterpriseServices: false$' "$(CLAIM_OF)")" == "1" ]] \
    && [[ "$(run 'gentian_enterprise_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "false" ]] \
    && [[ "$(run 'gentian_extra_services_enabled "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=)" == "true" ]]; then
    ok "--no-enterprise-services is recorded on the claim, once, and a later run follows it"
else
    bad "--no-enterprise-services is recorded on the claim, once, and a later run follows it" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_enterprise_services "'"$(CLAIM_OF)"'"' GENTIAN_NO_ENTERPRISE_SERVICES=0 >/dev/null
if [[ "$(grep -c 'enterpriseServices' "$(CLAIM_OF)")" == "1" && "$(grep -c '^    enterpriseServices: true$' "$(CLAIM_OF)")" == "1" ]] \
    && ! grep -q 'no-enterprise-services' "$(CLAIM_OF)"; then
    ok "--enterprise-services replaces the record"
else
    bad "--enterprise-services replaces the record" "$(cat "$(CLAIM_OF)")"
fi
section="$(run '_claim_catalogue_section' GENTIAN_NO_EXTRA_SERVICES=1 GENTIAN_NO_USAGE_STATISTICS=0)"
if [[ "${section}" == *$'\n    extraServices: false\n    sources:'* ]]; then
    ok "a new claim's catalog section records it"
else
    bad "a new claim's catalogue section records it" "${section}"
fi
section="$(run '_claim_catalogue_section' GENTIAN_NO_EXTRA_SERVICES= GENTIAN_NO_USAGE_STATISTICS=0)"
if [[ "${section}" == *$'\n    extraServices: true\n'* && "${section}" == *$'\n    enterpriseServices: true\n    sources:'* ]]; then
    ok "a new claim that says nothing records both as on"
else
    bad "a new claim that says nothing records both as on" "${section}"
fi
section="$(run '_claim_catalogue_section' GENTIAN_NO_EXTRA_SERVICES= GENTIAN_NO_ENTERPRISE_SERVICES=1 GENTIAN_NO_USAGE_STATISTICS=0)"
if [[ "${section}" == *$'\n    extraServices: true\n'* && "${section}" == *$'\n    enterpriseServices: false\n    sources:'* ]]; then
    ok "a new claim's catalog section records --no-enterprise-services"
else
    bad "a new claim's catalogue section records --no-enterprise-services" "${section}"
fi

# The monitoring chart, with the extra services: named on a claim that says
# nothing about monitoring, at the registry's current version; moved on a
# later run while nobody changed it; left alone on one that somebody did; and
# taken out again without them.
#
# The registry, as ghcr_tags answers: the tags in STUB_TAGS, or no answer.
# shellcheck disable=SC2016 # for the child shell to expand
REGISTRY='ghcr_tags() { [[ -n "${STUB_TAGS:-}" ]] || { GHCR_TAGS_ERROR="registry down"; return 1; }; printf -v "$2" "%s" "${STUB_TAGS}"; }; '
TAGS_1=$'0.1.0-main\n0.1.1-main\n0.1.1-main.2b0c33b\nsha256-abc'
TAGS_2=$'0.1.0-main\n0.1.1-main\n0.1.10-main\n0.1.2-main\n0.1.10-main.7d33f6e'
record() { run "${REGISTRY}"'_claim_record_monitoring_chart "'"$(CLAIM_OF)"'"' "$@"; }
version_of() { python3 -c 'import sys,yaml; print(yaml.safe_load(open(sys.argv[1]))["spec"]["monitoring"]["chart"]["version"])' "$(CLAIM_OF)"; }
fresh() { printf 'apiVersion: gentianos.io/v1alpha1\nkind: Cluster\nspec:\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"; }

new_world; fresh
record STUB_TAGS="${TAGS_1}" >/dev/null
record STUB_TAGS="${TAGS_1}" >/dev/null
if [[ "$(grep -c '^  monitoring:$' "$(CLAIM_OF)")" == "1" ]] && grep -q '^      repository: ghcr.io/aluvian-hq/charts$' "$(CLAIM_OF)" \
    && grep -q '^      name: monitoring$' "$(CLAIM_OF)" && [[ "$(version_of)" == "0.1.1-main" ]] \
    && python3 -c 'import sys,yaml; d=yaml.safe_load(open(sys.argv[1])); assert d["spec"]["monitoring"]["enabled"] is True' "$(CLAIM_OF)"; then
    ok "the extra services name the store's monitoring chart at the registry's current version, once, as valid YAML under spec"
else
    bad "the extra services name the store's monitoring chart at the registry's current version, once, as valid YAML under spec" "$(cat "$(CLAIM_OF)")"
fi
out="$(record STUB_TAGS="${TAGS_2}")"
if [[ "$(version_of)" == "0.1.10-main" && "${out}" == *"moves from 0.1.1-main to 0.1.10-main"* ]]; then
    ok "a later run moves the section it wrote to the current version, comparing numbers as numbers"
else
    bad "a later run moves the section it wrote to the current version, comparing numbers as numbers" "${out}"$'\n'"$(cat "$(CLAIM_OF)")"
fi
record STUB_TAGS="${TAGS_1}" >/dev/null
if [[ "$(version_of)" == "0.1.10-main" ]]; then
    ok "never back to an older version"
else
    bad "never back to an older version" "$(cat "$(CLAIM_OF)")"
fi
before="$(cat "$(CLAIM_OF)")"
out="$(record)"
if [[ "$(cat "$(CLAIM_OF)")" == "${before}" && "${out}" == *"stays at 0.1.10-main: registry down"* ]]; then
    ok "when the registry does not answer, the claim stays as it is, with a warning"
else
    bad "when the registry does not answer, the claim stays as it is, with a warning" "${out}"
fi
record STUB_TAGS="${TAGS_1}" GENTIAN_MONITORING_CHART_VERSION=0.1.1-main.2b0c33b >/dev/null
if [[ "$(version_of)" == "0.1.1-main.2b0c33b" ]]; then
    ok "GENTIAN_MONITORING_CHART_VERSION names its version, an older one too"
else
    bad "GENTIAN_MONITORING_CHART_VERSION names its version, an older one too" "$(cat "$(CLAIM_OF)")"
fi
before="$(cat "$(CLAIM_OF)")"
record STUB_TAGS="${TAGS_2}" >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == "${before}" ]]; then
    ok "a section pinned to a build is not moved"
else
    bad "a section pinned to a build is not moved" "$(cat "$(CLAIM_OF)")"
fi
fresh; record STUB_TAGS="${TAGS_1}" >/dev/null
claim_file="$(CLAIM_OF)"
awk '{ print } $0 == "    enabled: true" { print "    retention: 30d" }' "${claim_file}" >"${claim_file}.edited" \
    && mv "${claim_file}.edited" "${claim_file}"
before="$(cat "$(CLAIM_OF)")"
record STUB_TAGS="${TAGS_2}" >/dev/null
record STUB_TAGS="${TAGS_2}" GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == "${before}" ]]; then
    ok "a section somebody changed is theirs: neither moved nor taken out"
else
    bad "a section somebody changed is theirs: neither moved nor taken out" "$(cat "$(CLAIM_OF)")"
fi
fresh; record STUB_TAGS="${TAGS_2}" >/dev/null
record STUB_TAGS="${TAGS_2}" GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
if ! grep -q 'monitoring' "$(CLAIM_OF)" && [[ "$(tail -1 "$(CLAIM_OF)")" == "    sources: []" ]]; then
    ok "--no-extra-services takes the chart out again, comment and all"
else
    bad "--no-extra-services takes the chart out again, comment and all" "$(cat "$(CLAIM_OF)")"
fi
printf 'apiVersion: gentianos.io/v1alpha1\nkind: Cluster\nspec:\n  monitoring:\n    enabled: false\n  catalogue:\n    sources: []\n' > "$(CLAIM_OF)"
before="$(cat "$(CLAIM_OF)")"
record STUB_TAGS="${TAGS_2}" >/dev/null
record STUB_TAGS="${TAGS_2}" GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == "${before}" ]]; then
    ok "a claim that has a monitoring section of its own is somebody's: neither added to nor taken from"
else
    bad "a claim that has a monitoring section of its own is somebody's: neither added to nor taken from" "$(cat "$(CLAIM_OF)")"
fi
fresh
out="$(record)"
if ! grep -q 'monitoring' "$(CLAIM_OF)" && [[ "${out}" == *"spec.monitoring.chart was not added: registry down"* ]]; then
    ok "a new section waits for the registry: none is added without an answer, with a warning"
else
    bad "a new section waits for the registry: none is added without an answer, with a warning" "${out}"$'\n'"$(cat "$(CLAIM_OF)")"
fi
fresh; record STUB_TAGS="${TAGS_2}" GENTIAN_NO_ENTERPRISE_SERVICES=1 >/dev/null
if ! grep -q 'monitoring' "$(CLAIM_OF)"; then
    ok "without the enterprise services no chart is named"
else
    bad "without the enterprise services no chart is named" "$(cat "$(CLAIM_OF)")"
fi
section="$(run '_claim_monitoring_lines 9.9.9' GENTIAN_MONITORING_CHART_REPOSITORY=registry.example/charts)"
if [[ "${section}" == *"repository: registry.example/charts"* && "${section}" == *'version: "9.9.9"'* ]]; then
    ok "another chart is named by GENTIAN_MONITORING_CHART_*"
else
    bad "another chart is named by GENTIAN_MONITORING_CHART_*" "${section}"
fi
# shellcheck disable=SC2016 # for the child shell to expand
out="$(run 'gentian_monitoring_chart_version v; echo "rc=$? ${GENTIAN_MONITORING_CHART_ERROR}"' GENTIAN_MONITORING_CHART_REPOSITORY=registry.example/charts)"
if [[ "${out}" == *"rc=1 only a chart on ghcr.io"* ]]; then
    ok "a chart elsewhere than ghcr.io is not guessed at: it needs GENTIAN_MONITORING_CHART_VERSION"
else
    bad "a chart elsewhere than ghcr.io is not guessed at: it needs GENTIAN_MONITORING_CHART_VERSION" "${out}"
fi

# The store's vendor as every tenant's partner, with the extra services.
new_world
printf 'spec:\n  catalogue:\n    storeUrl: https://store.example\n' > "$(CLAIM_OF)"
run '_claim_record_partners "'"$(CLAIM_OF)"'"' >/dev/null
run '_claim_record_partners "'"$(CLAIM_OF)"'"' >/dev/null
if [[ "$(grep -c '^  partners:$' "$(CLAIM_OF)")" == "1" ]] \
    && grep -q '^        issuer: https://id.aluvian.io/auth/realms/customers$' "$(CLAIM_OF)" \
    && grep -q '^      - name: aluvian$' "$(CLAIM_OF)"; then
    ok "the extra services make the store's vendor every tenant's partner, once"
else
    bad "the extra services make the store's vendor every tenant's partner, once" "$(cat "$(CLAIM_OF)")"
fi
run '_claim_record_partners "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == $'spec:\n  catalogue:\n    storeUrl: https://store.example' ]]; then
    ok "--no-extra-services takes the partner out again, comment and all"
else
    bad "--no-extra-services takes the partner out again, comment and all" "$(cat "$(CLAIM_OF)")"
fi
printf 'spec:\n  partners:\n    allowedIssuers: ["https://*"]\n' > "$(CLAIM_OF)"
run '_claim_record_partners "'"$(CLAIM_OF)"'"' GENTIAN_NO_EXTRA_SERVICES=1 >/dev/null
run '_claim_record_partners "'"$(CLAIM_OF)"'"' >/dev/null
if [[ "$(cat "$(CLAIM_OF)")" == $'spec:\n  partners:\n    allowedIssuers: ["https://*"]' ]]; then
    ok "a partners section somebody wrote is left alone either way"
else
    bad "a partners section somebody wrote is left alone either way" "$(cat "$(CLAIM_OF)")"
fi

finish
