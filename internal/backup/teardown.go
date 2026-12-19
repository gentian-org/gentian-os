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
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gentian-org/gentian-os/api/bundle"
	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/meta"
	"github.com/gentian-org/gentian-os/internal/modelgateway"
)

// One inventory, one order.
//
// Five acts work on what an app of a tenant owns: provisioning makes it,
// export and backup copy it, uninstalling leaves it, a purge of the app
// destroys it, and deleting the tenant destroys it for every app at once.
// They must agree on what "it" is. This file is where that is written down:
// the kinds of thing an app owns, in the order provisioning makes them, and
// for each kind what every act does with it. Teardown is that order
// reversed, and nothing else defines one.
//
// The names of the things themselves are the functions in inventory.go, and
// the destruction of each store is a Job built below. The purge of one app
// and the deletion of a tenant run the same Jobs with the same scripts: the
// first waits for each in one request, the second creates them and comes
// back until they are done.

// Kind is one kind of thing an app owns.
type Kind string

const (
	// KindCredentials is what the vault holds for the app: the credentials
	// provisioning seeds for each store below, and the secrets generated for
	// the app and for its extensions.
	KindCredentials Kind = "credentials"
	// KindAccessGroup is what the rights store holds on the app: who was
	// given a role on it. The name is the one the answers carry.
	KindAccessGroup Kind = "accessGroup"
	// KindDatabase is the app's relational database and its login role.
	KindDatabase Kind = "database"
	// KindObjectStorage is the app's bucket, with the identity
	// made for it.
	KindObjectStorage Kind = "objectStorage"
	// KindCache is the app's user in the shared cache.
	KindCache Kind = "cache"
	// KindSignInScope is the client scope the app's sign-in pack describes,
	// with its protocol mappers, in the tenant's realm. It is the realm's
	// and not the client's, so it does not go when the client does.
	KindSignInScope Kind = "signInScope"
	// KindModelAccess is the key an app that declared the model gateway
	// calls models with there, on a cluster that serves models.
	KindModelAccess Kind = "modelAccess"
	// KindAuthorization is the app's authorization store at the arbiter
	// (requires.services.authorization).
	KindAuthorization Kind = "authorization"
	// KindSignInClient is the app's OIDC or SAML client in the tenant's
	// realm, with what is part of it: its client role and its default-scope
	// assignments.
	KindSignInClient Kind = "signInClient"
	// KindWorkloads is the app's Helm release: everything its chart renders
	// except the volume claims.
	KindWorkloads Kind = "workloads"
	// KindFiles is the volume claims the app's chart creates.
	KindFiles Kind = "files"
	// KindRecords is what provisioning left in the cluster about the app:
	// its Jobs, their pods and the Secrets labeled with it.
	KindRecords Kind = "provisioningRecords"
)

// What an act does with a kind.
type Disposition string

const (
	// Creates: the act makes it.
	Creates Disposition = "creates"
	// Keeps: the act leaves it in place.
	Keeps Disposition = "keeps"
	// Removes: the act takes it away; nothing a person stored goes with it.
	Removes Disposition = "removes"
	// Destroys: the act deletes it, and what it held.
	Destroys Disposition = "destroys"
	// Carries: the act copies it into a bundle.
	Carries Disposition = "carries"
	// Omits: the act deliberately does not copy it. The rule says why.
	Omits Disposition = "omits"
	// Gone: there is nothing left of it by the time the act runs.
	Gone Disposition = "gone"
)

// KindRule says what each act does with one kind.
type KindRule struct {
	Kind Kind
	// Provision is always Creates; MadeBy says where.
	MadeBy string
	// Export is what an export and a backup do: they are one mechanism, and
	// a restore or an import puts back exactly what was carried.
	Export Disposition
	// ExportNote says how it is carried, or why it is not.
	ExportNote string
	// Artefacts are the kinds of bundle artefact the kind is carried as
	// (bundle.Artefact...). Empty for a kind no artifact of its own carries:
	// one an export omits, and one carried inside the realm's.
	Artefacts []string
	// Uninstall is what removing the app from the tenant does.
	Uninstall Disposition
	// AppPurge is what purging the uninstalled app does.
	AppPurge Disposition
	// TenantDelete is what deleting the tenant with deletionPolicy: Delete
	// does. With Retain it keeps every kind and removes only the workloads.
	TenantDelete Disposition
	// TenantDeleteNote says by what, where it is not the app's own step.
	TenantDeleteNote string
	// FoundBy says how the kind is found for an app that is no longer
	// installed: by the read of what uninstalled apps hold, by a purge and by
	// the deletion of the tenant. Uninstalling keeps the kind, the app has
	// left the tenant's manifest, and something durable has to say the kind
	// is still there -- a Job that expires does not. Empty for a kind
	// uninstalling removes.
	FoundBy string
}

// AppKinds is every kind of thing an app owns, in the order provisioning
// makes them: the credentials first, because each store is created with the
// password the vault already holds; then the group and the stores; then the
// client, the release and, with the release, the files. The records come
// first because the first of them is written before anything else exists,
// and so go last in a teardown -- whose own Jobs are records too.
//
// A kind added here without saying what export and each teardown do with it
// fails the package's tests, which is the point of having one table.
var AppKinds = []KindRule{
	{
		Kind: KindRecords, MadeBy: "every provisioning Job, and the operator's labeled Secrets, from the first step on",
		Export: Omits, ExportNote: "not data; re-made by provisioning",
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		FoundBy: "the tenant's and the app's labels on each object",
	},
	{
		Kind: KindCredentials, MadeBy: "the tenant reconciler's seeders, generated secrets included",
		Export: Carries, ExportNote: "of the credentials, the app's own secrets only -- the ones its profile has the platform generate, which its data is written with -- encrypted by the operator itself, and set again by a restore at the app's own place in the tenant restored into; every other credential is not carried: the tenant restored into has its own, seeded when it was provisioned, and a restore changes none; what a person entered has to be entered again",
		Artefacts: []string{bundle.ArtefactSecrets},
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "with the tenant's whole vault subtree",
		FoundBy:          "the names below the tenant's apps path in the vault",
	},
	{
		Kind: KindAccessGroup, MadeBy: "the tenant's identity Job, from Tenant.spec.apps",
		Export: Carries, ExportNote: "inside the realm export",
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "with the realm",
		FoundBy:          "the group's name in the tenant's realm",
	},
	{
		Kind: KindSignInScope, MadeBy: "the tenant's identity Job, from the OIDC pack the app's profile names",
		// The purge of the scope also deletes the app's client, if one is
		// left: the identity Job makes it before the App claim exists, so an
		// install that never reached the claim leaves a client its uninstall
		// does not remove (KindSignInClient is the claim's).
		Export: Omits, ExportNote: "configuration with nothing of a person's in it; the identity Job makes it again when the app is installed",
		// Kept at an uninstall although it means nothing without the client:
		// taking it away there would need the uninstall to talk to the identity
		// provider and to fail when it cannot, and an uninstall is a commit
		// the cluster follows, with nobody waiting on an answer. A purge is
		// asked for, answers, and already talks to the provider for the group.
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "with the realm",
		FoundBy:          "the pack the app's profile names, which names the scope; the profile's client ID names the client",
	},
	{
		Kind: KindDatabase, MadeBy: "the tenant reconciler: a role Job and a CloudNativePG Database, or a MariaDB setup Job",
		Export: Carries, ExportNote: "a dump of the provisioned database, and of every other database that is the app's, which is what a purge drops: on PostgreSQL the ones the app's role owns, on MariaDB the ones named with the provisioned name as a prefix",
		Artefacts: []string{bundle.ArtefactPostgres, bundle.ArtefactPostgresOwned, bundle.ArtefactMariaDB, bundle.ArtefactMariaDBOwned},
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		FoundBy: "the tenant's record of what was provisioned; for PostgreSQL also the CloudNativePG Database object",
	},
	{
		Kind: KindObjectStorage, MadeBy: "the tenant reconciler's bucket Job",
		Export: Carries, ExportNote: "the bucket's objects; a restore makes the bucket and its identity with the code install uses, then writes the objects",
		Artefacts: []string{bundle.ArtefactS3},
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		FoundBy: "the tenant's record of what was provisioned",
	},
	{
		Kind: KindCache, MadeBy: "the tenant reconciler's ACL Job",
		Export: Omits, ExportNote: "a restored cache is at best useless and at worst stale",
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		FoundBy: "the tenant's record of what was provisioned",
	},
	{
		Kind: KindModelAccess, MadeBy: "the tenant reconciler, at the model gateway, for an app -- or a component the platform places on the tenant -- whose profile declares it (requires.services.llm), on a cluster that serves models",
		Export: Omits, ExportNote: "a credential; the tenant restored into has its own, registered when the app is installed there",
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "and the tenant's team at the gateway",
		FoundBy:          "the tenant's record of what was provisioned",
	},
	{
		Kind: KindAuthorization, MadeBy: "the arbiter, on the component's first call, for an app whose profile declares requires.services.authorization",
		Export: Carries, ExportNote: "its model and every tuple, read through the arbiter's platform path and encrypted by the operator itself; a restore puts them into a fresh store of the app in the tenant restored into",
		Artefacts: []string{bundle.ArtefactAuthorization},
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "with every store of the tenant, by the arbiter",
		FoundBy:          "the arbiter's record of the stores it made",
	},
	{
		Kind: KindSignInClient, MadeBy: "the component reconciler, or the tenant's identity Job",
		Export: Carries, ExportNote: "inside the realm export",
		// The client role, the client's default-scope assignments and the
		// group's mapping to the role are rendered with an Orphan policy, so
		// Crossplane deletes none of them itself. Each is part of the client
		// in the identity provider and goes when the client is deleted, which
		// the component reconciler does (deletionPolicy: Delete on the
		// Client).
		Uninstall: Removes, AppPurge: Gone, TenantDelete: Destroys,
		TenantDeleteNote: "with the realm",
	},
	{
		Kind: KindWorkloads, MadeBy: "the Helm release the component reconciler writes",
		Export: Omits, ExportNote: "re-made from the app's profile; the manifest records the chart version, the digest and the releases, and a restore checks the installed build against them",
		Uninstall: Removes, AppPurge: Gone, TenantDelete: Removes,
	},
	{
		Kind: KindFiles, MadeBy: "the app's chart, as volume claims of its release",
		Export: Carries, ExportNote: "an archive of each volume claim that is the app's, by the rule a purge deletes by (AppVolumes)",
		Artefacts: []string{bundle.ArtefactVolume},
		Uninstall: Keeps, AppPurge: Destroys, TenantDelete: Destroys,
		TenantDeleteNote: "with the tenant's namespace",
		FoundBy:          "the volume claims in the tenant's namespace, by the release each records (AppVolumes)",
	},
}

// TenantRule is one thing a tenant has that is no app's, and what each act
// does with it.
type TenantRule struct {
	// What is the thing, as a person would name it.
	What string
	// MadeBy says what makes it.
	MadeBy string
	// Artefact is the kind of bundle artefact the thing is carried as
	// (bundle.TenantArtefacts), "" when no bundle holds it.
	Artefact string
	// Export says what an export does with it: how it is carried, or why it
	// is not.
	Export string
	// Restore says what a restore into the tenant the bundle was taken of
	// does with it, and Import what an import into a new tenant does: the
	// same as a restore unless it says otherwise. Both are required of what
	// a bundle carries.
	Restore string
	Import  string
	// Retain and Delete say what deleting the tenant does with it under each
	// deletion policy, and by what.
	Retain string
	Delete string
	// Destroyed says whether deleting the tenant with deletionPolicy: Delete
	// takes it away. False for what no act removes, which Delete then says
	// in so many words ("NOT removed").
	Destroyed bool
}

// TenantOwned is what a tenant has besides what its apps own.
//
// The list exists because several of these lie outside everything a deletion
// sweeps by default -- outside the tenant's namespace, its realm and its
// vault subtree, and without the tenant's label -- which is how each of them
// came to be left behind; and outside what an export finds by going through
// the tenant's apps, which is how each came to be in no backup. Written
// down, each has to say what a backup, a restore, an import and a deletion
// do with it, and the package's tests hold the code to what it says.
var TenantOwned = []TenantRule{
	{
		What: "the record of what was provisioned", MadeBy: "the tenant reconciler",
		Export: "not carried: the tenant restored into has its own",
		Retain: "kept, because the stores are",
		Delete: "deleted, last", Destroyed: true,
	},
	{
		What: "the tenant's vault subtree", MadeBy: "the tenant reconciler's seeder, and people",
		Export: "not carried as a whole: of it a bundle holds each app's own secrets, as an artifact of the app, and no other stored credential",
		Retain: "kept",
		Delete: "deleted; an operator with no vault that was not told to run without one fails here", Destroyed: true,
	},
	{
		What: "the tenant's namespace, with every workload and volume in it", MadeBy: "the tenant's Composition",
		Export: "volumes: per app; workloads: not carried",
		Retain: "kept; its Components and the operator's quota, limits and network policy are removed",
		Delete: "deleted, and the deletion waits until it is gone", Destroyed: true,
	},
	{
		What: "the tenant's realm", MadeBy: "the tenant's identity Job and its Composition",
		Artefact: bundle.ArtefactIdentity,
		Export:   "carried: configuration, people and memberships, no passwords",
		Restore:  "clients, roles and groups here kept under their ids, groups given back their roles and attributes; the tenant's missing clients, roles and groups added, a client with a new secret and at this domain; the platform's never made from the bundle; missing people added, enabled and without a password",
		Import:   "the same, into the realm made for the new tenant",
		Retain:   "disabled",
		Delete:   "deleted; never when it is the kernel realm, which a tenant only adopts", Destroyed: true,
	},
	{
		What: "the client the tenant's realm signed in to the kernel realm as (broker-<realm>), and the mapper on it", MadeBy: "nothing any more; the tenant's identity Job and its Composition, on a cluster from before",
		Export: "not carried",
		Retain: "kept",
		Delete: "removed from the kernel realm, by the Job that deletes the realm", Destroyed: true,
	},
	{
		What: "the desktop's database: what people set up on the tenant's desktop, and its notices", MadeBy: "the component reconciler, on the tenants' PostgreSQL; for the tenant that adopts the kernel realm it is the one the kernel declares on its own PostgreSQL",
		Artefact: bundle.ArtefactPostgres,
		Export:   "carried: a dump of the database, taken beside the server it is on, with the credential that is there -- the administrator's on the tenants' PostgreSQL, the database's owner's on the kernel's",
		Restore:  "replaced by the dump",
		Import:   "replaced by the dump, in the database made for the new tenant's desktop",
		Retain:   "kept",
		Delete:   "destroyed: on the tenants' PostgreSQL the database and its role are dropped, with the apps' databases; on the kernel's the database is the kernel's to keep and is emptied", Destroyed: true,
	},
	{
		What: "the tenant's team at the model gateway", MadeBy: "the tenant reconciler",
		Export: "not carried",
		Retain: "kept",
		Delete: "removed, after the keys of its apps", Destroyed: true,
	},
	{
		What: "the entries in the rights store that follow from the tenant's entry in git: its attachment to the cluster, its positions, its apps and the roles on them", MadeBy: "the operator's projection, from the Tenant",
		Export: "not carried: they are derived again from the tenant wherever it is",
		Retain: "the apps' removed; the tenant's own kept",
		Delete: "NOT removed: the apps' go, the entries on the tenant itself stay",
	},
	{
		What: "the entries in the rights store on the tenant and its apps that follow from nothing else: a right granted there beyond the defaults, and a default since withdrawn (rights tuples)", MadeBy: "a person, through the store",
		Artefact: bundle.ArtefactRights,
		Export:   "carried, in the manifest: exactly the entries the projection would not write, and the defaults the store no longer holds",
		Restore:  "put back after the projection has run and the realm is back: what was granted is granted, what was withdrawn is withdrawn",
		Import:   "what was withdrawn is withdrawn, under this cluster's name; what was granted is NOT brought, and the result names each entry",
		Retain:   "kept",
		Delete:   "NOT removed: they stay on the tenant's name in the store",
	},
	{
		What: "the entries in the rights store that say who is the tenant's member (membership tuples)", MadeBy: "the membership service, from the identity provider's events",
		Export: "not carried: they are derived again from the realm's people",
		Retain: "kept",
		Delete: "NOT removed: the tenant's app grants go, the entries naming people as its members stay",
	},
	{
		What: "the tenant's edge: gateway, routes, wildcard certificate, edge routes and edge DNS records", MadeBy: "the tenant reconciler",
		Export: "not carried",
		Retain: "removed",
		Delete: "removed; a route that cannot be removed fails the deletion", Destroyed: true,
	},
	{
		What: "the tenant's mail routing, its submission and IMAP credentials, and its mail DNS records (DNSEndpoint mail-<tenant>)", MadeBy: "the tenant reconciler, in the mail namespaces",
		Export: "not carried",
		Retain: "removed: a retired tenant must stop receiving and sending",
		Delete: "removed; and its DKIM key and SMTP credentials", Destroyed: true,
	},
	{
		What: "the tenant's mailboxes: the mail its people received and filed, on the mail server's own volume; and the archived mailboxes of people who were removed from the tenant with their mail kept", MadeBy: "the mail server, as mail arrives; where the cluster runs its own. An archived mailbox by the operator, when a person is removed and whoever removed them chose to archive",
		Artefact: bundle.ArtefactMailboxes,
		Export:   "carried, where the cluster runs its own mail server and the mail domain is the tenant's alone: every mailbox of the domain, and every archived mailbox of it as an archived one, copied by the mail server's own synchronization beside its volume",
		Restore:  "put back on top: a message the bundle holds and the mailbox lacks is added with its flags, a message that arrived since stays; an archived mailbox comes back as an archived one, into no live mailbox",
		Import:   "the same, into the mailboxes of the tenant's mail domain here, by the part of each address before the @; the archived mailboxes into that domain's archive",
		Retain:   "kept, the archived ones too; the tenant's addresses stop receiving",
		Delete:   "destroyed, the archived ones with them, once the tenant's mail routing is gone so that nothing is delivered meanwhile; a mail domain the tenant shares with the cluster is not the tenant's to destroy and is left, with its archive", Destroyed: true,
	},
	{
		What: "the tenant's backup bucket", MadeBy: "the first export",
		Export: "it is where exports go",
		Retain: "kept",
		Delete: "destroyed, unless the tenant keeps its bundles (keepBundles)", Destroyed: true,
	},
}

// TenantRuleFor is the rule of what a tenant's own artifact kind is carried
// for. It panics on a kind no rule carries: an artifact nothing on the list
// accounts for is a programming error.
func TenantRuleFor(artefact string) TenantRule {
	for _, rule := range TenantOwned {
		if rule.Artefact == artefact {
			return rule
		}
	}
	panic("backup: nothing a tenant owns is carried as " + artefact)
}

// ProvisionOrder is the kinds in the order they are made.
func ProvisionOrder() []Kind {
	out := make([]Kind, 0, len(AppKinds))
	for _, rule := range AppKinds {
		out = append(out, rule.Kind)
	}
	return out
}

// TeardownOrder is the order a teardown works in: provisioning's, reversed.
// What was made last goes first, so nothing is destroyed while something
// made after it still depends on it -- the files before the stores, the
// stores before the group, and the credentials last, which also means a
// teardown that stops half-way can still be found by what is left of them.
func TeardownOrder() []Kind {
	out := ProvisionOrder()
	slices.Reverse(out)
	return out
}

// AppPurgeOrder is the kinds a purge of an uninstalled app destroys, in
// teardown order.
func AppPurgeOrder() []Kind {
	var out []Kind
	for _, kind := range TeardownOrder() {
		if RuleFor(kind).AppPurge == Destroys {
			out = append(out, kind)
		}
	}
	return out
}

// RuleFor returns the rule of a kind. It panics on a kind that has none:
// a kind nobody wrote a rule for is a programming error, not a state.
func RuleFor(kind Kind) KindRule {
	for _, rule := range AppKinds {
		if rule.Kind == kind {
			return rule
		}
	}
	panic("backup: no rule for kind " + string(kind))
}

// --- what one app owns ------------------------------------------------------

// AppInventory names everything one app of one tenant owns, kind by kind.
// Provisioning creates these names, export reads them and both teardowns
// destroy them; none of the three spells one out for itself.
type AppInventory struct {
	Tenant string
	App    string
	// Stores are the kernel stores the app's profile declares.
	Stores Stores
	// Database and DatabaseUser are the relational database and its login
	// (the PostgreSQL role, or the MariaDB user). Empty without a database.
	Database     string
	DatabaseUser string
	// DatabaseRecord is the CloudNativePG Database object that records a
	// PostgreSQL database. Empty for another engine.
	DatabaseRecord string
	// Bucket is the object-storage bucket. Empty without one.
	Bucket string
	// CacheUser is the user in the shared cache. Empty without one.
	CacheUser string
	// ModelKey is the alias the app's key is registered under at the model
	// gateway. Empty for an app whose profile does not declare the gateway.
	ModelKey string
	// Keys are the names the app's vault paths and access groups are kept
	// under: the app's own, and "{app}-{extension}" per declared extension.
	Keys []string
	// Releases are the Helm releases the app is installed as.
	Releases []string
	// Chart is the name of the app's chart, which a volume claim may carry
	// in place of the app's name.
	Chart string
}

// InventoryOf names what an app owns. The profile says which stores it has;
// with a nil profile only what every app has is named.
func InventoryOf(tenant *gentianov1alpha1.Tenant, app string, profile *gentianov1alpha1.ComponentProfile) AppInventory {
	inv := AppInventory{Tenant: tenant.Name, App: app, Stores: ProfileStores(profile), Keys: []string{app}}
	switch inv.Stores.Database {
	case gentianov1alpha1.DatabaseEnginePostgreSQL:
		inv.Database = DatabaseName(tenant, app)
		inv.DatabaseUser = PostgresRole(tenant.Name, app)
		inv.DatabaseRecord = CNPGDatabaseCR(tenant.Name, app)
	case gentianov1alpha1.DatabaseEngineMariaDB:
		inv.Database = DatabaseName(tenant, app)
		inv.DatabaseUser = MariaDBUser(tenant.Name, app)
	}
	if inv.Stores.S3 {
		inv.Bucket = S3Bucket(tenant, app)
	}
	if inv.Stores.Cache {
		inv.CacheUser = CacheACLUser(tenant.Name, app)
	}
	if DeclaresModelAccess(profile) {
		inv.ModelKey = modelgateway.KeyAlias(tenant.Name, app)
	}
	inv.Releases = []string{AppRelease(app), DirectRelease(TenantNamespace(tenant), app)}
	for _, ext := range SidecarNames(profile) {
		inv.Keys = append(inv.Keys, app+"-"+ext)
		inv.Releases = append(inv.Releases, ExtensionRelease(app, ext))
	}
	if chart := profile.Chart(); chart != nil {
		inv.Chart = chart.Name
	}
	return inv
}

// DeclaresModelAccess reports whether a profile declares that it calls models
// through the platform's gateway (requires.services.llm). It is no kernel
// store -- nothing of it is copied and no Job destroys it -- so it is not a
// field of Stores; it is a kind an app owns all the same, and the inventory
// names it.
func DeclaresModelAccess(profile *gentianov1alpha1.ComponentProfile) bool {
	return profile != nil && profile.Services() != nil && profile.Services().LLM != nil
}

// --- making a store ---------------------------------------------------------

// ObjectStorageProvisionContainer makes an app's bucket and, when it is
// given the Secret holding the key pair the vault holds for the app, the
// identity the app reads the bucket with. It is the one piece of code that
// does: install runs it as the bucket Job, and a restore runs it before it
// writes a bucket's objects back.
//
// The key pair is the operator's to hand over, because the operator seeds it
// and a Job cannot read the vault. It reaches the pod through keySecret, a
// Secret beside the Job that the Job owns (ObjectStorageKeySecret), never as
// a value in the pod's spec: the bucket Job's spec travels through a
// ConfigMap and a composed Object, and is readable wherever a Job is. Without
// a Secret only the bucket is made, which is what install does on a cluster
// with no vault.
//
// It runs weed shell, in the server's own image, against the master: the
// store is administered through the master and the filer, which accept a
// connection only with the client certificate of the store's own Jobs
// (ObjectStoreShellPod) and only from a pod the NetworkPolicy beside the
// server admits by its ObjectStorageShellLabel. A pod running it must be
// made with ObjectStoreShellPod.
func ObjectStorageProvisionContainer(name, bucket, keySecret string) corev1.Container {
	return ObjectStorageProvisionContainerWith(name, bucket, keySecret, ObjectStorageOptions{})
}

// ObjectStorageOptions are what a profile's requires.services.s3 asks of
// its bucket beyond the bucket itself.
type ObjectStorageOptions struct {
	// ObjectLock makes the bucket with S3 Object Lock, or switches it on for
	// a bucket made without it, and lets the app read and set the bucket's
	// default retention. Never off again: Object Lock cannot be removed.
	ObjectLock bool
	// Prefix scopes the identity to the keys under bucket/Prefix/ alone:
	// Read, Write and List there and nowhere else in the bucket, so two
	// writers that share a bucket cannot read or delete each other's
	// objects. The identity is then named Identity, which must differ from
	// the bucket's name and from every other prefix's identity, rather than
	// after the bucket. Empty: the whole bucket, as an app's.
	Prefix   string
	Identity string
	// ReadOnly allows the identity Read alone, on its prefix: it may fetch
	// an object whose key it knows, and can neither list, write nor delete.
	// For a reader of what another writes there; needs Prefix.
	ReadOnly bool
}

// ObjectStorageProvisionContainerWith is ObjectStorageProvisionContainer
// with the profile's options.
func ObjectStorageProvisionContainerWith(name, bucket, keySecret string, opts ObjectStorageOptions) corev1.Container {
	yes := true
	user := objectStoreUser
	sc := meta.RestrictedContainer()
	sc.RunAsNonRoot, sc.RunAsUser = &yes, &user
	c := corev1.Container{
		Name:            name,
		Image:           kernel.SeaweedFSImage(),
		Command:         []string{"/bin/sh", "-c", objectStorageProvisionScript(bucket, opts)},
		SecurityContext: sc,
		Env:             append(objectStoreShellEnv(), corev1.EnvVar{Name: "BUCKET_NAME", Value: bucket}),
		VolumeMounts:    []corev1.VolumeMount{objectStoreClientTLSMount()},
	}
	if keySecret != "" {
		c.Env = append(c.Env,
			meta.SecretEnv("APP_ACCESS_KEY", keySecret, ObjectStorageKeyAccessKey),
			meta.SecretEnv("APP_SECRET_KEY", keySecret, ObjectStorageKeySecretKey),
		)
	}
	return c
}

// The keys of the Secret an app's key pair is handed to its bucket's
// provisioning in.
const (
	ObjectStorageKeyAccessKey = "accessKey"
	ObjectStorageKeySecretKey = "secretKey"
)

// ObjectStorageKeySecret is the Secret a Job that provisions an app's bucket
// reads the app's key pair from: named as the Job, in its namespace, and
// owned by it, so that it is collected with the Job and lives no longer than
// the step that needs it. job must be the Job as the cluster has it: its
// UID is what the ownership names.
func ObjectStorageKeySecret(job *batchv1.Job, accessKey, secretKey string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      job.Name,
			Namespace: job.Namespace,
			Labels:    maps.Clone(job.Labels),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: batchv1.SchemeGroupVersion.String(),
				Kind:       "Job",
				Name:       job.Name,
				UID:        job.UID,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			ObjectStorageKeyAccessKey: []byte(accessKey),
			ObjectStorageKeySecretKey: []byte(secretKey),
		},
	}
}

// ObjectStorageShellLabel marks the pods that administer the object store
// with weed shell: the bucket Job, the destroy Job and a bucket's restore.
// The object store's NetworkPolicy admits these pods, and no other, to the
// master's and the filer's ports (kernel/services/infra-seaweedfs).
const ObjectStorageShellLabel = "gentianos.io/object-store-shell"

// objectStoreUser is the server image's own user, seaweed.
const objectStoreUser int64 = 1000

// objectStoreMasterEnv is the master's address, which the administrator's
// Secret carries beside the S3 endpoint and the keys.
func objectStoreMasterEnv() corev1.EnvVar {
	return meta.SecretEnv("S3_MASTER", StorageAdminSecret, "master")
}

// The object store's administration is mutual TLS: the master and the filer
// accept a gRPC connection only with a certificate of the cluster's internal
// CA whose common name is the server's own or this one
// (kernel/services/infra-seaweedfs, which issues both).
const (
	// ObjectStoreClientTLSSecret is the client certificate of the Jobs that
	// administer the store, kept current by cert-manager in the store's
	// namespace: tls.crt, tls.key and the CA's ca.crt.
	ObjectStoreClientTLSSecret = "seaweedfs-shell-tls"
	// ObjectStoreSigningSecret holds the keys the store signs its tokens
	// with, materialized from the vault in the store's namespace.
	ObjectStoreSigningSecret = "seaweedfs-jwt"

	objectStoreClientTLSVolume = "object-store-client-tls"
	objectStoreClientTLSDir    = "/etc/sw/tls"
)

// objectStoreShellEnv is what weed shell needs to administer the store: the
// master's address; the client certificate and the CA, as weed reads its
// [grpc.client] settings from the environment (WEED_GRPC_*); and the filer's
// signing key. The filer requires a token signed with that key on its
// identity API, which s3.configure uses, and weed shell mints one from it.
func objectStoreShellEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		objectStoreMasterEnv(),
		{Name: "WEED_GRPC_CA", Value: objectStoreClientTLSDir + "/ca.crt"},
		{Name: "WEED_GRPC_CLIENT_CERT", Value: objectStoreClientTLSDir + "/tls.crt"},
		{Name: "WEED_GRPC_CLIENT_KEY", Value: objectStoreClientTLSDir + "/tls.key"},
		meta.SecretEnv("WEED_JWT_FILER_SIGNING_KEY", ObjectStoreSigningSecret, "filer_signing_key"),
	}
}

func objectStoreClientTLSMount() corev1.VolumeMount {
	return corev1.VolumeMount{Name: objectStoreClientTLSVolume, MountPath: objectStoreClientTLSDir, ReadOnly: true}
}

// ObjectStoreShellPod makes a pod one that administers the object store with
// weed shell: the label its NetworkPolicy admits to the master and the filer
// by, and the client certificate, as a volume that only the containers
// running weed shell mount. The whole Secret is mounted, never a subPath of
// it, so a certificate cert-manager renews reaches a running pod.
func ObjectStoreShellPod(template *corev1.PodTemplateSpec) {
	if template.Labels == nil {
		template.Labels = map[string]string{}
	}
	template.Labels[ObjectStorageShellLabel] = "true"
	for _, v := range template.Spec.Volumes {
		if v.Name == objectStoreClientTLSVolume {
			return
		}
	}
	mode := int32(0o444)
	template.Spec.Volumes = append(template.Spec.Volumes, corev1.Volume{
		Name: objectStoreClientTLSVolume,
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName:  ObjectStoreClientTLSSecret,
			DefaultMode: &mode,
		}},
	})
}

// objectStoreShell is how the scripts below run one weed shell command: one
// command a call, so that its exit status is that command's; bounded, since
// a shell that cannot reach the master waits for it forever -- and bounded by
// SIGKILL, because weed shell answers SIGTERM by exiting 0, which read as the
// bucket made; and with the answer kept out of the log. s3.configure answers with the identity it
// wrote, secret key and all, so nothing it says is printed but the lines
// that say what failed.
const objectStoreShell = `shell() {
  printf '%s\n' "$1" | timeout -s KILL 120 weed shell -master="${S3_MASTER}" > /tmp/shell.out 2>&1
}
shell_error() {
  grep -i -e '^error' -e 'timeout' -e 'connection' /tmp/shell.out | head -n 5 >&2
}
`

// objectStorageProvisionScript makes the bucket and the identity named after
// it, allowed Read, Write, List and Tagging on that bucket alone: never
// Admin, so the app can neither delete its bucket nor see or make another.
// The identity is made again from nothing on every run: s3.configure adds a
// key pair to an identity that has one, and a re-seeded key must replace the
// old one, not join it.
//
// With opts.Prefix the identity is opts.Identity, allowed Read, Write and List
// on the keys under that prefix alone (bucket/prefix/*): SeaweedFS matches a
// grant that ends in * against bucket/key, and a listing against the prefix
// it asks for. No Tagging: nothing that writes under a prefix needs it.
func objectStorageProvisionScript(bucket string, opts ObjectStorageOptions) string {
	create, actions, lock := "", "Read,Write,List,Tagging", ""
	user, scope := bucket, bucket
	if opts.Prefix != "" {
		user, scope = opts.Identity, bucket+"/"+strings.Trim(opts.Prefix, "/")+"/*"
		actions = "Read,Write,List"
		if opts.ReadOnly {
			actions = "Read"
		}
	}
	what := "bucket " + bucket
	if opts.Prefix != "" {
		what = scope
	}
	if opts.ObjectLock {
		// Made with the lock, or given it if it was made without: a
		// profile that starts asking for it gets it on its existing bucket.
		// The two actions let the app read and set the bucket's default
		// retention; BypassGovernanceRetention is never among them.
		create = " -withLock"
		actions += ",GetBucketObjectLockConfiguration,PutBucketObjectLockConfiguration"
		// Idempotent: on a bucket that has the lock the store says so and
		// changes nothing.
		lock = fmt.Sprintf(`if ! shell "s3.bucket.lock -name %[1]s -enable"; then
  echo "ERROR: Object Lock could not be switched on for bucket %[1]s:" >&2; shell_error; exit 1
fi
echo "bucket %[1]s has Object Lock"
`, bucket)
	}
	return fmt.Sprintf(`set -eu
%[2]sif shell "s3.bucket.create -name %[1]s%[3]s"; then
  echo "bucket %[1]s made"
elif grep -q 'already exists' /tmp/shell.out; then
  echo "bucket %[1]s is there"
else
  echo "ERROR: bucket %[1]s could not be made:" >&2; shell_error; exit 1
fi
%[5]sif [ -n "${APP_ACCESS_KEY:-}" ] && [ -n "${APP_SECRET_KEY:-}" ]; then
  if ! shell "s3.configure -user=%[6]s -delete -apply" && ! grep -q 'not found' /tmp/shell.out; then
    echo "ERROR: the identity %[6]s could not be replaced:" >&2; shell_error; exit 1
  fi
  if ! shell "s3.configure -user=%[6]s -access_key=${APP_ACCESS_KEY} -secret_key=${APP_SECRET_KEY} -buckets=%[7]s -actions=%[4]s -apply"; then
    echo "ERROR: the identity %[6]s could not be made:" >&2; shell_error; exit 1
  fi
  echo "identity for %[8]s ready"
fi
echo "bucket %[1]s ready"`, bucket, objectStoreShell, create, actions, lock, user, scope, what)
}

// --- destroying a store -----------------------------------------------------

// The scripts below run in the store's own namespace with its admin
// credential. Each ends in success only when what it was asked to remove is
// verifiably not there: no command's failure is discarded, and "already
// absent" is established by asking the store, never inferred from a failed
// delete. They are the only scripts that destroy a store, for one app or for
// a whole tenant.

// Names of the destroy Jobs. One per store and app, in the store's
// namespace; the tenant's label and the app's are on each.
func PostgresDestroyJobName(tenantName, app string) string {
	return fmt.Sprintf("pg-delete-%s-%s", tenantName, app)
}

func MariaDBDestroyJobName(tenantName, app string) string {
	return fmt.Sprintf("mariadb-delete-%s-%s", tenantName, app)
}

func ObjectStorageDestroyJobName(tenantName, app string) string {
	return fmt.Sprintf("s3-delete-%s-%s", tenantName, app)
}

func CacheDestroyJobName(tenantName, app string) string {
	return fmt.Sprintf("cache-acl-delete-%s-%s", tenantName, app)
}

// Which databases are an app's.
//
// One rule, for the three acts that need it: an export copies them, a
// restore puts them back and a purge drops them.
//
// The provisioned database is the app's (DatabaseName). On PostgreSQL so is
// every other database the app's role owns: a role may create databases only
// when its profile asks (allowDynamicDatabaseCreation grants CREATEDB), what
// it creates it owns, and the server records the owner -- so ownership is
// both exact and something the server can be asked. postgresOwnedSQL is that
// question; it leaves out the provisioned database, which every act handles
// by name.
//
// On MariaDB a database has no owner, and the rule is by name: the
// provisioned database, and every database named with it as a prefix that no
// other account holds rights on. mariadb.go states it and holds its one
// query (mariadbOwnedSQL); the same names are all the app's user is granted.
const postgresOwnedSQL = `SELECT d.datname FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba
 WHERE r.rolname = :'app_role' AND d.datname <> :'app_db' AND NOT d.datistemplate
 ORDER BY d.datname;`

// postgresDestroyScript drops an app's database, every database its role
// still owns (postgresOwnedSQL), its schema roles (schemaRolesDropSQL), and
// the role.
//
// It connects through the admin Secret's host, which is the cluster's
// read-write Service: the primary, whichever instance that is. The owned
// databases are read into a file first and read back line by line: a
// command substitution in a for list does not stop the script when it fails,
// and it splits a name with a space in it into two names that are not there.
// Every name reaches psql as a variable, and psql or the server quotes it:
// a literal as :'name', an identifier as :"name" or through format's %I.
func postgresDestroyScript(database, role string) string {
	return fmt.Sprintf(`set -euo pipefail
ROLE=%[2]s
DB=%[3]s
psql -v ON_ERROR_STOP=1 -tA -v app_role="${ROLE}" -v app_db="${DB}" -d postgres > /tmp/owned <<'PSQL'
%[1]s
PSQL
printf '%%s\n' "${DB}" >> /tmp/owned
while IFS= read -r db; do
  [ -n "${db}" ] || continue
  psql -v ON_ERROR_STOP=1 -v db="${db}" -d postgres >/dev/null <<'PSQL'
SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = :'db';
SELECT format('DROP DATABASE IF EXISTS %%I', :'db')
\gexec
PSQL
  echo "database ${db} dropped"
done < /tmp/owned
psql -v ON_ERROR_STOP=1 -v app_role="${ROLE}" -d postgres >/dev/null <<'PSQL'
%[4]s
SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'app_role') AS role_exists
\gset
\if :role_exists
DROP OWNED BY :"app_role";
\endif
DROP ROLE IF EXISTS :"app_role";
PSQL
psql -v ON_ERROR_STOP=1 -tA -v app_db="${DB}" -d postgres > /tmp/left <<'PSQL'
SELECT count(*) FROM pg_database WHERE datname = :'app_db';
PSQL
if [ "$(cat /tmp/left)" != "0" ]; then
  echo "ERROR: database ${DB} is still there" >&2; exit 1
fi
echo "role ${ROLE} dropped"
`, postgresOwnedSQL, shellSingleQuote(role), shellSingleQuote(database), schemaRolesDropSQL)
}

// objectStorageDestroyScript removes the bucket, with every object in it,
// and the identity named after it. The backup bucket has no identity; one
// that is not there is not an error.
//
// Whether the bucket exists is read from the store's own listing, so a store
// that cannot be reached fails the Job. A delete whose failure was read as
// "already gone" once reported success for exactly that.
func objectStorageDestroyScript(bucket string) string {
	return fmt.Sprintf(`set -eu
%[2]sif ! shell "s3.bucket.list"; then
  echo "ERROR: the store did not list its buckets:" >&2; shell_error; exit 1
fi
if awk '{print $1}' /tmp/shell.out | grep -qxF '%[1]s'; then
  if shell "s3.bucket.delete -name %[1]s"; then
    echo "bucket %[1]s removed"
  elif grep -q 'active Object Lock retention or legal hold' /tmp/shell.out; then
    # Locked objects are kept until their retention ends: that is what the
    # lock is for, and the store refuses to delete them. The bucket stays;
    # the app's identity to it goes below, so nothing writes to it again.
    echo "bucket %[1]s kept: it holds objects under Object Lock until their retention ends"
  else
    echo "ERROR: bucket %[1]s could not be removed:" >&2; shell_error; exit 1
  fi
else
  echo "bucket %[1]s is not there"
fi
if shell "s3.configure -user=%[1]s -delete -apply"; then
  echo "identity %[1]s removed"
elif grep -q 'not found' /tmp/shell.out; then
  echo "identity %[1]s is not there"
else
  echo "ERROR: the identity %[1]s could not be removed:" >&2; shell_error; exit 1
fi
echo "object storage for %[1]s purged"
`, bucket, objectStoreShell)
}

// ObjectStorageIdentityRemovalContainer removes one identity from the store
// and nothing else: for a reader of a bucket that is not its own, whose
// bucket stays. One that is not there is not an error. A pod running it must
// be made with ObjectStoreShellPod.
func ObjectStorageIdentityRemovalContainer(name, identity string) corev1.Container {
	yes := true
	user := objectStoreUser
	sc := meta.RestrictedContainer()
	sc.RunAsNonRoot, sc.RunAsUser = &yes, &user
	return corev1.Container{
		Name:  name,
		Image: kernel.SeaweedFSImage(),
		Command: []string{"/bin/sh", "-c", fmt.Sprintf(`set -eu
%[2]sif shell "s3.configure -user=%[1]s -delete -apply"; then
  echo "identity %[1]s removed"
elif grep -q 'not found' /tmp/shell.out; then
  echo "identity %[1]s is not there"
else
  echo "ERROR: the identity %[1]s could not be removed:" >&2; shell_error; exit 1
fi
`, identity, objectStoreShell)},
		SecurityContext: sc,
		Env:             objectStoreShellEnv(),
		VolumeMounts:    []corev1.VolumeMount{objectStoreClientTLSMount()},
	}
}

// cacheDestroyScript removes the app's ACL user.
//
// The client exits 0 when the server answers with an error, so the exit code
// says nothing. The script asks for the user list afterwards and passes only
// if the list could be read -- it always names the default user -- and the
// app's user is not in it.
//
// The user is all that is removed. The keys the app wrote stay in the shared
// instance: they carry no owner, and nothing here can tell them from another
// app's.
func cacheDestroyScript(user string) string {
	return fmt.Sprintf(`set -eu
`+CacheCLI+`
cli ACL DELUSER '%[1]s'
users="$(cli ACL LIST)"
case "${users}" in
  *"user default "*) ;;
  *) echo "ERROR: the cache did not list its users: ${users}" >&2; exit 1 ;;
esac
if printf '%%s\n' "${users}" | grep -q '^user %[1]s '; then
  echo "ERROR: cache user %[1]s is still there" >&2; exit 1
fi
saved="$(cli ACL SAVE)"
[ "${saved}" = OK ] || { echo "ERROR: the cache did not save its users: ${saved}" >&2; exit 1; }
echo "cache user %[1]s is gone"
`, user)
}

// DestroyDeadline bounds one destroy Job. The purge of one app answers a
// person who is waiting and gives each Job a short one; the deletion of a
// tenant is not waited for by anybody and gives a bucket the time it takes
// to empty.
type DestroyDeadline int64

const (
	// DestroyWithinARequest is for a Job a request is waiting on.
	DestroyWithinARequest DestroyDeadline = 100
	// DestroyInTheBackground is for a Job a reconciler comes back to.
	DestroyInTheBackground DestroyDeadline = DestroyDeadline(meta.ProvisioningJobActiveDeadlineSeconds)
)

// PostgresDestroyJob drops an app's PostgreSQL database and role.
func PostgresDestroyJob(tenant *gentianov1alpha1.Tenant, app string, deadline DestroyDeadline) *batchv1.Job {
	return destroyJob(layout.System("postgresql"), PostgresDestroyJobName(tenant.Name, app), tenant.Name, app, deadline,
		corev1.Container{
			Name:    "delete-db",
			Image:   kernel.PostgresProvisionerImage(),
			Command: []string{"/bin/bash", "-c", postgresDestroyScript(DatabaseName(tenant, app), PostgresRole(tenant.Name, app))},
			Env:     PostgresAdminEnv(),
		})
}

// MariaDBDestroyJob drops an app's MariaDB databases -- the provisioned one
// and every one that is the app's by name -- and its user.
func MariaDBDestroyJob(tenant *gentianov1alpha1.Tenant, app string, deadline DestroyDeadline) *batchv1.Job {
	return destroyJob(layout.System("mariadb"), MariaDBDestroyJobName(tenant.Name, app), tenant.Name, app, deadline,
		corev1.Container{
			Name:    "delete-db",
			Image:   kernel.MariaDBProvisionerImage(),
			Command: []string{"/bin/bash", "-c", mariadbDestroyScript(DatabaseName(tenant, app), MariaDBUser(tenant.Name, app))},
			Env:     MariaDBAdminEnv(),
		})
}

// ObjectStorageDestroyJob removes a bucket with the identity made for it. unit is
// the app the bucket is for, or the name of a bucket that is no app's (the
// tenant's backup bucket) -- S3Bucket and BackupBucket agree on what a unit
// names, which is what lets one Job serve both.
func ObjectStorageDestroyJob(tenant *gentianov1alpha1.Tenant, unit string, deadline DestroyDeadline) *batchv1.Job {
	job := destroyJob(layout.System("s3"), ObjectStorageDestroyJobName(tenant.Name, unit), tenant.Name, unit, deadline,
		corev1.Container{
			Name:         "delete-bucket",
			Image:        kernel.SeaweedFSImage(),
			Command:      []string{"/bin/sh", "-c", objectStorageDestroyScript(S3Bucket(tenant, unit))},
			Env:          objectStoreShellEnv(),
			VolumeMounts: []corev1.VolumeMount{objectStoreClientTLSMount()},
		})
	yes := true
	user := objectStoreUser
	sc := job.Spec.Template.Spec.Containers[0].SecurityContext
	sc.RunAsNonRoot, sc.RunAsUser = &yes, &user
	ObjectStoreShellPod(&job.Spec.Template)
	return job
}

// CacheDestroyJob removes an app's user from the shared cache.
func CacheDestroyJob(tenant *gentianov1alpha1.Tenant, app string, deadline DestroyDeadline) *batchv1.Job {
	return destroyJob(layout.System("cache"), CacheDestroyJobName(tenant.Name, app), tenant.Name, app, deadline,
		corev1.Container{
			Name:    "del-acl-user",
			Image:   kernel.CacheProvisionerImage(),
			Command: []string{"/bin/sh", "-c", cacheDestroyScript(CacheACLUser(tenant.Name, app))},
			Env:     CacheAdminEnv(),
		})
}

// CacheAdminSecret holds the shared cache's admin credential, in its
// namespace (kernel/services/infra-cache).
const CacheAdminSecret = "cache-admin"

// CacheCLI is the shell function the cache Jobs talk to the shared cache
// through, as its administrator (CacheAdminEnv). redis-cli is the client's
// name in the Valkey image and the Redis image alike, so the provisioner
// image alone chooses the engine.
const CacheCLI = `cli() { redis-cli -h "$CACHE_HOST" -p "${CACHE_PORT:-6379}" -a "$CACHE_PASSWORD" --no-auth-warning "$@"; }`

// destroyJob wraps one destroy script as a Job.
//
// It does not retry inside itself: one more pod after a failure and then the
// Job is Failed, with a deadline over both. A destroy Job that cannot do its
// work has to say so while somebody is still looking; whoever runs it
// decides whether to run it again. The containers run under the restricted
// security context the store namespaces enforce -- without it the pod is
// refused admission and the Job sits there with nothing behind it.
func destroyJob(namespace, name, tenantName, app string, deadline DestroyDeadline, container corev1.Container) *batchv1.Job {
	ttl := meta.ProvisioningJobTTLSeconds
	seconds := int64(deadline)
	backoff := int32(1)
	container.SecurityContext = meta.RestrictedContainer()
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				meta.TenantLabel:    tenantName,
				meta.ManagedByLabel: meta.ManagedByValue,
				meta.AppLabel:       app,
			},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: &ttl,
			ActiveDeadlineSeconds:   &seconds,
			BackoffLimit:            &backoff,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					Containers:    []corev1.Container{container},
				},
			},
		},
	}
}

// StoreDestroyJobs are the Jobs that destroy the kernel stores one app
// owns, each under its kind, for the kinds the app's profile declares.
func StoreDestroyJobs(tenant *gentianov1alpha1.Tenant, app string, stores Stores, deadline DestroyDeadline) map[Kind]*batchv1.Job {
	jobs := map[Kind]*batchv1.Job{}
	switch stores.Database {
	case gentianov1alpha1.DatabaseEnginePostgreSQL:
		jobs[KindDatabase] = PostgresDestroyJob(tenant, app, deadline)
	case gentianov1alpha1.DatabaseEngineMariaDB:
		jobs[KindDatabase] = MariaDBDestroyJob(tenant, app, deadline)
	}
	if stores.S3 {
		jobs[KindObjectStorage] = ObjectStorageDestroyJob(tenant, app, deadline)
	}
	if stores.Cache {
		jobs[KindCache] = CacheDestroyJob(tenant, app, deadline)
	}
	return jobs
}
