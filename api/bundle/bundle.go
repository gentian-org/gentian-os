/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

// Package bundle is the format of a tenant bundle's index: the manifest that
// says what a bundle holds, and the unencrypted header that says how to open
// it. It is the part of an export that another implementation has to read and
// write the same way, which is why it lives with the API and not with the
// code that happens to produce it.
package bundle

import (
	"encoding/json"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// SchemaVersion is bumped whenever the manifest's shape changes in a
// way a reader must notice. A restore refuses a version it does not know
// rather than guessing at fields that moved.
//
// Version 1 named each app and the kinds of store captured for it, and
// nothing else: not the database, bucket or claim an artifact was taken
// from, nor where in the bundle it is. A restore could therefore only derive
// both from the tenant it was restoring into, and went by what that tenant
// had installed rather than by what the bundle held.
//
// Version 2 says, per app, every artefact: its kind, the name of what it was
// captured from, and its path in the bundle; and the build of the app that
// wrote the data -- its profile, chart version, pinned digest, Helm releases
// and database engine. It adds fields and renames none, so a version 1
// manifest still reads: its apps name no artifact, which is how a reader
// tells (Manifest.NamesArtefacts), and a restore of one falls back to
// deriving the names and says so in its result.
//
// Version 3 adds what a version 2 bundle did not hold, and renames nothing:
// an app that was uninstalled with its data kept (ManifestApp.Retained, and
// per volume the claim it was captured from, ManifestStore.Claim, so that the
// claim can be made again where it is not); the mailboxes of the tenant's
// mail domain (Manifest.Mailboxes); and the entries of the rights store that
// follow from nothing else (Manifest.Rights). A version 2 manifest has none
// of them and reads as before: a restore of one puts back what it holds.
//
// The version is bumped, although only fields were added, because a reader
// of version 2 would take a retained app for an installed one and would say
// nothing of the mailboxes and the rights it left out.
//
// Version 4 adds one kind of artifact to an app's, and renames nothing: the
// app's own secrets (ArtefactSecrets), the values the platform generated for
// it and its data is encrypted or signed with. A version 3 bundle holds none
// and reads as before: a restore of one changes no stored secret, so what an
// app encrypted is readable only where its secrets are the ones it was
// written with. The version is bumped because a reader of version 3 does not
// know the kind and would leave the app that has one out.
//
// Version 5 adds one kind of artifact to an app's, and renames nothing: the
// app's authorization store (ArtefactAuthorization), its model and every
// tuple, written by the operator itself as the secrets are. A version 4
// bundle holds none and reads as before. The version is bumped because a
// reader of version 4 does not know the kind and would leave the store out.
//
// A reader refuses a version newer than its own.
const SchemaVersion = 5

// OldestReadableSchemaVersion is the oldest manifest a restore still reads.
const OldestReadableSchemaVersion = 1

// TenantComponent is the name the tenant-wide captures -- the realm and the
// desktop's database -- are filed under in a manifest's app list. It is not
// an app: a version 1 manifest lists it among them, and a reader leaves it
// out.
const TenantComponent = "gentian-tenant"

// The kinds of artifact a bundle holds.
const (
	// ArtefactPostgres is a custom-format pg_dump of one database.
	ArtefactPostgres = "postgres"
	// ArtefactPostgresOwned is an archive of the databases the app's role
	// owns besides the provisioned one: the ones an app allowed to create
	// its own has made. Inside it, INDEX names them one per line and
	// <line number, from 0>.pgc is each one's custom-format dump.
	ArtefactPostgresOwned = "postgresOwned"
	// ArtefactMariaDB is a gzipped mariadb-dump of one database.
	ArtefactMariaDB = "mariadb"
	// ArtefactMariaDBOwned is an archive of the databases that are the
	// app's besides the provisioned one: the ones named with the
	// provisioned database's name and an underscore as a prefix, which an
	// app allowed to create its own has made. Inside it, INDEX names them
	// one per line and <line number, from 0>.sql.gz is each one's gzipped
	// mariadb-dump.
	//
	// The kind was added within version 2. A reader of version 2 that does
	// not know it refuses the app that has one and says so; it does not
	// restore the app without it.
	ArtefactMariaDBOwned = "mariadbOwned"
	// ArtefactS3 is a tar.gz of one bucket's objects, keys preserved.
	ArtefactS3 = "s3"
	// ArtefactVolume is a tar.gz of one volume claim's contents.
	ArtefactVolume = "volume"
	// ArtefactIdentity is the realm export.
	ArtefactIdentity = "identity"
	// ArtefactMailboxes is an archive of the mailboxes of one mail domain.
	// Inside it, INDEX names the mailboxes one per line, by the part of the
	// address before the @, and <line number, from 0>/ is each one's mail as
	// a Maildir++ tree, written by the mail server's own synchronization
	// (doveadm backup): every folder, every message, with its flags and its
	// identifiers. Since version 3.
	ArtefactMailboxes = "mailboxes"
	// ArtefactSecrets is an app's own secrets: the values the platform
	// generated for it because its profile asked for them
	// (spec.secrets.generated, an extension's appSecrets, and the keys
	// under spec.secrets.derived). One JSON
	// document per app (AppSecrets), encrypted like every artifact and by
	// the operator itself, so that the values are in no Job. It holds names
	// and values and no path: a restore writes a value only under a name
	// the app's profile declares where it is restored, at that app's own
	// place in the tenant restored into. Since version 4.
	ArtefactSecrets = "secrets"
	// ArtefactRights is no file: the entries are in the manifest itself
	// (Manifest.Rights). The name is what the inventory and a restore's
	// result call them by. Since version 3.
	ArtefactRights = "rights"
	// ArtefactAuthorization is an app's authorization store
	// (requires.services.authorization): its model and every tuple, one
	// JSON document per app (AppAuthorization), encrypted by the operator
	// itself. A restore puts it back into a fresh store of the app in the
	// tenant restored into. Since version 5.
	ArtefactAuthorization = "authorization"
)

// AppArtefacts are the kinds of artifact an app's data is carried as, for
// an installed app and for one that was uninstalled with its data kept
// alike.
var AppArtefacts = []string{ArtefactPostgres, ArtefactPostgresOwned, ArtefactMariaDB, ArtefactMariaDBOwned, ArtefactS3, ArtefactVolume, ArtefactSecrets, ArtefactAuthorization}

// AppAuthorization is the content of an app's authorization artefact: the
// model its store was decided against and every tuple in it -- the app's
// own, its starting tuples and the realm's memberships it mirrored alike.
type AppAuthorization struct {
	// App is the app the store is of.
	App string `json:"app"`
	// Model is the model as OpenFGA's API takes it.
	Model json.RawMessage `json:"model"`
	// Tuples are every tuple of the store.
	Tuples []RightsTuple `json:"tuples"`
}

// AppSecrets is the content of an app's secrets artifact.
//
// Names and values, and nothing that says where a value is kept: the place
// is the restoring platform's to decide, from the tenant restored into and
// the app's profile there.
type AppSecrets struct {
	// App is the app the secrets are of.
	App string `json:"app"`
	// Secrets are the app's own, by the name its profile declares each
	// under.
	Secrets map[string]string `json:"secrets,omitempty"`
	// Extensions are the secrets of the app's extensions, by the
	// extension's name and then by the name the extension declares each
	// under.
	Extensions map[string]map[string]string `json:"extensions,omitempty"`
	// Derived are the keys the app's profile declares under
	// spec.secrets.derived, by key: values the platform made for the app
	// and keeps in the vault like the generated ones, apart from them. A
	// document written before these traveled has none, and reads as
	// before.
	Derived map[string]string `json:"derived,omitempty"`
}

// Empty reports whether the document holds no value.
func (a *AppSecrets) Empty() bool {
	if a == nil {
		return true
	}
	if len(a.Secrets) > 0 || len(a.Derived) > 0 {
		return false
	}
	for _, ext := range a.Extensions {
		if len(ext) > 0 {
			return false
		}
	}
	return true
}

// TenantArtefacts are the kinds of artifact that are a tenant's own and no
// app's. A restore puts the rights back last, after the realm whose groups
// they name. A kind added here has to be captured, planned,
// restored and destroyed, or the tests of the inventory fail.
//
// The desktop's database is on the list as the PostgreSQL dump it is.
var TenantArtefacts = []string{ArtefactIdentity, ArtefactPostgres, ArtefactMailboxes, ArtefactRights}

// Manifest is the index of a bundle, and the only part of it a restore reads
// before deciding whether it can proceed.
//
// It exists because a bundle outlives the cluster that produced it. Two years
// on, the question "what was running when this was taken, and can this platform
// still read it" has to be answerable from the bundle alone — not from a wiki,
// and not by unpacking a hundred gigabytes of dumps to find out.
type Manifest struct {
	SchemaVersion int `json:"schemaVersion"`

	// Tenant and TenantSpec snapshot the claim. A restore into a fresh cluster
	// re-applies the spec and lets the platform re-compose the tenant, so the
	// bundle never needs to carry provisioned infrastructure.
	Tenant     string                       `json:"tenant"`
	TenantSpec *gentianov1alpha1.TenantSpec `json:"tenantSpec,omitempty"`

	// Export names the TenantExport that produced this bundle.
	Export string `json:"export"`

	// CreatedAt is when the export started, RFC3339.
	CreatedAt string `json:"createdAt"`

	// OperatorVersion is the version line of the platform that wrote the
	// bundle: its major and minor version, "0.5". A restore reads a bundle
	// of its own line as the one it is written for, an older line's as well
	// as it can and says so, and refuses a newer line's. Optional within
	// version 4: a bundle written before it was recorded has none, and is
	// read as one of an older line.
	OperatorVersion string `json:"operatorVersion,omitempty"`

	// Domain is the tenant's domain when the bundle was taken: the custom
	// domain a TenantDomain bound it to, or the one it had on the cluster.
	// Cluster is the id of the cluster the bundle was taken on, as its
	// deployments repository knows it. Both optional within version 4, and
	// neither secret: a restore compares them with where it restores to and
	// says what differs.
	Domain  string `json:"domain,omitempty"`
	Cluster string `json:"cluster,omitempty"`

	// CustomDomain is the custom domain a TenantDomain bound the tenant to
	// when the bundle was taken, "" without one. The binding is not part of
	// the tenant's settings. An import declares it again with the tenant,
	// unless asked not to; a restore does not, and says that it has to be
	// declared again. Optional within version 4.
	CustomDomain string `json:"customDomain,omitempty"`

	// KernelDomain is the cluster's own domain where the bundle was taken:
	// the one its sign-in issuer is under (id.<kernel domain>), which an
	// app's data may name apart from the tenant's domain. Optional within
	// version 4, and not secret.
	KernelDomain string `json:"kernelDomain,omitempty"`

	// ClusterUID is the random id the cluster the bundle was taken on was
	// given once, when it was installed (spec.clusterUID of its Cluster
	// claim, kept in its deployments repository). Cluster above is a name
	// somebody chose and many clusters share; this one is not. A restore
	// brings back the rights granted in the tenant only from a bundle
	// signed by the cluster it is restored on (SignatureFile) and taken on
	// a cluster of this id. Optional within version 4.
	ClusterUID string `json:"clusterUid,omitempty"`

	// Apps records what was captured per app, including the pause window. The
	// windows are published rather than smoothed over: an export is consistent
	// within an app and not across them, and the timestamps are what make that
	// visible instead of merely documented.
	Apps []ManifestApp `json:"apps"`

	// Identity records the realm capture, when one was taken.
	Identity *ManifestIdentity `json:"identity,omitempty"`

	// Shell records the portal shell database, which belongs to the tenant
	// rather than to any app.
	Shell *ManifestStore `json:"shell,omitempty"`

	// Mailboxes records the capture of the tenant's mailboxes, when the
	// cluster keeps them and one was taken. Name is the mail domain they
	// were captured from. Since version 3.
	Mailboxes *ManifestStore `json:"mailboxes,omitempty"`

	// ArchivedMailboxes names the archived mailboxes the mailboxes' archive
	// holds beside the live ones: the mailboxes of people who were removed
	// from the tenant with their mail kept. The mail itself is in the
	// archive (under archived/); this is who each was, for the record a
	// restore writes so that the archive is listed, and can be deleted,
	// where it is put back. Optional within version 3: a bundle taken
	// before mailboxes were archived has none.
	ArchivedMailboxes []ArchivedMailbox `json:"archivedMailboxes,omitempty"`

	// AlertSubscriptions is who was mailed which of the tenant's alerts when
	// the bundle was taken, and ClusterAlertSubscriptions the same for the
	// cluster's alerts, which the platform tenant's bundle carries. A
	// restore puts a list back only where there is none, and nobody on it
	// is mailed before the registrar has asked again whether they may be.
	// Optional within version 4.
	AlertSubscriptions        []gentianov1alpha1.AlertSubscriber `json:"alertSubscriptions,omitempty"`
	ClusterAlertSubscriptions []gentianov1alpha1.AlertSubscriber `json:"clusterAlertSubscriptions,omitempty"`

	// Rights records the entries of the rights store that are the tenant's
	// and follow from nothing else. Present, though it may list nothing,
	// whenever the store was read. Since version 3.
	Rights *ManifestRights `json:"rights,omitempty"`

	// NotIncluded names what the tenant had when the bundle was taken that
	// the bundle does not hold, beyond what no bundle ever holds: an app the
	// export was not asked for, and anything else an export found and could
	// not carry. One sentence each, for a
	// person. Empty when the export found nothing of the kind. A reader
	// repeats them; nothing is decided by them.
	NotIncluded []string `json:"notIncluded,omitempty"`
}

// ArchivedMailbox is one archived mailbox a bundle holds.
type ArchivedMailbox struct {
	// Archive is the archived mailbox's name in its domain's archive, and
	// in the archived/INDEX of the mailboxes' archive.
	Archive string `json:"archive"`
	// Address is the address the removed person received at.
	Address string `json:"address"`
	// ArchivedAt is when it was archived, RFC3339; By who removed the
	// person and chose to archive, as they were shown.
	ArchivedAt string `json:"archivedAt,omitempty"`
	By         string `json:"by,omitempty"`
	SizeBytes  int64  `json:"sizeBytes,omitempty"`
	Messages   int64  `json:"messages,omitempty"`
}

// ManifestApp is one app's entry in the bundle index.
type ManifestApp struct {
	Name         string `json:"name"`
	Profile      string `json:"profile,omitempty"`
	ChartVersion string `json:"chartVersion,omitempty"`

	// Digest is the pinned digest of the build that was installed, when the
	// tenant pinned one. Since version 2.
	Digest string `json:"digest,omitempty"`
	// DatabaseEngine is the engine of the app's database, "" without one.
	// Since version 2.
	DatabaseEngine string `json:"databaseEngine,omitempty"`
	// Releases are the Helm releases the app was installed as. Since
	// version 2.
	Releases []string `json:"releases,omitempty"`

	// Retained says the app was not installed when the bundle was taken: it
	// had been uninstalled and its data kept. The artifacts are the same as
	// an installed app's. No build is recorded, because none was running;
	// a restore puts the data back as retained and installs nothing. Since
	// version 3.
	Retained bool `json:"retained,omitempty"`

	// Stores lists what was captured. In version 1 each entry is a kind and
	// the app's name; since version 2 it is one entry per artifact, with the
	// name of what was captured and the artifact's path.
	Stores []ManifestStore `json:"stores,omitempty"`

	// QuiesceStart and QuiesceEnd bound the window this app's writes were
	// paused, RFC3339. A restore reads them as the instant the app's data is
	// consistent as of.
	QuiesceStart string `json:"quiesceStart,omitempty"`
	QuiesceEnd   string `json:"quiesceEnd,omitempty"`

	// QuiesceMode records how writes were actually paused, which is not always
	// what the profile asked for — see the controller's fallback.
	QuiesceMode string `json:"quiesceMode,omitempty"`

	// BoundSecretKeys is reserved and never written. Of what the vault
	// holds, a bundle carries the app's own secrets and nothing else, as an
	// artifact among the app's stores (ArtefactSecrets): no value is in the
	// manifest.
	BoundSecretKeys []string `json:"boundSecretKeys,omitempty"`
}

// NamesArtefacts reports whether the manifest says where each artifact is
// and what it was captured from. A version 1 manifest does not.
func (m *Manifest) NamesArtefacts() bool {
	return m != nil && m.SchemaVersion >= 2
}

// ManifestStore is one captured artifact.
type ManifestStore struct {
	// Kind is one of the Artifact kinds: postgres, postgresOwned, mariadb,
	// mariadbOwned, s3, volume, secrets, identity or mailboxes.
	Kind string `json:"kind"`
	// Name is the database, bucket or claim captured; for secrets, the app;
	// for postgresOwned,
	// the role whose databases the archive holds; for mariadbOwned, the
	// provisioned database whose name the archive's databases begin with.
	Name string `json:"name"`
	// Path is the artifact's location within the bundle prefix, without the
	// suffix encryption adds.
	Path string `json:"path"`
	// Release is the Helm release a volume claim recorded when it was
	// captured. Volumes only, and only when the claim recorded one. Since
	// version 2.
	Release string `json:"release,omitempty"`
	// Claim is the volume claim an artifact was captured from, as far as
	// making it again needs: volumes of a retained app only. Since version
	// 3.
	Claim *ManifestClaim `json:"claim,omitempty"`
}

// ManifestClaim is a volume claim, as much of it as making it again takes.
//
// A claim an uninstall kept is found again, by the next install and by a
// purge, through the release it records. That record is in its labels and
// annotations, which is why they are here.
type ManifestClaim struct {
	// Size is the storage the claim asked for, as a quantity ("10Gi").
	Size string `json:"size"`
	// AccessModes are the claim's.
	AccessModes []string `json:"accessModes,omitempty"`
	// StorageClass is the class the claim named, "" for the default.
	StorageClass string `json:"storageClass,omitempty"`
	// Labels and Annotations are the ones that say whose the claim is.
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ManifestRights is what a bundle holds of the rights store.
//
// The store is mostly a projection: who is whose member follows from the
// realm, which apps a tenant has and which groups hold its roles follow from
// the tenant's entry in git, and all of that is made again wherever the
// tenant is. What is here is the rest: entries on the tenant and on its apps
// that the projection would not write (Granted), and entries the projection
// writes once and that were since taken away (Withdrawn) -- a tenant that
// no longer lets its cluster administer it.
type ManifestRights struct {
	// Cluster is the name of the cluster the entries were read on. An entry
	// that names the cluster names this one.
	Cluster string `json:"cluster,omitempty"`
	// Granted are entries the store held that follow from nothing else.
	Granted []RightsTuple `json:"granted,omitempty"`
	// Withdrawn are entries the tenant starts with that the store no
	// longer held.
	Withdrawn []RightsTuple `json:"withdrawn,omitempty"`
}

// RightsTuple is one entry of the rights store: who holds which relation
// to what.
type RightsTuple struct {
	User     string `json:"user"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
}

// SignatureFile is the manifest's signature, beside it in the bundle: a
// ManifestSignature as JSON, in the clear like bundle-info.json. A bundle
// without one is unsigned, and a reader that does not know the file reads
// the bundle as before.
const SignatureFile = "manifest.json.sig"

// SignatureContext is put before the manifest's bytes in what is signed, so
// that a signature over a manifest is never also one over anything else the
// key might sign.
const SignatureContext = "gentian-os bundle manifest v1\n"

// SignatureAlgorithm is the one algorithm a manifest is signed with.
const SignatureAlgorithm = "ed25519"

// ManifestSignature is the cluster's signature over a bundle's manifest.
//
// What is signed is SignatureContext followed by the manifest exactly as
// manifest.json holds it once decrypted, without a final newline. The
// manifest names the tenant, the cluster's id (Manifest.ClusterUID) and the
// rights, so all three are covered.
type ManifestSignature struct {
	// Algorithm is SignatureAlgorithm.
	Algorithm string `json:"algorithm"`
	// PublicKey is the public half of the key that signed, base64. It says
	// which key to check with; it proves nothing by itself: a restore
	// checks with its own cluster's key and with no key a bundle names.
	PublicKey string `json:"publicKey"`
	// Signature is the signature, base64.
	Signature string `json:"signature"`
}

// ManifestIdentity records the realm capture.
type ManifestIdentity struct {
	Realm string `json:"realm"`
	Path  string `json:"path"`
	// PasswordsIncluded is always false today, and is recorded rather than
	// assumed: a restore has to tell members their password will not come back,
	// and it should read that from the bundle rather than from a constant that
	// might change.
	PasswordsIncluded bool `json:"passwordsIncluded"`
}

// Info is the one file in a bundle that is not encrypted.
//
// It says what the bundle is and how to open it, and nothing about what is
// inside. Without it a recipient facing a directory of .age files has to guess
// which identity applies; with it, the manifest — which carries the tenant's
// spec and app inventory — can stay encrypted like everything else.
type Info struct {
	SchemaVersion int      `json:"schemaVersion"`
	Tenant        string   `json:"tenant"`
	Export        string   `json:"export"`
	CreatedAt     string   `json:"createdAt"`
	Encryption    string   `json:"encryption"`
	Recipients    []string `json:"recipients,omitempty"`
	// HowToDecrypt is a literal command, because the person reading this is
	// having a bad day and should not have to look anything up.
	HowToDecrypt string `json:"howToDecrypt"`
}
