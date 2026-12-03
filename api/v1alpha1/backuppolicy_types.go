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

// BackupDestination names object storage to write bundles to.
//
// The platform's own object store is the default and needs none of this. A
// destination is stated when bundles should live somewhere else — which, on a
// cluster whose object store shares a disk with the data it protects, is the
// only arrangement that survives losing that disk.
//
// There is deliberately no credential field. The keys for an endpoint are a
// CredentialRequirement, which the operator derives from this policy and the
// custodian fills: the requirement validates the keys before anything
// depends on them, rotation is one write at one path, and ESO's sync status is
// the satisfaction probe. A Secret reference here would have been a second,
// hand-managed way to hold the same credential with none of that.
type BackupDestination struct {
	// Endpoint is the S3 API URL, e.g. https://sos-ch-gva-2.exo.io or
	// https://s3.example.org:9000. Empty means the platform's own storage.
	//
	// A scheme is required: "s3.example.org" is ambiguous about TLS, and a
	// backup silently sent in plaintext is worse than one that fails.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^$|^https?://[^\s/]+(/.*)?$`
	Endpoint string `json:"endpoint,omitempty"`

	// Bucket holds the bundles. Empty keeps the per-tenant default name.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^$|^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`
	Bucket string `json:"bucket,omitempty"`

	// Region, for providers that require one — Exoscale SOS and AWS do, the
	// platform's own store does not.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Region string `json:"region,omitempty"`

	// AddressingStyle is how a bucket is named in a request to Endpoint:
	// path (https://host/bucket/key, the default when empty) or virtualHost
	// (https://bucket.host/key), for a provider that serves only the
	// latter. Recorded on every bundle written here, so that its restore and
	// its deletion address the bucket as it was written.
	// +optional
	AddressingStyle S3AddressingStyle `json:"addressingStyle,omitempty"`
}

// S3AddressingStyle is how a bucket is named in a request to an S3 endpoint.
// +kubebuilder:validation:Enum=path;virtualHost
type S3AddressingStyle string

const (
	// S3AddressingPath names the bucket in the path: https://host/bucket/key.
	S3AddressingPath S3AddressingStyle = "path"
	// S3AddressingVirtualHost names it in the host: https://bucket.host/key.
	S3AddressingVirtualHost S3AddressingStyle = "virtualHost"
)

// VirtualHost reports whether requests name the bucket in the host. Empty is
// path, the default.
func (s S3AddressingStyle) VirtualHost() bool { return s == S3AddressingVirtualHost }

// IsSet reports whether this destination asks for anything other than the
// platform's own storage.
func (d *BackupDestination) IsSet() bool {
	return d != nil && (d.Endpoint != "" || d.Bucket != "")
}

// NeedsCredential reports whether this destination requires keys of its own.
// A bucket rename within the platform's own storage does not.
func (d *BackupDestination) NeedsCredential() bool {
	return d != nil && d.Endpoint != ""
}

// BackupEncryption decides who can read the bundles a policy produces.
//
// Scheduled backups cannot use a passphrase — there is nobody to type one at
// 03:00 — so the only question a policy answers is which age public keys the
// bundles are encrypted to.
//
// Unset means the cluster's own recipients, which is the right default: the
// platform can open a bundle, so support can help restore one. Naming
// recipients here replaces that rather than adding to it, so a tenant that
// states its own key gets bundles the platform cannot read at all. That is the
// guarantee, and it is also the whole risk — the platform can no longer help,
// and a lost identity is lost backups.
type BackupEncryption struct {
	// Recipients are age public keys (age1…) to encrypt to. Empty inherits.
	//
	// Every listed recipient can decrypt independently, so naming both a
	// tenant's key and the platform's is how a tenant keeps its own copy
	// without giving up support's ability to restore.
	//
	// The pattern is age's bech32 encoding of a public key in either of its
	// forms: an X25519 key, the "age1" prefix and 58 characters, or a hybrid
	// key of ML-KEM-768 and X25519, the "age1pq1" prefix and 1,952. The bech32
	// charset excludes the four letters most often misread off paper (1, b,
	// i, o). The keys of one list are of one form: age does not encrypt to
	// both at once. The 1,952 are written as two runs of 976: a pattern's
	// repeat count ends at 1,000. Checked here so a key
	// mistyped into a form is refused while the person is still looking at it,
	// rather than at 03:00 in an export's status.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=1959
	// +kubebuilder:validation:items:Pattern=`^age1(pq1[02-9ac-hj-np-z]{976}[02-9ac-hj-np-z]{976}|[02-9ac-hj-np-z]{58})$`
	Recipients []string `json:"recipients,omitempty"`
}

// IsSet reports whether this states any recipient of its own.
func (e *BackupEncryption) IsSet() bool {
	return e != nil && len(e.Recipients) > 0
}

// BackupPolicySpec is one backup arrangement: the cluster's default, or one
// tenant's override of it.
//
// One type for both, distinguished by Scope, because they carry the same
// fields and a tenant's policy is exactly the cluster's with some fields
// restated. Two types meant two schemas, two status shapes and a merge that
// could disagree with itself.
//
// The emptiness test is size(): see component_types.go for why a pair of
// straight single quotes in a marker does not survive gofmt.
// +kubebuilder:validation:XValidation:rule="self.scope == 'tenant' ? (has(self.tenant) && size(self.tenant) > 0) : (!has(self.tenant) || size(self.tenant) == 0)",message="tenant is required when scope is tenant, and must be empty when scope is cluster"
type BackupPolicySpec struct {
	// Scope decides whether this is the cluster default or one tenant's
	// override, and with it who may edit the policy and which OpenBao path its
	// credential lives at. A tenant admin must not reach cluster paths.
	// +kubebuilder:validation:Enum=cluster;tenant
	Scope string `json:"scope"`

	// Tenant names the tenant a tenant-scoped policy belongs to. Empty for
	// cluster scope, required for tenant scope; the CEL rule above rejects
	// either mistake at admission, because a tenant-scoped policy naming no
	// tenant would apply to all of them or none.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Tenant string `json:"tenant,omitempty"`

	// Destination is where bundles are written. Unset inherits: the cluster
	// default for a tenant policy, the platform's own storage for the cluster.
	// +optional
	Destination *BackupDestination `json:"destination,omitempty"`

	// Encryption names the keys bundles are encrypted to. Unset inherits, and
	// inheriting all the way up means the cluster's own key.
	// +optional
	Encryption *BackupEncryption `json:"encryption,omitempty"`

	// AllowTenantOverride lets tenants state policies of their own. Read only
	// from the cluster-scoped policy; meaningless on a tenant's own.
	//
	// On by default. Turning it off keeps every tenant's bundles in storage
	// the operator controls — worth stating, because bundles the platform
	// cannot reach are bundles it cannot help restore.
	// +optional
	// +kubebuilder:default=true
	AllowTenantOverride *bool `json:"allowTenantOverride,omitempty"`

	// BeforeMove is what is exported before an installed app moves to
	// another build (docs/concepts/versioning.md §5): tenant, the app and the
	// tenant's own -- its realm, its desktop's database, its mailboxes; app,
	// the app alone; none, nothing, so that the last backup is what there is
	// to go back to. An app that holds no data -- no database, no bucket, no
	// volume -- is never exported, whatever this says. Unset inherits, and
	// unset all the way up is app.
	// +optional
	BeforeMove BeforeMoveExport `json:"beforeMove,omitempty"`
}

// BeforeMoveExport is what is exported before an app moves to another build.
// +kubebuilder:validation:Enum=tenant;app;none
type BeforeMoveExport string

const (
	BeforeMoveTenant BeforeMoveExport = "tenant"
	BeforeMoveApp    BeforeMoveExport = "app"
	BeforeMoveNone   BeforeMoveExport = "none"
)

// OverrideAllowed reports whether tenants may state policies of their own.
func (s *BackupPolicySpec) OverrideAllowed() bool {
	if s == nil || s.AllowTenantOverride == nil {
		return true
	}
	return *s.AllowTenantOverride
}

// BackupPolicyStatus reports what this policy resolved to and whether it can
// actually be used.
type BackupPolicyStatus struct {
	// EffectiveEndpoint and EffectiveBucket are the values in force after
	// inheritance, published so an admin reads what applies rather than
	// recomputing the merge.
	// +optional
	EffectiveEndpoint string `json:"effectiveEndpoint,omitempty"`
	// +optional
	EffectiveBucket string `json:"effectiveBucket,omitempty"`

	// EffectiveRecipients are the age public keys in force, empty when the
	// cluster's own key is used. Published because "which key are my backups
	// encrypted to" is the one question this feature exists to answer, and an
	// admin must be able to read the answer rather than infer it from an
	// absence.
	// +optional
	EffectiveRecipients []string `json:"effectiveRecipients,omitempty"`

	// EffectiveBeforeMove is what is exported before an app moves, after
	// inheritance.
	// +optional
	EffectiveBeforeMove BeforeMoveExport `json:"effectiveBeforeMove,omitempty"`

	// CredentialRequirement names the requirement carrying this destination's
	// keys, and CredentialSatisfied reports whether it has been filled. A
	// destination whose credential is unsatisfied is a policy whose next
	// export will fail; surfaced here it is a red field in the console instead.
	// +optional
	CredentialRequirement string `json:"credentialRequirement,omitempty"`
	// +optional
	CredentialSatisfied bool `json:"credentialSatisfied,omitempty"`

	// Conditions carries Accepted: whether this policy is permitted and usable.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// BackupPolicy is where a tenant's bundles go and who can read them.
//
// Cluster-scoped for both scopes, as CredentialRequirement is: the console
// mediates access by spec.tenant, and the credential itself is governed by the
// OpenBao policy its scope selects.
//
// The name is not free. Every reader of a policy fetches it by name — the
// cluster's as "default", a tenant's as the tenant's own name — so a policy
// whose name does not match its scope is never read by anything. That failed
// silently: the policy reported Accepted, published an effective destination,
// and bundles went to the platform's own storage as though it had never been
// written. The two rules below make that object unadmittable rather than
// merely ineffective.
//
// +kubebuilder:object:root=true
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || self.spec.scope != 'tenant' || self.metadata.name == self.spec.tenant",message="a tenant-scoped BackupPolicy must be named after the tenant it applies to: metadata.name must equal spec.tenant, because that is the name the operator reads it by"
// +kubebuilder:validation:XValidation:rule="!has(self.spec) || self.spec.scope != 'cluster' || self.metadata.name == 'default'",message="the cluster-scoped BackupPolicy is a singleton and must be named 'default', because that is the name the operator reads it by"
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=bkpol
// +kubebuilder:printcolumn:name="Scope",type=string,JSONPath=`.spec.scope`
// +kubebuilder:printcolumn:name="Tenant",type=string,JSONPath=`.spec.tenant`
// +kubebuilder:printcolumn:name="Endpoint",type=string,JSONPath=`.status.effectiveEndpoint`
// +kubebuilder:printcolumn:name="Bucket",type=string,JSONPath=`.status.effectiveBucket`
// +kubebuilder:printcolumn:name="Credential",type=boolean,JSONPath=`.status.credentialSatisfied`,priority=1
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type BackupPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   BackupPolicySpec   `json:"spec,omitempty"`
	Status BackupPolicyStatus `json:"status,omitempty"`
}

// BackupPolicyList contains a list of BackupPolicy.
// +kubebuilder:object:root=true
type BackupPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BackupPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(&BackupPolicy{}, &BackupPolicyList{})
}
