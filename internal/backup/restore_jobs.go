/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/keycloak"
	"github.com/gentian-org/gentian-os/internal/meta"
)

// IdentityEnvVar carries an age identity into a restore's decryption step.
const IdentityEnvVar = "GENTIAN_BUNDLE_IDENTITY"

// Decryption is what a restore needs to open a bundle.
//
// A recipient bundle needs the identity, which by design lives off the cluster
// with the recovery kit — so a restore has to be handed it rather than finding
// it. That is the cost of the escrow model working at all, and asking for it at
// restore time is the point where an operator proves they still have it.
type Decryption struct {
	Mode gentianov1alpha1.ExportEncryptionMode

	// SecretName holds either the passphrase or the age identity, in the Job's
	// own namespace. The controller stages it and removes it afterwards.
	SecretName string
	SecretKey  string
}

// Validate reports why a bundle cannot be opened.
func (d Decryption) Validate() error {
	if d.SecretName == "" {
		switch d.Mode {
		case gentianov1alpha1.ExportEncryptionPassphrase:
			return fmt.Errorf("this bundle is passphrase-encrypted: spec.decryption.passphraseSecretRef is required")
		default:
			return fmt.Errorf(
				"this bundle is encrypted to an age recipient: spec.decryption.identitySecretRef is required " +
					"(the identity is escrowed off-cluster with the recovery kit)")
		}
	}
	return nil
}

// fetchAndDecrypt produces the init container that pulls one artifact from the
// bundle, checks it against the checksum recorded beside it, and decrypts it.
//
// Verification happens before decryption and the Job fails on a mismatch. A
// truncated upload is indistinguishable from a complete one until something
// compares it against what was written, and restoring half a database over a
// live one is the worst outcome this system can produce.
func fetchAndDecrypt(d Decryption, p JobParams, artefact, localFile string) corev1.Container {
	remote := fmt.Sprintf("%s:%s/%s/%s%s", bundleRemote, p.Bucket, p.Prefix, artefact, EncryptedSuffix)
	cipher := workDir + "/" + localFile + EncryptedSuffix
	plain := workDir + "/" + localFile

	var decrypt string
	switch d.Mode {
	case gentianov1alpha1.ExportEncryptionPassphrase:
		decrypt = fmt.Sprintf(`printf '%%s\n' "${%s}" \
  | script -qec "age -d -o '%s' '%s'" /dev/null >/dev/null`, PassphraseEnvVar, plain, cipher)
	default:
		decrypt = fmt.Sprintf(`printf '%%s' "${%s}" > /tmp/identity
chmod 600 /tmp/identity
age -d -i /tmp/identity -o '%s' '%s'
rm -f /tmp/identity`, IdentityEnvVar, plain, cipher)
	}

	// Nothing is fetched but the artefact: the storage tools carry rclone and
	// age. This step used to download MinIO's client at run time, from an
	// address that stopped answering when MinIO withdrew it -- and with it
	// every restore of every kind.
	script := fmt.Sprintf(`set -eu
%[1]s
%[7]s

rclone copyto "%[2]s" '%[3]s'
rclone cat "%[2]s.sha256" > /tmp/expected.sha256
actual="$(sha256sum '%[3]s' | cut -d' ' -f1)"
expected="$(cat /tmp/expected.sha256 | tr -d '[:space:]')"
if [ "${actual}" != "${expected}" ]; then
  echo "ERROR: checksum mismatch for %[4]s (expected ${expected}, got ${actual})" >&2
  exit 1
fi

%[5]s
[ -s '%[6]s' ] || { echo "ERROR: decryption produced no output" >&2; exit 1; }
rm -f '%[3]s'
echo "fetched and decrypted %[4]s"`,
		encryptBootstrap(Encryption{Mode: d.Mode}), remote, cipher, artefact, decrypt, plain, rcloneRemote(bundleRemote))

	container := storageTools("fetch", script, bundleEnv(p))
	if d.SecretName != "" {
		name := PassphraseEnvVar
		if d.Mode != gentianov1alpha1.ExportEncryptionPassphrase {
			name = IdentityEnvVar
		}
		container.Env = append(container.Env, meta.SecretEnv(name, d.SecretName, d.SecretKey))
	}
	return container
}

// Every restore Job below takes two names: artefact, the path in the bundle
// the manifest gives for what was captured, and the database, bucket or
// claim of the tenant being restored into. A bundle is restored only into the
// tenant of its own name, and still the two differ wherever the tenant's
// database or bucket prefix (spec.isolation) is not the one it had where the
// bundle was taken -- on another cluster, say.

// A restore loads what a bundle holds, and a bundle can be made by anyone
// who may upload one. So the bundle's SQL is never run as the server's
// administrator. The restore Jobs of a database are three steps:
//
//   - prepare, as the administrator: whose database it is, what has to be
//     made or emptied, and a login for the load (restoreLoginFile) that can
//     do what the app's own account can and nothing else;
//   - load, with that login and no administrator's credential in the
//     container: the bundle's SQL;
//   - finish, as the administrator: what only it may do after the load, and
//     the login taken away again.
//
// The load step records how it ended (restoreLoadStatusFile) and itself
// always ends well, so that the finish step runs whatever happened and
// takes the login away; the finish step then fails the Job for a load that
// failed. A load step that is killed outright leaves the login, and the
// next prepare step replaces it.

// restoreLoginFile holds the login a restore's load step connects with: its
// name on the first line, its password on the second.
const restoreLoginFile = workDir + "/login"

// restoreAccountFile holds how the app's own account signs in, as the
// prepare step found it; the finish step puts it back, so that the account
// comes out of a restore as it went in, whatever the bundle's SQL did to it.
const restoreAccountFile = workDir + "/account"

// restoreLoadStatusFile holds the exit status of a restore's load.
const restoreLoadStatusFile = workDir + "/load-status"

// restoreLoadScript is a load step: the load is run on its own, its status
// written down, and the step ends well. The load is a script file of its
// own so that set -e holds in it.
func restoreLoadScript(shell, load string) string {
	return fmt.Sprintf(`set -eu
rm -f %[1]s
cat > /tmp/load.sh <<'GENTIAN_LOAD'
set -eu
%[3]s
GENTIAN_LOAD
status=0
%[2]s /tmp/load.sh || status=$?
printf '%%s\n' "${status}" > %[1]s
if [ "${status}" != 0 ]; then
  echo "ERROR: the load ended with status ${status}; the next step takes the login away and fails the restore" >&2
fi
exit 0`, restoreLoadStatusFile, shell, load)
}

// restoreLoadFailed is the finish step's test, after its cleanup, of how
// the load ended.
var restoreLoadFailed = fmt.Sprintf(`status=missing
if [ -f %[1]s ]; then status="$(cat %[1]s)"; fi
rm -f %[1]s
if [ "${status}" != 0 ]; then
  echo "ERROR: the load failed (status ${status}); see the output of the load step" >&2; exit 1
fi`, restoreLoadStatusFile)

// postgresAdminInAppDatabase is how an administrator's step connects: with
// pg_catalog alone on its search path, so that nothing the bundle made in
// the app's database is found by name in place of the server's own.
func postgresAdminInAppDatabase() []corev1.EnvVar {
	return append(PostgresAdminEnv(), corev1.EnvVar{Name: "PGOPTIONS", Value: "-c search_path=pg_catalog"})
}

// postgresLoaderEnv reaches the server as the admin Secret says, without
// its user and password: the load step connects with restoreLoginFile.
func postgresLoaderEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("PGHOST", PostgresAdminSecret, "host"),
		meta.SecretEnv("PGPORT", PostgresAdminSecret, "port"),
		PostgresTLS,
	}
}

// postgresMakeLogin, in a prepare step with ROLE set, makes the load's
// login: a role of its own that may log in for a day and is a member of the
// app's role, and so has its rights and no others, and none of a
// superuser's. One a restore of the same role left behind is replaced.
const postgresMakeLogin = `LOGIN="restore.$(printf '%s' "${ROLE}" | md5sum | cut -c1-24)"
PW="$(head -c 24 /dev/urandom | od -An -v -tx1 | tr -d ' \n')"
psql -v ON_ERROR_STOP=1 -q -v login="${LOGIN}" -v app_role="${ROLE}" -v pw="${PW}" -d postgres >/dev/null <<'PSQL'
SELECT format('DROP ROLE %I', :'login') WHERE EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'login')
\gexec
SELECT format('CREATE ROLE %I LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS INHERIT VALID UNTIL %L PASSWORD %L IN ROLE %I',
              :'login', (now() + interval '1 day')::text, :'pw', :'app_role')
\gexec
PSQL
(umask 077; printf '%s\n%s\n' "${LOGIN}" "${PW}" > ` + restoreLoginFile + `)
unset PW
(umask 077; psql -v ON_ERROR_STOP=1 -tA -v app_role="${ROLE}" -d postgres > ` + restoreAccountFile + ` <<'PSQL'
SELECT coalesce(rolpassword, '') FROM pg_authid WHERE rolname = :'app_role';
PSQL
)
echo "a login for the load, as ${ROLE}, is ready"`

// postgresUseLogin, first in a load step, connects as the login.
const postgresUseLogin = `PGUSER="$(sed -n 1p ` + restoreLoginFile + `)"
PGPASSWORD="$(sed -n 2p ` + restoreLoginFile + `)"
export PGUSER PGPASSWORD
`

// postgresDropLogin, in a finish step, takes the login away.
const postgresDropLogin = `LOGIN=""
if [ -f ` + restoreLoginFile + ` ]; then LOGIN="$(sed -n 1p ` + restoreLoginFile + `)"; fi
rm -f ` + restoreLoginFile + `
if [ -n "${LOGIN}" ]; then
  psql -v ON_ERROR_STOP=1 -q -v login="${LOGIN}" -d postgres >/dev/null <<'PSQL'
SELECT format('DROP ROLE %I', :'login') WHERE EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'login')
\gexec
PSQL
fi
# The app's account as it was before the load, whatever the load did to it.
if [ -s ` + restoreAccountFile + ` ]; then
  psql -v ON_ERROR_STOP=1 -q -v app_role="${ROLE}" -v pw="$(cat ` + restoreAccountFile + `)" -d postgres >/dev/null <<'PSQL'
SELECT format('ALTER ROLE %I PASSWORD %L', :'app_role', :'pw')
  FROM pg_authid WHERE rolname = :'app_role' AND rolpassword IS DISTINCT FROM :'pw'
\gexec
PSQL
fi
rm -f ` + restoreAccountFile

func postgresContainer(name, script string, env []corev1.EnvVar) corev1.Container {
	return corev1.Container{
		Name:         name,
		Image:        kernel.PostgresProvisionerImage(),
		Command:      []string{"/bin/sh", "-c"},
		Args:         []string{script},
		Env:          env,
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
}

// PostgresRestoreJob loads one database back from its dump, in the three
// steps every database restore has (restoreLoginFile).
func PostgresRestoreJob(p JobParams, d Decryption, artefact, database string) *batchv1.Job {
	names := fmt.Sprintf("ROLE=%s\nDB=%s\n", shellSingleQuote(p.restoreRole()), shellSingleQuote(database))
	prepare := postgresContainer("pg-restore-prepare", fmt.Sprintf(`set -eu
%[1]s
# Whose database this is, before anything in it is touched. The database a
# restore loads is the one provisioning made for this app, and provisioning
# made its role the owner. One that is not there, or is another role's, is
# not this app's: everything below would hand its objects to this role and
# replace its contents. Refused, with nothing changed.
owner="$(psql -v ON_ERROR_STOP=1 -tA -v db="${DB}" -d postgres <<'PSQL'
SELECT r.rolname FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba WHERE d.datname = :'db';
PSQL
)"
if [ -z "${owner}" ]; then
  echo "ERROR: database ${DB} is not there; it is made when the app is installed, and a restore does not make it" >&2; exit 1
fi
if [ "${owner}" != "${ROLE}" ]; then
  echo "ERROR: refused: database ${DB} is owned by ${owner}, not by ${ROLE}, the role this restore loads for. Nothing was changed" >&2; exit 1
fi

# Ownership first. A restore that failed part way may leave objects owned by
# another role than the app's, and the load -- which can do what the app can
# -- cannot drop what the app does not own. The database then wedges at
# exactly the moment someone is trying to recover it. Normalising here makes
# a retry self-healing instead. Extension-owned objects are left alone: they
# belong to the extension, not the app, and so are dependent ones -- a
# serial or identity sequence follows the owner of the table it belongs to
# and postgres refuses to reassign it on its own.
#
# Generated statements piped through \gexec rather than a PL/pgSQL block:
# psql substitutes :'var' only outside quoted literals, and a dollar-quoted
# body is a quoted literal. No procedural block also means no dollar-quoting
# to be eaten by Kubernetes container-arg expansion.
psql -v ON_ERROR_STOP=1 -v app_role="${ROLE}" -d "${DB}" <<'PSQL'
SELECT format('ALTER SCHEMA %%I OWNER TO %%I', nspname, :'app_role')
  FROM pg_namespace
 WHERE nspname NOT LIKE 'pg\_%%'
   AND nspname NOT IN ('information_schema', 'public')
\gexec

SELECT format('ALTER %%s %%I.%%I OWNER TO %%I',
              CASE c.relkind
                WHEN 'S' THEN 'SEQUENCE'
                WHEN 'v' THEN 'VIEW'
                WHEN 'm' THEN 'MATERIALIZED VIEW'
                ELSE 'TABLE'
              END,
              n.nspname, c.relname, :'app_role')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname NOT LIKE 'pg\_%%'
   AND n.nspname <> 'information_schema'
   AND c.relkind IN ('r', 'p', 'S', 'v', 'm')
   AND NOT EXISTS (SELECT 1 FROM pg_depend d
                    WHERE d.objid = c.oid
                      AND d.deptype IN ('a', 'i', 'e'))
\gexec
PSQL
echo "ownership normalised to ${ROLE}"

# The schemas the app role's schema roles own: the load leaves them out of
# its count of the dump's schemas, and the finish step gives them back.
psql -v ON_ERROR_STOP=1 -tA -v app_role="${ROLE}" -d postgres > %[2]s/role-schemas <<'PSQL'
%[3]s
PSQL
%[4]s`, names, workDir, SchemaRoleNamesSQL, postgresMakeLogin), postgresAdminInAppDatabase())

	// --clean --if-exists drops each object before recreating it, so a
	// restore over a live database replaces its contents rather than merging
	// into them. Merging is the silent-corruption case: rows the bundle does
	// not contain would survive and look restored. --single-transaction makes
	// the whole load atomic: a failure half way leaves the database as it
	// was. --role: the login is a member of the app's role, and the objects
	// must belong to the app.
	//
	// The app's tables are in a schema of the database's name, the one its
	// role's search_path reads first (provisioning makes it). A dump taken of
	// another tenant's database -- a bundle brought to another tenant -- names
	// that schema after the database it was taken of. Loaded as it is, its
	// tables went in beside the tenant's own, under the old name, and the app
	// went on reading its own. So where the dump's one schema has another name
	// than this database, the tenant's schema goes, the dump's is made for the
	// clean step to find, the dump is loaded, and its schema takes the
	// database's name -- all in one transaction. A dump of several schemas,
	// or of this database's own, is loaded as it is. A schema role's schema
	// is not the app's one: it keeps its name in every tenant, and is left out
	// of that count.
	load := postgresContainer("pg-restore", restoreLoadScript("sh", fmt.Sprintf(`%[1]s%[2]s
schemas="$(pg_restore -l %[3]s/dump.pgc | awk '$4 == "SCHEMA" && $5 == "-" && $6 != "public" {print $6}' | sort -u | awk -v held=%[3]s/role-schemas 'BEGIN { while ((getline line < held) > 0) skip[line] = 1 } !($0 in skip)')"
src=""
if [ "$(printf '%%s\n' "${schemas}" | grep -c .)" = "1" ] && [ "${schemas}" != "${DB}" ]; then
  src="${schemas}"
fi
if [ -z "${src}" ]; then
  pg_restore --role="${ROLE}" --clean --if-exists --no-owner --no-acl --single-transaction \
    --dbname="${DB}" %[3]s/dump.pgc
  echo "loaded %[4]s"
  exit 0
fi
pg_restore --role="${ROLE}" --clean --if-exists --no-owner --no-acl -f %[3]s/restore.sql %[3]s/dump.pgc
cat > %[3]s/before.sql <<'PSQL'
SET ROLE :"app_role";
DROP SCHEMA IF EXISTS :"db" CASCADE;
CREATE SCHEMA IF NOT EXISTS :"src" AUTHORIZATION :"app_role";
PSQL
cat > %[3]s/after.sql <<'PSQL'
SET ROLE :"app_role";
ALTER SCHEMA :"src" RENAME TO :"db";
PSQL
psql -v ON_ERROR_STOP=1 -v db="${DB}" -v src="${src}" -v app_role="${ROLE}" --single-transaction -q \
  -d "${DB}" -f %[3]s/before.sql -f %[3]s/restore.sql -f %[3]s/after.sql >/dev/null
rm -f %[3]s/restore.sql
echo "loaded %[4]s; the dump's schema ${src} is its schema %[4]s"`, names, postgresUseLogin, workDir, database)), postgresLoaderEnv())

	// The load puts every object back as the app's own; each schema role is
	// given its schema again after it.
	finish := postgresContainer("pg-restore-finish", fmt.Sprintf(`set -eu
%[1]s
%[2]s
%[3]s
psql -v ON_ERROR_STOP=1 -q -v app_role="${ROLE}" -d "${DB}" >/dev/null <<'PSQL'
%[4]s
PSQL
echo "restored %[5]s"`, names, postgresDropLogin, restoreLoadFailed, SchemaRoleOwnershipSQL, database), postgresAdminInAppDatabase())

	return restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "dump.pgc"),
		prepare,
		load,
	}, finish, nil)
}

// PostgresOwnedRestoreJob puts back the databases an app's role owned
// besides the provisioned one, from the archive PostgresOwnedDumpJob wrote.
//
// Under which name: a database's name is whatever the app chose, and one
// server holds every tenant's. Where the provisioned database has the name
// it had in the bundle -- source and database are the same -- each keeps its
// name. Where it does not, the tenant's database prefix here is another than
// where the bundle was taken, and each is put back under the provisioned
// database here, as MariaDB's are: a name that began with the source's
// provisioned name begins with the target's instead, and any other name is
// prefixed with it.
//
// Each is created if it is not there, owned by the app's role, and loaded
// the way the provisioned one is: its contents are replaced by the dump's.
// One that is there and is another role's is not this app's to replace, and
// fails the restore before anything is changed -- under any name, which is
// what keeps a restore out of another tenant's database whatever the naming
// did. A database the role owns now that the archive does not hold is left
// as it is -- the bundle says nothing about it, and a restore does not
// destroy what its bundle does not cover -- and is named in the Job's
// output.
func PostgresOwnedRestoreJob(p JobParams, d Decryption, artefact, source, database string) *batchv1.Job {
	unpack := toolsContainer("unpack-owned", fmt.Sprintf(`set -eu
mkdir -p %[1]s/owned
tar xzf %[1]s/owned.tar.gz -C %[1]s/owned
[ -f %[1]s/owned/INDEX ] || { echo "ERROR: the archive has no INDEX" >&2; exit 1; }
echo "unpacked the archive of owned databases"`, workDir))
	names := fmt.Sprintf("ROLE=%s\nDB=%s\nSRC=%s\n", shellSingleQuote(p.restoreRole()), shellSingleQuote(database), shellSingleQuote(source))

	// Every name is settled and every database checked and made before any
	// is loaded: the name each is loaded under, one a line, in TARGETS, and
	// "<name in the bundle>=<name here>" in PAIRS for the report.
	prepare := postgresContainer("pg-restore-owned-prepare", fmt.Sprintf(`set -eu
%[1]s
: > %[2]s/owned/TARGETS
: > %[2]s/owned/PAIRS
n=0
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  [ -s "%[2]s/owned/${n}.pgc" ] || { echo "ERROR: the archive lists ${name} and holds no dump of it" >&2; exit 1; }
  if [ "${SRC}" = "${DB}" ]; then
    target="${name}"
  else
    case "${name}" in
      "${SRC}_"*) target="${DB}_${name#"${SRC}_"}" ;;
      *) target="${DB}_${name}" ;;
    esac
  fi
  # PostgreSQL cuts a longer name short and says so in a notice nobody reads.
  if [ "$(printf '%%s' "${target}" | wc -c)" -gt 63 ]; then
    echo "ERROR: ${name} would be restored as ${target}, which is longer than a database name may be" >&2; exit 1
  fi
  owner="$(psql -v ON_ERROR_STOP=1 -tA -v db="${target}" -d postgres <<'PSQL'
SELECT r.rolname FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba WHERE d.datname = :'db';
PSQL
)"
  if [ -n "${owner}" ] && [ "${owner}" != "${ROLE}" ]; then
    echo "ERROR: refused: ${name} would be restored as ${target}, which is a database ${owner} owns, not ${ROLE}. Nothing was changed" >&2; exit 1
  fi
  printf '%%s\n' "${target}" >> %[2]s/owned/TARGETS
  printf '%%s=%%s\n' "${name}" "${target}" >> %[2]s/owned/PAIRS
  n=$((n + 1))
done < %[2]s/owned/INDEX
while IFS= read -r target; do
  psql -v ON_ERROR_STOP=1 -v db="${target}" -v app_role="${ROLE}" -d postgres </dev/null <<'PSQL'
SELECT format('CREATE DATABASE %%I OWNER %%I', :'db', :'app_role')
 WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = :'db')
\gexec
PSQL
done < %[2]s/owned/TARGETS
echo "${n} database(s) to restore"
%[3]s`, names, workDir, postgresMakeLogin), postgresAdminInAppDatabase())

	// By PGDATABASE for the same reason the dump is: the name is the
	// tenant's. pg_restore connects only when it is given a database, so it
	// writes the script and psql applies it -- to a file first, not through
	// a pipe, so that a pg_restore that fails stops the load rather than
	// handing psql half a dump. Neither reads its input: the loop's is the
	// list of names still to do.
	load := postgresContainer("pg-restore-owned", restoreLoadScript("sh", fmt.Sprintf(`%[1]s%[2]s
n=0
while IFS= read -r target; do
  pg_restore --role="${ROLE}" --clean --if-exists --no-owner --no-acl -f "%[3]s/owned/${n}.sql" "%[3]s/owned/${n}.pgc" </dev/null
  PGDATABASE="${target}" psql -v ON_ERROR_STOP=1 --single-transaction -q -f "%[3]s/owned/${n}.sql" </dev/null >/dev/null
  rm -f "%[3]s/owned/${n}.sql"
  echo "loaded ${target}"
  n=$((n + 1))
done < %[3]s/owned/TARGETS`, names, postgresUseLogin, workDir)), postgresLoaderEnv())

	finish := postgresContainer("pg-restore-owned-finish", fmt.Sprintf(`set -eu
%[1]s
%[2]s
%[3]s
cp %[4]s/owned/PAIRS /tmp/pairs
while IFS= read -r pair; do echo "restored ${pair%%%%=*} as ${pair#*=}"; done < /tmp/pairs
echo "restored $(wc -l < /tmp/pairs | tr -d ' ') database(s) ${ROLE} owned besides ${DB}"
%[5]s

psql -v ON_ERROR_STOP=1 -tA -v app_role="${ROLE}" -v app_db="${DB}" -d postgres > /tmp/now <<'PSQL'
%[6]s
PSQL
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  if ! grep -qxF -- "${name}" %[4]s/owned/TARGETS; then
    echo "NOTE: ${ROLE} owns ${name}, which the bundle does not hold; it was left as it is"
  fi
done < /tmp/now`, names, postgresDropLogin, restoreLoadFailed, workDir, reportOwnedNames, postgresOwnedSQL), postgresAdminInAppDatabase())

	return restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "owned.tar.gz"),
		unpack,
		prepare,
		load,
	}, finish, nil)
}

// OwnedNamesMessageLimit is how much of a restore Job's termination message
// the names of the owned databases it put back may take: Kubernetes keeps
// 4096 bytes of it.
const OwnedNamesMessageLimit = 4000

// reportOwnedNames is the end of a restore of owned databases: each one put
// back, as "<name in the bundle>=<name here>" on a line of its own, in the
// Job's termination message, for the operator to tell the app's
// post-restore commands. The names are not known before the Job runs. As
// many whole lines as the message holds; the Job's output names every one.
var reportOwnedNames = fmt.Sprintf(`REPORT="${TERMINATION_LOG:-/dev/termination-log}"
: > "${REPORT}"
size=0
while IFS= read -r pair; do
  len=$(printf '%%s\n' "${pair}" | wc -c)
  if [ $((size + len)) -gt %d ]; then
    echo "NOTE: not every name fits in what this Job reports; the output above names every one"
    break
  fi
  printf '%%s\n' "${pair}" >> "${REPORT}"
  size=$((size + len))
done < /tmp/pairs`, OwnedNamesMessageLimit)

// ParseOwnedNames reads what reportOwnedNames left: the pairs, in order. A
// line that is not one name, "=" and another is left out: a name with "=" in
// it cannot be told apart from the pair.
func ParseOwnedNames(message string) []string {
	var pairs []string
	for _, line := range strings.Split(message, "\n") {
		if strings.Count(line, "=") == 1 {
			pairs = append(pairs, line)
		}
	}
	return pairs
}

// mariadbMakeLogin, in a prepare step with MARIADB set, lets the load sign
// in as the app's own account, user: MariaDB checks a definer against the
// account that loads, and a dump's views, triggers and routines name the
// app's. The account gets a second password beside its own for the load,
// random and written to restoreLoginFile; how it signs in otherwise is kept
// in restoreAccountFile for mariadbEndLogin. Its own password goes on
// working throughout. An account a restore left with two passwords is given
// a new second one: the first is always its own.
func mariadbMakeLogin(user string) string {
	return fmt.Sprintf(`PW="$(head -c 24 /dev/urandom | od -An -v -tx1 | tr -d ' \n')"
(umask 077; "${MARIADB[@]}" -N -s --raw > %[2]s <<'SQL'
SELECT CONCAT(HEX(JSON_VALUE(Priv, '$.plugin')), ' ', HEX(JSON_VALUE(Priv, '$.authentication_string')))
  FROM mysql.global_priv WHERE User = '%[1]s' AND Host = '%%';
SQL
)
[ -s %[2]s ] || { echo "ERROR: the app's account %[1]s is not there; it is made when the app is installed" >&2; exit 1; }
{
printf "SET @pw = '%%s';\n" "${PW}"
cat <<'SQL'
DELIMITER //
BEGIN NOT ATOMIC
  DECLARE account LONGTEXT;
  SET account = (SELECT Priv FROM mysql.global_priv WHERE User = '%[1]s' AND Host = '%%');
  IF JSON_VALUE(account, '$.plugin') IS NULL OR JSON_VALUE(account, '$.plugin') NOT REGEXP '^[a-z0-9_]+$'
     OR JSON_VALUE(account, '$.authentication_string') IS NULL THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'the app''s account does not sign in with a password';
  END IF;
  EXECUTE IMMEDIATE CONCAT('ALTER USER ''%[1]s''@''%%'' IDENTIFIED VIA ', JSON_VALUE(account, '$.plugin'),
    ' USING ', QUOTE(JSON_VALUE(account, '$.authentication_string')),
    ' OR mysql_native_password USING PASSWORD(', QUOTE(@pw), ')');
END//
SQL
} | "${MARIADB[@]}"
(umask 077; printf '%%s\n%%s\n' '%[1]s' "${PW}" > %[3]s)
unset PW
echo "the load signs in as %[1]s"`, user, restoreAccountFile, restoreLoginFile)
}

// mariadbEndLogin, in a finish step with MARIADB set, gives the app's
// account back the one way of signing in it had before the load.
func mariadbEndLogin(user string) string {
	return fmt.Sprintf(`rm -f %[2]s
if [ -s %[3]s ]; then
  read -r plugin auth < %[3]s
  {
  printf "SET @plugin = CONVERT(UNHEX('%%s') USING utf8mb4), @auth = CONVERT(UNHEX('%%s') USING utf8mb4);\n" "${plugin}" "${auth}"
  cat <<'SQL'
DELIMITER //
BEGIN NOT ATOMIC
  IF @plugin NOT REGEXP '^[a-z0-9_]+$' THEN
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'the account as it was could not be read back';
  END IF;
  EXECUTE IMMEDIATE CONCAT('ALTER USER ''%[1]s''@''%%'' IDENTIFIED VIA ', @plugin, ' USING ', QUOTE(@auth));
END//
SQL
  } | "${MARIADB[@]}"
  rm -f %[3]s
  echo "%[1]s signs in as before"
fi`, user, restoreLoginFile, restoreAccountFile)
}

// mariadbLoaderEnv reaches the server as the admin Secret says, without its
// user and password: the load signs in with restoreLoginFile.
func mariadbLoaderEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		meta.SecretEnv("MYSQL_HOST", MariaDBAdminSecret, "host"),
		meta.SecretEnv("MYSQL_TCP_PORT", MariaDBAdminSecret, "port"),
	}
}

// mariadbLoader is the client of a load step. --binary-mode: a dump is read
// as SQL and nothing else, none of the client's own commands.
const mariadbLoader = `MYSQL_PWD="$(sed -n 2p ` + restoreLoginFile + `)"
export MYSQL_PWD
LOADER=(mariadb --binary-mode --host="${MYSQL_HOST}" --port="${MYSQL_TCP_PORT}" --user="$(sed -n 1p ` + restoreLoginFile + `)")
`

// mariadbAnyDefiner makes a dump's definers the account that loads it: a
// dump taken where the app's account had another name names that one.
// Only in the statements that make views, triggers, routines and events,
// which are the lines that begin with CREATE or a versioned comment; rows
// are never touched.
const mariadbAnyDefiner = "sed -E '/^(CREATE|\\/\\*!)/ s/DEFINER=`[^`]*`@`[^`]*`/DEFINER=CURRENT_USER/g'"

func mariadbContainer(name, script string, env []corev1.EnvVar) corev1.Container {
	return corev1.Container{
		Name:         name,
		Image:        kernel.MariaDBProvisionerImage(),
		Command:      []string{"/bin/bash", "-c"},
		Args:         []string{script},
		Env:          env,
		VolumeMounts: []corev1.VolumeMount{{Name: "work", MountPath: workDir}},
	}
}

// MariaDBRestoreJob loads one MariaDB database back, in the three steps
// every database restore has (restoreLoginFile), as user, the app's account.
func MariaDBRestoreJob(p JobParams, d Decryption, artefact, database, user string) *batchv1.Job {
	refusal := mariadbRefusal(database, user)
	script := func(s string) string {
		if refusal != "" {
			return refusal
		}
		return s
	}
	// Recreated rather than loaded into whatever is there: the dump is a
	// complete picture, and rows it does not contain have no business
	// surviving a restore that claims to return the database to that point.
	// The account's rights are on the database's name and outlive it.
	prepare := mariadbContainer("mariadb-restore-prepare", script(fmt.Sprintf(`set -euo pipefail
MARIADB=(%[1]s)
%[2]s
"${MARIADB[@]}" -e 'DROP DATABASE IF EXISTS %[3]s; CREATE DATABASE %[3]s;'
echo "%[3]s is empty"`, mariadbClient, mariadbMakeLogin(user), database)), MariaDBAdminEnv())

	// Unpacked first and then loaded: in a pipe a truncated archive would end
	// the load early and the exit status would be the client's.
	load := mariadbContainer("mariadb-restore", script(restoreLoadScript("bash", fmt.Sprintf(`set -o pipefail
%[1]s
gunzip %[2]s/dump.sql.gz
%[3]s %[2]s/dump.sql > %[2]s/load.sql
rm -f %[2]s/dump.sql
"${LOADER[@]}" '%[4]s' < %[2]s/load.sql
rm -f %[2]s/load.sql
echo "loaded %[4]s"`, mariadbLoader, workDir, mariadbAnyDefiner, database))), mariadbLoaderEnv())

	finish := mariadbContainer("mariadb-restore-finish", script(fmt.Sprintf(`set -euo pipefail
MARIADB=(%[1]s)
%[2]s
%[3]s
echo "restored %[4]s"`, mariadbClient, mariadbEndLogin(user), restoreLoadFailed, database)), MariaDBAdminEnv())

	return restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "dump.sql.gz"),
		prepare,
		load,
	}, finish, nil)
}

// MariaDBOwnedRestoreJob puts back the databases that were an app's besides
// the provisioned one, from the archive MariaDBOwnedDumpJob wrote.
//
// A database is the app's by its name, and the name begins with the
// provisioned database's -- which is the tenant's prefix and the app's, and
// so is another name where the tenant's prefix here is another. Each
// database in the archive is therefore put back under the provisioned name
// here: source_reports of the bundle becomes database_reports. Under that
// name it is the app's here, within what its user may touch and what a
// purge drops.
//
// Each is created or, where it is there, replaced, as the provisioned one
// is. One whose name here is a database another account holds rights on is
// not the app's to replace, and fails the restore before any is replaced. A
// database that is the app's now and that the archive does not hold is left
// as it is -- the bundle says nothing about it -- and is named in the Job's
// output.
//
// The names are the app's own choice: each is handed to the server as hex
// and quoted by it, and reaches the client only as an argument.
func MariaDBOwnedRestoreJob(p JobParams, d Decryption, artefact, source, database, user string) *batchv1.Job {
	unpack := toolsContainer("unpack-owned", fmt.Sprintf(`set -eu
mkdir -p %[1]s/owned
tar xzf %[1]s/owned.tar.gz -C %[1]s/owned
[ -f %[1]s/owned/INDEX ] || { echo "ERROR: the archive has no INDEX" >&2; exit 1; }
echo "unpacked the archive of owned databases"`, workDir))
	refusal := mariadbRefusal(database, user)
	script := func(s string) string {
		if refusal != "" {
			return refusal
		}
		return s
	}
	names := fmt.Sprintf("SRC=%s\nDB=%s\n", shellSingleQuote(source), shellSingleQuote(database))

	// Every name is settled and every database checked before any is
	// replaced: the name each is loaded under, one a line, in TARGETS, and
	// "<name in the bundle>=<name here>" in PAIRS for the report.
	prepare := mariadbContainer("mariadb-restore-owned-prepare", script(fmt.Sprintf(`set -euo pipefail
%[1]s
MARIADB=(%[2]s)
: > %[3]s/owned/TARGETS
: > %[3]s/owned/PAIRS
n=0
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  [ -s "%[3]s/owned/${n}.sql.gz" ] || { echo "ERROR: the archive lists ${name} and holds no dump of it" >&2; exit 1; }
  case "${name}" in
    "${SRC}_"*) ;;
    *) echo "ERROR: the archive lists ${name}, which is not named as a database of ${SRC}" >&2; exit 1 ;;
  esac
  target="${DB}_${name#"${SRC}_"}"
  hex="$(printf '%%s' "${target}" | od -An -v -tx1 | tr -d ' \n')"
  {
  printf "SET @db = CONVERT(UNHEX('%%s') USING utf8mb4);\n" "${hex}"
  cat <<'SQL'
DELIMITER //
BEGIN NOT ATOMIC
  DECLARE why VARCHAR(512);
  IF %[4]s THEN
    SET why = CONCAT('refused: ', @db, ' is a database another account holds rights on');
    SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = why;
  END IF;
END//
SQL
  } | "${MARIADB[@]}"
  printf '%%s\n' "${target}" >> %[3]s/owned/TARGETS
  printf '%%s=%%s\n' "${name}" "${target}" >> %[3]s/owned/PAIRS
  n=$((n + 1))
done < %[3]s/owned/INDEX
%[5]s
while IFS= read -r target; do
  hex="$(printf '%%s' "${target}" | od -An -v -tx1 | tr -d ' \n')"
  {
  printf "SET @db = CONVERT(UNHEX('%%s') USING utf8mb4);\n" "${hex}"
  cat <<'SQL'
EXECUTE IMMEDIATE CONCAT('DROP DATABASE IF EXISTS `+"`', REPLACE(@db, '`', '``'), '`"+`');
EXECUTE IMMEDIATE CONCAT('CREATE DATABASE `+"`', REPLACE(@db, '`', '``'), '`"+`');
SQL
  } | "${MARIADB[@]}"
done < %[3]s/owned/TARGETS
echo "${n} database(s) to restore"`, names, mariadbClient, workDir, mariadbHeldByAnother("@db", user), mariadbMakeLogin(user))), MariaDBAdminEnv())

	load := mariadbContainer("mariadb-restore-owned", script(restoreLoadScript("bash", fmt.Sprintf(`set -o pipefail
%[1]s
n=0
while IFS= read -r target; do
  gunzip "%[2]s/owned/${n}.sql.gz"
  %[3]s "%[2]s/owned/${n}.sql" > "%[2]s/owned/${n}.load.sql"
  rm -f "%[2]s/owned/${n}.sql"
  "${LOADER[@]}" "${target}" < "%[2]s/owned/${n}.load.sql"
  rm -f "%[2]s/owned/${n}.load.sql"
  echo "loaded ${target}"
  n=$((n + 1))
done < %[2]s/owned/TARGETS`, mariadbLoader, workDir, mariadbAnyDefiner))), mariadbLoaderEnv())

	finish := mariadbContainer("mariadb-restore-owned-finish", script(fmt.Sprintf(`set -euo pipefail
%[1]s
MARIADB=(%[2]s)
%[3]s
%[4]s
cp %[5]s/owned/PAIRS /tmp/pairs
while IFS= read -r pair; do echo "restored ${pair%%%%=*} as ${pair#*=}"; done < /tmp/pairs
echo "restored $(wc -l < /tmp/pairs | tr -d ' ') database(s) that were ${SRC}'s besides itself"
%[6]s

"${MARIADB[@]}" -N -s --raw > /tmp/now <<'SQL'
%[7]s ORDER BY s.schema_name;
SQL
while IFS= read -r name; do
  [ -n "${name}" ] || continue
  if ! grep -qxF -- "${name}" %[5]s/owned/TARGETS; then
    echo "NOTE: ${name} is ${DB}'s and the bundle does not hold it; it was left as it is"
  fi
done < /tmp/now`, names, mariadbClient, mariadbEndLogin(user), restoreLoadFailed, workDir, reportOwnedNames, mariadbOwnedSQL(database, user))), MariaDBAdminEnv())

	return restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "owned.tar.gz"),
		unpack,
		prepare,
		load,
	}, finish, nil)
}

// restoreRole is the role a restore gives the objects to.
func (p JobParams) restoreRole() string {
	if p.Role != "" {
		return p.Role
	}
	return PostgresRole(p.Tenant, p.App)
}

// S3RestoreJob puts one app bucket back: the bucket, the identity the app
// reads it with, and its objects.
//
// provision is the container install provisions the bucket with
// (ObjectStorageProvisionContainer), holding the key pair the vault holds
// for the app. A restore used to make the bucket and fill it and leave it at
// that: into a cluster where the bucket's user had not been made, the app
// came back to a bucket it was not allowed to read. It runs before the
// objects are written, so a restore that cannot provision does not replace
// the bucket's contents either.
func S3RestoreJob(p JobParams, d Decryption, artefact, bucket string, provision corev1.Container) *batchv1.Job {
	unpack := toolsContainer("unpack-bucket", fmt.Sprintf(`set -eu
mkdir -p %[1]s/restore
tar xzf %[1]s/bucket.tar.gz -C %[1]s/restore
echo "unpacked bucket archive"`, workDir))
	// Platform storage, not the bundle's location. The init container above
	// fetched the archive from wherever the bundle lives; this one puts the
	// app's objects back into the cluster's own object store, which is a different
	// system with different credentials whenever the bundle is external.
	//
	// Sharing bundleEnv here sent both at the destination: the restore tried to
	// create the app's bucket in someone else's account — denied, since the
	// policy's credential is scoped to objects — and had it been permitted it
	// would have mirrored the tenant's objects into the bundle bucket instead
	// of restoring them.
	restore := storageTools("s3-restore", "set -eu\n"+rcloneRemote(platformRemote)+fmt.Sprintf(`
# The bucket and the key the app reads it with were made by the step before
# this one, with the code install uses.
# sync makes the bucket match the archive rather than merging into it: an
# object deleted before the backup must not reappear, and one created since must
# not survive a restore that claims to return the tenant to that point.
# --ignore-times writes every object of the archive, whatever the one there
# looks like: an object of the same size and time is not the same object.
rclone sync --ignore-times %[1]s/restore "%[3]s:%[2]s"
echo "restored bucket %[2]s"`, workDir, bucket, platformRemote), PlatformStorageEnv())
	job := restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "bucket.tar.gz"),
		unpack,
		provision,
	}, restore, nil)
	// The provision step administers the store with weed shell.
	ObjectStoreShellPod(&job.Spec.Template)
	return job
}

// VolumeRestoreJob unpacks one claim's archive back onto it.
//
// The claim is mounted read-write here, unlike during capture. That makes this
// the most destructive Job the platform runs, which is why the controller only
// creates it with the app already paused: unpacking over a running app's volume
// would race its own writes.
func VolumeRestoreJob(p JobParams, d Decryption, artefact, claim string) *batchv1.Job {
	// Root, as only root puts each file back under the owner it had.
	restore := volumeToolsContainer("volume-restore", fmt.Sprintf(`set -eu
# Deliberately not deleting the target first: excludePaths mean the archive is
# not always a complete picture of the volume, and wiping data the profile chose
# not to capture would turn a documented omission into data loss.
tar xzf %s/volume.tar.gz -C /target
echo "restored volume %s"`, workDir, claim))
	restore.VolumeMounts = append(restore.VolumeMounts, corev1.VolumeMount{Name: "target", MountPath: "/target"})
	target := corev1.Volume{
		Name: "target",
		VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
		},
	}
	return restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "volume.tar.gz"),
	}, restore, []corev1.Volume{target})
}

// RealmSource is where a realm capture was taken, as far as a realm import
// needs it: where the tenant's domains there are not the ones it is
// restored into, both of each; and which clients the platform makes.
type RealmSource struct {
	// MailDomain is the tenant's mail domain where the capture was taken and
	// TargetMailDomain the one it is put back into. Set, both, only where
	// they differ: each person's address at MailDomain is put back at
	// TargetMailDomain under the same name, and a username that was that
	// address with it. A value that is not a domain's name moves nothing.
	MailDomain       string
	TargetMailDomain string

	// Domain is the tenant's domain where the capture was taken and
	// TargetDomain the one here; KernelDomain and TargetKernelDomain are the
	// cluster's. Each pair is set only where both are known and differ: a
	// client the tenant made, made here from the bundle, has each address
	// at a host of the old domain put at the same host of the new one -- the
	// tenant's domain before the cluster's, as the tenant's may lie inside
	// it. A value that is not a domain's name moves nothing.
	Domain             string
	TargetDomain       string
	KernelDomain       string
	TargetKernelDomain string

	// PlatformClients are the clientIds of the clients the platform makes
	// for apps, which their profiles name (identity.oidc.clientId,
	// identity.saml.entityId): with keycloak.PlatformClientPatterns, how a
	// client of a bundle taken before the platform marked its clients
	// (keycloak.PlatformMarkerAttribute) is known as the platform's.
	PlatformClients []string
}

// mailDomainName is a domain's name, in lower case: what a mail domain a
// realm import rewrites addresses between may be.
var mailDomainName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// mailMove is the two mail domains a realm import moves addresses between,
// both "" when there is no move: they are the same, either is unknown, or
// either is not a domain's name.
func (s RealmSource) mailMove() (from, to string) {
	if move := domainMove(s.MailDomain, s.TargetMailDomain); move != nil {
		return move[0], move[1]
	}
	return "", ""
}

// domainMove is one pair of domains a realm import moves addresses
// between, nil when there is no move: they are the same, either is unknown,
// or either is not a domain's name.
func domainMove(from, to string) []string {
	from, to = strings.ToLower(from), strings.ToLower(to)
	if from == to || len(from) > 253 || len(to) > 253 || !mailDomainName.MatchString(from) || !mailDomainName.MatchString(to) {
		return nil
	}
	return []string{from, to}
}

// hostMoves is the JSON list of [from, to] domain pairs a client the tenant
// made has its addresses moved between, the tenant's domain first.
func (s RealmSource) hostMoves() string {
	moves := [][]string{}
	for _, pair := range [][2]string{{s.Domain, s.TargetDomain}, {s.KernelDomain, s.TargetKernelDomain}} {
		if move := domainMove(pair[0], pair[1]); move != nil {
			moves = append(moves, move)
		}
	}
	return mustJSON(moves)
}

// platformClients is the JSON list of the clientIds RealmSource names, each
// a plain one: no control character, and no longer than Keycloak keeps.
func (s RealmSource) platformClients() string {
	names := []string{}
	for _, name := range sortedUnique(s.PlatformClients) {
		if name != "" && len(name) <= 255 && !strings.ContainsFunc(name, unicode.IsControl) {
			names = append(names, name)
		}
	}
	return mustJSON(names)
}

func mustJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// RealmImportJob puts a tenant's realm, its people and their groups back.
//
// Passwords are not in the bundle — Keycloak's partial-export omits them — so
// restored members are created without credentials and have to be sent through
// a reset. The import is written to say so rather than leave an operator to
// discover it from members who cannot sign in.
//
// People keep the ids they had (Keycloak's partialImport keeps an id it is
// given, POST /users does not), so an app that keys an account by the
// token's subject finds the same person after a restore or an import. A
// person who is already in the realm is left under the id they have.
//
// Nothing the realm has is deleted and made anew. Every client, role and
// group here keeps its id, as the platform's provider-keycloak resources know
// them by it; the bundle is always of the tenant restored into, so the
// platform's groups (gentian:tenant:<tenant>:…) are named as they are here.
// A group here gets what the bundle recorded of it put onto it: the tenant's
// own its description and attributes, the platform's the attributes it
// lacks, and both the roles it held.
//
// What the platform declares is never made from the bundle: a client or
// group carrying keycloak.PlatformMarkerAttribute, or, in a bundle taken
// before the mark, named as the platform names its own
// (keycloak.PlatformClientPatterns, RealmSource.PlatformClients,
// keycloak.PlatformGroupPattern). The platform makes it on this cluster; a
// copy from the bundle would stand under the name its resource makes it by.
// A client the tenant made that is not here is made, with a new secret
// (the export holds each only masked), and at this tenant's addresses where
// the bundle was taken on another domain (RealmSource.Domain).
//
// Where the tenant's mail domain is another than where the bundle was taken
// (RealmSource.MailDomain), each person's address at the old one comes back
// at the new one, under the same name, and a username that was that address
// with it: the mailboxes are put back into the new domain under the same
// names (MailboxRestoreJob), and a person signs in to theirs by the address.
// An address at any other domain is the person's own and is not touched.
//
// Nothing is skipped in silence. A person who cannot be created, a group
// that is not there, a membership that is refused: each is said, the import
// goes on to the end so that the output names all of them, and the Job
// fails. It used to pass over each and report the count of what worked.
func RealmImportJob(p JobParams, d Decryption, artefact, realm string, source RealmSource) *batchv1.Job {
	mailFrom, mailTo := source.mailMove()
	restore := toolsContainer("realm-import", realmScriptPrelude+fmt.Sprintf(`REALM=%[1]s
MAIL_FROM=%[3]s
MAIL_TO=%[4]s
API="${KEYCLOAK_URL}/admin/realms/${REALM}"
tar xzf %[2]s/realm.tar.gz -C %[2]s
for f in realm.json users.ndjson memberships.ndjson; do
  [ -f "%[2]s/${f}" ] || { echo "ERROR: the realm archive holds no ${f}" >&2; exit 1; }
done

# The tenant's mail domain was MAIL_FROM where the bundle was taken and is
# MAIL_TO here. Each person's address at the old one comes back at the new
# one under the same name, and a username that was that address with it,
# before anything is read by a username: the memberships find each person by
# the name they come back under. An address at any other domain is the
# person's own. "@" belongs to the match, so a subdomain is not the domain.
if [ -n "${MAIL_FROM}" ] && [ -n "${MAIL_TO}" ]; then
  moved=$(jq -s --arg from "@${MAIL_FROM}" '[.[] | select((.email // "") | ascii_downcase | endswith($from))] | length' %[2]s/users.ndjson)
  jq -c --arg from "@${MAIL_FROM}" --arg to "@${MAIL_TO}" '
    if ((.email // "") | ascii_downcase | endswith($from)) then
      .email as $was
      | .email = (.email[0:((.email | length) - ($from | length))] + $to)
      | if ((.username // "") | ascii_downcase) == ($was | ascii_downcase) then .username = (.email | ascii_downcase) else . end
    else . end' %[2]s/users.ndjson > %[2]s/users.moved.ndjson
  mv %[2]s/users.moved.ndjson %[2]s/users.ndjson
  echo "the addresses at ${MAIL_FROM} are put back at ${MAIL_TO}, the tenant's mail domain here: ${moved} person(s)"
fi
new_token

enc() { printf '%%s' "$1" | jq -sRr @uri; }
segments() { printf '%%s' "$1" | jq -sRr 'ltrimstr("/") | split("/") | map(@uri) | join("/")'; }
failed=0

# found URL: the answer of a GET; nothing, and 1, where there is no such
# thing (404); 2, said, where it could not be read.
found() {
  _again=1
  while : ; do
    _code=$(curl -sS --max-time 120 -o /tmp/kc.answer -w '%%{http_code}' \
      -H "Authorization: Bearer ${TOKEN}" "$1") \
      || { echo "ERROR: GET $1: the identity provider did not answer" >&2; return 2; }
    case "${_code}" in
      2*) cat /tmp/kc.answer; return 0 ;;
      404) return 1 ;;
      401) if [ "${_again}" -eq 1 ]; then _again=0; new_token; continue; fi ;;
    esac
    echo "ERROR: GET $1 answered ${_code}: $(head -c 300 /tmp/kc.answer)" >&2
    return 2
  done
}

# What the platform declares, and where a client the tenant made moves.
# A client or group carrying the platform's mark (MARK) is the platform's;
# so is one of a bundle taken before the mark, by its name: a clientId
# PLATFORM_CLIENTS names or CLIENT_PATTERNS match, a group's name
# GROUP_PATTERN matches. HOST_MOVES are the [from, to] domains an address
# of a client the tenant made moves between, the tenant's domain first.
PLATFORM_CLIENTS=%[5]s
CLIENT_PATTERNS=%[6]s
GROUP_PATTERN=%[7]s
HOST_MOVES=%[8]s
MARK=%[9]s
MARK_VALUE=%[10]s
jqd() {
  jq --argjson names "${PLATFORM_CLIENTS}" --argjson patterns "${CLIENT_PATTERNS}" \
    --arg gpat "${GROUP_PATTERN}" --argjson moves "${HOST_MOVES}" \
    --arg mark "${MARK}" --arg markv "${MARK_VALUE}" "$@"
}
DEFS='
def marked: ((.attributes // {})[$mark] // null) as $v
  | if ($v | type) == "array" then any($v[]; . == $markv) else $v == $markv end;
def platform_client: marked
  or ((.clientId // "") as $c | any($names[]; . == $c) or any($patterns[]; . as $p | $c | test($p)));
def platform_group: marked or ((.name // "") | test($gpat));
def move_url:
  if type == "string" and ($moves | length) > 0 then
    (capture("^(?<pre>[A-Za-z][A-Za-z0-9+.-]*://(?:[^/@?#]*@)?)(?<host>[^/:?#]+)(?<post>.*)$") // null) as $u
    | if $u == null then . else
        ($u.host | ascii_downcase) as $h
        | ([$moves[] | select(.[0] as $d | $h == $d or ($h | endswith("." + $d)))] | first) as $m
        | if $m == null then . else $u.pre + $h[0:(($h | length) - ($m[0] | length))] + $m[1] + $u.post end
      end
  else . end;
def move_name:
  if test("^[A-Za-z][A-Za-z0-9+.-]*://") then move_url
  elif test("^[A-Za-z0-9.-]+$") then ("x://" + .) | move_url | ltrimstr("x://")
  else . end;
def at($k; f): if has($k) and .[$k] != null then .[$k] |= f else . end;
def move_client:
  at("clientId"; move_name)
  | at("redirectUris"; map(move_url)) | at("webOrigins"; map(move_url))
  | at("rootUrl"; move_url) | at("baseUrl"; move_url) | at("adminUrl"; move_url)
  | at("attributes"; with_entries(
      if .key == "post.logout.redirect.uris" and (.value | type) == "string"
      then .value |= (split("##") | map(move_url) | join("##"))
      else .value |= move_url end));
'

# ── Clients and roles ───────────────────────────────────────────────────────
# One partial import, SKIP throughout: whatever the realm has is left as it
# is, with its id, its secret, its addresses, its roles and who holds them.
# Keycloak's OVERWRITE deletes a client or a role and makes it anew from the
# bundle: under a new id, at the addresses the bundle was taken at, with the
# secret the export masked ("**********") as its secret, and -- a role --
# held by nobody any more.
#
# A client the platform declares is never made from the bundle, here or
# not: the platform makes it, on this cluster, and its provider-keycloak
# resource, which makes it when it is missing, could not make it under a
# name a copy from the bundle already has. Only a client the tenant made
# comes from the bundle, where it is not here, with no masked value, so
# Keycloak gives it a new secret, and at the addresses moved to this
# tenant's domains. Its roles come with it; a client here keeps its own,
# and a role of a client that is in neither is left out, as Keycloak would
# refuse the whole import for it.
kc GET "${API}/clients?first=0&max=100000" > %[2]s/clients-here.json
CLIENTS_PLAN='
  [($here[0] // [])[] | .clientId] as $have
  | [(.clients // [])[] | select(platform_client | not)] as $mine
  | {have: $have,
     rename: ([$mine[] | {key: .clientId, value: (move_client | .clientId)}] | from_entries),
     moved: [$mine[] | select(. != move_client) | .clientId],
     platform: [(.clients // [])[] | select(platform_client) | .clientId
                | select(. as $c | any($have[]; . == $c) | not)]}'
jqd -c --slurpfile here %[2]s/clients-here.json "${DEFS}${CLIENTS_PLAN}" \
  %[2]s/realm.json > %[2]s/clients-plan.json
jq -r '.platform[] | ("NOTE: the client \(.) is made by the platform and is not here; it is not made from the bundle, the platform makes it with its app")' \
  %[2]s/clients-plan.json
if [ "${HOST_MOVES}" != "[]" ]; then
  jq -r --argjson moves "${HOST_MOVES}" '.moved[] | ("the client \(.) is made at the addresses of this tenant: \($moves | map("\(.[0]) is now \(.[1])") | join(", "))")' \
    %[2]s/clients-plan.json
fi
CLIENTS_IMPORT='
  $plan[0] as $p
  | ($p.have + [$p.rename[]]) as $avail
  | def kept: . as $c | any($avail[]; . == $c);
    def renamed: $p.rename[.] // .;
    def composites: if (.composites.client | type) == "object"
      then .composites.client |= with_entries(.key |= renamed | select(.key | kept)) else . end;
  {ifResourceExists: "SKIP",
   clients: [(.clients // [])[] | select(platform_client | not) | move_client
             | del(.secret, .registrationAccessToken)
             | if (.attributes | type) == "object"
               then .attributes |= with_entries(select(.value != "**********"))
               else . end],
   roles: {realm: [(.roles.realm // [])[] | composites],
           client: ((.roles.client // {}) | with_entries(.key |= renamed | select(.key | kept))
                    | map_values(map(composites)))}}'
jqd --slurpfile plan %[2]s/clients-plan.json "${DEFS}${CLIENTS_IMPORT}" \
  %[2]s/realm.json > %[2]s/import.json
kc POST "${API}/partialImport" %[2]s/import.json >/dev/null

# ── Groups ──────────────────────────────────────────────────────────────────
# Each group of the bundle, a group before those in it, by its path. One
# that is here keeps its id: the platform's provider-keycloak Group knows
# its own by that id, and Keycloak's OVERWRITE would delete it and make it
# anew under the bundle's -- with nobody in it and none of its roles, and a
# Group resource that then makes one of the same name and is refused. What
# OVERWRITE brought back is put onto it instead: a group the tenant made
# gets the bundle's description and attributes; one of the platform's keeps
# its own and gets only those it does not have (the tenant's choices, such
# as which apps a new person is given); and each gets the roles the bundle
# says it held, added to those it has.
#
# One that is not here is made, with what is in it, under the ids the bundle
# recorded -- unless it is the platform's: the platform makes it, and its
# people are put into it below once it has. One made inside a group that is
# here is made under a new id, Keycloak's API giving no other.
GROUPS_FLAT='
  def flat($parent): .[]? as $g
    | ($g | del(.subGroups) + {parent: $parent, platform: ($g | platform_group)}),
      (($g.subGroups // []) | flat($g.path));
  (.groups // []) | flat("")'
jqd -c "${DEFS}${GROUPS_FLAT}" %[2]s/realm.json > %[2]s/groups.ndjson
n=0
while IFS= read -r g; do
  [ $((n %% 50)) -ne 0 ] || new_token
  n=$((n + 1))
  path=$(printf '%%s' "${g}" | jq -r '.path // empty')
  if [ -z "${path}" ]; then
    echo "ERROR: the bundle holds a group without a path" >&2; failed=$((failed + 1)); continue
  fi
  parent=$(printf '%%s' "${g}" | jq -r '.parent')
  platform=$(printf '%%s' "${g}" | jq -r '.platform')
  printf '%%s' "${g}" | jq '{name, description, attributes: (.attributes // {})}' > %[2]s/group-want.json
  rc=0; found "${API}/group-by-path/$(segments "${path}")" > %[2]s/group.json || rc=$?
  if [ "${rc}" -eq 2 ]; then failed=$((failed + 1)); continue; fi
  if [ "${rc}" -eq 0 ]; then
    gid=$(jq -r '.id // empty' %[2]s/group.json)
    if [ "${platform}" = true ]; then
      if ! jq -e --slurpfile b %[2]s/group-want.json '(.attributes // {}) as $a | ($b[0].attributes * $a) == $a' %[2]s/group.json >/dev/null; then
        jq --slurpfile b %[2]s/group-want.json '{name, description, attributes: ($b[0].attributes * (.attributes // {}))}' \
          %[2]s/group.json > %[2]s/group-put.json
        kc PUT "${API}/groups/${gid}" %[2]s/group-put.json >/dev/null \
          || { echo "ERROR: the attributes of ${path} could not be put back" >&2; failed=$((failed + 1)); }
      fi
    else
      kc PUT "${API}/groups/${gid}" %[2]s/group-want.json >/dev/null \
        || { echo "ERROR: ${path} could not be put back as the bundle recorded it" >&2; failed=$((failed + 1)); }
    fi
  elif [ "${platform}" = true ]; then
    echo "NOTE: the group ${path} is made by the platform and is not here; it is not made from the bundle, the platform makes it"
    continue
  elif [ -z "${parent}" ]; then
    GROUP_IMPORT='
      def bare: del(.realmRoles, .clientRoles)
        | if (.subGroups | type) == "array" then .subGroups |= map(select(platform_group | not) | bare) else . end;
      {ifResourceExists: "SKIP", groups: [(.groups // [])[] | select(.path == $p) | bare]}'
    jqd --arg p "${path}" "${DEFS}${GROUP_IMPORT}" \
      %[2]s/realm.json > %[2]s/group-import.json
    kc POST "${API}/partialImport" %[2]s/group-import.json >/dev/null \
      || { echo "ERROR: ${path} could not be made" >&2; failed=$((failed + 1)); continue; }
  else
    rc=0; found "${API}/group-by-path/$(segments "${parent}")" > %[2]s/parent.json || rc=$?
    if [ "${rc}" -eq 2 ]; then failed=$((failed + 1)); continue; fi
    if [ "${rc}" -eq 1 ]; then
      echo "NOTE: the group ${path} is not put back: ${parent}, which it is in, is not here"
      continue
    fi
    kc POST "${API}/groups/$(jq -r '.id' %[2]s/parent.json)/children" %[2]s/group-want.json >/dev/null \
      || { echo "ERROR: ${path} could not be made" >&2; failed=$((failed + 1)); continue; }
    echo "NOTE: ${path} is made inside ${parent}, which is here, under a new id"
  fi
  if [ "${rc}" -ne 0 ]; then
    if ! found "${API}/group-by-path/$(segments "${path}")" > %[2]s/group.json; then
      echo "ERROR: ${path} was made and cannot be found" >&2; failed=$((failed + 1)); continue
    fi
    gid=$(jq -r '.id // empty' %[2]s/group.json)
  fi

  # The roles the group held, added to those it has: each found by its name
  # here, as Keycloak grants a role only by its id. A role at a client that
  # is not here, or that the client here does not have, is said and left.
  printf '%%s' "${g}" | jq -r '(.realmRoles // [])[]' > %[2]s/want-roles
  while IFS= read -r role; do
    [ -n "${role}" ] || continue
    rc=0; found "${API}/roles/$(enc "${role}")" > %[2]s/role.json || rc=$?
    if [ "${rc}" -eq 1 ]; then
      echo "ERROR: ${path} held the realm role ${role}, which is not in the realm" >&2
    fi
    if [ "${rc}" -ne 0 ]; then failed=$((failed + 1)); continue; fi
    jq -c '[{id, name}]' %[2]s/role.json > %[2]s/grant.json
    kc POST "${API}/groups/${gid}/role-mappings/realm" %[2]s/grant.json >/dev/null \
      || { echo "ERROR: ${path} could not be given the realm role ${role}" >&2; failed=$((failed + 1)); }
  done < %[2]s/want-roles
  printf '%%s' "${g}" | jq -c --slurpfile plan %[2]s/clients-plan.json \
    '(.clientRoles // {}) | to_entries[] | (.key | $plan[0].rename[.] // .) as $c | .value[] | [$c, .]' > %[2]s/want-client-roles
  while IFS= read -r pair; do
    client=$(printf '%%s' "${pair}" | jq -r '.[0]')
    role=$(printf '%%s' "${pair}" | jq -r '.[1]')
    if ! kc GET "${API}/clients?clientId=$(enc "${client}")" > %[2]s/client.json; then
      failed=$((failed + 1)); continue
    fi
    cid=$(jq -r '.[0].id // empty' %[2]s/client.json)
    if [ -z "${cid}" ]; then
      echo "NOTE: ${path} held the role ${role} at the client ${client}, which is not here; it does not hold it here"
      continue
    fi
    rc=0; found "${API}/clients/${cid}/roles/$(enc "${role}")" > %[2]s/role.json || rc=$?
    if [ "${rc}" -eq 2 ]; then failed=$((failed + 1)); continue; fi
    if [ "${rc}" -eq 1 ]; then
      echo "NOTE: ${path} held the role ${role} at the client ${client}, which has no such role here; it does not hold it here"
      continue
    fi
    jq -c '[{id, name}]' %[2]s/role.json > %[2]s/grant.json
    kc POST "${API}/groups/${gid}/role-mappings/clients/${cid}" %[2]s/grant.json >/dev/null \
      || { echo "ERROR: ${path} could not be given the role ${role} at ${client}" >&2; failed=$((failed + 1)); }
  done < %[2]s/want-client-roles
done < %[2]s/groups.ndjson
echo "imported realm configuration"

# The realm's default role, which POST /users would grant and a partial
# import does not. It is read from this realm, so the import names no role
# that is not there: a partial import would make one up.
kc GET "${API}" > %[2]s/realm-now.json
default_role=$(jq -r '.defaultRole.name // empty' %[2]s/realm-now.json)

# People come back one at a time, each by a partial import of that one person
# under the id the bundle recorded: an app that keys an account by the token's
# subject finds its own person again, not a stranger. One at a time, so that a
# person the provider refuses is named and the others still come back. A
# person who is there already is left as they are, under the id they have;
# FAIL rather than SKIP, so that a clash on the e-mail address is said, not
# passed over. What describes the person is carried, with their links to
# other providers as before; no credential, role mapping or group the bundle
# might hold (a partial import would make up a role it does not find).
# A client's service account is the client's, made with it, and is not a
# person to create.
restored=0
n=0
while IFS= read -r line; do
  [ $((n %% 50)) -ne 0 ] || new_token
  n=$((n + 1))
  username=$(printf '%%s' "${line}" | jq -r '.username // empty')
  if [ -z "${username}" ]; then
    echo "ERROR: the bundle holds a person without a username" >&2; failed=$((failed + 1)); continue
  fi
  [ "$(printf '%%s' "${line}" | jq -r '.serviceAccountClientId // empty')" = "" ] || continue
  if ! kc GET "${API}/users?exact=true&username=$(enc "${username}")" > %[2]s/found.json; then
    failed=$((failed + 1)); continue
  fi
  have=$(jq -r '.[0].id // empty' %[2]s/found.json)
  was=$(printf '%%s' "${line}" | jq -r '.id // empty')
  if [ -n "${have}" ]; then
    if [ -n "${was}" ] && [ "${have}" != "${was}" ]; then
      echo "NOTE: ${username} is already in the realm under id ${have}, not ${was} as in the bundle, and is left as they are"
    fi
    continue
  fi
  # An id is kept only in the form Keycloak gives a person of its own (a
  # UUID): the id becomes the person's subject, which the rights store keys
  # people by, and a bundle is not signed. Any other id (a federated
  # person's f:<provider>:<id>) is left out, and the person gets a new one.
  if [ -n "${was}" ] && ! printf '%%s' "${was}" | grep -Eq '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'; then
    echo "NOTE: ${username} had the id ${was}, which is not one Keycloak gives a person of its own; they come back under a new id"
  fi
  printf '%%s' "${line}" \
    | jq --arg role "${default_role}" '{ifResourceExists: "FAIL",
        users: [{id, username, email, emailVerified, firstName, lastName, attributes, requiredActions, federatedIdentities}
                | if ((.id // "") | test("^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$")) then . else del(.id) end
                | with_entries(select(.value != null))
                + {enabled: true}
                + (if $role == "" then {} else {realmRoles: [$role]} end)]}' \
    > %[2]s/user.json
  if kc POST "${API}/partialImport" %[2]s/user.json >/dev/null; then
    restored=$((restored + 1))
  else
    echo "ERROR: ${username} could not be created" >&2; failed=$((failed + 1))
  fi
done < %[2]s/users.ndjson

# Group membership, which lives on the user rather than in the realm export.
n=0
while IFS= read -r line; do
  [ $((n %% 50)) -ne 0 ] || new_token
  n=$((n + 1))
  uid_old=$(printf '%%s' "${line}" | jq -r .userId)
  username=$(jq -rs --arg id "${uid_old}" '[.[] | select(.id == $id and .serviceAccountClientId == null)][0].username // empty' %[2]s/users.ndjson)
  [ -n "${username}" ] || continue
  printf '%%s' "${line}" | jq -r '.groups[]?.path | select(. != null and . != "")' > %[2]s/paths
  [ -s %[2]s/paths ] || continue
  if ! kc GET "${API}/users?exact=true&username=$(enc "${username}")" > %[2]s/found.json; then
    failed=$((failed + 1)); continue
  fi
  uid=$(jq -r '.[0].id // empty' %[2]s/found.json)
  if [ -z "${uid}" ]; then
    echo "ERROR: ${username} is not in the realm, so their memberships could not be put back" >&2; failed=$((failed + 1)); continue
  fi
  while IFS= read -r path; do
    [ -n "${path}" ] || continue
    segments=$(printf '%%s' "${path}" | jq -sRr 'ltrimstr("/") | split("/") | map(@uri) | join("/")')
    rc=0; found "${API}/group-by-path/${segments}" > %[2]s/group.json || rc=$?
    if [ "${rc}" -eq 2 ]; then failed=$((failed + 1)); continue; fi
    if [ "${rc}" -eq 1 ]; then
      # The platform's group of an app this tenant does not have -- one a
      # restore of some of its apps, or a bundle brought from another
      # tenant, leaves out -- is said, as the group itself is above. Any
      # other group not here is a failure: the tenant's own were made above,
      # and the platform makes its others with the tenant.
      if printf '%%s' "${path}" | grep -Eq '^/gentian:tenant:[^:/]+:app:[^/]+$'; then
        echo "NOTE: ${username} was a member of ${path}, the group of an app that is not here; the membership is left out"
      else
        echo "ERROR: ${username} was a member of ${path}, which is not in the realm" >&2; failed=$((failed + 1))
      fi
      continue
    fi
    gid=$(jq -r '.id // empty' %[2]s/group.json)
    if [ -z "${gid}" ] || ! kc PUT "${API}/users/${uid}/groups/${gid}" >/dev/null; then
      echo "ERROR: ${username} could not be put back into ${path}" >&2; failed=$((failed + 1))
    fi
  done < %[2]s/paths
done < %[2]s/memberships.ndjson

if [ "${failed}" -ne 0 ]; then
  echo "ERROR: ${failed} person(s) or membership(s) could not be put back; each is named above. ${restored} person(s) were created" >&2
  exit 1
fi
echo "restored ${restored} user(s) WITHOUT credentials - they must be sent a password reset"`,
		quotedRealm(realm), workDir, shellSingleQuote(mailFrom), shellSingleQuote(mailTo),
		shellSingleQuote(source.platformClients()), shellSingleQuote(mustJSON(keycloak.PlatformClientPatterns)),
		shellSingleQuote(keycloak.PlatformGroupPattern), shellSingleQuote(source.hostMoves()),
		shellSingleQuote(keycloak.PlatformMarkerAttribute), shellSingleQuote(keycloak.PlatformMarkerValue)))
	restore.Env = keycloakAdminEnv()
	return keycloak.AsProvisioner(restoreJob(p, []corev1.Container{
		fetchAndDecrypt(d, p, artefact, "realm.tar.gz"),
	}, restore, nil))
}

func quotedRealm(realm string) string { return shellSingleQuote(realm) }

// restoreJob assembles a fetch/decrypt init step and the loading container.
func restoreJob(p JobParams, initContainers []corev1.Container, main corev1.Container, extraVolumes []corev1.Volume) *batchv1.Job {
	return newJob(p, []corev1.Container{main}, initContainers, extraVolumes)
}
