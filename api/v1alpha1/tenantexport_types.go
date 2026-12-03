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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RequestedByAnnotation names who asked for an action.
//
// An action leaves no commit to read an actor off, the way a change to
// declared state does, so the object carries the name instead. Nothing
// reconciles on it: it is there for the person who finds a bundle months
// later and wants to know who took it.
const RequestedByAnnotation = "gentianos.io/requested-by"

// TenantExportScheduleLabel names, on an export, the schedule that took it.
// An export without it was started by a person. Schedules are not the
// platform's: an add-on that takes exports on one sets this, and the
// platform reads it only to tell scheduled exports from the others.
const TenantExportScheduleLabel = "gentianos.io/tenant-export-schedule"

// TenantExportNextDueAnnotation says, on an export a schedule took, when the
// schedule takes its next one, as an RFC 3339 time. The platform knows no
// schedule's interval; this is how it can tell that a scheduled export is
// overdue (the alert TenantBackupMissed). An add-on that takes exports on a
// schedule sets it when it creates the export.
const TenantExportNextDueAnnotation = "gentianos.io/next-export-due"

// TenantExportSavedStateLabel marks an export as the saved state of a
// sign-up tenant whose visitors are removed every night: its data is put
// back to the newest such export after each removal (spec.signUp.expiry).
// Taken like any backup a person asks for, with this label on it.
const TenantExportSavedStateLabel = "gentianos.io/saved-state"

// TenantExportReasonLabel says why the platform took an export nobody asked
// for; TenantExportReasonMove is one taken before an app moved to another
// build, kept for going back.
const (
	TenantExportReasonLabel = "gentianos.io/export-reason"
	TenantExportReasonMove  = "move"
)

// TenantExportSpec requests a point-in-time capture of one tenant's data.
//
// The resource lives in the tenant's own namespace, so a tenant's exports stay
// inside its blast radius the way its App claims do. What gets captured is
// derived from the tenant and its profiles, never listed here: an export that
// could be told which stores to read would drift from the stores that exist.
//
// +kubebuilder:validation:XValidation:rule="!has(self.tenantCore) || self.tenantCore || (has(self.apps) && size(self.apps) > 0)",message="tenantCore: false needs spec.apps"
type TenantExportSpec struct {
	// Apps limits the export to these installed profile names. Empty — the
	// normal case — captures every app the tenant has installed, plus the
	// tenant-wide state (identity realm, portal shell database) that belongs to
	// no single app.
	// +optional
	Apps []string `json:"apps,omitempty"`

	// TenantCore says whether the tenant's own is captured beside the apps:
	// its realm, its desktop's database and its mailboxes. Unset or true, it
	// is. False captures the apps in spec.apps and nothing else, and holds
	// only those apps: it runs beside another export that also captures
	// only apps, other ones. False needs spec.apps.
	// +optional
	TenantCore *bool `json:"tenantCore,omitempty"`

	// TTLSeconds is how long the bundle should be kept before it may be
	// collected. Zero or unset means keep it until something else removes it;
	// retention policy itself is a Phase 6 concern.
	// +optional
	// +kubebuilder:validation:Minimum=0
	TTLSeconds int64 `json:"ttlSeconds,omitempty"`

	// Encryption selects how the bundle is protected. Omitting it uses the
	// cluster's configured recipients, which is what an unattended export
	// wants; there is no way to ask for no encryption at all.
	// +optional
	Encryption *ExportEncryption `json:"encryption,omitempty"`

	// Destination overrides where this one bundle is written. Omitting it
	// follows the tenant's BackupPolicy, which is what scheduled exports do
	// and what keeps a manual backup beside the nightly ones.
	// +optional
	Destination *ExportDestination `json:"destination,omitempty"`
}

// ExportDestinationMode selects where one export's bundle is written.
// +kubebuilder:validation:Enum=policy;platform;custom;source
type ExportDestinationMode string

const (
	// ExportDestinationPolicy writes wherever the tenant's BackupPolicy
	// resolves to. The default, and the only mode a scheduled export uses:
	// a nightly backup has nobody present to choose anything else.
	ExportDestinationPolicy ExportDestinationMode = "policy"

	// ExportDestinationPlatform writes to the platform's own storage whatever
	// the policy says. It is the mode for a backup taken just before a risky
	// change, where the point is a copy within reach rather than a copy that
	// survives the cluster.
	//
	// Worth being clear about what it is not: storage that shares a disk with
	// the data it protects is not disaster recovery, which is why it is not
	// the default and why the policy exists.
	ExportDestinationPlatform ExportDestinationMode = "platform"

	// ExportDestinationCustom writes to an endpoint named on this export,
	// authenticated with keys supplied alongside it.
	//
	// The keys are per-export and deliberately not a CredentialRequirement:
	// a requirement is a standing arrangement someone administers, and this
	// is a destination used once. They are staged beside the capture Jobs the
	// way a passphrase is, and discarded with the export.
	ExportDestinationCustom ExportDestinationMode = "custom"

	// ExportDestinationSource writes to one of the tenant's own stores
	// (BundleSource with spec.tenant), named by source: an address its
	// administrator declared, authenticated with the keys the custodian
	// holds for it. Below the store's prefix, the bundle is the export's name.
	ExportDestinationSource ExportDestinationMode = "source"
)

// ExportCredentialSource selects which keys authenticate a custom destination.
// +kubebuilder:validation:Enum=managed;transient
type ExportCredentialSource string

const (
	// ExportCredentialManaged authenticates with the workspace's own backup
	// destination credential, the one the custodian holds and the
	// schedule uses. The Secret is already where the capture Jobs read it.
	ExportCredentialManaged ExportCredentialSource = "managed"

	// ExportCredentialTransient authenticates with keys supplied for this
	// export alone, staged beside the Jobs and removed when it ends.
	ExportCredentialTransient ExportCredentialSource = "transient"
)

// ResolvedCredentialSource reports the source in force, treating an unstated
// one as managed — reusing a credential someone already administers is the
// safer default than inviting keys into a spec.
func (d *ExportDestination) ResolvedCredentialSource() ExportCredentialSource {
	if d == nil || d.CredentialSource == "" {
		return ExportCredentialManaged
	}
	return d.CredentialSource
}

// ExportDestination is where one export's bundle goes, when that should not be
// what the policy says.
//
// The rules test emptiness with size() rather than comparing against an empty
// string literal. Not style: gofmt rewrites a pair of straight single quotes
// in a doc comment into a
// typographic quote, the way it does for backticks, and a marker is a doc
// comment. CEL has no such token, so the API server then refuses the whole CRD
// — which happened three times before the cause was understood, each time
// surfacing as an envtest panic several steps away.
//
// +kubebuilder:validation:XValidation:rule="self.mode != 'custom' || (has(self.endpoint) && size(self.endpoint) > 0)",message="mode: custom requires an endpoint"
// +kubebuilder:validation:XValidation:rule="self.mode != 'custom' || self.credentialSource != 'transient' || (has(self.credentialSecretRef) && size(self.credentialSecretRef) > 0)",message="credentialSource: transient requires credentialSecretRef"
// +kubebuilder:validation:XValidation:rule="self.mode != 'custom' || self.credentialSource != 'managed' || !has(self.credentialSecretRef) || size(self.credentialSecretRef) == 0",message="credentialSource: managed takes the workspace credential; credentialSecretRef belongs to transient"
// +kubebuilder:validation:XValidation:rule="self.mode != 'source' || (has(self.source) && size(self.source) > 0 && (!has(self.bucket) || size(self.bucket) == 0))",message="mode: source names the store, and takes its bucket from it"
// +kubebuilder:validation:XValidation:rule="self.mode == 'source' || !has(self.source) || size(self.source) == 0",message="source belongs to mode: source only"
// +kubebuilder:validation:XValidation:rule="self.mode == 'custom' || ((!has(self.endpoint) || size(self.endpoint) == 0) && (!has(self.credentialSecretRef) || size(self.credentialSecretRef) == 0) && (!has(self.region) || size(self.region) == 0) && !has(self.addressingStyle))",message="endpoint, region, addressingStyle and credentialSecretRef belong to mode: custom only"
type ExportDestination struct {
	// Mode selects between the policy's answer, the platform's own storage,
	// an endpoint named here, and one of the tenant's own stores.
	// +kubebuilder:default=policy
	Mode ExportDestinationMode `json:"mode,omitempty"`

	// Endpoint is the S3 API URL for mode: custom, e.g.
	// https://sos-ch-dk-2.exo.io. A scheme is required: "s3.example.org" is
	// ambiguous about TLS, and a backup silently sent in plaintext is worse
	// than one that fails.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^$|^https?://[^\s/]+(/.*)?$`
	Endpoint string `json:"endpoint,omitempty"`

	// Bucket holds the bundle. Empty keeps the tenant's default bucket name,
	// which is the right answer for mode: platform and usually wrong for a
	// bucket someone else created.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`
	Bucket string `json:"bucket,omitempty"`

	// Region, for providers that require one — Exoscale SOS and AWS do,
	// the platform's own object store does not.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Region string `json:"region,omitempty"`

	// AddressingStyle is how a bucket is named in a request to Endpoint:
	// path (the default when empty) or virtualHost (BackupDestination).
	// +optional
	AddressingStyle S3AddressingStyle `json:"addressingStyle,omitempty"`

	// Source names the tenant's store for mode: source, by the
	// BundleSource's name (<tenant>.<label>). A store of another tenant, or
	// one of the cluster's, is refused.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Source string `json:"source,omitempty"`

	// CredentialSource decides where mode: custom gets its keys.
	//
	// managed reuses what the custodian already holds for this
	// workspace's backups — the same keys the nightly schedule authenticates
	// with — so a one-off backup to a different bucket on the same provider
	// needs nobody to retype a secret. Nothing is copied: those keys are
	// already materialized beside the capture Jobs.
	//
	// transient is for keys that exist for this export only. They are supplied
	// in a Secret, staged beside the Jobs, and removed when the export ends.
	// +kubebuilder:default=managed
	// +optional
	CredentialSource ExportCredentialSource `json:"credentialSource,omitempty"`

	// CredentialSecretRef names a Secret in the tenant's namespace holding
	// accessKey and secretKey for this endpoint. Required by, and only by,
	// credentialSource: transient.
	//
	// A reference rather than the keys themselves, for the reason the
	// passphrase is a reference: a spec is readable by anyone who can read the
	// resource, and object storage keys in a manifest are keys in every
	// backup of etcd.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	CredentialSecretRef string `json:"credentialSecretRef,omitempty"`
}

// Resolved reports the mode in force, treating an unstated destination as the
// policy's.
func (d *ExportDestination) Resolved() ExportDestinationMode {
	if d == nil || d.Mode == "" {
		return ExportDestinationPolicy
	}
	return d.Mode
}

// ExportEncryptionMode selects who is able to decrypt a bundle.
// +kubebuilder:validation:Enum=recipient;passphrase;policy
type ExportEncryptionMode string

const (
	// ExportEncryptionRecipient encrypts to age public keys. With the cluster's
	// configured recipients this needs nobody present, which is what makes it
	// the mode for scheduled exports and for disaster recovery: the matching
	// identity is escrowed with the recovery kit, so the platform can still
	// read the bundle when the tenant admin who took it is unreachable.
	ExportEncryptionRecipient ExportEncryptionMode = "recipient"
	// ExportEncryptionPassphrase encrypts under a passphrase the requester
	// supplies and the platform does not keep. Nobody but the holder can read
	// the bundle afterwards — including the platform, including support, and
	// including anyone who later compromises the cluster. That is the point,
	// and it is also the risk: a lost passphrase is a lost bundle.
	ExportEncryptionPassphrase ExportEncryptionMode = "passphrase"
	// ExportEncryptionPolicy encrypts to the keys the tenant's backup policy
	// resolves to, or the cluster's when it names none: what a scheduled
	// backup has always been encrypted to. It names no key, so an export
	// started by an add-on (tenant-export-guard.yaml) asks for it rather than
	// copying the policy's keys, which it may not name. The bundle is a
	// recipient bundle like any other.
	ExportEncryptionPolicy ExportEncryptionMode = "policy"
)

// ExportEncryption configures bundle protection.
//
// Both modes produce an ordinary age file. A passphrase bundle opens with
// `age -d`, and a recipient bundle with `age -d -i <identity>` — no Gentian
// tooling required, which matters most in exactly the situation a backup is
// for.
type ExportEncryption struct {
	// Mode selects the protection. Defaults to recipient.
	// +optional
	// +kubebuilder:default=recipient
	Mode ExportEncryptionMode `json:"mode,omitempty"`

	// Recipients are age public keys (age1…) to encrypt to, used with
	// mode: recipient. When empty the cluster's configured recipients are
	// used; naming them here instead lets an admin encrypt to a key the
	// platform has no identity for, so the bundle is readable only by them.
	//
	// Every listed recipient can decrypt independently, so this is also how an
	// export is made readable both by its requester and by platform escrow.
	// +optional
	Recipients []string `json:"recipients,omitempty"`

	// PassphraseSecretRef names a Secret in this tenant's namespace holding the
	// passphrase, used with mode: passphrase.
	//
	// A reference rather than a literal: a passphrase written into the spec
	// would be readable by anyone who can get the resource, would sit in
	// etcd, and would be echoed back by every kubectl get. The controller
	// copies the Secret next to the capture Job and removes the copy when the
	// export finishes.
	// +optional
	PassphraseSecretRef *SecretKeyRef `json:"passphraseSecretRef,omitempty"`
}

// SecretKeyRef points at one key in a Secret.
type SecretKeyRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key defaults to "passphrase".
	// +optional
	Key string `json:"key,omitempty"`
}

// Resolved reports the mode to use, applying the default.
func (e *ExportEncryption) Resolved() ExportEncryptionMode {
	if e == nil || e.Mode == "" {
		return ExportEncryptionRecipient
	}
	return e.Mode
}

// PassphraseKey returns the Secret key holding the passphrase.
func (e *ExportEncryption) PassphraseKey() string {
	if e == nil || e.PassphraseSecretRef == nil || e.PassphraseSecretRef.Key == "" {
		return "passphrase"
	}
	return e.PassphraseSecretRef.Key
}

// TenantExportPhase is the overall lifecycle phase of an export.
// +kubebuilder:validation:Enum=Pending;Running;Ready;Failed;Skipped
type TenantExportPhase string

const (
	// TenantExportPhasePending means the export has been accepted but no app
	// has been captured yet — usually waiting on another export or restore in
	// the same namespace to finish.
	TenantExportPhasePending TenantExportPhase = "Pending"
	// TenantExportPhaseRunning means at least one app is being captured. An
	// app may be paused for writes while the export is in this phase.
	TenantExportPhaseRunning TenantExportPhase = "Running"
	// TenantExportPhaseReady means every requested app was captured and the
	// bundle is complete and readable.
	TenantExportPhaseReady TenantExportPhase = "Ready"
	// TenantExportPhaseFailed means the export gave up. Any app it paused has
	// been resumed; the partial bundle is left in place for diagnosis.
	TenantExportPhaseFailed TenantExportPhase = "Failed"
	// TenantExportPhaseSkipped means the export was not taken and nothing
	// went wrong: its tenant is asleep, and a sleeping tenant is not exported.
	// Nothing was captured and there is no bundle.
	TenantExportPhaseSkipped TenantExportPhase = "Skipped"
)

// TenantExportStatus reports progress, and carries the state needed to undo a
// half-finished export after a controller restart.
type TenantExportStatus struct {
	// Phase is the overall lifecycle phase.
	// +optional
	Phase TenantExportPhase `json:"phase,omitempty"`

	// Conditions carry the usual per-concern detail. Accepted reports whether
	// the export was admitted (it is False while another export or restore
	// holds the tenant), and Complete reports the terminal outcome.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Bundle locates the output. It is set as soon as the destination is known,
	// before any data lands, so a failed export can still be found and removed.
	// +optional
	Bundle *BundleRef `json:"bundle,omitempty"`

	// Apps reports per-app progress, including the window each app was paused
	// for. The skew between apps is recorded rather than hidden: an export is
	// consistent within an app, not across them.
	// +optional
	Apps []AppExportStatus `json:"apps,omitempty"`

	// Quiesced names the apps currently paused for writes.
	//
	// This exists so a resume survives a crash. If the operator restarts
	// between pausing an app and capturing it, nothing else records that the
	// app is down, and it would stay down until someone noticed. The controller
	// reads this on every reconcile and resumes anything listed that it is not
	// actively capturing.
	// +optional
	Quiesced []string `json:"quiesced,omitempty"`

	// NotIncluded names what the tenant has that this export's bundle does
	// not hold, beyond what no bundle holds: the data uninstalled apps left
	// behind, which an export does not capture although deleting the tenant
	// destroys it. One sentence each. The bundle's manifest carries the same
	// list.
	// +optional
	NotIncluded []string `json:"notIncluded,omitempty"`

	// StartedAt is when the first app began capturing.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// CompletedAt is when the export reached a terminal phase.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`

	// Encryption records how the bundle was protected, so a restore knows what
	// it needs before it starts and an operator can tell at a glance whether a
	// bundle is one the platform can still read.
	// +optional
	Encryption *ExportEncryptionStatus `json:"encryption,omitempty"`

	// ObservedGeneration is the spec generation this status was computed from.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// ExportEncryptionStatus reports the protection actually applied.
type ExportEncryptionStatus struct {
	// Mode is the protection used.
	// +optional
	Mode ExportEncryptionMode `json:"mode,omitempty"`

	// Recipients are the public keys the bundle was encrypted to. Public keys
	// only — they are not secret, and recording them is what lets an operator
	// work out which escrowed identity opens a given bundle.
	// +optional
	Recipients []string `json:"recipients,omitempty"`

	// PlatformReadable states plainly whether any platform-held identity can
	// decrypt this bundle. False means the requester's key is the only way in,
	// and no amount of cluster access will substitute for it.
	// +optional
	PlatformReadable bool `json:"platformReadable,omitempty"`
}

// BundleRef locates an export bundle in object storage.
type BundleRef struct {
	// Bucket holds the tenant's bundles. It is provisioned per tenant and is
	// deliberately not one of the app buckets, so exports never capture
	// previous exports.
	// +optional
	Bucket string `json:"bucket,omitempty"`

	// Prefix is the directory-like key prefix this bundle occupies. The bundle
	// is a prefix rather than a single object so a capture can stream, a
	// restore can be partial, and no tenant-sized scratch space is needed.
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Endpoint records the storage this bundle was actually written to, empty
	// for the platform's own. Recorded rather than resolved again at restore
	// time: changing a BackupPolicy does not move bundles already written, so
	// a bundle that does not carry its own address becomes unfindable the
	// moment the policy that produced it changes.
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// Region accompanies Endpoint for tooling that needs it.
	// +optional
	Region string `json:"region,omitempty"`

	// AddressingStyle is how the bucket was named in requests to Endpoint
	// when the bundle was written: path (empty) or virtualHost. Recorded for
	// the reason Endpoint is: a restore or a deletion of this bundle
	// addresses it as it was written, whatever the policy says today.
	// +optional
	AddressingStyle S3AddressingStyle `json:"addressingStyle,omitempty"`

	// CredentialSecret names the Secret whose keys open this endpoint. Also
	// recorded, and for the same reason: a bundle written to a destination the
	// tenant has since changed still needs the credential it was written with.
	// +optional
	CredentialSecret string `json:"credentialSecret,omitempty"`
}

// BundleArtefact is one artifact of a bundle: a database dump, a bucket's
// archive, a volume's archive.
type BundleArtefact struct {
	// Kind is postgres, postgresOwned, mariadb, mariadbOwned, s3, volume or
	// secrets; for what is the tenant's own also identity, mailboxes or
	// rights.
	Kind string `json:"kind"`
	// Name is what the artifact was captured from: the database, bucket or
	// volume claim, by its name in the tenant the bundle was taken of; for
	// secrets, the app.
	Name string `json:"name"`
	// Path is the artifact's place in the bundle.
	// +optional
	Path string `json:"path,omitempty"`
	// Release is the Helm release a captured volume claim recorded.
	// +optional
	Release string `json:"release,omitempty"`
	// Target is where a restore puts the artifact: the database, bucket or
	// claim of that kind in the tenant being restored into, which is named
	// differently when the tenant is. Set by a restore only.
	// +optional
	Target string `json:"target,omitempty"`
	// Databases are, for an archive of the databases an app made itself
	// (postgresOwned, mariadbOwned), each database it held as
	// "<name in the bundle>=<name here>", as the restore's Job reported
	// them once it had put them back. Set by a restore only.
	// +optional
	// +listType=atomic
	Databases []string `json:"databases,omitempty"`
	// Claim is the volume claim a volume was captured from, as far as making
	// it again takes. Recorded for the volumes of an app that was uninstalled
	// with its data kept: where such an app's data is brought into a tenant
	// that never had it, the claim is not there and is made from this.
	// +optional
	Claim *BundleClaim `json:"claim,omitempty"`
}

// AppAuthorizationStatus is what an export or a restore did with an app's
// authorization store.
type AppAuthorizationStatus struct {
	// Tuples is how many tuples the bundle holds of the store.
	// +optional
	Tuples int32 `json:"tuples,omitempty"`
	// RestoredAt is when a restore put the store back.
	// +optional
	RestoredAt *metav1.Time `json:"restoredAt,omitempty"`
}

// AppSecretsStatus is what an export or a restore did with an app's own
// secrets (spec.secrets.generated of its profile, its extensions'
// appSecrets, and the keys under spec.secrets.derived). An extension's
// secret is named "<extension>/<name>", a declared key "derived:<key>".
type AppSecretsStatus struct {
	// Names are the secrets an export captured, or the ones a restore sets:
	// those the bundle holds and the app's profile here declares.
	// +optional
	// +listType=atomic
	Names []string `json:"names,omitempty"`
	// NotDeclared are the secrets the bundle holds that the app's profile
	// here does not declare. A restore writes none of them.
	// +optional
	// +listType=atomic
	NotDeclared []string `json:"notDeclared,omitempty"`
	// NotHeld are the secrets the app's profile here declares that the
	// bundle holds no value for. A restore leaves them as they are.
	// +optional
	// +listType=atomic
	NotHeld []string `json:"notHeld,omitempty"`
	// Replaced are the secrets the app was handed anew: those whose stored
	// value was another than the bundle's and was replaced by it, and those
	// the vault held already while a Secret of the app did not. Restore
	// only.
	// +optional
	// +listType=atomic
	Replaced []string `json:"replaced,omitempty"`
	// Releases are the Helm releases that are handed a replaced secret as a
	// value, each with the revision it was at before the secret was
	// replaced. The restore waits for each to have been upgraded.
	// +optional
	// +listType=atomic
	Releases []SecretsRelease `json:"releases,omitempty"`
	// Planned says Replaced and Releases are final: the stored values were
	// compared with the bundle's.
	// +optional
	Planned bool `json:"planned,omitempty"`
	// AppliedAt is when the vault held the bundle's values.
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`
	// DeliveredAt is when the app's Secrets held them too and its releases
	// had been upgraded with them.
	// +optional
	DeliveredAt *metav1.Time `json:"deliveredAt,omitempty"`
}

// SecretsRelease is one Helm release a restore waits for after replacing a
// secret the release is handed as a value.
type SecretsRelease struct {
	// Name is the Release object's.
	Name string `json:"name"`
	// Revision is the revision the release was at before.
	// +optional
	Revision int64 `json:"revision,omitempty"`
}

// BundleClaim is a volume claim, as much of it as making it again takes.
type BundleClaim struct {
	// Size is the storage the claim asked for.
	Size string `json:"size"`
	// AccessModes are the claim's.
	// +optional
	// +listType=atomic
	AccessModes []string `json:"accessModes,omitempty"`
	// StorageClass is the class the claim named, empty for the default.
	// +optional
	StorageClass string `json:"storageClass,omitempty"`
	// Labels and Annotations are the ones that say whose the claim is: the
	// release it records is how the next install and a purge find it.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// AppExportStatus reports the capture of one app.
type AppExportStatus struct {
	// Retained says the app is not installed: it was uninstalled and its
	// data kept. An export captures that data as it captures an installed
	// app's, without pausing anything; a restore puts it back as retained and
	// installs nothing.
	// +optional
	Retained bool `json:"retained,omitempty"`

	// Name is the installed profile name.
	// +optional
	Name string `json:"name,omitempty"`

	// ChartVersion records the chart the app was running when captured.
	// Restoring a bundle into an older app than produced it corrupts silently,
	// so the restore path refuses it — which it can only do if this is here.
	// +optional
	ChartVersion string `json:"chartVersion,omitempty"`

	// Stores lists the kinds captured for this app (postgres, mariadb, s3,
	// volumes), derived from the profile's requires.services.
	// +optional
	Stores []string `json:"stores,omitempty"`

	// Artefacts lists each artifact captured for this app, or planned to be
	// restored for it: what the bundle's manifest says the bundle holds. An
	// export writes them into the manifest; a restore reads them from it.
	// +optional
	// +listType=atomic
	Artefacts []BundleArtefact `json:"artefacts,omitempty"`

	// Digest is the pinned digest of the app's build, when the tenant pins one.
	// +optional
	Digest string `json:"digest,omitempty"`

	// Secrets says what was done with the app's own secrets: which an
	// export put into the bundle, and which a restore set from it. Names
	// only; no value is ever in a status.
	// +optional
	Secrets *AppSecretsStatus `json:"secrets,omitempty"`

	// Authorization says what was done with the app's authorization store:
	// how many tuples an export put into the bundle, and when a restore
	// put them back into a fresh store.
	// +optional
	Authorization *AppAuthorizationStatus `json:"authorization,omitempty"`

	// Phase is this app's own phase, using the same vocabulary as the export.
	// +optional
	Phase TenantExportPhase `json:"phase,omitempty"`

	// QuiesceStart and QuiesceEnd bound the window this app was paused for.
	// Published rather than merely logged: it is the honest measure of what an
	// export costs a tenant, and the evidence that the pause is per app.
	// +optional
	QuiesceStart *metav1.Time `json:"quiesceStart,omitempty"`
	// +optional
	QuiesceEnd *metav1.Time `json:"quiesceEnd,omitempty"`

	// HeldBackAt is when a restore asked the edge to hold this app back
	// (TenantRestoreStatus.HeldBack). Restore only.
	// +optional
	HeldBackAt *metav1.Time `json:"heldBackAt,omitempty"`

	// RolloutStart is when a restore started this app again on the restored
	// data, after its post-restore commands. The app is done once that
	// rollout has finished. Restore only.
	// +optional
	RolloutStart *metav1.Time `json:"rolloutStart,omitempty"`

	// Attempts counts capture Jobs run for this app. Bounded, because the
	// shared Job waiter deletes a failed Job so it gets recreated — right for
	// provisioning, an infinite loop for an export.
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// QuiesceMode records how this app was actually paused — command
	// (maintenance hook) or scale-down. Resume must match it: an app paused
	// by its maintenance hook has to be taken out of maintenance, not merely
	// scaled, or it comes back serving its maintenance page forever. A
	// dedicated field because the status message it used to be parsed from
	// is overwritten while the capture runs.
	// +optional
	QuiesceMode string `json:"quiesceMode,omitempty"`

	// CompletedUnits records each capture Job that finished, by Job name.
	//
	// This is the durable completion record; the Job object is not one. A
	// finished Job can be TTL-collected while a
	// sibling unit is still running, and inferring completion from the Job's
	// existence made the controller re-run a dump it had already uploaded.
	// +optional
	// +listType=atomic
	CompletedUnits []string `json:"completedUnits,omitempty"`

	// Message explains a non-terminal or failed state.
	// +optional
	Message string `json:"message,omitempty"`

	// LastFailure is what the capture container actually said, from the last
	// attempt that failed.
	//
	// Without it a capture failure reads "did not succeed after 3 attempts",
	// names a Job, and stops — while the reason sits in a pod that was deleted
	// the moment the failure was counted. Three separate faults were reported
	// that way in one evening: an object storage key with no permissions, a key
	// that had been deleted at the provider, and a source bucket read aimed at
	// the wrong system. Each named an app that was working, and each needed the
	// request reproduced by hand to find out anything at all.
	//
	// Captured before the Job is deleted, because after that there is nothing
	// left to read.
	// +optional
	LastFailure string `json:"lastFailure,omitempty"`
}

// TenantExport captures one tenant's data into an encrypted bundle.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=texp;export
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Bundle",type=string,JSONPath=`.status.bundle.prefix`
// +kubebuilder:printcolumn:name="Paused",type=string,JSONPath=`.status.quiesced`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type TenantExport struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TenantExportSpec   `json:"spec,omitempty"`
	Status TenantExportStatus `json:"status,omitempty"`
}

// TenantExportList contains a list of TenantExport.
// +kubebuilder:object:root=true
type TenantExportList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []TenantExport `json:"items"`
}

// IsTerminal reports whether the export has finished, whichever way. Callers
// use it to decide whether a tenant is free for another export or a restore.
func (e *TenantExport) IsTerminal() bool {
	switch e.Status.Phase {
	case TenantExportPhaseReady, TenantExportPhaseFailed, TenantExportPhaseSkipped:
		return true
	}
	return false
}

// CapturesTenantCore reports whether the export captures the tenant's own
// (realm, desktop database, mailboxes) beside its apps: unless
// spec.tenantCore is false and it names the apps it captures.
func (e *TenantExport) CapturesTenantCore() bool {
	return e.Spec.TenantCore == nil || *e.Spec.TenantCore || len(e.Spec.Apps) == 0
}

// OverlapsWith reports whether two exports would hold something in common: a
// capture of the tenant's own holds the whole tenant, and one of apps alone
// holds those apps.
func (e *TenantExport) OverlapsWith(other *TenantExport) bool {
	if e.CapturesTenantCore() || other.CapturesTenantCore() {
		return true
	}
	for _, app := range e.Spec.Apps {
		for _, theirs := range other.Spec.Apps {
			if app == theirs {
				return true
			}
		}
	}
	return false
}

func init() {
	SchemeBuilder.Register(&TenantExport{}, &TenantExportList{})
}
