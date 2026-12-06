/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel"
)

func recipientDecryption() Decryption {
	return Decryption{
		Mode:       gentianov1alpha1.ExportEncryptionRecipient,
		SecretName: "trs-nightly-key",
		SecretKey:  "identity",
	}
}

func passphraseDecryption() Decryption {
	return Decryption{
		Mode:       gentianov1alpha1.ExportEncryptionPassphrase,
		SecretName: "trs-nightly-key",
		SecretKey:  "passphrase",
	}
}

// A restore cannot open a bundle it has no key for, and the message has to say
// which key is missing — an operator holding the wrong one has no other way to
// find out.
func TestRestoreRefusesWithoutKeyMaterial(t *testing.T) {
	recipient := Decryption{Mode: gentianov1alpha1.ExportEncryptionRecipient}
	err := recipient.Validate()
	if err == nil {
		t.Fatal("accepted a recipient bundle with no identity")
	}
	if !strings.Contains(err.Error(), "identitySecretRef") || !strings.Contains(err.Error(), "off-cluster") {
		t.Errorf("unhelpful message: %v", err)
	}

	passphrase := Decryption{Mode: gentianov1alpha1.ExportEncryptionPassphrase}
	err = passphrase.Validate()
	if err == nil {
		t.Fatal("accepted a passphrase bundle with no passphrase")
	}
	if !strings.Contains(err.Error(), "passphraseSecretRef") {
		t.Errorf("unhelpful message: %v", err)
	}

	if err := recipientDecryption().Validate(); err != nil {
		t.Errorf("valid decryption rejected: %v", err)
	}
}

// The checksum is compared before anything is decrypted or loaded. Restoring a
// truncated dump over a live database is the worst outcome this system has.
func TestRestoreVerifiesChecksumBeforeLoading(t *testing.T) {
	jobs := map[string]*batchv1.Job{
		"postgres": PostgresRestoreJob(params(), recipientDecryption(), PostgresArtefact("demo_app"), "demo_app"),
		"mariadb":  MariaDBRestoreJob(params(), recipientDecryption(), MariaDBArtefact("demo_app"), "demo_app", "demo_app"),
		"s3":       S3RestoreJob(params(), recipientDecryption(), S3Artefact("demo-app"), "demo-app", ObjectStorageProvisionContainer("provision-bucket", "demo-app", "key-secret")),
		"volume":   VolumeRestoreJob(params(), recipientDecryption(), VolumeArtefact("data"), "data"),
		"realm":    RealmImportJob(params(), recipientDecryption(), IdentityArtefact, "demo", RealmSource{}),
	}
	for name, job := range jobs {
		fetch := containerByName(job, "fetch")
		if fetch == nil {
			t.Errorf("%s: no fetch step", name)
			continue
		}
		script := strings.Join(fetch.Args, "\n")
		if !strings.Contains(script, "sha256sum") || !strings.Contains(script, "checksum mismatch") {
			t.Errorf("%s: does not verify the artefact before use:\n%s", name, script)
		}
		// And the fetch is an init container, so a mismatch stops the pod
		// before the loading container ever runs.
		var isInit bool
		for _, c := range job.Spec.Template.Spec.InitContainers {
			if c.Name == "fetch" {
				isInit = true
			}
		}
		if !isInit {
			t.Errorf("%s: fetch is not an init container, so a bad artifact would still be loaded", name)
		}
	}
}

func TestRestoreDecryptionUsesTheRightMechanism(t *testing.T) {
	byIdentity := strings.Join(
		containerByName(PostgresRestoreJob(params(), recipientDecryption(), PostgresArtefact("demo_app"), "demo_app"), "fetch").Args, "\n")
	if !strings.Contains(byIdentity, "age -d -i /tmp/identity") {
		t.Errorf("recipient restore does not decrypt with an identity:\n%s", byIdentity)
	}
	if !strings.Contains(byIdentity, "rm -f /tmp/identity") {
		t.Error("the identity is left on disk after use")
	}

	byPassphrase := strings.Join(
		containerByName(PostgresRestoreJob(params(), passphraseDecryption(), PostgresArtefact("demo_app"), "demo_app"), "fetch").Args, "\n")
	if !strings.Contains(byPassphrase, "script -qec") {
		t.Errorf("passphrase restore has no pty; age cannot read a piped passphrase:\n%s", byPassphrase)
	}
}

// Restores replace rather than merge. Anything the bundle does not contain has
// no business surviving a restore that claims to return the app to that point.
func TestDatabaseRestoresReplaceRatherThanMerge(t *testing.T) {
	pg := restoreSteps(PostgresRestoreJob(params(), recipientDecryption(), PostgresArtefact("demo_app"), "demo_app"))
	for _, want := range []string{"--clean", "--if-exists", "--single-transaction"} {
		if !strings.Contains(pg, want) {
			t.Errorf("pg_restore missing %s:\n%s", want, pg)
		}
	}

	maria := restoreSteps(MariaDBRestoreJob(params(), recipientDecryption(), MariaDBArtefact("demo_app"), "demo_app", "demo_app"))
	if !strings.Contains(maria, "DROP DATABASE IF EXISTS") || !strings.Contains(maria, "CREATE DATABASE") {
		t.Errorf("mariadb restore does not recreate the database:\n%s", maria)
	}
	// The database name is interpolated into SQL, so its shape is checked
	// rather than trusted: an unsafe one makes every step a refusal.
	if unsafe := restoreSteps(MariaDBRestoreJob(params(), recipientDecryption(), MariaDBArtefact("demo_app"), "demo_app; x", "demo_app")); !strings.Contains(unsafe, "invalid MariaDB database name") || strings.Contains(unsafe, "DROP DATABASE") {
		t.Errorf("mariadb restore does not refuse an unsafe database name:\n%s", unsafe)
	}

	s3 := strings.Join(containerByName(
		S3RestoreJob(params(), recipientDecryption(), S3Artefact("demo-app"), "demo-app", ObjectStorageProvisionContainer("provision-bucket", "demo-app", "key-secret")), "s3-restore").Args, "\n")
	if !strings.Contains(s3, "rclone sync ") {
		t.Errorf("bucket restore merges instead of matching the archive:\n%s", s3)
	}
}

// Volumes are the exception: excludePaths mean the archive is not always a
// complete picture, so wiping the target would turn a documented omission into
// data loss.
func TestVolumeRestoreDoesNotWipeTheTarget(t *testing.T) {
	job := VolumeRestoreJob(params(), recipientDecryption(), VolumeArtefact("nextcloud-data"), "nextcloud-data")
	script := strings.Join(containerByName(job, "volume-restore").Args, "\n")

	if strings.Contains(script, "rm -rf /target") {
		t.Error("volume restore wipes the target, discarding data excludePaths chose not to capture")
	}

	var target *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == "target" {
			target = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	if target == nil || target.PersistentVolumeClaim == nil {
		t.Fatal("no target claim")
	}
	// Writable here, unlike capture — which is why the controller only runs
	// this with the app already paused.
	if target.PersistentVolumeClaim.ReadOnly {
		t.Error("target claim is read-only; the restore could not write")
	}
}

// Members come back without credentials, and the Job says so rather than
// leaving an operator to learn it from users who cannot sign in.
func TestRealmImportRestoresPeopleAndWarnsAboutPasswords(t *testing.T) {
	script := strings.Join(containerByName(
		RealmImportJob(params(), recipientDecryption(), IdentityArtefact, "demo", RealmSource{}), "realm-import").Args, "\n")

	for _, want := range []string{"partialImport", "users.ndjson", "memberships.ndjson", "OVERWRITE"} {
		if !strings.Contains(script, want) {
			t.Errorf("realm import missing %q:\n%s", want, script)
		}
	}
	if !strings.Contains(script, "WITHOUT credentials") {
		t.Error("realm import does not warn that members cannot sign in yet")
	}
}

// The fetch step of every restore downloads nothing. It used to fetch
// MinIO's client at run time, and when MinIO withdrew the client the address
// stopped answering: every restore of every kind failed on its first step.
// The storage tools carry rclone and age.
func TestRestoreFetchesNothingButTheArtefact(t *testing.T) {
	for _, d := range []Decryption{recipientDecryption(), {Mode: gentianov1alpha1.ExportEncryptionPassphrase, SecretName: "key", SecretKey: "passphrase"}} {
		fetch := containerByName(PostgresRestoreJob(params(), d, PostgresArtefact("demo_app"), "demo_app"), "fetch")
		if fetch.Image != kernel.StorageToolsImage() {
			t.Errorf("fetch runs %s, not the storage tools", fetch.Image)
		}
		script := strings.Join(fetch.Args, "\n")
		for _, forbidden := range []string{"wget", "curl", "apk ", "dl.min.io", "mc "} {
			if strings.Contains(script, forbidden) {
				t.Errorf("the fetch step runs %q:\n%s", forbidden, script)
			}
		}
		for _, want := range []string{
			`rclone copyto "bundle:demo-gentian-backup/nightly/postgres/demo_app.pgc.age" '/work/dump.pgc.age'`,
			`rclone cat "bundle:demo-gentian-backup/nightly/postgres/demo_app.pgc.age.sha256" > /tmp/expected.sha256`,
		} {
			if !strings.Contains(script, want) {
				t.Errorf("the fetch step does not run %q:\n%s", want, script)
			}
		}
	}
}

// A failed restore leaves objects owned by the admin that ran it, and the next
// attempt — running as the app, correctly — cannot drop what it does not own.
// The database wedges precisely when someone is recovering it, and only
// hand-written psql gets it back. So the restore normalizes ownership first.
func TestPostgresRestoreNormalisesOwnershipBeforeLoading(t *testing.T) {
	job := PostgresRestoreJob(params(), recipientDecryption(), PostgresArtefact("demo_nextcloud_base_ce"), "demo_nextcloud_base_ce")
	script := restoreSteps(job)

	// Go's fmt leaves %!verb(...) markers behind when a format string escapes
	// its own percent signs wrongly — and SQL is full of them.
	if strings.Contains(script, "%!") {
		t.Fatalf("format verb mishandled in rendered script:\n%s", script)
	}
	// Kubernetes collapses $$ to a single $ in container args — it is the
	// escape for its own $(VAR) syntax — so a script that writes $$ does not
	// arrive as $$. "DO $$" became "DO $" and failed the restore at its first
	// statement. Tagged dollar-quotes ($tag$) use single $ and survive.
	if strings.Contains(script, "$$") {
		t.Errorf("script contains $$, which Kubernetes collapses to $:\n%s", script)
	}
	// psql substitutes :'var' only outside quoted literals, and a dollar-quoted
	// PL/pgSQL body is a quoted literal — the variable reached postgres as a
	// bare colon. Generated statements through \gexec need no procedural block,
	// so neither hazard applies.
	if strings.Contains(script, "DO $") {
		t.Errorf("procedural block reintroduced; psql cannot interpolate inside it:\n%s", script)
	}
	for _, want := range []string{
		"ALTER SCHEMA",
		"OWNER TO",
		`\gexec`,
		"pg_restore --role=",
		// Extension members, and serial/identity sequences, are owned by
		// something else that owns them: skipping them is what lets the rest
		// of the normalizer run to completion.
		"deptype IN ('a', 'i', 'e')",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script missing %q:\n%s", want, script)
		}
	}
	// Ownership must be settled before the load, or the load is what fails.
	if strings.Index(script, "ALTER SCHEMA") > strings.Index(script, "pg_restore") {
		t.Error("ownership is normalized after the restore, which is too late")
	}
}

// A restore reads from wherever the bundle lives and writes into the cluster's
// own object store. Those are one system only when bundles go to platform storage;
// with an external destination they are two, with different credentials.
//
// Sharing one alias sent both at the destination: the restore tried to create
// the app's bucket in someone else's account, which the policy's object-scoped
// credential is denied, and had it been permitted it would have mirrored the
// tenant's objects into the bundle bucket rather than restoring them.
func TestS3RestoreWritesToPlatformStorageNotTheBundleDestination(t *testing.T) {
	p := params()
	p.Endpoint = "https://sos-ch-dk-2.exo.io"
	p.Region = "ch-dk-2"
	p.UploadCredentialsSecret = "backup-destination-corp"

	job := S3RestoreJob(p, recipientDecryption(), S3Artefact("corp-nextcloud"), "corp-nextcloud", ObjectStorageProvisionContainer("provision-bucket", "corp-nextcloud", "key-secret"))

	var restore *corev1.Container
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == "s3-restore" {
			restore = &job.Spec.Template.Spec.Containers[i]
		}
	}
	if restore == nil {
		t.Fatal("no s3-restore container")
	}

	// Every credential it uses names the platform's own Secret.
	for _, env := range restore.Env {
		if env.Name == "S3_ENDPOINT" && env.Value != "" {
			t.Errorf("endpoint is the bundle's literal %q; the app's bucket does not live there", env.Value)
		}
		if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			if got := env.ValueFrom.SecretKeyRef.Name; got != StorageAdminSecret {
				t.Errorf("%s comes from %q, want the platform's %q", env.Name, got, StorageAdminSecret)
			}
		}
	}

	script := restore.Args[0]
	if !strings.Contains(script, `rclone sync --ignore-times /work/restore "platform:corp-nextcloud"`) {
		t.Errorf("restore does not sync into platform storage:\n%s", script)
	}
	if strings.Contains(script, `"bundle:corp-nextcloud"`) {
		t.Errorf("restore addresses the bundle remote:\n%s", script)
	}
}

// The portal shell restores into the role the provisioner made, not the one
// its label implies.
//
// This is the one place where a Job's label and its database disagree on
// purpose: the shell is labeled with the tenant-wide component so its progress
// aggregates there, while its database and role are named for the shell. The
// role was derived from the label, so every restore ended at
//
//	ERROR: role "<tenant>_gentian-tenant" does not exist
//
// after the bundle had been fetched and decrypted — far enough to look like it
// was working, and only on the tenant-wide step, which is the last one.
func TestPostgresRestoreUsesTheRoleThatExists(t *testing.T) {
	shell := JobParams{
		Namespace: "system-postgresql",
		Name:      "tx-r-shellr",
		Tenant:    "corp",
		App:       "gentian-tenant", // the label, deliberately
		Role:      PostgresRole("corp", "shell"),
	}
	script := restoreSteps(PostgresRestoreJob(shell, Decryption{Mode: "recipient", SecretName: "k", SecretKey: "identity"},
		PostgresArtefact("corp_shell"), "corp_shell"))

	if !strings.Contains(script, "'corp_shell'") {
		t.Errorf("restore does not name the shell role:\n%s", script)
	}
	if strings.Contains(script, "corp_gentian-tenant") {
		t.Errorf("restore still derives the role from the label:\n%s", script)
	}

	// An app names one thing, so leaving Role empty must keep working.
	app := JobParams{Namespace: "system-postgresql", Name: "tx-r-pgr", Tenant: "corp", App: "docmost-ce"}
	appScript := restoreSteps(PostgresRestoreJob(app, Decryption{Mode: "recipient", SecretName: "k", SecretKey: "identity"},
		PostgresArtefact("corp_docmost_ce"), "corp_docmost_ce"))
	if !strings.Contains(appScript, "'corp_docmost-ce'") {
		t.Errorf("an app's role is no longer derived from its name:\n%s", appScript)
	}
}

// A restore loads every object as the app's own, so each schema role is
// given its schema again after the load, whichever way the load went: by
// the finish step, after both. And a schema role's schema does not count as
// the app's one schema.
func TestPostgresRestoreGivesSchemaRolesTheirSchemasBack(t *testing.T) {
	job := PostgresRestoreJob(JobParams{Tenant: "demo", App: "wiki", Name: "restore"}, Decryption{}, "apps/wiki/dump.pgc", "demo_wiki")
	finish := containerByName(job, "pg-restore-finish").Args[0]
	if !strings.Contains(finish, SchemaRoleOwnershipSQL) || strings.Index(finish, SchemaRoleOwnershipSQL) < strings.Index(finish, restoreLoadFailed) {
		t.Errorf("the finish step does not give the schemas back after a load that succeeded:\n%s", finish)
	}
	for _, want := range []string{"gentian:schema-role:", "ALTER SCHEMA %I OWNER TO %I", "awk -v held=/work/role-schemas"} {
		if !strings.Contains(restoreSteps(job), want) {
			t.Errorf("the restore lacks %q", want)
		}
	}
}

// The bundle's SQL is loaded with the app's rights and no more: the step
// that loads it holds no credential of the server's administrator, for
// either server, and the steps that do run nothing of the bundle's.
func TestTheLoadOfARestoreHoldsNoAdministratorsCredential(t *testing.T) {
	p, d := params(), recipientDecryption()
	for name, c := range map[string]struct {
		job  *batchv1.Job
		load string
	}{
		"postgres":       {PostgresRestoreJob(p, d, PostgresArtefact("demo_wiki"), "demo_wiki"), "pg-restore"},
		"postgres owned": {PostgresOwnedRestoreJob(p, d, PostgresOwnedArtefact("demo_wiki"), "demo_wiki", "demo_wiki"), "pg-restore-owned"},
		"mariadb":        {MariaDBRestoreJob(p, d, MariaDBArtefact("demo_shop"), "demo_shop", "demo_shop"), "mariadb-restore"},
		"mariadb owned":  {MariaDBOwnedRestoreJob(p, d, MariaDBOwnedArtefact("demo_shop"), "demo_shop", "demo_shop", "demo_shop"), "mariadb-restore-owned"},
	} {
		all := append(append([]corev1.Container{}, c.job.Spec.Template.Spec.InitContainers...), c.job.Spec.Template.Spec.Containers...)
		for _, step := range all {
			loads := strings.Contains(step.Args[0], "pg_restore -") && !strings.Contains(step.Args[0], "pg_restore -l") ||
				strings.Contains(step.Args[0], `"${LOADER[@]}"`) || strings.Contains(step.Args[0], "psql -v ON_ERROR_STOP=1 --single-transaction")
			for _, e := range step.Env {
				if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil {
					continue
				}
				secret := e.ValueFrom.SecretKeyRef
				admin := (secret.Name == PostgresAdminSecret || secret.Name == MariaDBAdminSecret) && secret.Key != "host" && secret.Key != "port"
				if admin && (step.Name == c.load || loads) {
					t.Errorf("%s: %s loads the bundle and holds the administrator's %s", name, step.Name, secret.Key)
				}
			}
		}
		load := containerByName(c.job, c.load)
		if load == nil {
			t.Errorf("%s: no step %s", name, c.load)
			continue
		}
		if !strings.Contains(load.Args[0], restoreLoginFile) {
			t.Errorf("%s: the load does not sign in with the restore's own login:\n%s", name, load.Args[0])
		}
	}
}

// restoreSteps is what a restore's database steps run, in order: every
// step but fetching and unpacking the bundle's artifact.
func restoreSteps(job *batchv1.Job) string {
	var steps []string
	for _, c := range append(append([]corev1.Container{}, job.Spec.Template.Spec.InitContainers...), job.Spec.Template.Spec.Containers...) {
		if c.Name == "fetch" || strings.HasPrefix(c.Name, "unpack") {
			continue
		}
		steps = append(steps, c.Args[0])
	}
	return strings.Join(steps, "\n")
}

// A purge drops an app's schema roles with its role.
func TestPostgresDestroyDropsTheSchemaRoles(t *testing.T) {
	script := postgresDestroyScript("demo_wiki", "demo_wiki")
	for _, want := range []string{"gentian:schema-role:", "DROP OWNED BY %I", "DROP ROLE %I"} {
		if !strings.Contains(script, want) {
			t.Errorf("the destroy script lacks %q", want)
		}
	}
}
