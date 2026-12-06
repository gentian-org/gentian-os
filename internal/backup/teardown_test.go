/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gentian-org/gentian-os/api/bundle"
	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/modelgateway"
)

// The table is what keeps five acts agreeing about what an app owns, so it
// has to be complete: a kind that provisioning makes must say what an export
// does with it and what each teardown does with it. Adding a kind to
// AppKinds -- or a field to Stores, which is how a new kernel store is
// declared -- without doing so fails here.
func TestEveryKindProvisioningMakesIsAccountedForByExportAndTeardown(t *testing.T) {
	seen := map[Kind]bool{}
	for _, rule := range AppKinds {
		if rule.Kind == "" || seen[rule.Kind] {
			t.Fatalf("kind %q is empty or listed twice", rule.Kind)
		}
		seen[rule.Kind] = true
		if rule.MadeBy == "" {
			t.Errorf("%s: nothing says what makes it", rule.Kind)
		}
		switch rule.Export {
		case Carries:
		case Omits:
			if rule.ExportNote == "" {
				t.Errorf("%s: an export omits it and does not say why", rule.Kind)
			}
		default:
			t.Errorf("%s: an export must either carry it or omit it for a stated reason, not %q", rule.Kind, rule.Export)
		}
		if rule.Uninstall != Keeps && rule.Uninstall != Removes {
			t.Errorf("%s: uninstalling must keep it or remove it, not %q", rule.Kind, rule.Uninstall)
		}
		// What uninstalling keeps, a purge of the app destroys; what it
		// removes is gone by then. There is no third case: something kept
		// that no purge destroys would be kept for ever.
		switch {
		case rule.Uninstall == Keeps && rule.AppPurge != Destroys:
			t.Errorf("%s: uninstalling keeps it and the app's purge does not destroy it", rule.Kind)
		case rule.Uninstall == Removes && rule.AppPurge != Gone:
			t.Errorf("%s: uninstalling removes it, so there is nothing for a purge to do, not %q", rule.Kind, rule.AppPurge)
		}
		// What uninstalling keeps has to be findable afterwards by something
		// that does not expire: a MariaDB database, a bucket and a cache user
		// used to be found only through their setup Jobs, and a tenant
		// deleted after those were gone left them behind.
		if rule.Uninstall == Keeps && rule.FoundBy == "" {
			t.Errorf("%s: uninstalling keeps it and nothing says how it is found afterwards", rule.Kind)
		}
		if rule.TenantDelete != Destroys && rule.TenantDelete != Removes {
			t.Errorf("%s: deleting the tenant must destroy or remove it, not %q", rule.Kind, rule.TenantDelete)
		}
	}

	// Every store a profile can declare is a kind with a destroy Job: a new
	// field on Stores that StoreDestroyJobs does not know leaves this short.
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	declared := reflect.TypeOf(Stores{}).NumField()
	all := Stores{Database: gentianov1alpha1.DatabaseEnginePostgreSQL, S3: true, Cache: true}
	jobs := StoreDestroyJobs(tenant, "wiki", all, DestroyWithinARequest)
	if len(jobs) != declared {
		t.Fatalf("a profile can declare %d kinds of store and %d have a destroy Job: %v", declared, len(jobs), jobs)
	}
	// And every one of them is written down when it is provisioned: a store
	// the record leaves out is one nothing finds once its app is uninstalled.
	recorded := ProvisionedOf(InventoryOf(tenant, "wiki", allStoresProfile()))
	if recorded.Stores() != all {
		t.Fatalf("the record of what was provisioned says %+v for a profile that declares %+v", recorded.Stores(), all)
	}
	for kind := range jobs {
		if !recorded.Has(kind) {
			t.Errorf("%s has a destroy Job and the record of what was provisioned does not name it", kind)
		}
		if recorded.Without(kind).Has(kind) {
			t.Errorf("%s cannot be taken out of the record once it is destroyed", kind)
		}
		if !seen[kind] {
			t.Errorf("the destroy Job for %s is of a kind the table does not list", kind)
		}
		if RuleFor(kind).AppPurge != Destroys || RuleFor(kind).TenantDelete != Destroys {
			t.Errorf("%s has a destroy Job and the table does not say it is destroyed", kind)
		}
	}
}

// One order: teardown is provisioning reversed, and the purge of an app is
// the part of it that destroys.
func TestTeardownIsProvisioningReversed(t *testing.T) {
	made, torn := ProvisionOrder(), TeardownOrder()
	reversed := slices.Clone(made)
	slices.Reverse(reversed)
	if !reflect.DeepEqual(torn, reversed) {
		t.Fatalf("teardown %v is not provisioning %v reversed", torn, made)
	}
	want := []Kind{KindFiles, KindAuthorization, KindModelAccess, KindCache, KindObjectStorage, KindDatabase, KindSignInScope, KindAccessGroup, KindCredentials, KindRecords}
	if got := AppPurgeOrder(); !reflect.DeepEqual(got, want) {
		t.Fatalf("an app's purge works in the order %v, want %v", got, want)
	}
	// The stores are made with the passwords the vault already holds, and
	// the records are written from the first step on.
	if made[0] != KindRecords || made[1] != KindCredentials {
		t.Errorf("provisioning starts with %v", made[:2])
	}
}

// The names of what an app owns, pinned: provisioning creates them, export
// reads them and both teardowns destroy them, and none spells one out again.
func TestTheInventoryNamesWhatAnAppOwns(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	profile := &gentianov1alpha1.ComponentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "docmost-ce"},
		Spec: gentianov1alpha1.ComponentProfileSpec{
			Package: gentianov1alpha1.PackageSpec{Chart: &gentianov1alpha1.ChartRef{Name: "docmost"}},
			Requires: &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
				Database: &gentianov1alpha1.DatabaseRequirement{Engine: gentianov1alpha1.DatabaseEnginePostgreSQL},
				Storage:  &gentianov1alpha1.StorageRequirement{S3: &gentianov1alpha1.S3Requirement{}},
				Cache:    &gentianov1alpha1.CacheRequirement{Engine: gentianov1alpha1.CacheEngineRedis},
			}},
			Extensions: []gentianov1alpha1.AppSidecarSpec{{Name: "mcp"}},
		},
	}
	got := InventoryOf(tenant, "docmost-ce", profile)
	want := AppInventory{
		Tenant: "demo", App: "docmost-ce",
		Stores:         Stores{Database: gentianov1alpha1.DatabaseEnginePostgreSQL, S3: true, Cache: true},
		Database:       "demo_docmost_ce",
		DatabaseUser:   "demo_docmost-ce",
		DatabaseRecord: "db-demo-docmost-ce",
		Bucket:         "demo-docmost-ce",
		CacheUser:      "demo-docmost-ce",
		Keys:           []string{"docmost-ce", "docmost-ce-mcp"},
		Releases:       []string{"docmost-ce-release", "tenant-demo-docmost-ce", "docmost-ce-mcp-release"},
		Chart:          "docmost",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("inventory =\n%+v\nwant\n%+v", got, want)
	}

	maria := profile.DeepCopy()
	maria.Spec.Requires.Services.Database.Engine = gentianov1alpha1.DatabaseEngineMariaDB
	if inv := InventoryOf(tenant, "docmost-ce", maria); inv.DatabaseUser != "demo_docmost_ce" || inv.DatabaseRecord != "" {
		t.Errorf("a MariaDB app: user %q, record %q", inv.DatabaseUser, inv.DatabaseRecord)
	}
	// Without a profile only what every app has is named.
	bare := InventoryOf(tenant, "docmost-ce", nil)
	if bare.Database != "" || bare.Bucket != "" || bare.CacheUser != "" || len(bare.Keys) != 1 {
		t.Errorf("an inventory without a profile names stores nothing declared: %+v", bare)
	}
}

func destroyScripts() map[string]string {
	return map[string]string{
		"postgres": postgresDestroyScript("demo_wiki", "demo_wiki"),
		"mariadb":  mariadbDestroyScript("demo_wiki", "demo_wiki"),
		"s3":       objectStorageDestroyScript("demo-wiki"),
		"cache":    cacheDestroyScript("demo-wiki"),
	}
}

// The destroy scripts end in success only when what they were asked to
// remove is verifiably gone: they stop at the first failing command and
// discard no failure. And they have to parse -- a Job that fails at `sh -n`
// strands a deletion on a syntax error nobody sees until a purge.
func TestTheDestroyScriptsDiscardNoFailure(t *testing.T) {
	for name, script := range destroyScripts() {
		if !strings.HasPrefix(script, "set -eu") {
			t.Errorf("%s: the script does not stop at the first failing command", name)
		}
		for _, line := range strings.Split(script, "\n") {
			if strings.Contains(line, "|| true") || strings.Contains(line, "|| echo") {
				t.Errorf("%s: a failure is discarded: %s", name, line)
			}
			if strings.Contains(line, "2>/dev/null") && !strings.Contains(line, "user info") {
				t.Errorf("%s: an error is hidden: %s", name, line)
			}
		}
		shell := "sh"
		if strings.Contains(script, "pipefail") {
			shell = "bash"
		}
		if out, err := exec.Command(shell, "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: %s -n: %v\n%s", name, shell, err, out)
		}
	}
	scripts := destroyScripts()
	for _, want := range []string{
		`format('DROP DATABASE IF EXISTS %I', :'db')`, `DROP OWNED BY :"app_role";`, `DROP ROLE IF EXISTS :"app_role";`,
		// Which databases are the app's is the inventory's one question.
		postgresOwnedSQL, `-v app_role="${ROLE}"`, "ROLE='demo_wiki'", "DB='demo_wiki'",
		"ON_ERROR_STOP=1", "is still there",
	} {
		if !strings.Contains(scripts["postgres"], want) {
			t.Errorf("the PostgreSQL script is missing %q", want)
		}
	}
	// The bucket is found in the store's listing by its whole name -- a
	// prefix match would take a sibling bucket with it -- and the identity
	// by its name, which is the bucket's.
	for _, want := range []string{`grep -qxF 'demo-wiki'`, `shell "s3.bucket.delete -name demo-wiki"`, `shell "s3.configure -user=demo-wiki -delete -apply"`, "timeout -s KILL 120 weed shell"} {
		if !strings.Contains(scripts["s3"], want) {
			t.Errorf("the object-storage script is missing %q", want)
		}
	}
	if !strings.Contains(scripts["cache"], "ACL SAVE") {
		t.Errorf("a removed cache user is not saved, and comes back at the next restart:\n%s", scripts["cache"])
	}
	if !strings.Contains(scripts["cache"], "ACL DELUSER 'demo-wiki'") || !strings.Contains(scripts["cache"], "ACL LIST") {
		t.Error("the cache script does not remove the user and then look for it")
	}
}

// The role and the database reach the PostgreSQL script once each, as shell
// words quoted for the shell, and every SQL statement names them through
// psql's variables: no name is pasted into SQL, so no name can end a
// quoted identifier or a literal.
func TestThePostgresScriptPastesNoNameIntoSQL(t *testing.T) {
	const role, db = `ro"le'; DROP ROLE x; --`, `da"tab'ase`
	script := postgresDestroyScript(db, role)
	assignments := map[string]bool{
		"ROLE=" + shellSingleQuote(role): true,
		"DB=" + shellSingleQuote(db):     true,
	}
	for _, line := range strings.Split(script, "\n") {
		if assignments[line] {
			delete(assignments, line)
			continue
		}
		for _, name := range []string{role, db, `ro"le`, `da"tab`} {
			if strings.Contains(line, name) {
				t.Errorf("a name is pasted into %q", line)
			}
		}
	}
	if len(assignments) != 0 {
		t.Errorf("the names are not given to the script once each: %v", assignments)
	}
	if out, err := exec.Command("bash", "-n", "-c", script).CombinedOutput(); err != nil {
		t.Errorf("bash -n: %v\n%s", err, out)
	}
}

// One Job per store, the same for an app's purge and a tenant's deletion but
// for how long it may run: named and labeled so both can find it, in the
// store's own namespace, under the restricted context those namespaces
// enforce, and failing rather than retrying for ever.
func TestTheDestroyJobs(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	cases := []struct {
		job       *batchv1.Job
		name, ns  string
		mustNamed string
	}{
		{PostgresDestroyJob(tenant, "wiki", DestroyWithinARequest), "pg-delete-demo-wiki", "system-postgresql", "demo_wiki"},
		{MariaDBDestroyJob(tenant, "wiki", DestroyWithinARequest), "mariadb-delete-demo-wiki", "system-mariadb", "DROP DATABASE"},
		{ObjectStorageDestroyJob(tenant, "wiki", DestroyWithinARequest), "s3-delete-demo-wiki", "system-s3", "-name demo-wiki"},
		{CacheDestroyJob(tenant, "wiki", DestroyWithinARequest), "cache-acl-delete-demo-wiki", "system-cache", "demo-wiki"},
	}
	for _, c := range cases {
		job := c.job
		if job.Name != c.name || job.Namespace != c.ns {
			t.Errorf("job %s/%s, want %s/%s", job.Namespace, job.Name, c.ns, c.name)
		}
		if job.Labels["gentianos.io/tenant"] != "demo" || job.Labels["gentianos.io/app"] != "wiki" || job.Labels["app.kubernetes.io/managed-by"] != "gentian-os" {
			t.Errorf("%s: labels %v", c.name, job.Labels)
		}
		spec := job.Spec
		if spec.BackoffLimit == nil || *spec.BackoffLimit != 1 || spec.Template.Spec.RestartPolicy != corev1.RestartPolicyNever {
			t.Errorf("%s: a destroy Job that cannot do its work must fail, not retry for ever", c.name)
		}
		if spec.ActiveDeadlineSeconds == nil || *spec.ActiveDeadlineSeconds != 100 {
			t.Errorf("%s: deadline %v", c.name, spec.ActiveDeadlineSeconds)
		}
		container := spec.Template.Spec.Containers[0]
		sc := container.SecurityContext
		if sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || sc.SeccompProfile == nil || sc.Capabilities == nil {
			t.Errorf("%s: the pod would be refused admission in %s", c.name, c.ns)
		}
		if !strings.Contains(strings.Join(container.Command, " "), c.mustNamed) {
			t.Errorf("%s: the script does not name %q", c.name, c.mustNamed)
		}
	}
	// A tenant's deletion is not waited for by anybody and gives the same
	// Job the time a bucket takes to empty.
	if got := *ObjectStorageDestroyJob(tenant, "wiki", DestroyInTheBackground).Spec.ActiveDeadlineSeconds; got != 3600 {
		t.Errorf("background deadline = %d", got)
	}
	// The backup bucket is deleted as its own unit, and the unit's name
	// resolves to exactly the bucket exports write to.
	backupJob := ObjectStorageDestroyJob(tenant, "gentian-backup", DestroyInTheBackground)
	if !strings.Contains(strings.Join(backupJob.Spec.Template.Spec.Containers[0].Command, " "), "-name "+BackupBucket(tenant)+`"`) {
		t.Error("the backup bucket's unit does not name the bucket exports write to")
	}
}

// allStoresProfile declares every kernel store a profile can.
func allStoresProfile() *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "wiki"},
		Spec: gentianov1alpha1.ComponentProfileSpec{
			Requires: &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
				Database: &gentianov1alpha1.DatabaseRequirement{Engine: gentianov1alpha1.DatabaseEnginePostgreSQL},
				Storage:  &gentianov1alpha1.StorageRequirement{S3: &gentianov1alpha1.S3Requirement{}},
				Cache:    &gentianov1alpha1.CacheRequirement{Engine: gentianov1alpha1.CacheEngineRedis},
			}},
		},
	}
}

// Which databases are an app's is one rule, and the three acts that need it
// ask the same question: an export copies the databases the app's role owns,
// a restore puts them back and a purge drops them. An export used to copy
// the provisioned database alone, so a purge destroyed more than a bundle
// held.
func TestExportRestoreAndPurgeAgreeOnWhichDatabasesAreAnApps(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	role, db := PostgresRole("demo", "wiki"), DatabaseName(tenant, "wiki")
	p := JobParams{Namespace: "system-s3", Name: "j", Tenant: "demo", App: "wiki", Bucket: "b", Prefix: "p",
		Encryption: Encryption{Mode: gentianov1alpha1.ExportEncryptionRecipient, Recipients: []string{"age1qqqsyqcyq5rqwzqfpg9scrgwpugpzysnzs23v9ccrydpk8qarc0sxpzkh"}}}
	d := Decryption{Mode: gentianov1alpha1.ExportEncryptionRecipient, SecretName: "k", SecretKey: "identity"}

	scripts := map[string]string{
		"purge":   PostgresDestroyJob(tenant, "wiki", DestroyWithinARequest).Spec.Template.Spec.Containers[0].Command[2],
		"export":  containerByName(PostgresOwnedDumpJob(p, role, db), "pg-dump-owned").Args[0],
		"restore": ownedRestoreScripts(PostgresOwnedRestoreJob(p, d, PostgresOwnedArtefact(db), db, db)),
	}
	for act, script := range scripts {
		if !strings.Contains(script, postgresOwnedSQL) {
			t.Errorf("%s does not ask the inventory's question about which databases the role owns", act)
		}
		if !strings.Contains(script, "ROLE='demo_wiki'") || !strings.Contains(script, "DB='demo_wiki'") {
			t.Errorf("%s does not ask it of the app's role and database:\n%s", act, script)
		}
		shell := "sh"
		if strings.Contains(script, "pipefail") {
			shell = "bash"
		}
		if out, err := exec.Command(shell, "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("%s: %s -n: %v\n%s", act, shell, err, out)
		}
		// A name is the tenant's own choice: it reaches the server as a
		// variable the server quotes, never spliced into SQL or split on
		// spaces.
		if strings.Contains(script, "for db in") {
			t.Errorf("%s splits database names on white space", act)
		}
	}
	// The question leaves out the provisioned database, which each act
	// handles by name, and templates, which are nobody's.
	for _, want := range []string{"d.datname <> :'app_db'", "r.rolname = :'app_role'", "NOT d.datistemplate"} {
		if !strings.Contains(postgresOwnedSQL, want) {
			t.Errorf("the ownership question lacks %q", want)
		}
	}
	// The export files the archive under the provisioned database's name,
	// where the restore's manifest entry points.
	if got := PostgresOwnedArtefact(db); got != "postgres/demo_wiki.owned.tar.gz" {
		t.Errorf("artifact = %q", got)
	}
	// A restore puts back what the archive holds and leaves what it does
	// not: it creates and loads, and drops no database.
	if strings.Contains(scripts["restore"], "DROP DATABASE") {
		t.Error("a restore drops a database the bundle does not hold")
	}
	if !strings.Contains(scripts["restore"], "CREATE DATABASE %I OWNER %I") {
		t.Error("a restore does not create a database the archive holds and the server lacks")
	}

}

// ownedRestoreScripts is what an owned restore's database steps run,
// prepare, load and finish, one after the other.
func ownedRestoreScripts(job *batchv1.Job) string {
	var steps []string
	for _, name := range []string{"pg-restore-owned-prepare", "pg-restore-owned", "pg-restore-owned-finish"} {
		steps = append(steps, containerByName(job, name).Args[0])
	}
	return strings.Join(steps, "\n")
}

// A restore of a bucket makes the bucket's user and policy first, with the
// container install makes them with, and only then writes the objects.
func TestABucketIsProvisionedBeforeItsObjectsAreRestored(t *testing.T) {
	p := JobParams{Namespace: "system-s3", Name: "j", Tenant: "demo", App: "wiki", Bucket: "b", Prefix: "p"}
	d := Decryption{Mode: gentianov1alpha1.ExportEncryptionRecipient, SecretName: "k", SecretKey: "identity"}
	install := ObjectStorageProvisionContainer("create-bucket", "demo-wiki", "key-secret")
	provision := ObjectStorageProvisionContainer("provision-bucket", "demo-wiki", "key-secret")
	job := S3RestoreJob(p, d, S3Artefact("old-wiki"), "demo-wiki", provision)

	inits := job.Spec.Template.Spec.InitContainers
	last := inits[len(inits)-1]
	if last.Name != "provision-bucket" {
		t.Fatalf("the last step before the objects are written is %q, want the bucket's provisioning", last.Name)
	}
	// The same code, not a copy: the script and the environment are
	// install's.
	if last.Command[2] != install.Command[2] || !reflect.DeepEqual(last.Env, install.Env) {
		t.Error("a restore provisions the bucket with something other than what install runs")
	}
	for _, want := range []string{`shell "s3.bucket.create -name demo-wiki"`, `-buckets=demo-wiki -actions=Read,Write,List,Tagging -apply`} {
		if !strings.Contains(last.Command[2], want) {
			t.Errorf("provisioning lacks %q", want)
		}
	}
	// The artifact is the bundle's name for it and the bucket is the
	// tenant's: two names.
	fetch := containerByName(job, "fetch").Args[0]
	if !strings.Contains(fetch, "s3/old-wiki.tar.gz") {
		t.Errorf("the artefact fetched is not the one the manifest names:\n%s", fetch)
	}
	write := containerByName(job, "s3-restore").Args[0]
	if !strings.Contains(write, `"platform:demo-wiki"`) || strings.Contains(write, "old-wiki") {
		t.Errorf("the objects are not written to the tenant's bucket:\n%s", write)
	}
	if strings.Contains(write, "mkdir") {
		t.Error("the restore makes the bucket a second time, by itself")
	}
}

// What a tenant has that is no app's has to say what every act does with
// it: what makes it, whether a bundle carries it and as what, what a restore
// and an import do with what was carried, and what a deletion does under
// each policy. The mail records, the client in the kernel realm and the
// model gateway's team were each left behind for want of the last; the
// mailboxes, the desktop's database on the kernel's PostgreSQL and the
// rights nobody can derive were in no backup for want of the rest.
//
// The directions are held together here: a thing carried is a thing with a
// kind of artifact, a restore and an import; a kind of artifact a bundle
// can hold for a tenant is some thing's on this list; and what a deletion
// does not take away says so. Adding to one direction only fails.
func TestWhatATenantOwnsSaysWhatEveryActDoesWithIt(t *testing.T) {
	seen := map[string]bool{}
	carried := map[string]string{}
	for _, rule := range TenantOwned {
		if rule.What == "" || seen[rule.What] {
			t.Fatalf("%q is empty or listed twice", rule.What)
		}
		seen[rule.What] = true
		for field, value := range map[string]string{"madeBy": rule.MadeBy, "export": rule.Export, "retain": rule.Retain, "delete": rule.Delete} {
			if value == "" {
				t.Errorf("%s: nothing is said for %s", rule.What, field)
			}
		}
		if rule.Artefact == "" {
			// Not in a bundle: there is nothing for a restore to do, and a
			// rule that describes one describes what does not happen.
			if rule.Restore != "" || rule.Import != "" {
				t.Errorf("%s: no bundle carries it, and it says what a restore or an import does with it", rule.What)
			}
			if strings.HasPrefix(rule.Export, "carried") {
				t.Errorf("%s: an export is said to carry it, as no kind of artifact", rule.What)
			}
		} else {
			if !slices.Contains(bundle.TenantArtefacts, rule.Artefact) {
				t.Errorf("%s: carried as %q, which is not a kind of artifact a bundle holds for a tenant", rule.What, rule.Artefact)
			}
			if other, taken := carried[rule.Artefact]; taken {
				t.Errorf("%s and %s are both carried as %q", rule.What, other, rule.Artefact)
			}
			carried[rule.Artefact] = rule.What
			if !strings.HasPrefix(rule.Export, "carried") {
				t.Errorf("%s: it has a kind of artifact and an export is not said to carry it: %q", rule.What, rule.Export)
			}
			if rule.Restore == "" || rule.Import == "" {
				t.Errorf("%s: a bundle carries it, and nothing says what a restore and an import do with it", rule.What)
			}
		}
		// What a deletion leaves says so in so many words, and nothing else
		// does: a reader of the list is not left to infer it.
		if rule.Destroyed == strings.HasPrefix(rule.Delete, "NOT removed") {
			t.Errorf("%s: destroyed = %v, and the deletion says %q", rule.What, rule.Destroyed, rule.Delete)
		}
	}
	// Every kind of artifact a bundle can hold for a tenant is some thing's.
	for _, kind := range bundle.TenantArtefacts {
		if carried[kind] == "" {
			t.Errorf("a bundle can hold a tenant's %q, and nothing the tenant owns is carried as it", kind)
			continue
		}
		if TenantRuleFor(kind).Artefact != kind {
			t.Errorf("TenantRuleFor(%s) = %+v", kind, TenantRuleFor(kind))
		}
	}
	all := ""
	for _, rule := range TenantOwned {
		all += rule.What + "\n"
	}
	for _, must := range []string{"kernel realm", "model gateway", "mail DNS records", "vault subtree", "namespace", "backup bucket", "record of what was provisioned",
		"mailboxes", "membership tuples", "rights tuples", "desktop's database"} {
		if !strings.Contains(all, must) {
			t.Errorf("the list of what a tenant owns does not name its %s", must)
		}
	}
}

// The four things a backup did not hold and now does, each in both
// directions: carried, put back by a restore and by an import, and -- but
// for the rights, which nothing removes from the store yet -- destroyed
// with the tenant.
func TestTheMailboxesTheDesktopAndTheRightsAreCarriedAndPutBack(t *testing.T) {
	for kind, destroyed := range map[string]bool{
		bundle.ArtefactMailboxes: true,
		bundle.ArtefactPostgres:  true,
		bundle.ArtefactIdentity:  true,
		bundle.ArtefactRights:    false,
	} {
		rule := TenantRuleFor(kind)
		if rule.Destroyed != destroyed {
			t.Errorf("%s: destroyed with the tenant = %v", rule.What, rule.Destroyed)
		}
	}
	// An import brings no right that was granted: the rule says so, where
	// whoever reads the inventory looks.
	if rights := TenantRuleFor(bundle.ArtefactRights); !strings.Contains(rights.Import, "NOT brought") {
		t.Errorf("an import of rights: %q", rights.Import)
	}
}

// What no act removes is on the list as that, in so many words: a reader of
// the inventory, and the page written from it, is not left to infer from a
// missing row that a deleted tenant's memberships and rights are gone.
func TestWhatNoDeletionRemovesIsSaidToStay(t *testing.T) {
	for _, what := range []string{"membership tuples", "rights tuples"} {
		found := false
		for _, rule := range TenantOwned {
			if !strings.Contains(rule.What, what) {
				continue
			}
			found = true
			if rule.Destroyed || !strings.HasPrefix(rule.Delete, "NOT removed") {
				t.Errorf("%s: delete = %q", what, rule.Delete)
			}
		}
		if !found {
			t.Errorf("the tenant's %s are not on the list", what)
		}
	}
}

// An app that was uninstalled with its data kept is carried by a bundle as
// an installed one is: the same kinds, by the same artifacts. So every kind
// an artifact carries is one an uninstall keeps -- there is then something
// to carry -- and every kind of artifact a bundle can hold for an app is
// some kind's.
func TestWhatABundleCarriesOfAnAppIsWhatAnUninstallKeeps(t *testing.T) {
	claimed := map[string]Kind{}
	for _, rule := range AppKinds {
		for _, artefact := range rule.Artefacts {
			if other, taken := claimed[artefact]; taken {
				t.Errorf("%s and %s are both carried as %q", rule.Kind, other, artefact)
			}
			claimed[artefact] = rule.Kind
		}
		if len(rule.Artefacts) == 0 {
			continue
		}
		if rule.Export != Carries {
			t.Errorf("%s has artifacts and an export does not carry it", rule.Kind)
		}
		if rule.Uninstall != Keeps || rule.AppPurge != Destroys {
			t.Errorf("%s is carried as %v, and an uninstall does not keep it for a purge to destroy: a retained app's would be in no bundle", rule.Kind, rule.Artefacts)
		}
	}
	for _, artefact := range bundle.AppArtefacts {
		if claimed[artefact] == "" {
			t.Errorf("a bundle can hold an app's %q, and no kind an app owns is carried as it", artefact)
		}
	}
	for artefact := range claimed {
		if !slices.Contains(bundle.AppArtefacts, artefact) {
			t.Errorf("%s is carried as %q, which is not a kind of artifact a bundle holds for an app", claimed[artefact], artefact)
		}
	}
	// What is carried and has no artifact of its own is inside the realm's.
	for _, rule := range AppKinds {
		if rule.Export == Carries && len(rule.Artefacts) == 0 && !strings.Contains(rule.ExportNote, "inside the realm export") {
			t.Errorf("%s: carried, by no artifact, and not inside the realm's", rule.Kind)
		}
	}
}

// The model key is on record like a store: found after an uninstall, and
// taken off when it is removed.
func TestTheModelKeyIsOnRecord(t *testing.T) {
	p := Provisioned{ModelKey: "demo-wiki"}
	if p.Empty() || !p.Has(KindModelAccess) || p.Without(KindModelAccess).Has(KindModelAccess) || !p.Without(KindModelAccess).Empty() {
		t.Errorf("record entry = %+v", p)
	}
	// It is no kernel store: it adds nothing to what a destroy Job is run for.
	if p.Stores() != (Stores{}) {
		t.Errorf("stores = %+v", p.Stores())
	}
	record := NewProvisionedRecord("demo")
	if _, err := RecordProvisioned(record, "wiki", Provisioned{Bucket: "demo-wiki"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RecordProvisioned(record, "wiki", p); err != nil {
		t.Fatal(err)
	}
	got, _ := ReadProvisioned(record)
	if got["wiki"].ModelKey != "demo-wiki" || got["wiki"].Bucket != "demo-wiki" {
		t.Errorf("recorded = %+v", got["wiki"])
	}

	// It is the record of a declared requirement: the inventory names the key
	// for a profile that declares the model gateway, under the alias the
	// gateway knows it by, and for no other profile.
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	declaring := allStoresProfile()
	declaring.Spec.Requires.Services.LLM = &gentianov1alpha1.LLMRequirement{}
	inv := InventoryOf(tenant, "wiki", declaring)
	if inv.ModelKey != modelgateway.KeyAlias("demo", "wiki") || !ProvisionedOf(inv).Has(KindModelAccess) {
		t.Errorf("a declaring profile: inventory names %q, record has it = %v", inv.ModelKey, ProvisionedOf(inv).Has(KindModelAccess))
	}
	if plain := InventoryOf(tenant, "wiki", allStoresProfile()); plain.ModelKey != "" || ProvisionedOf(plain).Has(KindModelAccess) {
		t.Errorf("a profile that declares no gateway is given a model key: %q", plain.ModelKey)
	}
	if DeclaresModelAccess(nil) || DeclaresModelAccess(allStoresProfile()) || !DeclaresModelAccess(declaring) {
		t.Error("DeclaresModelAccess does not follow requires.services.llm")
	}
	// And the table says what every act does with it: kept at an uninstall,
	// destroyed by a purge and by the tenant's deletion, carried by no export.
	rule := RuleFor(KindModelAccess)
	if rule.Uninstall != Keeps || rule.AppPurge != Destroys || rule.TenantDelete != Destroys || rule.Export != Omits {
		t.Errorf("rule = %+v", rule)
	}
}
