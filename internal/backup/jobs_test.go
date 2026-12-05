/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"regexp"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/meta"
)

func params() JobParams {
	return JobParams{
		Namespace:    "system-postgresql",
		Name:         "tx-demo-app-pg",
		Tenant:       "demo",
		App:          "nextcloud-base-ce",
		Export:       "nightly",
		Bucket:       "demo-gentian-backup",
		Prefix:       "nightly",
		ScratchLimit: "20Gi",
		BackoffLimit: 2,
		Encryption: Encryption{
			Mode:       gentianov1alpha1.ExportEncryptionRecipient,
			Recipients: []string{"age1testkeyxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"},
		},
	}
}

func initContainerScript(job *batchv1.Job) string {
	if len(job.Spec.Template.Spec.InitContainers) == 0 {
		return ""
	}
	return strings.Join(job.Spec.Template.Spec.InitContainers[0].Args, "\n")
}

func mainScript(job *batchv1.Job) string {
	if len(job.Spec.Template.Spec.Containers) == 0 {
		return ""
	}
	return strings.Join(job.Spec.Template.Spec.Containers[0].Args, "\n")
}

// The producer writes a fixed filename and the artifact is named after the
// database. Deriving one from the other uploads nothing at all, silently, so
// the two are pinned together here.
func TestPostgresDumpUploadsTheFileItActuallyWrote(t *testing.T) {
	job := PostgresDumpJob(params(), "demo_nextcloud_base_ce")

	dump := initContainerScript(job)
	if !strings.Contains(dump, "--file=/work/dump.pgc") {
		t.Fatalf("dump does not write the expected path:\n%s", dump)
	}

	// The upload reads the encrypted form of exactly that file: the encrypt
	// step renames it, and losing that correspondence uploads nothing.
	upload := mainScript(job)
	if !strings.Contains(upload, `rclone copyto "/work/dump.pgc`+EncryptedSuffix+`"`) {
		t.Errorf("upload does not read the encrypted file the dump wrote:\n%s", upload)
	}
	if !strings.Contains(upload, "demo-gentian-backup/nightly/postgres/demo_nextcloud_base_ce.pgc") {
		t.Errorf("upload target is wrong:\n%s", upload)
	}
	if !strings.Contains(upload, "sha256sum") {
		t.Error("upload records no checksum")
	}
}

// A dump that fails must never be followed by an upload, or the bundle gains a
// truncated artifact and the export reports success. Init containers give that
// for free: they run in order and a failure stops the pod.
func TestProducerAndEncryptRunAsInitContainersBeforeUpload(t *testing.T) {
	for name, job := range map[string]*batchv1.Job{
		"postgres": PostgresDumpJob(params(), "demo_app"),
		"mariadb":  MariaDBDumpJob(params(), "demo_app"),
		"volume":   VolumeArchiveJob(params(), "data", nil),
		"s3":       S3ArchiveJob(params(), "demo-app"),
		"realm":    RealmExportJob(params(), "demo"),
	} {
		inits := job.Spec.Template.Spec.InitContainers
		// At least one producer, encrypt strictly last: the uploader must only
		// ever see ciphertext, however many steps produced the plaintext.
		if len(inits) < 2 {
			t.Errorf("%s: want producer(s) and an encrypt step, got %d", name, len(inits))
			continue
		}
		if inits[len(inits)-1].Name != "encrypt" {
			t.Errorf("%s: encrypt is not the final init step: %s", name, inits[len(inits)-1].Name)
		}
		if len(job.Spec.Template.Spec.Containers) != 1 {
			t.Errorf("%s: want exactly one main container, got %d",
				name, len(job.Spec.Template.Spec.Containers))
		}
	}
}

func TestMariaDBDumpUploadsTheFileItWrote(t *testing.T) {
	job := MariaDBDumpJob(params(), "demo_app")
	// Written to a file and compressed there: through a pipe the exit status
	// would be gzip's, and a dump that failed would be uploaded as taken.
	dump := initContainerScript(job)
	if !strings.Contains(dump, "--result-file=/work/dump.sql 'demo_app'\ngzip /work/dump.sql\n") || strings.Contains(dump, "|") {
		t.Errorf("dump path unexpected:\n%s", dump)
	}
	if !strings.Contains(mainScript(job), `rclone copyto "/work/dump.sql.gz`+EncryptedSuffix+`"`) {
		t.Errorf("upload path unexpected:\n%s", mainScript(job))
	}
}

func TestVolumeArchiveMountsClaimReadOnlyAndAppliesExcludes(t *testing.T) {
	job := VolumeArchiveJob(params(), "nextcloud-data", []string{"**/appdata_*/preview", "**/cache"})

	var source *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == "source" {
			source = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	if source == nil || source.PersistentVolumeClaim == nil {
		t.Fatal("no source claim volume")
	}
	if source.PersistentVolumeClaim.ClaimName != "nextcloud-data" {
		t.Errorf("claim = %q", source.PersistentVolumeClaim.ClaimName)
	}
	// Read-only matters: a capture must never be able to modify the data it is
	// preserving, even through a bug in the archive command.
	if !source.PersistentVolumeClaim.ReadOnly {
		t.Error("source claim is not mounted read-only")
	}

	script := initContainerScript(job)
	for _, want := range []string{`--exclude='**/appdata_*/preview'`, `--exclude='**/cache'`} {
		if !strings.Contains(script, want) {
			t.Errorf("missing %s in:\n%s", want, script)
		}
	}
}

// Bucket capture stages on disk rather than mirroring object to object, and
// that is a deliberate reversal: mirroring needed no scratch space but put the
// objects into the bundle as plaintext, since artifacts are encrypted
// individually. Paying for staging is what makes bucket contents as protected
// as everything else.
func TestS3CaptureStagesSoItCanBeEncrypted(t *testing.T) {
	job := S3ArchiveJob(params(), "demo-nextcloud-base-ce")

	var staged bool
	for _, v := range job.Spec.Template.Spec.Volumes {
		if v.Name == "work" {
			staged = true
		}
	}
	if !staged {
		t.Error("bucket capture has no scratch volume, so it cannot encrypt before upload")
	}

	var all strings.Builder
	for _, c := range job.Spec.Template.Spec.InitContainers {
		if c.Name == "encrypt" {
			break
		}
		all.WriteString(c.Args[0])
		all.WriteString("\n")
	}
	producers := all.String()
	if !strings.Contains(producers, `rclone copy "platform:demo-nextcloud-base-ce" /work/bucket`) {
		t.Errorf("bucket is not fetched to disk:\n%s", producers)
	}
	if !strings.Contains(producers, "tar czf") {
		t.Errorf("bucket is not archived before encryption:\n%s", producers)
	}
}

// An app that never wrote may have no bucket at all. Its capture archives an
// empty directory, as for an empty bucket; failing it halted every move of the
// app, since a move exports first. Only "not there" is read that way: any
// other failure to list the bucket still fails the capture.
func TestS3CaptureOfABucketNeverMadeArchivesItEmpty(t *testing.T) {
	script := initContainerScript(S3ArchiveJob(params(), "demo-docmost-ce"))
	for _, want := range []string{
		`rclone lsf --max-depth 1 "platform:demo-docmost-ce"`,
		`if [ "${status}" -eq 3 ]; then`,
		"no bucket demo-docmost-ce - archiving it empty",
		`if [ "${status}" -ne 0 ]; then`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("bucket capture missing %q:\n%s", want, script)
		}
	}
	if strings.Index(script, "-eq 3") > strings.Index(script, `rclone copy "platform:demo-docmost-ce"`) {
		t.Errorf("the bucket is copied before it is known to be there:\n%s", script)
	}
}

// Keycloak's partial-export carries no users, so a realm capture that only
// called it would restore an empty workspace.
func TestRealmExportCapturesUsersAndMemberships(t *testing.T) {
	script := initContainerScript(RealmExportJob(params(), "demo"))

	for _, want := range []string{"partial-export", "/users?", "/groups", "users.ndjson", "memberships.ndjson"} {
		if !strings.Contains(script, want) {
			t.Errorf("realm export missing %q:\n%s", want, script)
		}
	}
	// Paging: a realm bigger than one page would otherwise be captured
	// half-empty with nothing reporting an error.
	if !strings.Contains(script, "first=$((first + page_size))") {
		t.Error("user fetch does not page")
	}
}

func TestCaptureJobsAreBoundedAndLabelled(t *testing.T) {
	job := PostgresDumpJob(params(), "demo_app")

	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 2 {
		t.Error("capture Job has no bounded backoff")
	}
	if job.Spec.Template.Spec.RestartPolicy != corev1.RestartPolicyOnFailure {
		t.Errorf("restart policy = %q", job.Spec.Template.Spec.RestartPolicy)
	}
	if job.Labels[ExportLabel] != "nightly" {
		t.Errorf("export label = %q", job.Labels[ExportLabel])
	}
	if job.Labels["gentianos.io/tenant"] != "demo" {
		t.Errorf("tenant label = %q", job.Labels["gentianos.io/tenant"])
	}
	if _, ok := job.Labels[RunKindLabel]; ok {
		t.Errorf("run-kind label %q set with no RunKind", job.Labels[RunKindLabel])
	}
	p := params()
	p.RunKind = RunKindRestore
	if got := PostgresDumpJob(p, "demo_app").Labels[RunKindLabel]; got != RunKindRestore {
		t.Errorf("run-kind label = %q, want %q", got, RunKindRestore)
	}

	// The scratch mount must be bounded, or one oversized tenant fills a node's
	// ephemeral storage and evicts unrelated workloads.
	var work *corev1.Volume
	for i := range job.Spec.Template.Spec.Volumes {
		if job.Spec.Template.Spec.Volumes[i].Name == "work" {
			work = &job.Spec.Template.Spec.Volumes[i]
		}
	}
	if work == nil || work.EmptyDir == nil || work.EmptyDir.SizeLimit == nil {
		t.Fatal("scratch volume is unbounded")
	}
	if got := work.EmptyDir.SizeLimit.String(); got != "20Gi" {
		t.Errorf("scratch limit = %s", got)
	}
}

func TestCapturesNeverMountTheMasterPassword(t *testing.T) {
	jobs := []*batchv1.Job{
		PostgresDumpJob(params(), "demo_app"),
		MariaDBDumpJob(params(), "demo_app"),
		S3ArchiveJob(params(), "demo-app"),
		VolumeArchiveJob(params(), "data", nil),
		RealmExportJob(params(), "demo"),
	}
	allowed := map[string]struct{}{
		StorageAdminSecret:  {},
		PostgresAdminSecret: {},
		MariaDBAdminSecret:  {},
		KeycloakAdminSecret: {},
	}
	for _, job := range jobs {
		containers := append([]corev1.Container{}, job.Spec.Template.Spec.InitContainers...)
		containers = append(containers, job.Spec.Template.Spec.Containers...)
		for _, c := range containers {
			for _, env := range c.Env {
				if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
					continue
				}
				name := env.ValueFrom.SecretKeyRef.Name
				if _, ok := allowed[name]; !ok {
					t.Errorf("%s reads unexpected secret %q", job.Name, name)
				}
			}
			for _, env := range c.Env {
				if env.Value != "" && strings.Contains(strings.ToLower(env.Name), "master") {
					t.Errorf("%s carries a master-password-shaped env var %q", job.Name, env.Name)
				}
			}
		}
	}
}

func TestManifestJobEmbedsCompactJSON(t *testing.T) {
	job, err := ManifestJob(params(), &Manifest{
		SchemaVersion: ManifestSchemaVersion,
		Tenant:        "demo",
		Export:        "nightly",
		// A display name with a quote and a newline is the shape that breaks
		// naive here-doc embedding.
		Apps: []ManifestApp{{Name: "app\"one", ChartVersion: "1.0.0"}},
	}, NewBundleInfo("demo", "nightly", "now", params().Encryption), nil)
	if err != nil {
		t.Fatalf("ManifestJob: %v", err)
	}
	// The manifest is staged, then encrypted, then uploaded like any other
	// artifact — it carries the tenant's spec and app inventory, which has no
	// business sitting readable beside an encrypted bundle.
	staged := initContainerScript(job)
	if strings.Count(staged, "GENTIAN_MANIFEST_EOF") != 2 {
		t.Errorf("heredoc delimiters unbalanced:\n%s", staged)
	}
	if !strings.Contains(staged, "> /work/manifest.json") {
		t.Errorf("manifest is not staged for encryption:\n%s", staged)
	}
	// Compact JSON is what keeps a display name from ever producing a line that
	// matches the delimiter.
	if strings.Contains(staged, "\n  \"tenant\"") {
		t.Error("manifest JSON is indented; it must be compact")
	}

	upload := strings.Join(containerByName(job, "upload").Args, "\n")
	if !strings.Contains(upload, "nightly/manifest.json"+EncryptedSuffix) {
		t.Errorf("manifest is not uploaded encrypted:\n%s", upload)
	}

	// bundle-info.json is the deliberate exception, and goes up in the clear.
	info := containerByName(job, "bundle-info")
	if info == nil {
		t.Fatal("no bundle-info container")
	}
	infoScript := strings.Join(info.Args, "\n")
	if !strings.Contains(infoScript, `rclone rcat "bundle:demo-gentian-backup/nightly/bundle-info.json"`) {
		t.Errorf("bundle info target unexpected:\n%s", infoScript)
	}
	if strings.Contains(infoScript, "bundle-info.json"+EncryptedSuffix) {
		t.Error("bundle info must stay readable; it is how you learn to open the rest")
	}
	if !strings.Contains(infoScript, "howToDecrypt") {
		t.Errorf("bundle info does not say how to open the bundle:\n%s", infoScript)
	}
}

// Nothing gates a tenant's readiness on the bundle bucket — coupling every
// install to backup infrastructure would be the wrong trade — so each writer
// creates it. Every one of them, because any can be the first to run.
func TestBundleWritersCreateTheirOwnBucket(t *testing.T) {
	manifest, err := ManifestJob(params(), &Manifest{Tenant: "demo"},
		NewBundleInfo("demo", "nightly", "now", params().Encryption), nil)
	if err != nil {
		t.Fatalf("ManifestJob: %v", err)
	}
	writers := map[string]*batchv1.Job{
		"postgres upload": PostgresDumpJob(params(), "demo_app"),
		"mariadb upload":  MariaDBDumpJob(params(), "demo_app"),
		"volume upload":   VolumeArchiveJob(params(), "data", nil),
		"realm upload":    RealmExportJob(params(), "demo"),
		"s3 mirror":       S3ArchiveJob(params(), "demo-app"),
		"manifest":        manifest,
	}

	for name, job := range writers {
		script := mainScript(job)
		if !strings.Contains(script, `RCLONE_S3_NO_CHECK_BUCKET=false rclone mkdir "bundle:${BUNDLE_BUCKET}"`) {
			t.Errorf("%s does not ensure the bundle bucket:\n%s", name, script)
		}

		var bucket string
		for _, env := range job.Spec.Template.Spec.Containers[0].Env {
			if env.Name == "BUNDLE_BUCKET" {
				bucket = env.Value
			}
		}
		if bucket != "demo-gentian-backup" {
			t.Errorf("%s: BUNDLE_BUCKET = %q", name, bucket)
		}
	}
}

func TestShellSingleQuoteNeutralisesQuotes(t *testing.T) {
	if got, want := shellSingleQuote("demo_app"), "'demo_app'"; got != want {
		t.Errorf("got %s want %s", got, want)
	}
	// The POSIX idiom: close the quote, emit an escaped quote, reopen. The
	// result still *contains* the dangerous-looking text, which is the point —
	// it is one literal word, not a quote followed by a command.
	if got, want := shellSingleQuote("a'; rm -rf /"), `'a'\''; rm -rf /'`; got != want {
		t.Errorf("got %s want %s", got, want)
	}
	// Every value must come back as a balanced quoted word.
	for _, v := range []string{"", "plain", "with space", "with'quote", `back\slash`} {
		got := shellSingleQuote(v)
		if !strings.HasPrefix(got, "'") || !strings.HasSuffix(got, "'") {
			t.Errorf("shellSingleQuote(%q) = %s, not a quoted word", v, got)
		}
	}
}

// A shellSingleQuote'd value embedded inside double quotes stops being
// quoting and becomes data: --dbname="'demo_app'" asks postgres for a
// database literally named 'demo_app', quotes included. That exact mistake
// shipped and made every capture fail on its first live run, so every script
// any job renders is scanned for the two-character sequence «"'» — which is
// only ever produced by wrapping an already-quoted value in double quotes.
func TestNoScriptWrapsAQuotedValueInDoubleQuotes(t *testing.T) {
	p := params()
	jobs := map[string]*batchv1.Job{
		"postgres-dump": PostgresDumpJob(p, "demo_app"),
		"mariadb-dump":  MariaDBDumpJob(p, "demo_app"),
		"volume":        VolumeArchiveJob(p, "data", []string{"**/cache"}),
		"s3":            S3ArchiveJob(p, "demo-bucket"),
		"realm-export":  RealmExportJob(p, "demo"),
		"pg-restore":    PostgresRestoreJob(p, recipientDecryption(), PostgresArtefact("demo_app"), "demo_app"),
		"maria-restore": MariaDBRestoreJob(p, recipientDecryption(), MariaDBArtefact("demo_app"), "demo_app", "demo_app"),
		"s3-restore":    S3RestoreJob(p, recipientDecryption(), S3Artefact("demo-bucket"), "demo-bucket", ObjectStorageProvisionContainer("provision-bucket", "demo-bucket", "key-secret")),
		"realm-import":  RealmImportJob(p, recipientDecryption(), IdentityArtefact, "demo", RealmSource{}),
		"bundle-delete": BundleDeleteJob(p),
	}
	for name, job := range jobs {
		containers := append(append([]corev1.Container{},
			job.Spec.Template.Spec.InitContainers...),
			job.Spec.Template.Spec.Containers...)
		for _, c := range containers {
			for _, arg := range c.Args {
				if strings.Contains(arg, `"'`) {
					t.Errorf("%s/%s: script wraps a single-quoted value in double quotes:\n%s",
						name, c.Name, arg)
				}
			}
		}
	}
}

// Deleting a bundle must only ever be able to delete THAT bundle. The two
// properties that make a recursive delete safe to automate: the prefix is part of
// the target (never the bare bucket), and an empty prefix refuses instead of
// widening the glob to everything the tenant has.
func TestBundleDeleteScopesToThePrefixAndRefusesAnEmptyOne(t *testing.T) {
	job := BundleDeleteJob(params())
	script := job.Spec.Template.Spec.Containers[0].Args[0]

	if !strings.Contains(script, `[ -n "${BUNDLE_PREFIX}" ]`) {
		t.Error("no empty-prefix guard: an export with no prefix would rm the whole bucket")
	}
	if !strings.Contains(script, `rclone purge "bundle:${BUNDLE_BUCKET}/${BUNDLE_PREFIX}"`+"\n") {
		t.Error("the purge is not scoped to the bundle prefix")
	}
	if strings.Contains(script, `purge "bundle:${BUNDLE_BUCKET}"`) {
		t.Error("script can address the bare bucket")
	}
	// A bundle that was never written (capture failed before first upload)
	// must delete cleanly, or failed exports become undeletable.
	if !strings.Contains(script, "nothing to delete") {
		t.Error("missing absent-bundle tolerance")
	}
	var prefixed bool
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "BUNDLE_PREFIX" && env.Value == params().Prefix {
			prefixed = true
		}
	}
	if !prefixed {
		t.Error("BUNDLE_PREFIX env not wired from JobParams.Prefix")
	}
}

// Volume Jobs run in the tenant namespace, so their credentials cannot come
// from s3-admin — the controller stages a copy and names it in JobParams.
// Every S3_ env var must follow that name, or the Job mounts a Secret that
// does not exist where it runs and sits in CreateContainerConfigError.
func TestVolumeArchiveUsesStagedCredentialsWhenNamed(t *testing.T) {
	p := params()
	p.Namespace = "tenant-demo"
	p.UploadCredentialsSecret = "tx-nightly-vol-creds"
	job := VolumeArchiveJob(p, "nextcloud-data", nil)

	if job.Namespace != "tenant-demo" {
		t.Fatalf("job namespace = %q", job.Namespace)
	}
	containers := append(append([]corev1.Container{},
		job.Spec.Template.Spec.InitContainers...),
		job.Spec.Template.Spec.Containers...)
	for _, c := range containers {
		for _, env := range c.Env {
			ref := env.ValueFrom
			if ref == nil || ref.SecretKeyRef == nil {
				continue
			}
			if strings.HasPrefix(env.Name, "S3_") && ref.SecretKeyRef.Name != "tx-nightly-vol-creds" {
				t.Errorf("%s/%s reads %s from %q, not the staged copy",
					c.Name, env.Name, env.Name, ref.SecretKeyRef.Name)
			}
		}
	}
	if got := job.Spec.Template.Labels[meta.ComponentLabel]; got != "tenant-export" {
		t.Errorf("pod component label = %q; the export NetworkPolicy selects on it", got)
	}
}

// Tenant namespaces enforce the pod-security baseline at admission — the
// first tenant-namespace capture pod was denied for exactly these fields.
// Every Job this package builds must satisfy it, wherever it runs.
func TestAllJobsSatisfyTheTenantSecurityBaseline(t *testing.T) {
	p := params()
	jobs := map[string]*batchv1.Job{
		"postgres-dump": PostgresDumpJob(p, "demo_app"),
		"mariadb-dump":  MariaDBDumpJob(p, "demo_app"),
		"volume":        VolumeArchiveJob(p, "data", nil),
		"s3":            S3ArchiveJob(p, "demo-bucket"),
		"realm-export":  RealmExportJob(p, "demo"),
		"pg-restore":    PostgresRestoreJob(p, recipientDecryption(), PostgresArtefact("demo_app"), "demo_app"),
		"maria-restore": MariaDBRestoreJob(p, recipientDecryption(), MariaDBArtefact("demo_app"), "demo_app", "demo_app"),
		"s3-restore":    S3RestoreJob(p, recipientDecryption(), S3Artefact("demo-bucket"), "demo-bucket", ObjectStorageProvisionContainer("provision-bucket", "demo-bucket", "key-secret")),
		"realm-import":  RealmImportJob(p, recipientDecryption(), IdentityArtefact, "demo", RealmSource{}),
		"bundle-delete": BundleDeleteJob(p),
	}
	for name, job := range jobs {
		podSC := job.Spec.Template.Spec.SecurityContext
		if podSC == nil || podSC.SeccompProfile == nil ||
			podSC.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
			t.Errorf("%s: pod seccompProfile not RuntimeDefault", name)
		}
		containers := append(append([]corev1.Container{},
			job.Spec.Template.Spec.InitContainers...),
			job.Spec.Template.Spec.Containers...)
		for _, c := range containers {
			sc := c.SecurityContext
			if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
				t.Errorf("%s/%s: allowPrivilegeEscalation not false", name, c.Name)
			}
			if sc == nil || sc.SeccompProfile == nil ||
				sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
				t.Errorf("%s/%s: container seccompProfile not RuntimeDefault", name, c.Name)
			}
		}
	}
}

// installsAtRuntime matches a script line that installs a package.
var installsAtRuntime = regexp.MustCompile(`\b(apk|apt-get|apt|yum|dnf|pip3?|npm)\s+(add|install)\b`)

// No Job installs a tool when it runs, and none runs a bare Alpine image to
// install one into: the realm and archive steps did, on an alpine:3.20 that
// was named by a tag anyone can move, and fetched curl and jq from the
// network into every pod. The storage tools image carries them, built,
// signed and tagged with the operator.
//
// Every container of that image says who it runs as. The image's user, under
// the restricted context, unless it is the step that reads or writes an
// app's volume, which only root can (volumeToolsContainer), or the one that
// packs the copies the mail server's user made, which only that user can
// read.
func TestTheToolsJobsInstallNothingAndRunAsTheirUser(t *testing.T) {
	jobs := unitJobs(t)
	p := params()
	d := Decryption{Mode: gentianov1alpha1.ExportEncryptionRecipient, SecretName: "key", SecretKey: "identity"}
	jobs["mailbox backup"] = MailboxBackupJob(p, "mail", "example.org")
	jobs["mailbox restore"] = MailboxRestoreJob(p, d, MailboxesArtefact, "mail", "example.org")
	asRoot := map[string]bool{"archive": true, "volume-restore": true}
	asUser := map[string]int64{"pack-mailboxes": MailUser}
	tools := 0
	for name, job := range jobs {
		containers := append(append([]corev1.Container{},
			job.Spec.Template.Spec.InitContainers...),
			job.Spec.Template.Spec.Containers...)
		for _, c := range containers {
			where := name + "/" + c.Name
			for _, word := range append(append([]string{}, c.Command...), c.Args...) {
				if m := installsAtRuntime.FindString(word); m != "" {
					t.Errorf("%s installs a package when it runs (%s)", where, m)
				}
			}
			if strings.HasPrefix(c.Image, "alpine:") || strings.HasPrefix(c.Image, "docker.io/library/alpine:") {
				t.Errorf("%s runs a bare Alpine image: %s", where, c.Image)
			}
			if c.Image != kernel.StorageToolsImage() {
				continue
			}
			tools++
			sc := c.SecurityContext
			if sc == nil || sc.RunAsUser == nil {
				t.Errorf("%s: runs the storage tools without saying as whom", where)
				continue
			}
			if asRoot[c.Name] {
				if *sc.RunAsUser != 0 {
					t.Errorf("%s: runs as %d, and only root reads and restores every file of a volume", where, *sc.RunAsUser)
				}
				continue
			}
			want := kernel.StorageToolsUser
			if u, ok := asUser[c.Name]; ok {
				want = u
			}
			if *sc.RunAsUser != want {
				t.Errorf("%s: runs as %d, want %d", where, *sc.RunAsUser, want)
			}
			if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
				t.Errorf("%s: runAsNonRoot is not true", where)
			}
			if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
				t.Errorf("%s: does not drop every capability", where)
			}
		}
	}
	if tools == 0 {
		t.Fatal("no container runs the storage tools: the test checks nothing")
	}
}

// Every container that archives or unpacks runs an image that has tar: the
// first live volume capture ran a client image without one and exited 127 on
// its first command, because this was assumed rather than held. The image
// the platform runs that has it: the storage tools.
func TestEveryContainerThatRunsTarHasIt(t *testing.T) {
	withTar := map[string]bool{kernel.StorageToolsImage(): true}
	for name, job := range unitJobs(t) {
		containers := append(append([]corev1.Container{},
			job.Spec.Template.Spec.InitContainers...),
			job.Spec.Template.Spec.Containers...)
		for _, c := range containers {
			for _, arg := range c.Args {
				if strings.Contains(arg, "tar c") || strings.Contains(arg, "tar x") {
					if !withTar[c.Image] {
						t.Errorf("%s/%s runs tar in %s:\n%s", name, c.Name, c.Image, arg)
					}
				}
			}
		}
	}
}

// The mirror image of TestBundleWritersCreateTheirOwnBucket, and the reason it
// could not simply be extended: an external bucket belongs to whoever owns the
// account, and the credential a policy carries is scoped to objects. Creating
// the bucket or rewriting its anonymous policy is denied there, and "make it
// if it is not there" does not cover a denial — so issuing them killed the upload
// container on its first command, before any artifact was sent, and every
// backup to an external destination failed with nothing written.
func TestExternalDestinationDoesNotAdministerSomeoneElsesBucket(t *testing.T) {
	p := params()
	p.Endpoint = "https://sos-ch-dk-2.exo.io"
	p.Region = "ch-dk-2"
	p.UploadCredentialsSecret = "backup-destination-corp"

	manifest, err := ManifestJob(p, &Manifest{Tenant: "demo"},
		NewBundleInfo("demo", "nightly", "now", p.Encryption), nil)
	if err != nil {
		t.Fatalf("ManifestJob: %v", err)
	}
	writers := map[string]*batchv1.Job{
		"postgres upload": PostgresDumpJob(p, "demo_app"),
		"mariadb upload":  MariaDBDumpJob(p, "demo_app"),
		"volume upload":   VolumeArchiveJob(p, "data", nil),
		"realm upload":    RealmExportJob(p, "demo"),
		"s3 mirror":       S3ArchiveJob(p, "demo-app"),
		"manifest":        manifest,
	}

	for name, job := range writers {
		script := mainScript(job)
		for _, forbidden := range []string{"rclone mkdir", "NO_CHECK_BUCKET=false"} {
			if strings.Contains(script, forbidden) {
				t.Errorf("%s runs %q on a bucket it does not own:\n%s", name, forbidden, script)
			}
		}
		// Still reaches the destination; only the administering is dropped.
		if !strings.Contains(script, "rclone copyto") {
			t.Errorf("%s no longer writes to the destination:\n%s", name, script)
		}
	}
}

// Where a bundle goes is a fact from the policy; the keys to get in are a
// credential. Reading the endpoint from the credential Secret would mean
// whoever can edit that Secret can redirect every tenant's backups — so a
// configured destination carries its address as a literal, and only the keys
// come from the custodian.
func TestConfiguredEndpointIsNotReadFromTheCredential(t *testing.T) {
	p := params()
	p.Endpoint = "https://sos-ch-gva-2.exo.io"
	p.Region = "ch-gva-2"
	p.UploadCredentialsSecret = "backup-destination-cluster"

	job := PostgresDumpJob(p, "demo_app")
	var endpoint, region *corev1.EnvVar
	fromSecret := map[string]string{}
	for _, c := range job.Spec.Template.Spec.Containers {
		for i := range c.Env {
			env := &c.Env[i]
			switch {
			case env.Name == "S3_ENDPOINT":
				endpoint = env
			case env.Name == "S3_REGION":
				region = env
			case env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil:
				fromSecret[env.Name] = env.ValueFrom.SecretKeyRef.Name
			}
		}
	}

	if endpoint == nil || endpoint.Value != "https://sos-ch-gva-2.exo.io" {
		t.Fatalf("endpoint = %v, want the policy's value as a literal", endpoint)
	}
	if endpoint.ValueFrom != nil {
		t.Error("endpoint is read from a Secret; editing it would redirect backups")
	}
	if region == nil || region.Value != "ch-gva-2" {
		t.Errorf("S3_REGION = %v, want the destination's region", region)
	}
	for _, key := range []string{"S3_ACCESS_KEY", "S3_SECRET_KEY"} {
		if fromSecret[key] != "backup-destination-cluster" {
			t.Errorf("%s comes from %q, want the destination credential", key, fromSecret[key])
		}
	}
}

// The platform's own object store records its address beside its keys, so all three
// still come from one Secret and nothing about the default path changes.
func TestPlatformStorageStillReadsItsEndpointFromTheSecret(t *testing.T) {
	job := PostgresDumpJob(params(), "demo_app")
	for _, c := range job.Spec.Template.Spec.Containers {
		for _, env := range c.Env {
			if env.Name != "S3_ENDPOINT" {
				continue
			}
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil {
				t.Fatalf("platform endpoint is no longer read from %s", StorageAdminSecret)
			}
			if env.ValueFrom.SecretKeyRef.Name != StorageAdminSecret {
				t.Errorf("platform endpoint reads from %q", env.ValueFrom.SecretKeyRef.Name)
			}
			return
		}
	}
	t.Fatal("no S3_ENDPOINT in the upload container")
}

// An app's bucket lives in the platform's own object store. The bundle may not, and
// the two are the same system only when bundles go to platform storage.
//
// Sharing the destination's credentials for the source read sent fetch-bucket
// looking for the tenant's bucket in someone else's account. It failed before a
// byte was captured, and reported "capture did not succeed after 3 attempts"
// against an app that was fine. It stayed hidden for as long as every bundle
// went to the same store the apps use.
func TestBucketCaptureReadsTheSourceFromPlatformStorage(t *testing.T) {
	p := JobParams{
		Namespace: "system-postgresql",
		Name:      "tx-demo-docmost-s3",
		Tenant:    "demo",
		App:       "docmost-ce",
		Export:    "demo-export",
		// An external bundle destination: a different system entirely.
		Bucket:                  "bigbucket",
		Prefix:                  "demo-export",
		Endpoint:                "https://sos-ch-dk-2.exo.io",
		Region:                  "ch-dk-2",
		UploadCredentialsSecret: "backup-destination-demo",
	}
	job := S3ArchiveJob(p, "demo-docmost-ce")

	var fetch *corev1.Container
	for i := range job.Spec.Template.Spec.InitContainers {
		if job.Spec.Template.Spec.InitContainers[i].Name == "fetch-bucket" {
			fetch = &job.Spec.Template.Spec.InitContainers[i]
		}
	}
	if fetch == nil {
		t.Fatal("no fetch-bucket container")
	}

	for _, env := range fetch.Env {
		if env.Name == "S3_ENDPOINT" {
			if env.Value == p.Endpoint {
				t.Fatalf("the source read is aimed at the bundle destination (%s); the "+
					"app's bucket is not there", env.Value)
			}
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil ||
				env.ValueFrom.SecretKeyRef.Name != StorageAdminSecret {
				t.Errorf("S3_ENDPOINT does not come from %s: %+v", StorageAdminSecret, env)
			}
		}
		if env.Name == "S3_ACCESS_KEY" {
			if env.ValueFrom == nil || env.ValueFrom.SecretKeyRef == nil ||
				env.ValueFrom.SecretKeyRef.Name != StorageAdminSecret {
				t.Errorf("the source read uses the destination's keys, not the "+
					"platform's: %+v", env)
			}
		}
	}

	// The upload half must still address the destination, or the bundle would
	// be written back into the platform's own storage.
	var upload *corev1.Container
	for i := range job.Spec.Template.Spec.Containers {
		if job.Spec.Template.Spec.Containers[i].Name == "upload" {
			upload = &job.Spec.Template.Spec.Containers[i]
		}
	}
	if upload == nil {
		t.Fatal("no upload container")
	}
	var sawDestination bool
	for _, env := range upload.Env {
		if env.Name == "S3_ENDPOINT" && env.Value == p.Endpoint {
			sawDestination = true
		}
	}
	if !sawDestination {
		t.Error("the upload no longer addresses the external destination")
	}
}

// A ReadWriteOnce claim attaches to one node, and a pod running with it keeps
// it there. A capture that mounts the same claim and lands elsewhere waits on
//
//	Multi-Attach error for volume "pvc-..."
//	Volume is already used by pod(s) nextcloud-...
//
// for ever — never failing, because a pod that cannot attach never starts. The
// app stays paused and the export stays Running. It worked until it didn't:
// RWO permits many pods on one node, so a capture landing on the app's node
// attaches fine, and on a two-node cluster that is a coin flip.
func TestAVolumeCaptureRunsWhereTheVolumeIs(t *testing.T) {
	p := JobParams{
		Namespace: "tenant-demo",
		Name:      "tx-demo-nextcloud-vol0",
		Tenant:    "demo",
		App:       "nextcloud-base-ce",
		Bucket:    "demo-backup",
		Prefix:    "demo-export",
		Node:      "node-holding-the-volume",
	}
	job := VolumeArchiveJob(p, "nextcloud-nextcloud", nil)

	sel := job.Spec.Template.Spec.NodeSelector
	if sel[corev1.LabelHostname] != "node-holding-the-volume" {
		t.Fatalf("nodeSelector = %v, want the node the claim is attached to", sel)
	}
}

// Nothing holds the claim — an app paused by scaling down has released it — so
// the scheduler must be left alone. Pinning to a stale node would be worse than
// not pinning: it would refuse the placements that do work.
func TestAnUnheldVolumeLeavesSchedulingAlone(t *testing.T) {
	p := JobParams{
		Namespace: "tenant-demo",
		Name:      "tx-demo-odoo-vol0",
		Tenant:    "demo",
		App:       "odoo-base-ce",
		Bucket:    "demo-backup",
		Prefix:    "demo-export",
	}
	job := VolumeArchiveJob(p, "odoo-data", nil)

	if sel := job.Spec.Template.Spec.NodeSelector; sel != nil {
		t.Fatalf("nodeSelector = %v, want none when no node is named", sel)
	}
}

// Everything that mounts no claim must stay unpinned, or a dump would be
// confined to whichever node happened to be named.
func TestJobsWithoutAVolumeAreNotPinned(t *testing.T) {
	p := JobParams{
		Namespace: "system-postgresql", Name: "tx-demo-pg", Tenant: "demo",
		App: "docmost-ce", Bucket: "demo-backup", Prefix: "demo-export",
	}
	if sel := PostgresDumpJob(p, "demo_docmost").Spec.Template.Spec.NodeSelector; sel != nil {
		t.Errorf("a database dump was pinned to %v", sel)
	}
}

// The bundle's addressing style reaches rclone: path unless the destination
// says virtualHost, and the platform's own store always path.
func TestTheAddressingStyleReachesRclone(t *testing.T) {
	styleOf := func(p JobParams) (string, string) {
		job := BundleDeleteJob(p)
		c := job.Spec.Template.Spec.Containers[0]
		style := ""
		for _, e := range c.Env {
			if e.Name == "S3_ADDRESSING_STYLE" {
				style = e.Value
			}
		}
		return style, strings.Join(append(append([]string{}, c.Command...), c.Args...), "\n")
	}
	p := params()
	p.Endpoint, p.UploadCredentialsSecret = "https://s3.example.org", "backup-destination-cluster"
	p.AddressingStyle = gentianov1alpha1.S3AddressingVirtualHost
	style, script := styleOf(p)
	if style != "virtualHost" {
		t.Errorf("S3_ADDRESSING_STYLE = %q, want virtualHost", style)
	}
	if !strings.Contains(script, `if [ "${S3_ADDRESSING_STYLE:-path}" = virtualHost ]; then export RCLONE_CONFIG_BUNDLE_FORCE_PATH_STYLE=false; else export RCLONE_CONFIG_BUNDLE_FORCE_PATH_STYLE=true; fi`) {
		t.Errorf("the remote does not follow S3_ADDRESSING_STYLE:\n%s", script)
	}
	for name, p := range map[string]JobParams{
		"path":     func() JobParams { q := p; q.AddressingStyle = gentianov1alpha1.S3AddressingPath; return q }(),
		"empty":    func() JobParams { q := p; q.AddressingStyle = ""; return q }(),
		"platform": params(),
	} {
		if style, _ := styleOf(p); style != "" {
			t.Errorf("%s: S3_ADDRESSING_STYLE = %q, want none (path)", name, style)
		}
	}
}

// Every container of the manifest Job is hardened, the one appended after
// the upload included: the tenant baseline policy refuses the whole pod for
// one container without allowPrivilegeEscalation false, and an export that
// never writes its manifest never finishes.
func TestEveryContainerOfTheManifestJobIsHardened(t *testing.T) {
	job, err := ManifestJob(params(), &Manifest{SchemaVersion: ManifestSchemaVersion, Tenant: "demo", Export: "nightly"},
		NewBundleInfo("demo", "nightly", "now", params().Encryption), nil)
	if err != nil {
		t.Fatalf("ManifestJob: %v", err)
	}
	for _, c := range job.Spec.Template.Spec.Containers {
		sc := c.SecurityContext
		if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || sc.SeccompProfile == nil {
			t.Errorf("container %s is not hardened: %+v", c.Name, sc)
		}
	}
}

// Every container of a volume capture asks for less than the tenant
// LimitRange's defaultRequest. The capture is pinned to the node that holds
// the volume; with the default 100m per container a node with 79m free
// refused the pod, and the export failed three nights running (#1463).
func TestVolumeCaptureContainersRequestLessThanTheTenantDefault(t *testing.T) {
	p := params()
	p.Node = "node-a"
	job := VolumeArchiveJob(p, "data", nil)
	spec := job.Spec.Template.Spec
	all := append(append([]corev1.Container{}, spec.InitContainers...), spec.Containers...)
	if len(all) == 0 {
		t.Fatal("no containers")
	}
	defaultCPU, defaultMemory := resource.MustParse("100m"), resource.MustParse("128Mi")
	for _, c := range all {
		cpu, ok := c.Resources.Requests[corev1.ResourceCPU]
		if !ok || cpu.Cmp(defaultCPU) >= 0 || !cpu.Equal(resource.MustParse("10m")) {
			t.Errorf("container %s: cpu request %v, want 10m", c.Name, c.Resources.Requests)
		}
		memory, ok := c.Resources.Requests[corev1.ResourceMemory]
		if !ok || memory.Cmp(defaultMemory) >= 0 || !memory.Equal(resource.MustParse("64Mi")) {
			t.Errorf("container %s: memory request %v, want 64Mi", c.Name, c.Resources.Requests)
		}
		if c.Resources.Limits != nil {
			t.Errorf("container %s: limits %v, want none (the LimitRange's default)", c.Name, c.Resources.Limits)
		}
	}
}

// A request a producer set itself is kept.
func TestHardenedKeepsAnExplicitRequest(t *testing.T) {
	got := hardened([]corev1.Container{{Name: "a", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("1")},
	}}})
	r := got[0].Resources.Requests
	if cpu := r[corev1.ResourceCPU]; !cpu.Equal(resource.MustParse("1")) {
		t.Errorf("cpu request %v, want 1", r)
	}
	if memory := r[corev1.ResourceMemory]; !memory.Equal(resource.MustParse("64Mi")) {
		t.Errorf("memory request %v, want 64Mi", r)
	}
}
