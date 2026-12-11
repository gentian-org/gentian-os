/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"fmt"
	"sort"
	"strings"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/keycloak"
	"github.com/gentian-org/gentian-os/internal/meta"
)

const (
	// StorageAdminSecret holds the address of the platform's object store and
	// the administrator's keys, beside the store: what every capture uses to
	// write into the tenant's backup bucket, and what a capture or a restore
	// of an app's bucket reads it with. Captures authenticate as the
	// administrator because they read app buckets they were never issued a
	// key for; the bundle they produce is encrypted, and no tenant workload
	// can reach it.
	StorageAdminSecret = "s3-admin"
	// PostgresAdminSecret and MariaDBAdminSecret hold the superuser credentials
	// the dumps run as. A per-app role can read only its own database, which is
	// exactly what a dump needs, but the roles are per app and the connection
	// details are not — using the admin secret keeps one code path.
	PostgresAdminSecret = "postgres-admin"
	MariaDBAdminSecret  = "mariadb-admin"
	// KeycloakAdminSecret holds the realm-export credentials, the same Secret
	// the identity reconciler's Jobs authenticate with.
	KeycloakAdminSecret = keycloak.ProvisionerSecret

	// workDir is the scratch mount a dump is staged in before upload.
	//
	// Staging rather than streaming is a deliberate v1 simplification: piping a
	// dump straight into the upload needs the dump tool and rclone in one
	// image, and the platform has no such image. The cost is real — a capture needs
	// ephemeral node storage the size of the artifact — so ScratchLimit exists
	// to bound it, and streaming is the obvious Phase 6 follow-up.
	workDir = "/work"
)

// JobParams is the shared shape of every capture Job.
type JobParams struct {
	// Namespace is the kernel namespace the Job runs in.
	Namespace string
	// Name is the Job's own name; it must be unique per export and unit.
	Name string
	// Tenant and App label the Job so it is swept by the same machinery as
	// every other kernel Job. App is the component name for tenant-wide units
	// such as the portal shell database.
	Tenant string
	App    string
	// Role overrides the database role a restore hands ownership to. Empty
	// derives it from Tenant and App, which is right for an app: its database,
	// its role and its label are all the same name. The portal shell is the
	// exception -- it is labeled with the tenant-wide component so its
	// progress aggregates there, while its database and role are named for the
	// shell. Deriving the role from the label restored into a role that has
	// never existed.
	Role string
	// Export names the TenantExport this Job serves, for provenance.
	Export string
	// RunKind says whether Export names a TenantExport or a TenantRestore
	// (RunKindExport, RunKindRestore): the two may share a name.
	RunKind string
	// Node pins this Job to one node, when it must run where a volume already
	// is. Empty leaves scheduling alone, which is right for every Job that
	// mounts no claim.
	Node string

	// Bucket and Prefix locate the bundle this Job writes into.
	Bucket string
	Prefix string
	// Endpoint is the S3 API URL when bundles go somewhere other than the
	// platform's own object store, whose address travels with its credentials.
	// Resolved from BackupPolicy; empty means the platform's own storage.
	Endpoint string
	// Region is the destination's, for a provider that requires one; rclone
	// signs with it. Empty leaves rclone's default.
	Region string
	// AddressingStyle is how the destination names a bucket in a request:
	// path when empty, as the platform's own store does, or virtualHost.
	AddressingStyle gentianov1alpha1.S3AddressingStyle
	// ScratchLimit bounds the emptyDir a dump is staged in. Zero leaves it
	// unbounded, which lets one large tenant fill a node's ephemeral storage.
	ScratchLimit string
	// BackoffLimit bounds retries. Export sets this low deliberately: the
	// shared Job waiter recreates a failed Job, so an unbounded capture would
	// retry a genuinely broken dump forever while holding an app paused.
	BackoffLimit int32
	// Encryption protects every artifact this Job writes. There is no unset
	// value that means plaintext; Encryption.Validate rejects that before any
	// Job is built.
	Encryption Encryption
	// UploadCredentialsSecret overrides where the bundle store's credentials
	// come from.
	//
	// Empty means StorageAdminSecret, which is right for every Job that runs
	// beside the object store. Volume Jobs cannot: a PVC is only mountable
	// from its own namespace, so they run in the tenant namespace -- where
	// the administrator's Secret does not exist and must not. The controller stages a
	// short-lived copy there and names it here.
	UploadCredentialsSecret string
}

// Every container of a backup Job asks for this much, unless it states its own.
//
// Below the tenant LimitRange's defaultRequest (100m / 128Mi) on purpose. A
// container that asks for nothing gets that default, and a volume capture is
// pinned to the node that already holds the volume: a node with less than
// 100m free refused the pod, and the export failed three nights running
// (#1463). A capture is I/O-bound and runs at night; it needs a place on its
// node, not reserved cores. The limit stays the LimitRange's default.
var (
	backupRequestCPU    = resource.MustParse("10m")
	backupRequestMemory = resource.MustParse("64Mi")
)

// hardened gives every container the security context the tenant baseline
// admission policies require, and the small requests above. Idempotent per
// container; an explicit context or request a producer already set is
// preserved and only the missing fields are filled.
func hardened(containers []corev1.Container) []corev1.Container {
	no := false
	for i := range containers {
		requests := containers[i].Resources.Requests
		if requests == nil {
			requests = corev1.ResourceList{}
		}
		if _, ok := requests[corev1.ResourceCPU]; !ok {
			requests[corev1.ResourceCPU] = backupRequestCPU
		}
		if _, ok := requests[corev1.ResourceMemory]; !ok {
			requests[corev1.ResourceMemory] = backupRequestMemory
		}
		containers[i].Resources.Requests = requests
		sc := containers[i].SecurityContext
		if sc == nil {
			sc = &corev1.SecurityContext{}
		}
		if sc.AllowPrivilegeEscalation == nil {
			sc.AllowPrivilegeEscalation = &no
		}
		if sc.SeccompProfile == nil {
			sc.SeccompProfile = &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}
		}
		containers[i].SecurityContext = sc
	}
	return containers
}

// uploadSecretName resolves which Secret carries the bundle store's
// credentials.
func (p JobParams) uploadSecretName() string {
	if p.UploadCredentialsSecret != "" {
		return p.UploadCredentialsSecret
	}
	return StorageAdminSecret
}

// Where each artifact is in a bundle, below the bundle's prefix and before
// the suffix encryption adds. An export writes to these and records them in
// the manifest; a restore reads the manifest. Nothing else spells a path.
func PostgresArtefact(database string) string { return "postgres/" + database + ".pgc" }

// PostgresOwnedArtefact is the archive of the databases an app's role owns
// besides the provisioned one, filed under the provisioned one's name.
func PostgresOwnedArtefact(database string) string {
	return "postgres/" + database + ".owned.tar.gz"
}

func MariaDBArtefact(database string) string { return "mariadb/" + database + ".sql.gz" }

// MariaDBOwnedArtefact is the archive of the databases that are an app's
// besides the provisioned one, filed under the provisioned one's name.
func MariaDBOwnedArtefact(database string) string {
	return "mariadb/" + database + ".owned.tar.gz"
}
func S3Artefact(bucket string) string    { return "s3/" + bucket + ".tar.gz" }
func VolumeArtefact(claim string) string { return "volumes/" + claim + ".tar.gz" }

// IdentityArtefact is the realm export; there is one per bundle.
const IdentityArtefact = "identity/realm.tar.gz"

// PostgresDumpJob captures one PostgreSQL database as a custom-format dump.
//
// Custom format (-Fc) rather than plain SQL: it is compressed, it is what
// pg_restore consumes, and it allows a selective restore of individual tables
// later without re-running the whole export.
func PostgresDumpJob(p JobParams, database string) *batchv1.Job {
	return postgresDumpJob(p, database, PostgresAdminEnv())
}

// postgresDumpJob is the dump of one database, as whoever env connects as:
// the server's administrator, or the database's owner where a server has no
// administrator's Secret (KernelDesktopDumpJob).
func postgresDumpJob(p JobParams, database string, env []corev1.EnvVar) *batchv1.Job {
	artefact := PostgresArtefact(database)
	dump := corev1.Container{
		Name:    "pg-dump",
		Image:   kernel.PostgresProvisionerImage(),
		Command: []string{"/bin/sh", "-c"},
		Args: []string{fmt.Sprintf(`set -eu
# --no-owner / --no-acl: roles are re-derived on restore, so recording the
# owner would only pin the dump to this cluster's role names.
pg_dump --format=custom --no-owner --no-acl --dbname=%s --file=%s/dump.pgc
echo "dumped %s"`, shellSingleQuote(database), workDir, database)},
		Env:          env,
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
	return uploadJob(p, "dump.pgc", artefact, []corev1.Container{dump}, nil)
}

// PostgresOwnedDumpJob captures every database an app's role owns besides
// the provisioned one, into one archive.
//
// An app allowed to create databases of its own owns each one it made, and a
// purge drops them all with the role. An export used to dump the provisioned
// database alone: what a purge destroyed was more than a bundle held, and for
// an app whose whole purpose is letting people make databases, that was most
// of its data. Which databases are the app's is the inventory's one rule
// (postgresOwnedSQL), the one the purge drops by.
//
// The names are the tenant's own choice and are not known before the Job
// runs, so they are not in the manifest: INDEX inside the archive lists them,
// one per line, and <line number>.pgc is each one's dump. The archive is
// written when the role owns nothing else too -- an empty INDEX is the
// record that it was looked at.
func PostgresOwnedDumpJob(p JobParams, role, database string) *batchv1.Job {
	artefact := PostgresOwnedArtefact(database)
	dump := corev1.Container{
		Name:    "pg-dump-owned",
		Image:   kernel.PostgresProvisionerImage(),
		Command: []string{"/bin/sh", "-c"},
		Args: []string{fmt.Sprintf(`set -eu
ROLE=%[1]s
DB=%[2]s
# Anyone's: the pack step runs as another user and removes what is in it.
mkdir -p -m 0777 %[3]s/owned
psql -v ON_ERROR_STOP=1 -tA -v app_role="${ROLE}" -v app_db="${DB}" -d postgres > %[3]s/owned/INDEX <<'PSQL'
%[4]s
PSQL
n=0
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  # By PGDATABASE, not --dbname: a --dbname holding "=" is read as a
  # connection string, and these names are whatever the tenant typed.
  PGDATABASE="${name}" pg_dump --format=custom --no-owner --no-acl --file="%[3]s/owned/${n}.pgc"
  echo "dumped ${name}"
  n=$((n + 1))
done < %[3]s/owned/INDEX
echo "dumped ${n} database(s) ${ROLE} owns besides ${DB}"`,
			shellSingleQuote(role), shellSingleQuote(database), workDir, postgresOwnedSQL)},
		Env:          PostgresAdminEnv(),
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
	// A separate container because the dump image is not relied on for tar.
	pack := toolsContainer("pack-owned", fmt.Sprintf(`set -eu
tar czf %[1]s/owned.tar.gz -C %[1]s/owned .
rm -rf %[1]s/owned
echo "archived the databases owned besides %[2]s"`, workDir, database))
	return uploadJob(p, "owned.tar.gz", artefact, []corev1.Container{dump, pack}, nil)
}

// mariadbDump is one database's dump, to a file: --single-transaction reads
// the whole database at one instant without locking it. To a file and
// compressed afterwards, not through a pipe: in a pipe the exit status is
// gzip's, and a dump that failed half-way was uploaded as a bundle's
// artefact and reported as taken.
const mariadbDump = `mariadb-dump --single-transaction --routines --triggers --events \
  --host="${MYSQL_HOST}" --port="${MYSQL_TCP_PORT}" --user="${MYSQL_ADMIN_USER}"`

// MariaDBDumpJob captures one MariaDB database as compressed SQL.
func MariaDBDumpJob(p JobParams, database string) *batchv1.Job {
	artefact := MariaDBArtefact(database)
	dump := corev1.Container{
		Name:    "mariadb-dump",
		Image:   kernel.MariaDBProvisionerImage(),
		Command: []string{"/bin/sh", "-c"},
		Args: []string{fmt.Sprintf(`set -eu
# The app is already paused, so the snapshot only guards in-flight work.
%[1]s \
  --result-file=%[3]s/dump.sql %[2]s
gzip %[3]s/dump.sql
echo "dumped %[4]s"`, mariadbDump, shellSingleQuote(database), workDir, database)},
		Env:          MariaDBAdminEnv(),
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
	return uploadJob(p, "dump.sql.gz", artefact, []corev1.Container{dump}, nil)
}

// MariaDBOwnedDumpJob captures every database that is an app's besides the
// provisioned one, into one archive: the databases an app allowed to create
// its own has made, which a purge drops with the provisioned one. Which they
// are is the inventory's one rule (mariadbOwnedSQL), the one the purge drops
// by.
//
// The names are the app's own choice below its prefix and are not known
// before the Job runs, so they are not in the manifest: INDEX inside the
// archive lists them, one per line, and <line number>.sql.gz is each one's
// dump. The archive is written when there is none too -- an empty INDEX is
// the record that it was looked at.
//
// Each database is dumped as the provisioned one is, at one instant of its
// own; across them the export relies on the app being paused, as it does
// across an app's database and its files. A name with a control character
// in it cannot be listed one per line, and fails the export rather than
// being left out of it.
func MariaDBOwnedDumpJob(p JobParams, user, database string) *batchv1.Job {
	artefact := MariaDBOwnedArtefact(database)
	script := mariadbRefusal(database, user)
	if script == "" {
		script = fmt.Sprintf(`set -euo pipefail
MARIADB=(%[4]s)
# Anyone's: the pack step runs as another user and removes what is in it.
mkdir -p -m 0777 %[2]s/owned
unlistable="$("${MARIADB[@]}" -N -s <<'SQL'
SELECT COUNT(*) FROM (%[3]s) o WHERE o.schema_name REGEXP '[[:cntrl:]]';
SQL
)"
if [ "${unlistable}" != "0" ]; then
  echo "ERROR: ${unlistable} database(s) of %[1]s have a control character in their name and cannot be carried" >&2; exit 1
fi
"${MARIADB[@]}" -N -s --raw > %[2]s/owned/INDEX <<'SQL'
%[3]s ORDER BY s.schema_name;
SQL
n=0
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  %[5]s \
    --result-file="%[2]s/owned/${n}.sql" "${name}"
  gzip "%[2]s/owned/${n}.sql"
  echo "dumped ${name}"
  n=$((n + 1))
done < %[2]s/owned/INDEX
echo "dumped ${n} database(s) that are %[1]s's besides itself"`,
			database, workDir, mariadbOwnedSQL(database, user), mariadbClient, mariadbDump)
	}
	dump := corev1.Container{
		Name:         "mariadb-dump-owned",
		Image:        kernel.MariaDBProvisionerImage(),
		Command:      []string{"/bin/bash", "-c"},
		Args:         []string{script},
		Env:          MariaDBAdminEnv(),
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
	// A separate container, as for PostgreSQL: one image packs every archive.
	pack := toolsContainer("pack-owned", fmt.Sprintf(`set -eu
tar czf %[1]s/owned.tar.gz -C %[1]s/owned .
rm -rf %[1]s/owned
echo "archived the databases that are %[2]s's besides itself"`, workDir, database))
	return uploadJob(p, "owned.tar.gz", artefact, []corev1.Container{dump, pack}, nil)
}

// VolumeArchiveJob captures one PersistentVolumeClaim as a compressed archive.
//
// The claim is mounted read-only. Excludes come from the profile's
// spec.backup.volumes.excludePaths and are the app author's statement about
// which bytes are derived; they are applied as tar patterns, so a pattern that
// matched a config directory would silently drop the key an app's data is
// encrypted with — which is why the catalog rejects such patterns rather
// than trusting this layer to notice. A pattern is a glob: its * does not
// match a /, and it matches at the start of any of a path's components.
func VolumeArchiveJob(p JobParams, claim string, excludePaths []string) *batchv1.Job {
	artefact := VolumeArtefact(claim)
	var excludes strings.Builder
	for _, pattern := range sortedUnique(excludePaths) {
		fmt.Fprintf(&excludes, " --exclude=%s", shellSingleQuote(pattern))
	}
	// Every container that runs tar must use an image that has it; the first
	// live volume capture ran a client image without one and exited 127 on
	// its first command. Root, as only root reads every file of the volume.
	archive := volumeToolsContainer("archive", fmt.Sprintf(`set -eu
tar czf %s/volume.tar.gz -C /source --no-wildcards-match-slash%s .
echo "archived %s"`, workDir, excludes.String(), claim))
	archive.VolumeMounts = append(archive.VolumeMounts, corev1.VolumeMount{Name: "source", MountPath: "/source", ReadOnly: true})
	source := corev1.Volume{
		Name: "source",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: claim,
				ReadOnly:  true,
			},
		},
	}
	return uploadJob(p, "volume.tar.gz", artefact, []corev1.Container{archive}, []corev1.Volume{source})
}

// S3ArchiveJob captures one app bucket into the bundle.
//
// It copies the bucket to disk and archives it rather than mirroring object to
// object. Mirroring was the obvious shape and the wrong one: bundle artifacts
// are encrypted individually, and a mirrored bucket would have landed as
// plaintext objects — leaving the largest part of most tenants' data readable
// by anyone who could list the bundle, in a bundle whose whole premise is that
// it is encrypted. The cost is staging space bounded by ScratchLimit.
//
// Object keys are preserved inside the archive, which is what lets a restore
// put each object back under the name the app's database refers to.
func S3ArchiveJob(p JobParams, sourceBucket string) *batchv1.Job {
	artefact := S3Artefact(sourceBucket)
	// The app's bucket is in the platform's own object store, always — it is where the
	// app writes. The bundle may be somewhere else entirely, and the two are the
	// same system only when bundles go to platform storage.
	//
	// Sharing bundleEnv here pointed the source read at the destination: with an
	// external bundle store this went looking for the tenant's bucket in someone
	// else's account, and failed in fetch-bucket before a byte was captured. It
	// worked for as long as it did because every bundle went to the same store
	// the apps use, which made one set of credentials look like enough for both.
	// The restore path already carries this distinction; capture did not.
	fetch := storageTools("fetch-bucket", "set -eu\n"+rcloneRemote(platformRemote)+fmt.Sprintf(`
mkdir -p %[1]s/bucket
# An empty bucket is normal (an app may never have written), so copy into a
# directory that already exists and let the pack step archive it empty too.
# A bucket that was never made is the same case: an app that has not written
# yet may not have one at all. rclone says a bucket is not there by its exit
# status, 3; any other failure to list it fails the capture.
status=0
rclone lsf --max-depth 1 "%[3]s:%[2]s" >/dev/null 2>/tmp/lsf.err || status=$?
if [ "${status}" -eq 3 ]; then
  echo "no bucket %[2]s - archiving it empty"
  exit 0
fi
if [ "${status}" -ne 0 ]; then
  echo "ERROR: could not list bucket %[2]s: $(cat /tmp/lsf.err)" >&2
  exit 1
fi
# Each object's modification time comes with it, as a file's.
rclone copy "%[3]s:%[2]s" %[1]s/bucket
echo "fetched bucket %[2]s"`, workDir, sourceBucket, platformRemote), PlatformStorageEnv())
	pack := toolsContainer("pack-bucket", fmt.Sprintf(`set -eu
tar czf %[1]s/bucket.tar.gz -C %[1]s/bucket .
rm -rf %[1]s/bucket
echo "archived bucket %[2]s"`, workDir, sourceBucket))
	return uploadJob(p, "bucket.tar.gz", artefact, []corev1.Container{fetch, pack}, nil)
}

// RealmExportJob captures a tenant's Keycloak realm: its configuration, and
// separately its people.
//
// Keycloak's partial-export returns the realm, its clients, groups and roles —
// and deliberately no users at all. A realm restored from partial-export alone
// is a correctly configured workspace with nobody in it, which is why this also
// pages through the users endpoint and records each user's group membership.
//
// Passwords are not captured. Partial-export omits credentials by design, and
// the whole-realm export that includes hashes is an offline operation against
// the running instance. So a restored realm re-invites its members rather than
// silently resurrecting an old password — stated here because it is a product
// decision hiding in an API limitation, not an oversight.
func RealmExportJob(p JobParams, realm string) *batchv1.Job {
	quoted := shellSingleQuote(realm)
	export := toolsContainer("realm-export", realmScriptPrelude+fmt.Sprintf(`REALM=%[1]s
API="${KEYCLOAK_URL}/admin/realms/${REALM}"
new_token

kc POST "${API}/partial-export?exportGroupsAndRoles=true&exportClients=true" > %[2]s/realm.json

# Users are paged: Keycloak caps a single response, so a realm larger than one
# page would otherwise be captured half-empty with no error anywhere.
first=0
page_size=100
: > %[2]s/users.ndjson
while : ; do
  new_token
  kc GET "${API}/users?briefRepresentation=false&first=${first}&max=${page_size}" > %[2]s/page.json
  count=$(jq 'length' %[2]s/page.json)
  [ "${count}" -eq 0 ] && break
  jq -c '.[]' %[2]s/page.json >> %[2]s/users.ndjson
  first=$((first + page_size))
  [ "${count}" -lt "${page_size}" ] && break
done
rm -f %[2]s/page.json

# Group membership lives on the user, not in the realm export, so it is
# collected per user. Restoring people without their groups would restore
# accounts that can sign in and reach nothing.
#
# A read that fails fails the export. It used to be recorded as "no groups":
# a token that expired half-way through a large realm left every later
# person without memberships, in a bundle that said it was complete.
: > %[2]s/memberships.ndjson
n=0
while IFS= read -r line; do
  [ $((n %% 50)) -ne 0 ] || new_token
  n=$((n + 1))
  uid=$(printf '%%s' "${line}" | jq -r .id)
  kc GET "${API}/users/${uid}/groups" > %[2]s/groups.json
  jq -c --arg id "${uid}" '{userId:$id, groups:.}' %[2]s/groups.json >> %[2]s/memberships.ndjson
done < %[2]s/users.ndjson
rm -f %[2]s/groups.json
[ "$(wc -l < %[2]s/memberships.ndjson)" -eq "$(wc -l < %[2]s/users.ndjson)" ] \
  || { echo "ERROR: the memberships of some people were not recorded" >&2; exit 1; }

tar czf %[2]s/realm.tar.gz -C %[2]s realm.json users.ndjson memberships.ndjson
echo "exported realm ${REALM} (${n} users)"`, quoted, workDir))
	export.Env = keycloakAdminEnv()
	return keycloak.AsProvisioner(uploadJob(p, "realm.tar.gz", IdentityArtefact, []corev1.Container{export}, nil))
}

// realmScriptPrelude is what the realm export and the realm import begin
// with: the administrator's token, and the one way either talks to the
// identity provider. curl and jq are the storage tools image's.
//
// kc answers with the body on success and fails, saying what was refused and
// how, on anything else -- these scripts used curl -sf, which says nothing,
// and several call sites then discarded the failure. A token lasts about a
// minute and a realm takes longer: kc asks for a new one when the provider
// answers 401, and the loops ask for one as they go.
//
// Not passed through fmt: it holds curl's own %{http_code}.
const realmScriptPrelude = `set -eu
new_token() {
  TOKEN=$(curl -sS --max-time 30 -X POST \
    "${KEYCLOAK_URL}/realms/master/protocol/openid-connect/token" \
    --data-urlencode "client_id=${KEYCLOAK_CLIENT_ID}" \
    --data-urlencode "client_secret=${KEYCLOAK_CLIENT_SECRET}" \
    --data-urlencode "grant_type=client_credentials" | jq -r '.access_token // empty')
  [ -n "${TOKEN}" ] || { echo "ERROR: the identity provider gave no administrator token" >&2; exit 1; }
}
# kc METHOD URL [FILE]: the answer's body, or an error that says what was refused.
kc() {
  _method="$1"; _url="$2"; _body="${3:-}"; _again=1
  while : ; do
    if [ -n "${_body}" ]; then
      _code=$(curl -sS --max-time 120 -o /tmp/kc.answer -w '%{http_code}' -X "${_method}" \
        -H "Authorization: Bearer ${TOKEN}" -H "Content-Type: application/json" --data @"${_body}" "${_url}") \
        || { echo "ERROR: ${_method} ${_url}: the identity provider did not answer" >&2; return 1; }
    else
      _code=$(curl -sS --max-time 120 -o /tmp/kc.answer -w '%{http_code}' -X "${_method}" \
        -H "Authorization: Bearer ${TOKEN}" "${_url}") \
        || { echo "ERROR: ${_method} ${_url}: the identity provider did not answer" >&2; return 1; }
    fi
    case "${_code}" in
      2*) cat /tmp/kc.answer; return 0 ;;
      401) if [ "${_again}" -eq 1 ]; then _again=0; new_token; continue; fi ;;
    esac
    echo "ERROR: ${_method} ${_url} answered ${_code}: $(head -c 300 /tmp/kc.answer)" >&2
    return 1
  done
}
`

// uploadJob wires a producing container to an uploader that puts the artifact
// in the bundle and records its checksum next to it.
//
// localFile and artefact are separate on purpose: producers write a fixed
// filename into the scratch mount, while the artifact carries the database or
// claim name it should be filed under in the bundle. Deriving one from the
// other looks tidy and silently uploads nothing.
//
// The producer runs as an init container so a failed dump never reaches the
// upload step: a Job whose dump failed but whose upload succeeded would leave a
// truncated artefact in the bundle and report success, which is the one failure
// mode a backup must never have.
// bucketPreparation returns the commands that ready the destination bucket,
// which differ by who owns it.
//
// The platform's own object store is administered by this operator with the kernel's
// admin credential, and the bundle bucket may not exist yet — creating it here
// is what keeps tenant provisioning from depending on backup infrastructure.
//
// An external destination is the opposite on every count. The bucket was
// created by whoever owns the account, and the credential the policy carries is
// deliberately scoped to objects, so create-bucket and put-bucket-policy are
// denied. "Make it if it is not there" does not cover a denial; it covers a
// bucket you already own. Issuing these against someone else's bucket failed
// on the upload container's first command, before a single artefact was
// sent:
//
//	mc: <ERROR> Unable to make bucket gentian/<bucket>.
//	    You are not authorized to perform create-bucket on bucket <bucket>
//
// A bucket that genuinely is not there still fails, on the copy below, with
// the S3 error that says so. Prechecking instead would mean asking for a
// listing permission we have equally little right to assume.
func bucketPreparation(p JobParams) string {
	if p.Endpoint != "" {
		return "# External destination: the bucket is not ours to create or configure."
	}
	return `# The bundle bucket is created here rather than during tenant provisioning.
# Gating a tenant's readiness on backup infrastructure would couple every
# install to a bucket only exports need. rclone makes a bucket only when it is
# not there, and only when it is told to check (the remote is told not to).
# No bucket of the store is readable without a key: it has no anonymous
# identity.
RCLONE_S3_NO_CHECK_BUCKET=false rclone mkdir "` + bundleRemote + `:${BUNDLE_BUCKET}"`
}

func uploadJob(p JobParams, localFile, artefact string, producers []corev1.Container, extraVolumes []corev1.Volume) *batchv1.Job {
	// Encryption runs as the last init container, so the uploader below can
	// only ever see ciphertext: the plaintext is removed before it starts.
	producers = append(producers, encryptContainer(p.Encryption, localFile))
	local := workDir + "/" + localFile + EncryptedSuffix
	target := fmt.Sprintf("%s:%s/%s/%s%s", bundleRemote, p.Bucket, p.Prefix, artefact, EncryptedSuffix)
	upload := storageTools("upload", "set -eu\n"+rcloneRemote(bundleRemote)+fmt.Sprintf(`
%[4]s
rclone copyto "%[1]s" "%[2]s"
# The checksum is written after the artefact and read before any restore, so a
# bundle whose upload was cut short fails verification instead of restoring
# quietly truncated data. One line, the hex digest and a newline: what every
# bundle has carried, and what a restore of an older one reads.
sha256sum "%[1]s" | cut -d' ' -f1 | rclone rcat "%[2]s.sha256"
echo "uploaded %[3]s"`, local, target, artefact, bucketPreparation(p)), bundleEnv(p))
	return newJob(p, []corev1.Container{upload}, producers, extraVolumes)
}

// BundleDeleteJob removes a bundle's objects from the backup bucket, once
// the bucket's locks on them have ended.
//
// It deletes the export's prefix, never the bucket: the bucket holds every
// bundle the tenant has, and deleting one backup must not be able to take the
// rest with it. An empty prefix is refused for the same reason — rm
// --recursive on the bare bucket is exactly the command the guard exists to
// make unwritable.
func BundleDeleteJob(p JobParams) *batchv1.Job {
	del := storageTools("bundle-delete", `set -eu
[ -n "${BUNDLE_PREFIX}" ] || { echo "refusing to delete: empty bundle prefix" >&2; exit 1; }
`+rcloneRemote(bundleRemote)+`
# Nothing there is success, not failure: the bundle may never have been
# written (a capture that failed before its first upload), the bucket may not
# exist yet, or a previous attempt already removed the objects. But "nothing
# there" is what the store's listing says, not what a failed question means:
# a store that cannot be reached fails this Job. A failing "mc stat" used to
# be read as "nothing to delete", and the bundle was reported deleted.
#
# rclone says a bucket is not there by its exit status, 3; under a bucket
# that is there, a prefix with nothing below it lists empty.
status=0
listing="$(rclone lsf -R "bundle:${BUNDLE_BUCKET}/${BUNDLE_PREFIX}/" 2>/tmp/lsf.err)" || status=$?
if [ "${status}" -eq 3 ]; then
  echo "no bucket ${BUNDLE_BUCKET} - nothing to delete"
  exit 0
fi
if [ "${status}" -ne 0 ]; then
  echo "ERROR: could not list ${BUNDLE_BUCKET}/${BUNDLE_PREFIX}: $(cat /tmp/lsf.err)" >&2
  exit 1
fi
if [ -z "${listing}" ]; then
  echo "no objects under ${BUNDLE_BUCKET}/${BUNDLE_PREFIX} - nothing to delete"
  exit 0
fi
# A write-protected (WORM) bucket refuses to delete an object before its lock
# ends, and that refusal is the bucket doing its job, not a failure. So the
# objects' locks are read first: while any of them holds, nothing is deleted
# and the Job ends saying until when, in its termination message, which the
# operator reads to come back then. A legal hold has no end date: it is said
# as such. A store that keeps no locks reports none, and the bundle goes.
locks="$(rclone lsjson -R -M --files-only "bundle:${BUNDLE_BUCKET}/${BUNDLE_PREFIX}/")"
if printf '%s' "${locks}" | jq -e 'any(.[]; .Metadata["object-lock-legal-hold-status"] == "ON")' >/dev/null; then
  echo "bundle ${BUNDLE_BUCKET}/${BUNDLE_PREFIX} is under a legal hold - not deleted"
  printf '%s' "`+BundleLegalHold+`" > /dev/termination-log
  exit 0
fi
lock_end="$(printf '%s' "${locks}" | jq -r '[.[] | .Metadata["object-lock-retain-until-date"] // empty
  | sub("\\.[0-9]+"; "") | fromdateiso8601 | select(. > now)] | max // empty | todate')"
if [ -n "${lock_end}" ]; then
  echo "bundle ${BUNDLE_BUCKET}/${BUNDLE_PREFIX} is locked until ${lock_end} - not deleted yet"
  printf '%s %s' "`+BundleLockedUntil+`" "${lock_end}" > /dev/termination-log
  exit 0
fi
# The prefix as a directory: everything below BUNDLE_PREFIX/, and nothing of
# a bundle whose name merely begins the same way.
rclone purge "bundle:${BUNDLE_BUCKET}/${BUNDLE_PREFIX}"
echo "deleted bundle ${BUNDLE_BUCKET}/${BUNDLE_PREFIX}"`,
		append(bundleEnv(p), corev1.EnvVar{Name: "BUNDLE_PREFIX", Value: p.Prefix}))
	del.VolumeMounts = nil
	// A failure says why in the pod's status as well, where it outlives the
	// log's rotation; a lock says until when (BundleLockedUntil).
	del.TerminationMessagePolicy = corev1.TerminationMessageFallbackToLogsOnError
	return newJob(p, []corev1.Container{del}, nil, nil)
}

// What a bundle-delete container's termination message says when it deleted
// nothing because the bucket would refuse it: "locked-until <RFC 3339>", or
// "legal-hold".
const (
	BundleLockedUntil = "locked-until"
	BundleLegalHold   = "legal-hold"
)

// nodeSelectorFor pins a Job to one node by hostname, or leaves scheduling
// alone when no node is named.
//
// A selector rather than affinity: the requirement is absolute — the volume is
// on that node and nowhere else — and a selector says so in one line that
// kubectl describe prints plainly.
func nodeSelectorFor(node string) map[string]string {
	if node == "" {
		return nil
	}
	return map[string]string{corev1.LabelHostname: node}
}

// RunJobTTLSeconds is how long a finished Job of an export or a restore is
// kept. A run records a unit done when a pass sees its Job complete; the
// Job outliving the busiest operator's queue is what makes that certain.
// The run removes its Jobs when it is deleted.
const RunJobTTLSeconds int32 = 6 * 60 * 60

func newJob(p JobParams, containers, initContainers []corev1.Container, extraVolumes []corev1.Volume) *batchv1.Job {
	ttl := RunJobTTLSeconds
	backoff := p.BackoffLimit

	volumes := extraVolumes
	if needsWorkDir(containers, initContainers) {
		work := corev1.EmptyDirVolumeSource{}
		if p.ScratchLimit != "" {
			if q, err := resource.ParseQuantity(p.ScratchLimit); err == nil {
				work.SizeLimit = &q
			}
		}
		volumes = append(volumes, corev1.Volume{
			Name:         "work",
			VolumeSource: corev1.VolumeSource{EmptyDir: &work},
		})
	}

	labels := map[string]string{
		meta.TenantLabel:    p.Tenant,
		meta.AppLabel:       p.App,
		meta.ManagedByLabel: meta.ManagedByValue,
		meta.ComponentLabel: "tenant-export",
		ExportLabel:         p.Export,
	}
	if p.RunKind != "" {
		labels[RunKindLabel] = p.RunKind
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      p.Name,
			Namespace: p.Namespace,
			Labels:    labels,
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: &ttl,
			BackoffLimit:            &backoff,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						meta.TenantLabel:    p.Tenant,
						meta.ManagedByLabel: meta.ManagedByValue,
						// On the pod, not only the Job: the tenant-namespace
						// NetworkPolicy that lets a capture pod reach the
						// object store selects on this.
						meta.ComponentLabel: "tenant-export",
						ExportLabel:         p.Export,
					},
				},
				Spec: corev1.PodSpec{
					// Where the volume already is, when that matters. A
					// ReadWriteOnce claim attaches to one node, and the app
					// holding it keeps it there: a capture pod scheduled
					// anywhere else waits on
					//
					//   Multi-Attach error for volume "pvc-..."
					//   Volume is already used by pod(s) nextcloud-...
					//
					// for ever. Never failing, because a pod that cannot attach
					// never starts and so never fails — the app stays paused and
					// the export stays Running. It worked until now by luck: RWO
					// permits many pods on one node, so a capture landing on the
					// app's node attaches fine, and on a two-node cluster that is
					// a coin flip.
					NodeSelector: nodeSelectorFor(p.Node),
					// Never Always: a capture is a one-shot, and a restarting
					// pod would re-dump into an artifact already uploaded.
					RestartPolicy: corev1.RestartPolicyOnFailure,
					// Volume Jobs run in tenant namespaces, where Kyverno
					// enforces the pod-security baseline that platform-kernel
					// does not — the first tenant-namespace capture pod was
					// denied at admission for exactly these two settings.
					// Root without escalation is deliberate: an archive must
					// read app files whatever uid owns them, and neither
					// policy requires non-root.
					SecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					InitContainers: hardened(initContainers),
					Containers:     hardened(containers),
					Volumes:        volumes,
				},
			},
		},
	}
}

// ExportLabel ties every Job, and the pod it creates, back to the TenantExport
// that asked for it — which is how a controller restart finds work already in
// flight instead of starting it again.
const ExportLabel = "gentianos.io/tenant-export"

// RunKindLabel says which kind of run a Job's ExportLabel names: an export
// and a restore may share a name, and their Jobs then share ExportLabel.
const RunKindLabel = "gentianos.io/run-kind"

// The values of RunKindLabel.
const (
	RunKindExport  = "export"
	RunKindRestore = "restore"
)

func needsWorkDir(groups ...[]corev1.Container) bool {
	for _, group := range groups {
		for _, c := range group {
			for _, m := range c.VolumeMounts {
				if m.Name == "work" {
					return true
				}
			}
		}
	}
	return false
}

// bundleEnv gives a container the credentials to reach the bundle store and
// the name of the bucket it must ensure exists before writing.
//
// The endpoint comes from a different place depending on where bundles go, and
// that asymmetry is the point. The platform's own store records its address
// alongside its keys, so all three read from one Secret. A destination the
// operator configured has its address in the policy — a fact, not a
// credential — while only the keys come from the custodian. Reading
// the endpoint from the credential Secret in that case would mean an admin
// could change where every tenant's backups go by editing a secret.
func bundleEnv(p JobParams) []corev1.EnvVar {
	env := []corev1.EnvVar{{Name: "BUNDLE_BUCKET", Value: p.Bucket}}

	if p.Endpoint == "" {
		return append(env, storageEnv(p.uploadSecretName())...)
	}

	secret := p.uploadSecretName()
	env = append(env,
		corev1.EnvVar{Name: "S3_ENDPOINT", Value: p.Endpoint},
		meta.SecretEnv("S3_ACCESS_KEY", secret, DestinationAccessKeyField),
		meta.SecretEnv("S3_SECRET_KEY", secret, DestinationSecretKeyField),
	)
	if p.Region != "" {
		// The destination's region: rclone signs every request with it, and a
		// provider that requires one (AWS, Exoscale SOS) refuses a request
		// signed for another.
		env = append(env, corev1.EnvVar{Name: "S3_REGION", Value: p.Region})
	}
	if p.AddressingStyle.VirtualHost() {
		// A provider that serves a bucket only by its own host name.
		env = append(env, corev1.EnvVar{Name: "S3_ADDRESSING_STYLE", Value: string(p.AddressingStyle)})
	}
	return env
}

// PlatformStorageEnv addresses the platform's own object store, whose address
// travels with its credentials.
//
// Distinct from bundleEnv, which addresses wherever the bundle lives. The two
// are the same place only when bundles go to platform storage; with an external
// destination they are different systems with different credentials, and a Job
// that needs both must not assume one covers the other.
func PlatformStorageEnv() []corev1.EnvVar {
	return storageEnv(StorageAdminSecret)
}

// PostgresTLS makes a psql, pg_dump or pg_restore client refuse an unencrypted
// connection.
var PostgresTLS = corev1.EnvVar{Name: "PGSSLMODE", Value: "require"}

// PostgresAdminEnv, MariaDBAdminEnv and CacheAdminEnv are how a Job reaches
// a shared store as its administrator: the store's admin Secret, in the
// store's own namespace. Provisioning, capture, restore and destruction all
// connect this way, and each used to spell the block out for itself.
func PostgresAdminEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("PGHOST", PostgresAdminSecret, "host"),
		meta.SecretEnv("PGPORT", PostgresAdminSecret, "port"),
		meta.SecretEnv("PGUSER", PostgresAdminSecret, "username"),
		meta.SecretEnv("PGPASSWORD", PostgresAdminSecret, "password"),
		PostgresTLS,
	}
}

func keycloakAdminEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("KEYCLOAK_URL", KeycloakAdminSecret, "url"),
		meta.SecretEnv("KEYCLOAK_CLIENT_ID", KeycloakAdminSecret, "client_id"),
		meta.SecretEnv("KEYCLOAK_CLIENT_SECRET", KeycloakAdminSecret, "client_secret"),
	}
}

func MariaDBAdminEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("MYSQL_HOST", MariaDBAdminSecret, "host"),
		meta.SecretEnv("MYSQL_TCP_PORT", MariaDBAdminSecret, "port"),
		meta.SecretEnv("MYSQL_PWD", MariaDBAdminSecret, "password"),
		meta.SecretEnv("MYSQL_ADMIN_USER", MariaDBAdminSecret, "username"),
	}
}

// CacheAdminEnv addresses the shared cache as its administrator.
func CacheAdminEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("CACHE_HOST", CacheAdminSecret, "host"),
		meta.SecretEnv("CACHE_PORT", CacheAdminSecret, "port"),
		meta.SecretEnv("CACHE_PASSWORD", CacheAdminSecret, "password"),
	}
}

// shellSingleQuote renders a value as a single-quoted shell word.
//
// Every name reaching these scripts is derived by this package from a Tenant
// name and a profile name, both constrained by the API server, so none of them
// can currently contain a quote. That is a property of today's callers rather
// than of the scripts, and these scripts run as database and storage
// superusers, so they do not rely on it.
func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func sortedUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
