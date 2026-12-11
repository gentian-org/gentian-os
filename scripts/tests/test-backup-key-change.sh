#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2015,SC2030,SC2031,SC2034,SC2329 # sourced lib; ok/bad report, never fail the line; cases run in subshells on purpose; settings and stand-ins the sourced functions read and call
# The cluster's backup key (os #1588): a new cluster's is a hybrid key, and
# ./install.sh --new-backup-key replaces the one in force only with its
# identity in hand, in a kit that carries both. Against a stand-in for the
# vault; age itself is real, and has to make hybrid keys (1.3 or newer).
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
fail=0
ok()  { echo "  ok   $*"; }
bad() { echo "  FAIL $*"; fail=1; }

if ! age-keygen --help 2>&1 | grep -q -- '-pq'; then
    echo "  skip: this machine's age does not make hybrid keys (1.3 or newer does)"
    exit 0
fi

W="$(mktemp -d)"
trap 'rm -rf "${W}"' EXIT
SCRIPT_DIR="${ROOT}"
# shellcheck source=../lib/load.sh
source "${ROOT}/scripts/lib/load.sh" >/dev/null 2>&1
set +e +u; trap 'rm -rf "${W}"' EXIT; trap - ERR
info() { echo "INFO $*"; }; warn() { echo "WARN $*"; }; error() { echo "ERROR $*"; }; success() { echo "OK $*"; }

# The vault: one file per path and field.
BAO_TOKEN=stand-in
bao() {
    [[ "$1 $2" == "kv get" || "$1 $2" == "kv put" ]] || return 1
    local verb="$2" field="" path="" arg; shift 2
    for arg in "$@"; do
        case "${arg}" in
            -mount=*) ;;
            -field=*) field="${arg#-field=}" ;;
            -) jq -r '.identity' > "${W}/vault/${path//\//_}.identity" ;;
            *=*) printf '%s' "${arg#*=}" > "${W}/vault/${path//\//_}.${arg%%=*}" ;;
            *) path="${arg}" ;;
        esac
    done
    [[ "${verb}" == "put" ]] && return 0
    cat "${W}/vault/${path//\//_}.${field}" 2>/dev/null
}
kubectl() { return 1; }                  # no Cluster to read: escrow follows its default, on
_kit_print_backup_key() { :; }           # the sheet and its QR code are not under test
vault_get() { cat "${W}/vault/gentian-os_kernel_backup_$1" 2>/dev/null; }
new_vault() { rm -rf "${W}/vault"; mkdir -p "${W}/vault"; }

# A new cluster: no key in force, and the one made is a hybrid key.
new_vault
BACKUP_AGE_IDENTITY=""
_kit_backup_identity >"${W}/out" 2>&1; rc=$?
first="$(vault_get recipients.recipients)"
[[ ${rc} -eq 0 && "${first}" == age1pq1* && ${#first} -eq 1959 ]] && ok "a new cluster's backup key is a hybrid key" || bad "new cluster: rc=${rc} recipient=${first:0:20} $(cat "${W}/out")"
[[ "$(grep -c 'AGE-SECRET-KEY-PQ-' <<<"${BACKUP_AGE_IDENTITY}")" == "1" ]] && ok "its identity is in the kit" || bad "identity not in the kit"
[[ "$(vault_get identity.identity)" == "${BACKUP_AGE_IDENTITY}" ]] && ok "and in escrow" || bad "identity not escrowed"

# A second export changes nothing.
before="${BACKUP_AGE_IDENTITY}"
_kit_backup_identity >/dev/null 2>&1
[[ "$(vault_get recipients.recipients)" == "${first}" && "${BACKUP_AGE_IDENTITY}" == "${before}" ]] && ok "an export never replaces the key" || bad "an export replaced the key"

# An older cluster: an X25519 key in force, its identity in escrow only.
new_vault
age-keygen -o "${W}/old.txt" 2>/dev/null
old_recipient="$(age-keygen -y "${W}/old.txt")"
printf '%s' "${old_recipient}" > "${W}/vault/gentian-os_kernel_backup_recipients.recipients"
cp "${W}/old.txt" "${W}/vault/gentian-os_kernel_backup_identity.identity"
echo "written before the change" | age -r "${old_recipient}" -o "${W}/old-bundle.age"

BACKUP_AGE_IDENTITY=""
GENTIAN_NEW_BACKUP_KEY=1 _kit_backup_identity >"${W}/out" 2>&1; rc=$?
[[ ${rc} -eq 0 && "$(vault_get recipients.recipients)" == "${old_recipient}" ]] &&
    ok "until the kit is written the old key stays in force" || bad "the key changed before the kit: rc=${rc} $(cat "${W}/out")"
_kit_commit_backup_key >>"${W}/out" 2>&1; rc=$?
new_recipient="$(vault_get recipients.recipients)"
[[ ${rc} -eq 0 && "${new_recipient}" == age1pq1* && "${new_recipient}" != "${old_recipient}" ]] && ok "--new-backup-key puts a hybrid key in force" || bad "key change: rc=${rc} $(cat "${W}/out")"
printf '%s\n' "${BACKUP_AGE_IDENTITY}" > "${W}/kit-identity.txt"
[[ "$(grep -c 'AGE-SECRET-KEY-' "${W}/kit-identity.txt")" == "2" && "$(grep -m1 'AGE-SECRET-KEY-' "${W}/kit-identity.txt")" == AGE-SECRET-KEY-PQ-* ]] &&
    ok "the kit carries both identities, the new one first" || bad "kit identities: $(grep -c 'AGE-SECRET-KEY-' "${W}/kit-identity.txt")"
echo "written after the change" | age -r "${new_recipient}" -o "${W}/new-bundle.age"
[[ "$(age -d -i "${W}/kit-identity.txt" "${W}/old-bundle.age" 2>/dev/null)" == "written before the change" ]] && ok "a bundle written to the old key opens with the kit's identities" || bad "old bundle does not open"
[[ "$(age -d -i "${W}/kit-identity.txt" "${W}/new-bundle.age" 2>/dev/null)" == "written after the change" ]] && ok "and so does one written to the new key" || bad "new bundle does not open"
age -d -i "${W}/old.txt" "${W}/new-bundle.age" >/dev/null 2>&1 && bad "the old identity opens a new bundle" || ok "the old identity alone does not open a new bundle"
[[ "$(vault_get identity.identity)" == "${BACKUP_AGE_IDENTITY}" ]] && ok "escrow holds both too" || bad "escrow does not hold both"

# Without the old identity nothing changes.
new_vault
printf '%s' "${old_recipient}" > "${W}/vault/gentian-os_kernel_backup_recipients.recipients"
BACKUP_AGE_IDENTITY=""
GENTIAN_NEW_BACKUP_KEY=1 _kit_backup_identity >"${W}/out" 2>&1; rc=$?
[[ ${rc} -ne 0 && "$(vault_get recipients.recipients)" == "${old_recipient}" ]] && grep -q "not available here" "${W}/out" &&
    ok "without the old identity the key stays, and the run fails" || bad "no old identity: rc=${rc} $(cat "${W}/out")"

# Nor with the identity of another key.
age-keygen -o "${W}/other.txt" 2>/dev/null
BACKUP_AGE_IDENTITY="$(cat "${W}/other.txt")"
GENTIAN_NEW_BACKUP_KEY=1 _kit_backup_identity >"${W}/out" 2>&1; rc=$?
[[ ${rc} -ne 0 && "$(vault_get recipients.recipients)" == "${old_recipient}" ]] && grep -q "does not belong" "${W}/out" &&
    ok "another key's identity is refused" || bad "wrong identity: rc=${rc} $(cat "${W}/out")"

# Supplied by hand, where the cluster does not escrow.
BACKUP_AGE_IDENTITY="$(cat "${W}/old.txt")"
GENTIAN_BACKUP_ESCROW_IDENTITY=false GENTIAN_NEW_BACKUP_KEY=1 _kit_backup_identity >"${W}/out" 2>&1; rc=$?
_kit_commit_backup_key >>"${W}/out" 2>&1
[[ ${rc} -eq 0 && "$(vault_get recipients.recipients)" == age1pq1* && -z "$(vault_get identity.identity)" ]] &&
    ok "an identity supplied by hand changes the key, and nothing is escrowed where escrow is off" || bad "by hand: rc=${rc} $(cat "${W}/out")"

# A run that replaced no key commits nothing.
before="$(vault_get recipients.recipients)"
_kit_commit_backup_key >/dev/null 2>&1; rc=$?
[[ ${rc} -eq 0 && "$(vault_get recipients.recipients)" == "${before}" ]] && ok "nothing pending, nothing committed" || bad "a commit without a pending key"
awk '/^export_recovery_kit\(\) \{/{f=1} f&&/install -m 0600/{w=NR} f&&/_kit_commit_backup_key/{c=NR} END{exit !(w && c && c>w)}' "${ROOT}/scripts/lib/recovery.sh" &&
    ok "the export puts the key in force after the kit is written" || bad "the export commits before the kit is written"

grep -q -- '--new-backup-key)' "${ROOT}/install.sh" && ok "install.sh takes --new-backup-key" || bad "install.sh has no --new-backup-key"

exit "${fail}"
