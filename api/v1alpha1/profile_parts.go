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

// The parts a ComponentProfile is made of: what it requires of the platform,
// what it is packaged as, how its values are mapped, what it backs up, and
// what it puts on a desktop.
//
// Separate from componentprofile_types.go because the two together are two
// thousand lines, and the split that reads best is the kind in one file and
// its parts in another.

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime"
)

// DefaultRolesClaim is the token claim a person's roles on an app are
// written to where its profile names none.
const DefaultRolesClaim = "gentian_app_roles"

// ProfileRoles are the roles of an app, as its profile declares them.
//
// Every app has user, the lowest, and admin, the highest: admin holds every
// other role of the app. A profile may leave either without a name inside
// the app, and then the token says nothing for it.
//
// Where at least one role has a name inside the app, the token of a person
// who signs in through the app's own client carries two claims: the claim
// named here, with the in-app names of the roles the person holds on the app
// and on the add-ons activated in it, and that claim's name followed by
// "_mapped", with every in-app name the platform decides. An app sets the
// first and takes away the rest of the second; what is in neither is its own
// to keep. A token the front door exchanges for the app (exchangeToken)
// carries gentian_app_roles in the platform's names instead: user, admin,
// the declared roles, and an add-on's as <add-on>/<role>.
type ProfileRoles struct {
	// Claim is the token claim the roles are written to. An add-on's is not
	// read: its roles are written to the claim of the app it is activated in.
	// +optional
	// +kubebuilder:default=gentian_app_roles
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_-]*$`
	Claim string `json:"claim,omitempty"`

	// User is what the role user is called inside the app.
	// +optional
	User *ProfileRoleNames `json:"user,omitempty"`

	// Admin is what the role admin is called inside the app.
	// +optional
	Admin *ProfileRoleNames `json:"admin,omitempty"`

	// Declared are the roles of the app between user and admin.
	// +optional
	// +kubebuilder:validation:MaxItems=40
	// +listType=map
	// +listMapKey=name
	Declared []ProfileRole `json:"declared,omitempty"`
}

// ProfileRoleNames is what a role is called inside the app.
type ProfileRoleNames struct {
	// InApp are the app's own names for the role: a group, a role, whatever
	// the app reads from the claim.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	InApp []string `json:"inApp,omitempty"`
}

// ProfileRole is a role an app declares beside user and admin.
type ProfileRole struct {
	// Name is the role's name on the platform.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!(self in ['user', 'admin'])",message="user and admin are roles every app has"
	Name string `json:"name"`

	// Title is the role as people read it.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	Title string `json:"title,omitempty"`

	// Description says what the role is for.
	// +optional
	// +kubebuilder:validation:MaxLength=400
	Description string `json:"description,omitempty"`

	// Includes are other declared roles of the app whose holders the holders
	// of this one are too: manager includes salesman.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=set
	Includes []string `json:"includes,omitempty"`

	// InApp are the app's own names for the role.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=set
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=128
	InApp []string `json:"inApp,omitempty"`
}

// RolesClaim is the claim the profile's roles are written to.
func (r *ProfileRoles) RolesClaim() string {
	if r == nil || r.Claim == "" {
		return DefaultRolesClaim
	}
	return r.Claim
}

// InAppNames is what each role of the profile is called inside the app, by
// the role's name on the platform. A role with no name inside the app is
// left out; nil for a profile that declares no roles.
func (r *ProfileRoles) InAppNames() map[string][]string {
	if r == nil {
		return nil
	}
	out := map[string][]string{}
	if r.User != nil && len(r.User.InApp) > 0 {
		out["user"] = r.User.InApp
	}
	if r.Admin != nil && len(r.Admin.InApp) > 0 {
		out["admin"] = r.Admin.InApp
	}
	for _, role := range r.Declared {
		if len(role.InApp) > 0 {
			out[role.Name] = role.InApp
		}
	}
	return out
}

// ProvisioningSpec declares app-specific user lifecycle mappings.
type ProvisioningSpec struct {
	// PrivilegedRole is the in-app administrator role the app's
	// administrators -- whoever holds admin on it in the rights store -- are
	// put in, for an app that cannot read its people's roles from a token
	// (for example the Nextcloud "admin" group).
	// +optional
	PrivilegedRole *PrivilegedRoleSpec `json:"privilegedRole,omitempty"`

	// SyncJob is how this app applies PrivilegedRole. The operator reads who
	// administers and who uses the app from the rights store, publishes both
	// lists, and runs this Job; the script inside speaks whatever protocol the
	// application happens to expose.
	//
	// The division is deliberate and load-bearing: reading the rights store,
	// detecting changes and running a Job to completion are platform
	// concerns, so they live here. Knowing that one app wants a JSON-RPC call
	// and another an OCS POST is not, so it lives in the catalog entry that
	// owns that app. No application's protocol, endpoint or account model may
	// be encoded in the kernel — see the platform boundary in
	// gentian-apps/docs/app-profile-guide.md.
	// +optional
	SyncJob *ProvisioningJobSpec `json:"syncJob,omitempty"`
}

// ProvisioningJobSpec is an app-supplied Job the operator runs to apply a
// provisioning decision the platform has made.
type ProvisioningJobSpec struct {
	// Image the script runs in. Usually the application's own image, which
	// already has whatever client library its API needs.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image"`

	// Script executed with /bin/sh. It is re-run whenever either membership
	// changes, and whenever the profile changes the role or this Job, so it must be
	// idempotent: converge the app to exactly the membership it is given
	// rather than applying a delta.
	//
	// The operator provides:
	//   GENTIAN_APP_ADMINS_FILE  path to a JSON array of the privileged
	//                            members, each {"id","username","email"};
	//                            email is the address the app receives in
	//                            the email claim
	//   GENTIAN_APP_USERS_FILE   path to a JSON array, of the same shape, of
	//                            everyone the tenant entitled to the app
	//   GENTIAN_PRIVILEGED_ROLE  spec.provisioning.privilegedRole.name
	//   GENTIAN_TENANT           tenant name
	//   GENTIAN_APP              this profile's name
	// plus every key of envFrom below.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Script string `json:"script"`

	// Env binds individual Secret keys to environment variables. Prefer this
	// over EnvFrom for platform-managed credentials: the keys of an app's
	// sensitive-values Secret are hyphenated (db-host, internal-admin_password),
	// and Kubernetes silently drops any envFrom key that is not a valid
	// identifier — the variable simply never appears and the script fails on
	// something unrelated.
	// +optional
	Env []ProvisioningEnvVar `json:"env,omitempty"`

	// EnvFrom names Secrets in the tenant namespace whose keys become
	// environment variables. Only useful when every key is already a valid
	// environment variable name; see Env above.
	// +optional
	EnvFrom []string `json:"envFrom,omitempty"`

	// ServiceAccountName runs the Job under an existing ServiceAccount.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
}

// ProvisioningEnvVar binds one key of a Secret in the tenant namespace to an
// environment variable in the Job.
type ProvisioningEnvVar struct {
	// Name of the environment variable.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// SecretKeyRef is the Secret key to read it from.
	// +kubebuilder:validation:Required
	SecretKeyRef ProvisioningSecretKeyRef `json:"secretKeyRef"`
}

// ProvisioningSecretKeyRef selects one key of one Secret.
type ProvisioningSecretKeyRef struct {
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// PrivilegedRoleKind is the native app role type referenced by PrivilegedRoleSpec.
// +kubebuilder:validation:Enum=group
type PrivilegedRoleKind string

const (
	// PrivilegedRoleKindGroup puts the app's administrators in an application-native group.
	PrivilegedRoleKindGroup PrivilegedRoleKind = "group"
)

// PrivilegedRoleSpec identifies the in-app privileged role of the app's administrators.
type PrivilegedRoleSpec struct {
	// Kind is the application's native role type. Only "group" is supported today.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Enum=group
	Kind PrivilegedRoleKind `json:"kind"`

	// Name is the in-app role identifier (for example Nextcloud group "admin").
	// It is passed to the sync Job as GENTIAN_PRIVILEGED_ROLE. Apps whose
	// privilege model is a flag rather than a named role may ignore it; set a
	// descriptive value anyway so the declaration reads honestly.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Name string `json:"name"`
}

// TileSpec configures a tile icon: a square PNG, 128x128.
// Set icon (catalog path) or logo (custom data URI). image is source-repo only
// and must be inlined to logo before the profile is applied to a cluster.
type TileSpec struct {
	// Icon selects a pre-made tile from the Gentian catalog (path 2).
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9-]*$`
	Icon string `json:"icon,omitempty"`

	// Logo is a custom tile as a PNG data URI (path 1). Mutually exclusive
	// with icon. PNG only: an SVG is only ever the template a PNG is rendered
	// from, never what is drawn.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	// +kubebuilder:validation:Pattern=`^data:image/png;base64,iVBORw0KGgo[A-Za-z0-9+/]*=*$`
	Logo string `json:"logo,omitempty"`

	// Image is a profile-relative PNG path used in git only (e.g. assets/tile.png).
	// Run gentian-apps' scripts/sync-profile-tile.py to inline into tile.logo
	// before commit — profiles live in that repository, and so does the script.
	// +optional
	Image string `json:"image,omitempty"`
}

// ServiceRequirements is what the platform must fulfill before a component
// runs: identity, a database, object storage, a cache, mail, MCP.
//
// It was called KernelRequirements, which named a fulfiller that is not the
// fulfiller. A database comes from a component of class "service"; mail may
// be a relay outside the cluster; object storage may be a bucket at a cloud
// provider. ComponentProfile spells it requires.services; an extension
// (spec.extensions[]) still writes the key kernelRequirements.
type ServiceRequirements struct {
	// Identity specifies OIDC requirements.
	// +optional
	Identity *IdentityRequirement `json:"identity,omitempty"`

	// Database specifies a relational database requirement.
	// +optional
	Database *DatabaseRequirement `json:"database,omitempty"`

	// Storage specifies object storage (S3) and/or filesystem (WebDAV) requirements.
	// +optional
	Storage *StorageRequirement `json:"storage,omitempty"`

	// Cache specifies a caching backend requirement.
	// +optional
	Cache *CacheRequirement `json:"cache,omitempty"`

	// Mail specifies SMTP and/or IMAP requirements.
	// +optional
	Mail *MailRequirement `json:"mail,omitempty"`

	// MCP declares that the component exposes a Model Context Protocol
	// endpoint. It is a declaration only: there is no MCP registry, and the
	// platform registers nothing and wires no authentication for it.
	// +optional
	MCP *MCPRequirement `json:"mcp,omitempty"`

	// LLM declares that the component calls language models through the
	// platform's model gateway. Only a component that declares it is given a
	// key at the gateway, the address and the key, and a network path to the
	// gateway; a component that does not is given none of the three.
	// +optional
	LLM *LLMRequirement `json:"llm,omitempty"`

	// Rights declares that the component asks the platform whether a person
	// may use an app of its tenant, for a person who is not at a browser.
	// Only a component that declares it is given a key for that question and
	// a network path to where it is answered.
	// +optional
	Rights *RightsRequirement `json:"rights,omitempty"`

	// LogDestination declares that the component receives the platform's log
	// forwarder over HTTPS inside the cluster. See LogDestinationRequirement.
	// +optional
	LogDestination *LogDestinationRequirement `json:"logDestination,omitempty"`

	// Vouching declares that the component obtains tokens of a person who is
	// not at a browser, on the strength of that person's earlier consent: it
	// signs a short statement naming the person, and the tenant's realm
	// answers with a token of that person for one app.
	// +optional
	Vouching *VouchingRequirement `json:"vouching,omitempty"`

	// PersonSecrets declares that the component keeps secrets that belong to
	// one person each, with the confidant: the lasting credential of a
	// sign-in a person gave it at a service outside the cluster, for example.
	// See PersonSecretsRequirement.
	// +optional
	PersonSecrets *PersonSecretsRequirement `json:"personSecrets,omitempty"`

	// Partners declares that the component calls apps of partner realms on
	// a person's behalf, takes such calls, or commissions partners of other
	// tenants. See PartnersRequirement.
	// +optional
	Partners *PartnersRequirement `json:"partners,omitempty"`

	// Authorization declares that the component keeps its own relations in
	// an authorization store the platform makes for it. See
	// AuthorizationRequirement.
	// +optional
	Authorization *AuthorizationRequirement `json:"authorization,omitempty"`

	// TURN declares that the component's clients relay real-time media
	// through the platform's TURN edge. See TURNRequirement.
	// +optional
	TURN *TURNRequirement `json:"turn,omitempty"`

	// Runs declares that the component starts runs: of the actions installed
	// in its tenant, and of images of its own. See RunsRequirement.
	// +optional
	Runs *RunsRequirement `json:"runs,omitempty"`

	// SignUps declares that the component takes the confirmed sign-ups of
	// its tenant, when the tenant names it (spec.signUp.notify). See
	// SignUpsRequirement.
	// +optional
	SignUps *SignUpsRequirement `json:"signUps,omitempty"`

	// Accounts declares that the component makes accounts in the realms of
	// tenants that name it. See AccountsRequirement.
	// +optional
	Accounts *AccountsRequirement `json:"accounts,omitempty"`
}

// AccountsRequirement declares a component's part in making people's
// accounts.
//
// Commission is half of a grant, as for partners: the tenant whose realm
// gets the account names the component in spec.accountCommissioners. With
// both, the component's own key (the Secret rights-check-<component>,
// RIGHTS_CHECK_KEY, beside the registrar's address REGISTRAR_URL) admits it
// at the registrar's POST /v1/tenants/{tenant}/accounts, for that tenant and
// nothing else. The body is {"email": "<address>"}. A new address gets an
// account whose address is confirmed, which holds the tenant's
// spec.signUp.positions, and the answer (201) carries a single-use link that
// sets the password and signs the person in, with its expiry. An address
// that has an account gets nothing; the answer (409) says
// {"exists": true}.
type AccountsRequirement struct {
	// Commission says the component asks the registrar to make accounts in
	// the tenants that name it.
	// +optional
	Commission bool `json:"commission,omitempty"`
}

// SignUpsRequirement declares where a component takes confirmed sign-ups.
//
// The operator posts each to Service:Port/Path once the address is
// confirmed, as JSON: {"id","tenant","account","email","confirmedAt",
// "consents":[{"id","version","at"}]}. id is the same on every retry of one
// sign-up. The request carries X-Gentian-Signature: t=<unix seconds>,
// sig=<hex HMAC-SHA256 over "<t>.<body>">, keyed with SIGN_UPS_KEY of the
// Secret sign-ups-<component> in the tenant's namespace, which the operator
// writes and the component mounts. Any 2xx answer is a delivery; anything
// else is retried a minute later.
type SignUpsRequirement struct {
	// Service is the name of the Service, in the component's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Service string `json:"service"`

	// Port is the Service's port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// Path is where the sign-ups are posted. Empty means /.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)*$`
	Path string `json:"path,omitempty"`
}

// RunsRequirement declares that the component starts runs through the
// dispatcher. It is given a key of its own for that (Secret runs-<component>,
// RUNS_URL and RUNS_KEY), good for its tenant's runs and nothing else.
//
// A run is one pod in the tenant's namespace for runs. It reaches the
// component that started it, at Callback, and nothing else of the platform:
// its inputs and outputs, a question to a person and a call to a bridge all
// go through the component, with a credential the component made for that
// run.
type RunsRequirement struct {
	// Callback is where a run reaches this component.
	Callback RunsCallback `json:"callback"`

	// Concurrency is the most runs the component has under way at once.
	// +optional
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	Concurrency int32 `json:"concurrency,omitempty"`

	// Own are runs of the component's own images, such as a runner that is
	// not an action of a catalog. Each is started like an action, by this
	// component alone.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Own []OwnRun `json:"own,omitempty"`
}

// RunsCallback is the Service of the component a run calls back to. A run's
// pod is let through to the component's pods on that port and to nothing else.
type RunsCallback struct {
	// Service is the name of the Service, in the component's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Service string `json:"service"`

	// Port is the Service's port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// Path is put before the paths a run calls. Empty means none.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9._~-]+)*$`
	Path string `json:"path,omitempty"`
}

// OwnRun is one run of the component's own.
type OwnRun struct {
	// Name is what the component asks for.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Image is the repository of the image, which package.images pins.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Image string `json:"image"`

	// Command is what a run starts in the image, as an action's is.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	// +listType=atomic
	Command []string `json:"command"`

	// DeadlineSeconds is the longest one attempt may take.
	// +optional
	// +kubebuilder:default=600
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=86400
	DeadlineSeconds int32 `json:"deadlineSeconds,omitempty"`

	// Resources is what one attempt is given.
	// +optional
	Resources *ActionResources `json:"resources,omitempty"`
}

// TURNRequirement declares that the component's clients relay real-time
// media (WebRTC) through the platform's TURN edge. Being present is the
// declaration.
//
// The component receives the edge's address and the secret it mints
// time-limited credentials with, in the Secret turn-credentials-<component>
// of its namespace: TURN_SERVER, TURN_PORT, TURNS_PORT, TURN_URIS, STUN_URI
// and TURN_SECRET. A credential is the TURN REST scheme's: the username is
// "<expiry>:<id>", the password the base64 HMAC-SHA1 of the username under
// the secret. A chart reads the Secret by its name. Nothing in it names the
// server software, which is the platform's to choose.
//
// An addon that declares it is served in the component it activates into,
// because that is where the addon runs: the Secret is named after that
// component.
//
// The edge is composed the first time a component declares it, and the
// component waits until it answers. A cluster whose edge is a tunnel carries
// no UDP and cannot serve the requirement; the component then waits for
// good, and says why.
type TURNRequirement struct{}

// AuthorizationRequirement declares an authorization store of the
// component's own: one per tenant and component, with the component's own
// model, kept with the tenant's data.
//
// The platform then, for each install:
//
//   - gives the component a key for that store and nothing else, in the
//     Secret authorization-<component> of the tenant's namespace
//     (AUTHORIZATION_URL, AUTHORIZATION_KEY);
//   - opens a network path from its pods to the arbiter's port, and to
//     nothing else of the namespace the arbiter runs in;
//   - creates the store on the component's first call, and writes a new
//     model of the same store, keeping every tuple, when a new build of the
//     profile changes the model.
//
// The arbiter speaks OpenFGA's API with the store and the model taken from
// the key. The store holds only the component's own relations, and nothing
// in it is read by the platform, so every trust tier may declare it.
type AuthorizationRequirement struct {
	// Model is the store's authorization model in the OpenFGA DSL
	// ("model / schema 1.1 / type user / ..."). A profile whose model does
	// not compile is refused.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	Model string `json:"model"`

	// Groups "mirror" is accepted and has no effect: no group of the realm
	// carries a right, and the platform writes nothing for it. Remove it
	// from a profile. A component's own key cannot write a tuple whose user
	// or object is a group.
	// +optional
	// +kubebuilder:validation:Enum=mirror
	Groups string `json:"groups,omitempty"`

	// Roles "handOver" has the platform keep, in the store, the roles each
	// person holds on the app: one tuple user:<realm>/<subject> holder
	// role:<name> per role, for user, admin and every role the profile
	// declares (spec.roles.declared), as the rights store answers them --
	// through positions, included roles and the base's administrators. The
	// positions they come through are not handed over. The model must
	// declare a type role whose relation holder users are written with; the
	// component's own key may not write a tuple about a role, and the
	// starting tuples name no role as their object. A role given or taken
	// in the console reaches the store within seconds.
	// +optional
	// +kubebuilder:validation:Enum=handOver
	Roles string `json:"roles,omitempty"`

	// Tuples are the store's starting tuples, written by the platform and
	// held to the model when the profile is admitted. One the profile no
	// longer names is taken out again; what the component wrote itself is
	// never touched. A store that mirrors groups names no group as an
	// object here, and one that is handed roles no role.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	Tuples []AuthorizationTuple `json:"tuples,omitempty"`
}

// MirrorsGroups reports whether the profile declares groups "mirror",
// which reserves the type group in its store and mirrors nothing.
func (a *AuthorizationRequirement) MirrorsGroups() bool {
	return a != nil && a.Groups == AuthorizationGroupsMirror
}

// AuthorizationGroupsMirror is requires.services.authorization.groups'
// one value.
const AuthorizationGroupsMirror = "mirror"

// HandsOverRoles reports whether the profile declares roles "handOver".
func (a *AuthorizationRequirement) HandsOverRoles() bool {
	return a != nil && a.Roles == AuthorizationRolesHandOver
}

// AuthorizationRolesHandOver is requires.services.authorization.roles' one
// value.
const AuthorizationRolesHandOver = "handOver"

// AuthorizationTuple is one relation between a user and an object, as
// OpenFGA writes it: user:acme/123 is viewer of project:42.
type AuthorizationTuple struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	User string `json:"user"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Relation string `json:"relation"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Object string `json:"object"`
}

// PartnersRequirement declares a component's part in the partner relations of
// its tenant's realm (Tenant spec.partners, AD-17).
//
// For a component that calls or accepts, the platform makes, in the tenant's
// realm, the client partner-<profile>, authenticated by the component's
// Kubernetes service account token (federated client authentication: no
// secret), and writes the Secret partners-<profile> in the tenant's namespace
// (PARTNER_CLIENT_ID, PARTNER_TOKEN_URL, PARTNER_TOKEN_AUDIENCE). The
// component mounts a projected service account token with that audience and
// presents it as its client assertion.
//
// Commission is half of a grant, as the rights check's key is: the tenant
// whose partners are changed names the component in spec.partnerCommissioners.
// With both, the component's own key (the Secret rights-check-<component>,
// RIGHTS_CHECK_KEY, beside the director's address DIRECTOR_URL) admits it at
// the director for that tenant's receiving partners and nothing else.
type PartnersRequirement struct {
	// Call names the tenant's partners the component asks assertions towards
	// (standard token exchange, scope partner-<name>): a person's token in,
	// a token for the partner out, with the person's pairwise subject only.
	// Naming a partner here is what puts the component on that partner's
	// list.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Call []string `json:"call,omitempty"`

	// Accept says the component takes partners' assertions, turning each into
	// the linked local account by the JWT authorization grant, for every
	// partner the tenant accepts.
	// +optional
	Accept bool `json:"accept,omitempty"`

	// Commission says the component asks the director to add receiving
	// partners to the tenants that name it, or to take them away.
	// +optional
	Commission bool `json:"commission,omitempty"`

	// ServiceAccount is the Kubernetes service account the component's pods
	// run as; its token is the client's credential. Default: the profile's
	// name.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ServiceAccount string `json:"serviceAccount,omitempty"`
}

// PersonSecretsRequirement declares that a component keeps secrets of
// people with the confidant (docs/security/secrets.md).
//
// The component is given a key of its own and the confidant's address, in
// the Secret rights-check-<component> (RIGHTS_CHECK_KEY, CONFIDANT_URL), and
// the confidant is told the key's digest. With the key the component reads,
// replaces and removes its own entries of the people of its own tenant, and
// no other component's. The first entry it keeps for a person needs a token
// of that person as well: the one the front door hands the component's own
// page for them (an exposure with exchangeToken).
//
// It requires trustTier platform: a secret kept for a person opens what
// that person may reach somewhere else.
type PersonSecretsRequirement struct{}

// VouchingRequirement declares that a component vouches for people at the
// tenant's realm (RFC 7523, the JWT authorization grant).
//
// The platform then, for each install:
//
//   - issues the component a signing key and enters it in the tenant's
//     realm as a trusted issuer, under the alias vouch-<profile>, with the
//     key's public half;
//   - gives it a client of the realm to ask with, vouch-<profile>, which can
//     do nothing else, and which may ask for the scope of any app of the
//     tenant that has one (app-<profile>, which makes that app the token's
//     audience);
//   - delivers the client's secret and what the component has to know in the
//     Secret vouching-<profile> of the tenant's namespace (VOUCHING_ISSUER,
//     VOUCHING_CLIENT_ID, VOUCHING_CLIENT_SECRET, VOUCHING_TOKEN_URL), and the
//     signing key in the Secret vouching-key-<profile> beside it
//     (VOUCHING_SIGNING_KEY, VOUCHING_KEY_ID), both kept current, which the
//     component mounts as files and reads when it uses them;
//   - gives it the component's own key (the Secret rights-check-<profile>),
//     as for requires.services.rights.
//
// The realm issues a token only for a person who is linked to that issuer.
// Nothing here links anybody: a person is linked on a request that carries
// that person's own token, and unlinked on theirs, an administrator's, or
// the component's own. So the people a component can speak for are the
// people who said so.
//
// A component that can obtain a person's token for any app of the tenant is
// of platform trust.
//
// A component that only exchanges the token of a person who is present
// (exchange, below) signs no statements and names no keys. It is given the
// client and the Secret, without VOUCHING_ISSUER and without a key, and is
// not entered as an issuer: the realm believes nothing it says about anybody.
// +kubebuilder:validation:XValidation:rule="has(self.keys) || (has(self.exchange) && self.exchange)",message="vouching.keys is required: only a component that does nothing but exchange a present person's token (exchange: true) may leave it out"
// +kubebuilder:validation:XValidation:rule="has(self.keys) || !has(self.director) || size(self.director) == 0",message="vouching.director needs vouching.keys: a token for the director is obtained with a signed statement"
// +kubebuilder:validation:XValidation:rule="has(self.keys) || !has(self.homes) || !self.homes",message="vouching.homes needs vouching.keys: a person's token for a home is obtained with a signed statement"
// +kubebuilder:validation:XValidation:rule="has(self.keys) || !has(self.consent) || self.consent == ''",message="vouching.consent needs vouching.keys: a person is linked to a component that signs statements"
type VouchingRequirement struct {
	// Keys says the component signs statements about people, with a key
	// the platform issues it: written "keys: {}". Left out only by a
	// component that exchanges and does not vouch.
	// +optional
	Keys *VouchingKeys `json:"keys,omitempty"`

	// Director names what a token the component obtains for a person may do
	// at the platform's own API, beside the apps: plans-read reads the
	// cluster's plans, its tenants and their billed intervals, plans-apply
	// also moves a tenant to another plan, never forced. The person's own
	// relations are asked on every call as well, so a component never does
	// more than the person may. Given only to a component placed in the
	// platform tenant, whose realm the cluster's administrators sign in at;
	// anywhere else it is ignored.
	// +optional
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	Director []DirectorScope `json:"director,omitempty"`

	// Exchange lets the component's client also exchange a person's own
	// token for one valid at a single app (RFC 8693), for the same scopes it
	// may ask for when it vouches. The realm exchanges a token only for a
	// client the token names, and only a token entry that says so
	// (exchangedBy on the entry) names this one. So what the component can
	// exchange is what came in through such an entry: a person present, who
	// connected a program and need not be linked.
	//
	// A certified component that calls a home as the person
	// (integrations[].asPerson) and names no keys exchanges too, and only
	// this: the token the edge hands it on an entry that says exchangeToken
	// also names its client, and its client is given the scopes of the homes
	// granted to it and no other. It reaches a home for a person who is
	// signed in and at its address, and for nobody else.
	// +optional
	Exchange bool `json:"exchange,omitempty"`

	// Homes gives the component's client the scopes of the tenant's homes
	// (home-<profile> for the provider of calendar-store, contacts-store and
	// file-store), and has the people who sign in to an app that declares
	// homeSync linked to it: what the platform's home sync acts with. It
	// needs keys, and trustTier platform as all vouching for any app does.
	// +optional
	Homes bool `json:"homes,omitempty"`

	// Consent names the profile of the component whose page asks people
	// whether this one may speak for them, where that is not this
	// component's own page. A person is then linked to this component also
	// on a request to the registrar that carries the token the front door
	// made out to the named component for that person (exposure
	// exchangeToken): the token the page holds while the person is on it.
	// It links the person the token names and nobody else, and opens no
	// other route. It counts while the named component is installed in the
	// same tenant, at trustTier platform, with such an exposure.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Consent string `json:"consent,omitempty"`
}

// DirectorScope is one thing a vouched token may do at the director.
// +kubebuilder:validation:Enum=plans-read;plans-apply
type DirectorScope string

const (
	// DirectorScopePlansRead reads the cluster's plans, its tenants and
	// their billed intervals.
	DirectorScopePlansRead DirectorScope = "plans-read"
	// DirectorScopePlansApply moves a tenant to another plan.
	DirectorScopePlansApply DirectorScope = "plans-apply"
)

// VouchingKeys declares that a component signs statements. It names nothing:
// the platform issues the key, one per component and tenant, and gives its
// public half to the tenant's realm. The component reads the private half
// from its Secret vouching-key-<profile> (VOUCHING_SIGNING_KEY, PKCS #8 in PEM,
// ECDSA on P-256), signs with ES256 and names the key by VOUCHING_KEY_ID. It
// makes no key of its own and publishes none.
type VouchingKeys struct{}

// RightsRequirement declares that a component asks the platform one question:
// may this person use that app of the component's own tenant. Being present
// is the declaration.
//
// It is for a component that acts for a person who has no session at the
// edge at that moment, and which would otherwise need the authorization
// store's own credential. The component receives the address the question is
// answered at and a key of its own -- random, per tenant and component -- in
// the Secret rights-check-<component> of the tenant's namespace
// (RIGHTS_CHECK_URL, RIGHTS_CHECK_KEY). The key is good for that question
// about that tenant, and for nothing else: it cannot write, cannot list and
// cannot name another tenant's app.
//
// The answer says who in the tenant may use what, so the requirement is for
// a profile of platform trust.
// LogDestinationRequirement names where a component of the platform tenant
// takes the platform's log forwarder (spec.logForwarding.destination of the
// Cluster claim), so that the records never leave the cluster.
//
// The platform then does two things for that one Service and port: it issues
// the Service's names (<service>.<namespace>.svc and .svc.cluster.local) a
// serving certificate from the internal CA, delivered as the Secret
// log-destination-tls-<profile> in the component's namespace (tls.crt,
// tls.key, ca.crt), which the forwarder trusts; and it admits the forwarder's
// pods to that port of the component's pods, and nothing else of the kernel.
// A cluster has one log destination: a second component declaring it is
// held with a condition saying which one is.
//
// Honored for a component of platform trust in the platform tenant only;
// anywhere else the declaration does nothing.
type LogDestinationRequirement struct {
	// Service is the name of the component's Service the forwarder is sent
	// to.
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	Service string `json:"service"`
	// Port is the port that Service and its pods serve HTTPS on, the same
	// number on both: it is the pods' port the network admits.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

type RightsRequirement struct {
	// Audit lets the same key ask three more questions, for a person of the
	// platform tenant: may they audit the cluster (cluster#can_audit), may
	// they configure it (cluster#can_configure), which keeps the evidence's
	// own settings from its readers, and may they read one tenant's evidence
	// (tenant#can_read_evidence, which the cluster's auditors and that
	// tenant's auditor hold). It is for the
	// service that keeps the evidence and the console that shows it, and is
	// honored for a component of the platform tenant only: anywhere else
	// the key asks the app question alone.
	// +optional
	Audit bool `json:"audit,omitempty"`
	// BreakGlass lets the same key ask one question more, for a person of
	// the platform tenant: do they hold break_glass on the cluster now
	// (cluster#break_glass): named on the Cluster claim, until their
	// expiresAt. It is for a component that hands such a
	// person a short-lived credential, and is honored for a component of the
	// platform tenant only, as Audit is.
	// +optional
	BreakGlass bool `json:"breakGlass,omitempty"`
}

// LLMRequirement declares that a component uses the platform's model gateway.
// Being present is the declaration.
//
// The gateway speaks the OpenAI API. The component receives its base address
// and a key of its own -- made in the vault per tenant and component, derived
// from the cluster's master password in derived mode and random otherwise, never
// from their names alone -- in the Secret llm-credentials-<component> of the
// tenant's namespace (OPENAI_API_BASE, OPENAI_API_BASE_URL, OPENAI_API_KEY),
// and, where its chart takes them as values, through valueMapping.llm.
//
// It is served for an app a tenant installs, and for a component the
// platform places on tenants itself (defaultForTenants, defaultForPlatform,
// defaultWhereStoreOffered) when its profile is of platform trust.
//
// On a cluster that runs no model gateway the requirement cannot be met, and
// the component waits and says so, as it does for a database that is not
// there -- unless the requirement is optional.
type LLMRequirement struct {
	// Optional means the component runs without the gateway. While the
	// cluster serves no models, or the component's key is not delivered yet,
	// it is released all the same: without credentials and without a network
	// path to the gateway. When the key arrives the component is rendered
	// again with it.
	//
	// A component the platform places on tenants itself is told so through
	// valueMapping.llm.availableKey. An app a tenant installs is given
	// neither valueMapping.llm.baseUrlKey nor apiKeyKey until then, so its
	// chart's defaults for the two are what say there is no gateway.
	// +optional
	Optional bool `json:"optional,omitempty"`
}

// IdentityRequirement says how the app signs people in: with an OIDC client
// of its own, with a SAML client of its own, or -- for an app that can do
// neither -- through the platform's sign-in sidecar.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sidecar) || (!has(self.oidc) && !has(self.saml))",message="identity.sidecar signs people in for an app that can do neither OIDC nor SAML itself: it cannot be declared beside identity.oidc or identity.saml"
type IdentityRequirement struct {
	// OIDC describes the OIDC client to register in the tenant's Keycloak realm.
	// When set, the composition emits a Client CR so every newly deployed tenant
	// automatically gets the correct Keycloak client without manual setup.
	// Leave unset for apps whose Keycloak client is managed externally
	// (e.g. kernel-realm clients managed via keycloak-config).
	// +optional
	OIDC *OIDCClientSpec `json:"oidc,omitempty"`

	// SAML describes the SAML client to register in the tenant's Keycloak realm.
	// +optional
	SAML *SAMLClientSpec `json:"saml,omitempty"`

	// Sidecar signs people in through the platform's sign-in sidecar.
	// +optional
	Sidecar *SignInSidecarSpec `json:"sidecar,omitempty"`
}

// SignInSidecarSpec declares that an app's people are signed in by the
// platform's sign-in sidecar: for an app that, in the edition installed,
// speaks neither OIDC nor SAML, so that a person who is signed in at the
// platform opens it and is in -- with no second sign-in and no password.
//
// Declaring it is all a profile does. The platform then, for each install:
//
//   - registers the sidecar as a SAML service provider in the tenant's realm,
//     under a name and with the one address it derives from where the app
//     answers. A profile states neither;
//   - runs the sidecar beside the app, told where the realm is, and gives it
//     the handler from the profile's bundle;
//   - routes two paths of the app's own host to it: /sso/login, behind the
//     front door like the rest of the app, and /sso/acs, which the realm
//     posts its answer to and which therefore takes no session;
//   - opens the sidecar's network paths: to the realm's certificate, and to
//     what is declared below, and to nothing else;
//   - removes all of it with the app.
//
// The handler is the app's part: the code that makes a session in this app
// for the person the sidecar names. It is the ConfigMap
// "<profile>.sign-in-handler" of the profile's bundle (key handler.js, label
// gentianos.io/asset: sign-in-handler), so the install's digest covers it. A
// handler holds whatever is declared here, which is why it runs only from a
// bundle the install is pinned to, and never from a tenant's own catalog.
//
// Who may use the app is not decided here. A sign-in begins on /sso/login,
// which only a person the front door admits to this app reaches.
type SignInSidecarSpec struct {
	// Exposure names the gateway entry people open the app at: the sidecar's
	// two paths are on that entry's host. It may be omitted when the profile
	// has exactly one gateway entry with authMode oidc.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Exposure string `json:"exposure,omitempty"`

	// EntryPaths are paths of the app that lead to the sign-in instead of to
	// the app: its front page, and the address of its own sign-in form.
	// Matched exactly, and only for a page load; a request the app's own page
	// makes in the background is the app's to deal with. The page a handler
	// sends a person to after signing them in must not be among them, and
	// neither may a path under /sso/ or /oauth2/, which are the sign-in's own:
	// the operator holds an install whose profile names one.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:items:Pattern=`^/[A-Za-z0-9._~/-]*$`
	EntryPaths []string `json:"entryPaths,omitempty"`

	// Database gives the handler the app's own database: where it is and the
	// app's own login to it, as DB_HOST, DB_PORT, DB_NAME, DB_USER and
	// DB_PASSWORD, and the network path to that server. The profile must
	// declare requires.services.database.
	// +optional
	Database bool `json:"database,omitempty"`

	// Secrets gives the handler secrets of this app, by the names they have
	// under spec.secrets.generated: each as SECRET_<NAME>, the name in upper
	// case. An app's session-signing key is the usual one. A name that is not
	// under spec.secrets.generated holds the install: what is read is always
	// this app's own vault path, so no name reaches another app's secret.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=64
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9_]+$`
	Secrets []string `json:"secrets,omitempty"`

	// AppPort lets the handler call the app itself inside the cluster: it
	// is the port the app's pods listen on, and the network path is opened
	// to that port of the app's own pods. The handler is told where the app
	// is as APP_URL -- the Service and port the exposure routes to, which
	// need not carry the same number. Such a call does not pass the front
	// door.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	AppPort int32 `json:"appPort,omitempty"`
}

// SAMLClientSpec describes a SAML client to be registered in the tenant's Keycloak realm.
type SAMLClientSpec struct {
	// EntityID is the SAML Service Provider Entity ID registered in Keycloak.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	EntityID string `json:"entityId"`

	// ACSURL is the SAML Assertion Consumer Service URL for the auth callback.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ACSURL string `json:"acsUrl"`
}

// OIDCClientSpec describes an OIDC client to be registered in the tenant's
// Keycloak realm by the Crossplane composition. Adding this block to an
// profile is all that is needed to get automatic client registration for
// any new app — no manual Keycloak setup required per tenant.
//
// +kubebuilder:validation:XValidation:rule="!has(self.backchannelLogoutUrl) || self.backchannelLogoutUrl.size() == 0",message="backchannelLogoutUrl is withdrawn: declare backchannelLogout (exposure and path) instead. The platform builds the address from the entry's own Service inside the cluster; a profile no longer names one"
type OIDCClientSpec struct {
	// ClientID is the OIDC client identifier registered in Keycloak.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ClientID string `json:"clientId"`

	// Name is the human-readable display name shown in the Keycloak admin UI.
	// Defaults to ClientID when empty.
	// +optional
	Name string `json:"name,omitempty"`

	// AccessType controls whether the client requires a shared secret
	// (CONFIDENTIAL, for server-side apps) or relies on PKCE without a secret
	// (PUBLIC, for SPAs and mobile apps). Defaults to PUBLIC.
	// +optional
	// +kubebuilder:validation:Enum=PUBLIC;CONFIDENTIAL
	// +kubebuilder:default=PUBLIC
	AccessType string `json:"accessType,omitempty"`

	// RedirectURIs lists the valid OAuth2 redirect URIs for the authorization
	// code flow. Supports ${TENANT_DOMAIN} substitution.
	// +optional
	RedirectURIs []string `json:"redirectUris,omitempty"`

	// PostLogoutRedirectURIs lists the allowed post-logout redirect URIs.
	// Supports ${TENANT_DOMAIN} substitution.
	// +optional
	PostLogoutRedirectURIs []string `json:"postLogoutRedirectUris,omitempty"`

	// BackchannelLogoutURL is withdrawn and refused: declare BackchannelLogout
	// instead.
	//
	// It was an address of the profile's own writing, which the realm then
	// posted a logout token to when a person signed out. Two things were
	// wrong with that. Every profile wrote the app's public address, where
	// every path is behind a session, so the realm's own request was answered
	// with a redirect to the sign-in and never arrived. And it let a
	// catalog entry make the identity provider send a request to any
	// address at all, inside the cluster or outside it.
	//
	// The field stays in the definition so that a profile which still
	// carries it is refused and told why, where an unknown field would be
	// dropped without a word.
	// +optional
	BackchannelLogoutURL string `json:"backchannelLogoutUrl,omitempty"`

	// BackchannelLogout says where in the app the realm tells it that a
	// person signed out (OpenID Connect Back-Channel Logout).
	// +optional
	BackchannelLogout *BackchannelLogoutSpec `json:"backchannelLogout,omitempty"`

	// DirectAccessGrantsEnabled enables the Resource Owner Password Credentials
	// grant (legacy / CLI apps). Defaults to false.
	// +optional
	DirectAccessGrantsEnabled bool `json:"directAccessGrantsEnabled,omitempty"`

	// Audiences are names the access tokens of this client carry in aud,
	// beside what Keycloak puts there itself: the name a service the app
	// hands its tokens to checks for.
	//
	// It is a grant: a service that checks for a name accepts every token
	// that carries it. So a name is the app's own -- the profile's name, a
	// dash and a label of the app's choosing, e.g. "example-api" for the
	// profile "example" -- and is never the name of anything else: not one
	// beginning with "gentian", which is how the platform's own services are
	// named, not a kernel service's or a Keycloak client's of the realm's own,
	// and not another profile's (the operator holds an install that would).
	// Each name is put in the access token alone, not in the ID token, by a
	// mapper on this client that goes when the name is no longer declared.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	Audiences []TokenAudience `json:"audiences,omitempty"`

	// RequestParameter binds an authorization-request parameter of this
	// client's sign-ins to where the code is delivered, and puts it in the
	// access token: for an app whose one client serves many places, each
	// with a callback address of its own that is computed from the request.
	// See OIDCRequestParameterSpec.
	// +optional
	RequestParameter *OIDCRequestParameterSpec `json:"requestParameter,omitempty"`

	// OIDCPackRef selects a pack entry from an OIDCPackCatalog CR when the
	// pack key differs from clientId. When empty, clientId is used as the pack key.
	// +optional
	OIDCPackRef string `json:"oidcPackRef,omitempty"`
}

// TokenAudience is a name an app's access tokens carry in aud: one DNS label,
// and none of the platform's own (see OIDCClientSpec.Audiences).
//
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=63
// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
// +kubebuilder:validation:XValidation:rule="!self.startsWith('gentian')",message="an audience may not begin with gentian: the platform's own services are named so, and a token naming one would be accepted by it"
type TokenAudience string

// OIDCRequestParameterSpec declares one parameter the app sends on its
// authorization requests, what it may be, and the one address the code for
// such a request may be delivered to, computed from it:
//
//	requestParameter:
//	  name: tenant_url
//	  pattern: 'https://(?<host>[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+)'
//	  redirectUri: 'https://store.${host}/oauth/callback'
//	  claim: tenant_url
//
// The realm then, for this client:
//
//   - refuses an authorization request, with an error page and no redirect,
//     unless it carries the parameter once, the value matches the pattern as
//     a whole, and redirect_uri is, character for character, redirectUri
//     with each ${group} replaced by that named group of the match. A
//     request object or a pushed request is refused too: what it carries is
//     not what was checked;
//   - accepts any https redirect address for it otherwise -- the client is
//     registered with https://* and narrowed by that refusal, which is
//     registered first: until the realm has the refusal, the client has no
//     such address;
//   - puts the value in the access token as claim, at the exchange of a code
//     only, and only when the redirect_uri of that exchange -- which the
//     realm has checked is the code's -- is the one computed from the value.
//     A token got any other way, by a refresh among them, does not carry it,
//     so the client is issued no refresh token.
//
// Both halves are the platform's Keycloak extension (gentian-request-bound-
// redirect, gentian-request-parameter-mapper), and both fail closed: an
// extension that is not there issues no token with the claim, and a service
// that requires the claim then accepts none.
//
// The pattern is a regular expression in the syntax Go and Java share --
// named groups as (?<name>...), no back-references, no look-around -- and is
// matched against at most 512 characters, with a bound on the work.
type OIDCRequestParameterSpec struct {
	// Name is the parameter, as the app sends it on the authorization request.
	// Not one of OAuth's or OpenID Connect's own: the operator holds an
	// install that names one.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]*$`
	Name string `json:"name"`

	// Pattern is what the value must be, matched as a whole.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Pattern string `json:"pattern"`

	// RedirectURI is the one address a code for the request is delivered to:
	// https, with at least one ${group} for a named group of the pattern's
	// match, and no wildcard, query or fragment.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^https://[^*?#\s]*\$\{[^*?#\s]+$`
	RedirectURI string `json:"redirectUri"`

	// Claim is the access-token claim the value is put in. Omitted, the
	// value is checked and bound to the redirect address but not put in the
	// token. Not a claim Keycloak or JWT already gives a meaning: the
	// operator holds an install that names one.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]*$`
	Claim string `json:"claim,omitempty"`
}

// BackchannelLogoutSpec declares where an app with its own OIDC client is
// told that a person signed out.
//
// When a person signs out at the platform, the realm ends its session and
// posts a logout token -- a JWT it signs, naming the client, the person and
// the session -- to every client of that session which registered an address
// for it. The app checks the token and ends its own session for that person,
// which otherwise outlives the sign-out: the next person at the same browser
// would open the app as the one before.
//
// A profile states a path and which of its entries the path belongs to. It
// states no address. The platform builds one from the entry's own backend:
//
//	http://<backend.service>.<the component's namespace>.svc.cluster.local:<backend.port><path>
//
// So the realm calls the app inside the cluster, server to server, at the
// app's own Service. It does not call the app's public address, where the
// front door would ask the realm for a session it does not have; and it can
// be made to call nothing but the Service this component's own entry routes
// to -- no other namespace, no address outside the cluster.
//
// Nothing is opened for it. The realm's namespace is already admitted to a
// tenant's pods, and the path is no more public than before.
//
// What the app has to do is its own, and the profile's author checks it: the
// app must verify the token's signature against the realm's keys, its issuer,
// that its audience is this client, and that it carries the back-channel
// logout event, before it ends a session. An app that ends a session on an
// unverified token lets whoever can reach that path sign people out -- never
// in -- so say in the profile's customization record what the app checks.
//
// The realm posts once, when a person signs out or an administrator ends
// their session. It does not post again if the app did not answer, and not
// when a session merely runs out.
type BackchannelLogoutSpec struct {
	// Exposure names the entry of this profile (spec.expose) whose backend
	// the path is served by. The entry must route to this component's own
	// Service: one that names another component's (backend.component) is
	// refused, and so is a name the profile has no entry for.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Exposure string `json:"exposure"`

	// Path is the app's back-channel logout endpoint: a plain path. One or
	// more segments of letters, digits, "_", "~" and "-", which may have
	// single dots inside them. So no query and no fragment, no empty segment
	// ("//", which begins a host), no ".." and no segment that begins or ends
	// with a dot, and nothing else that could be read as part of an address.
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^(/[A-Za-z0-9_~-]+(\.[A-Za-z0-9_~-]+)*)+/?$`
	Path string `json:"path"`
}

// DefaultDatabaseConnectionLimit is the most connections an app's account
// holds on a shared database server when its profile names no
// connectionLimit. A tenant app's pools rarely need more: a request worker
// holds one or two, and the shared servers take 400 (PostgreSQL) and 151
// (MariaDB) in all.
const DefaultDatabaseConnectionLimit int32 = 25

// DatabaseRequirement specifies a relational database need.
type DatabaseRequirement struct {
	// Engine selects the database engine. Defaults to postgresql.
	// +optional
	// +kubebuilder:default=postgresql
	Engine DatabaseEngine `json:"engine,omitempty"`

	// ConnectionLimit is the most connections the app's account may hold at
	// once on the shared server, which every tenant's apps use. Unset is
	// DefaultDatabaseConnectionLimit; a profile raises it for an app whose
	// pools need more, within the maximum.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	ConnectionLimit *int32 `json:"connectionLimit,omitempty"`
	// AllowDynamicDatabaseCreation lets the app create databases of its own at
	// runtime. Ask for it only when creating databases is what the app is for
	// (a data explorer, say); an app that merely stores its own state must not.
	//
	// On postgresql the app's role is given CREATEDB. Databases created this
	// way are the app's by ownership: the app role owns each one it made, so
	// an export copies them, a restore puts them back and a purge drops them
	// with the role. They are not otherwise governed — the tenant chooses the
	// names, and they do not appear in the catalog's provisioning model.
	//
	// On mariadb a database has no owner and the server is shared by every
	// tenant, so the app's databases are the ones named for it: the app may
	// create, use and drop databases whose name is the name of its
	// provisioned database followed by an underscore and anything —
	// "<database>_reports" — and no other. It is granted all privileges on
	// those names and on its provisioned database, and none on the server:
	// CREATE DATABASE under any other name is refused, as is any statement
	// that needs a global privilege. An app that names its databases itself
	// must therefore be configured, by the profile, to prefix them with
	// "<database>_"; one that cannot be is not installable with this field on
	// the shared server. Databases so named are exported, restored (under the
	// provisioned name of the tenant restored into) and purged with the
	// provisioned one. Provisioning refuses an app whose provisioned database
	// would itself lie under another app's prefix, or the reverse.
	//
	// Omitted is equivalent to false, which is also Go's zero value for bool —
	// left undefaulted at the schema level so profiles that omit it don't
	// permanently diff against GitOps tooling that applies CRD defaults
	// server-side.
	// +optional
	AllowDynamicDatabaseCreation bool `json:"allowDynamicDatabaseCreation,omitempty"`

	// SchemaPreference decides which schema the app's role resolves unqualified
	// table names against first.
	//
	// Default (app-schema) puts the per-tenant schema ahead of public, which is
	// what an app doing its own schema isolation expects. Apps whose migrations
	// create everything in public — and then look it up unqualified — need
	// public first, or the migration writes to one schema and the query reads
	// the other.
	//
	// This is declared rather than inferred: the platform cannot know an app's
	// migration behavior from its name, and matching on the name is how a
	// second app with the same need silently gets the wrong search_path.
	// +optional
	// +kubebuilder:validation:Enum=app-schema;public
	SchemaPreference SchemaPreference `json:"schemaPreference,omitempty"`

	// SchemaRoles are further accounts on the app's database, each the owner
	// of one schema there and with no right on anything else in it: for a
	// workload of the app that keeps state of its own and is to reach none of
	// the app's. The platform makes each account and its schema with the
	// app's, and exports, restores and purges the schema with the database.
	// The chart is handed an account through
	// package.valueMapping.database.schemaRoles. PostgreSQL only.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	SchemaRoles []DatabaseSchemaRole `json:"schemaRoles,omitempty"`
}

// DatabaseSchemaRole is one further account on an app's database, and the
// schema it owns.
type DatabaseSchemaRole struct {
	// Name is the schema's name, and what the account's name ends with. Not
	// the database's own name, nor public, nor one PostgreSQL keeps (pg_...).
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]{0,23}$`
	// +kubebuilder:validation:XValidation:rule="self != 'public' && self != 'information_schema' && !self.startsWith('pg_')",message="public, information_schema and names beginning with pg_ are PostgreSQL's own"
	Name string `json:"name"`

	// ConnectionLimit is the most connections the account may hold at once.
	// Unset is DefaultDatabaseConnectionLimit.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	ConnectionLimit *int32 `json:"connectionLimit,omitempty"`
}

// SchemaPreference selects the search_path order for an app's PostgreSQL role.
type SchemaPreference string

const (
	// SchemaPreferenceAppSchema resolves the app's own schema before public.
	// This is the default when unset.
	SchemaPreferenceAppSchema SchemaPreference = "app-schema"
	// SchemaPreferencePublic resolves public before the app's own schema.
	SchemaPreferencePublic SchemaPreference = "public"
)

// StorageRequirement specifies object storage and/or filesystem needs.
type StorageRequirement struct {
	// S3 requests a per-tenant S3 bucket from the platform's object store.
	// +optional
	S3 *S3Requirement `json:"s3,omitempty"`

	// Files requests WebDAV access to the tenant's file-storage service.
	// +optional
	Files *FilesRequirement `json:"files,omitempty"`

	// Branding asks to read the cluster's brand images: the default desktop
	// background the cluster's Branding names. The component is given a key
	// that reads those images and can neither write nor list them, nor read
	// anything else in the store.
	// +optional
	Branding *BrandingStorageRequirement `json:"branding,omitempty"`
}

// BrandingStorageRequirement asks for read access to the brand's images. It
// has no options: the images are the cluster's, the same for every reader.
type BrandingStorageRequirement struct{}

// S3Requirement describes S3 storage needs.
type S3Requirement struct {
	// ObjectLock makes the bucket with S3 Object Lock, which cannot be
	// switched off again, and lets the app read and set the bucket's default
	// retention (GetBucketObjectLockConfiguration,
	// PutBucketObjectLockConfiguration). Nobody but the store's own
	// administrator may bypass a lock; the app is never given that right. A
	// purge keeps a bucket that still holds locked objects, and removes the
	// app's identity to it.
	// +optional
	ObjectLock bool `json:"objectLock,omitempty"`
}

// FilesRequirement describes WebDAV filesystem access needs.
type FilesRequirement struct {
	// Protocol is the access protocol. Currently only webdav is supported.
	// +kubebuilder:validation:Enum=webdav
	// +kubebuilder:default=webdav
	Protocol string `json:"protocol,omitempty"`

	// Capabilities lists the required access capabilities.
	// +optional
	// +kubebuilder:validation:Items:Enum=read;write
	Capabilities []string `json:"capabilities,omitempty"`
}

// CacheRequirement specifies a caching backend need.
type CacheRequirement struct {
	// Engine selects the caching backend. Defaults to redis.
	// +optional
	// +kubebuilder:default=redis
	Engine CacheEngine `json:"engine,omitempty"`
}

// MailRequirement specifies SMTP and/or IMAP needs.
type MailRequirement struct {
	// SMTP requests outbound mail (SMTP submission) credentials.
	// +optional
	SMTP *SMTPRequirement `json:"smtp,omitempty"`

	// IMAP requests inbound mail (IMAP) credentials.
	// +optional
	IMAP *IMAPRequirement `json:"imap,omitempty"`
}

// SMTPRequirement declares that an app sends mail. It carries nothing.
//
// It had auth and port, and neither was ever read — not by the operator, not by
// any Composition. They also asked the wrong party: the mechanism a server
// accepts and the port it listens on are the platform's to know, and an app
// asserting "587, plain" is asserting something it cannot verify and would be
// wrong about the moment the cluster changed. The values an app receives are
// mapped through valueMapping.smtp, which is where the app describes its own
// chart rather than the cluster's mail server.
//
// Empty on purpose, and a struct rather than a bool so a future field that is
// genuinely the app's to state — a required TLS level, say — has somewhere to
// go without changing every profile.
type SMTPRequirement struct{}

// IMAPRequirement declares that an app reads mail. The mail server's address
// is the cluster's, for the same reason as in SMTPRequirement.
type IMAPRequirement struct {
	// TokenSignIn declares that the app opens a person's mailbox with that
	// person's sign-in token (SASL XOAUTH2) instead of an app password.
	//
	// It is a grant, which is why it is said and never implied by imap: the
	// mail server accepts a token only when it carries the client scope
	// "mailbox" of the tenant's realm, which names the mail server in the
	// token's audience, and then for the mailbox of the person it was issued
	// to. Who is given the scope follows from this declaration alone:
	//
	//   - an app with a sign-in of its own (requires.services.identity.oidc):
	//     that client, as an optional scope, so a token opens a mailbox only
	//     when the app asked for "mailbox" at that sign-in;
	//   - a bridge, which has no client: the components that vouch for
	//     people in the tenant, which ask for it with the token they obtain
	//     for a call to this bridge. The bridge passes that token on.
	//
	// Served where the cluster runs its own mail server and the tenant has
	// mailboxes on it in a realm of its own; elsewhere it does nothing.
	// +optional
	TokenSignIn bool `json:"tokenSignIn,omitempty"`
}

// MCPRequirement describes a Model Context Protocol server endpoint. Nothing
// reads its fields yet (see ServiceRequirements.MCP).
type MCPRequirement struct {
	// Enabled says the component exposes the endpoint.
	// +kubebuilder:default=true
	Enabled bool `json:"enabled"`

	// Endpoint is the HTTP path where the app exposes its MCP server.
	// +optional
	// +kubebuilder:default=/mcp
	// +kubebuilder:validation:Pattern=`^/.*`
	Endpoint string `json:"endpoint,omitempty"`

	// Auth is the authentication method the endpoint expects.
	// +optional
	// +kubebuilder:validation:Enum=oidc;none
	// +kubebuilder:default=oidc
	Auth string `json:"auth,omitempty"`
}

// ChartRef references an upstream Helm chart.
// APIIntegration configures how an ApiProfile (deploymentMethod: api) reaches
// its backing external service. No workload pods are created; the operator only
// contributes catalog and portal metadata.
//
// +kubebuilder:validation:XValidation:rule="has(self.baseUrl) != has(self.backend)",message="an api names where it is answered once: baseUrl, or backend for a bridge"
type APIIntegration struct {
	// Runtime selects how the tenant reaches the external service.
	// redirect sends the browser to baseUrl (default).
	// proxy routes through a kernel API proxy (reserved for a later phase).
	// portal-proxy reverse-proxies requests through the portal BFF same-origin.
	// +optional
	// +kubebuilder:default=redirect
	// +kubebuilder:validation:Enum=redirect;proxy;portal-proxy
	Runtime APIIntegrationRuntime `json:"runtime,omitempty"`

	// BaseURL is the external service origin (e.g. https://service.example).
	// Every entry packaged as an api names one, except a bridge, which names
	// a backend.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^https?://.+`
	BaseURL string `json:"baseUrl,omitempty"`

	// Backend is the Service of the tenant a bridge is answered by: the
	// Service of the app it connects, which speaks the bridge's protocols
	// itself. Runtime, TenantBinding and Tile say nothing of such an entry.
	// +optional
	Backend *APIBackend `json:"backend,omitempty"`

	// TenantBinding declares how the tenant is identified to the external
	// service. tenant-domain appends the tenant effective domain as a query
	// parameter (default). none passes no tenant hint.
	// +optional
	// +kubebuilder:default=tenant-domain
	// +kubebuilder:validation:Enum=tenant-domain;none
	TenantBinding APIIntegrationTenantBinding `json:"tenantBinding,omitempty"`

	// Tile puts this entry on the desktop of whoever holds its relation.
	//
	// An entry that runs nothing has nothing to expose, so it cannot carry a
	// tile the way a component does, under an exposure with a backend. The
	// tile is here instead and leads straight to baseUrl: there is no host
	// of the cluster's in between, because a redirect through one would be a
	// route, a certificate and a session for the sake of a link.
	//
	// Read for runtime redirect only. The proxy runtimes put a host of the
	// cluster's in front of the service, and that host is what a tile of
	// theirs would name.
	// +optional
	Tile *ExposureTile `json:"tile,omitempty"`
}

// APIIntegrationRuntime selects how an ApiProfile reaches its external service.
// +kubebuilder:validation:Enum=redirect;proxy;portal-proxy
type APIIntegrationRuntime string

const (
	// APIIntegrationRuntimeRedirect sends the browser to the external baseUrl.
	APIIntegrationRuntimeRedirect APIIntegrationRuntime = "redirect"
	// APIIntegrationRuntimeProxy routes via a kernel API proxy (future phase).
	APIIntegrationRuntimeProxy APIIntegrationRuntime = "proxy"
	// APIIntegrationRuntimePortalProxy routes via the portal BFF proxy.
	APIIntegrationRuntimePortalProxy APIIntegrationRuntime = "portal-proxy"
)

// APIIntegrationTenantBinding declares how the tenant is identified to the
// external service.
// +kubebuilder:validation:Enum=tenant-domain;none
type APIIntegrationTenantBinding string

const (
	// APIIntegrationTenantBindingDomain appends the tenant effective domain.
	APIIntegrationTenantBindingDomain APIIntegrationTenantBinding = "tenant-domain"
	// APIIntegrationTenantBindingNone passes no tenant hint.
	APIIntegrationTenantBindingNone APIIntegrationTenantBinding = "none"
)

type ChartRef struct {
	// Repository is the OCI repository URL (e.g., oci://registry.example.com/charts).
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Repository string `json:"repository"`

	// Name is the chart name within the repository.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Version is the chart version to deploy.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version"`
}

// ValueMapping declares which Helm value keys receive kernel-provided values.
// The orchestrator validates this schema at admission time and uses it to
// render ExternalSecret targets and Helm values.
type ValueMapping struct {
	// OIDC maps OIDC provider values to Helm keys.
	// +optional
	OIDC *OIDCValueMapping `json:"oidc,omitempty"`

	// Database maps database connection values to Helm keys.
	// +optional
	Database *DatabaseValueMapping `json:"database,omitempty"`

	// S3 maps object storage values to Helm keys.
	// +optional
	S3 *S3ValueMapping `json:"s3,omitempty"`

	// Cache maps caching backend values to Helm keys.
	// +optional
	Cache *CacheValueMapping `json:"cache,omitempty"`

	// LLM maps the model gateway's address and the component's key to Helm
	// keys, for a component that declares requires.services.llm.
	// +optional
	LLM *LLMValueMapping `json:"llm,omitempty"`

	// Branding tells the chart where its key to the brand's images is, for a
	// component that declares requires.services.storage.branding.
	// +optional
	Branding *BrandingValueMapping `json:"branding,omitempty"`

	// SMTP maps mail submission values to Helm keys.
	// +optional
	SMTP *SMTPValueMapping `json:"smtp,omitempty"`

	// IMAP maps mail access values to Helm keys.
	// +optional
	IMAP *IMAPValueMapping `json:"imap,omitempty"`

	// Volumes names where this chart takes extra pod volumes and mounts, for
	// charts that do not use the conventional extraVolumes/extraVolumeMounts.
	// Used when the platform has to mount something into the app itself, such as
	// the staging CA trust bundle.
	// +optional
	Volumes *VolumeValueMapping `json:"volumes,omitempty"`

	// Integrations maps optional integration credentials to Helm keys,
	// keyed by the contract name.
	// +optional
	Integrations map[string]IntegrationValueMapping `json:"integrations,omitempty"`

	// Platform maps the facts of the cluster a component runs in to Helm keys:
	// which zone it is served in, which realm signs that zone's tokens, where
	// the director answers. These are not requirements the platform fulfils
	// on the component's behalf, like a database; they are things every
	// component behind the edge has to be told and none can discover.
	//
	// Declared per profile rather than handed to one profile by name. The
	// desktop used to receive exactly these values through a special case
	// keyed on its annotation, which meant no second component could be built
	// from the app template and put behind the edge without another special
	// case. A profile that names no key here receives nothing, which is what
	// a component with no exposure wants.
	// +optional
	Platform *PlatformValueMapping `json:"platform,omitempty"`
}

// PlatformValueMapping names where a chart takes the facts of the cluster it
// runs in. Every field is a dot-notation Helm value path; an empty field is
// simply not set. The values themselves are the operator's to know: nothing
// here is configurable, only where it lands.
type PlatformValueMapping struct {
	// IssuerKey receives the zone's OIDC issuer, the realm on the identity
	// provider whose tokens the edge forwards. A backend verifies the
	// forwarded token against it and nothing else.
	// +optional
	IssuerKey string `json:"issuerKey,omitempty"`
	// JWKSBaseKey receives the identity provider's base address inside the
	// cluster, where a backend fetches the realm's signing keys
	// (<base>/realms/<realm>/protocol/openid-connect/certs). The issuer a
	// token must carry stays the one IssuerKey receives. Naming it opens
	// the component's egress to the identity provider's pods on that port,
	// and its pods are not given the issuer's public name to dial.
	// +optional
	JWKSBaseKey string `json:"jwksBaseKey,omitempty"`
	// ZoneClientIDKey receives the client id the edge holds the zone's session
	// with. Not the component's own client, which comes with the identity
	// requirement; this is the one whose token arrives on forwardToken routes.
	// +optional
	ZoneClientIDKey string `json:"zoneClientIdKey,omitempty"`
	// AudienceKey receives the audience the forwarded edge token carries, so
	// a backend can require it rather than accept any token the realm signs.
	// +optional
	AudienceKey string `json:"audienceKey,omitempty"`
	// DirectorURLKey receives the director's in-cluster URL. Only meaningful
	// on a platform-trust component that relays the forwarded token there;
	// naming it also opens the component's egress to the control namespace.
	// +optional
	DirectorURLKey string `json:"directorUrlKey,omitempty"`

	// UsherURLKey receives the usher's in-cluster URL: where a desktop asks,
	// with the person's own token, what that person may open. Naming it also
	// opens the component's egress to the control namespace, where the usher
	// runs.
	// +optional
	UsherURLKey string `json:"usherUrlKey,omitempty"`

	// CustodianURLKey receives the custodian's in-cluster
	// URL. Like DirectorURLKey it is more than a fact: naming it is what
	// opens the component's egress to the control namespace, because a
	// component that does not relay there has no business reaching it.
	//
	// The custodian holds no authority of its own -- every write
	// takes the caller's token and exchanges it for one OpenBao will accept
	// -- so a component that relays to it is passing the person through,
	// exactly as it does with the director.
	// +optional
	CustodianURLKey string `json:"custodianUrlKey,omitempty"`

	// RegistrarURLKey receives the registrar's in-cluster URL: where a
	// console relays, with the person's own token, the managing of a
	// tenant's people and what they hold. Like the two above, naming it is what
	// opens the component's egress to the control namespace.
	//
	// The registrar serves the paths the director served for people, so a
	// component that called the director for them changes the address and
	// nothing else.
	// +optional
	RegistrarURLKey string `json:"registrarUrlKey,omitempty"`
	// ClusterKey receives the id the director knows this cluster by.
	// +optional
	ClusterKey string `json:"clusterKey,omitempty"`
	// TenantKey receives the name of the tenant the component runs in.
	// +optional
	TenantKey string `json:"tenantKey,omitempty"`
	// KernelDomainKey receives the cluster's kernel domain.
	// +optional
	KernelDomainKey string `json:"kernelDomainKey,omitempty"`
	// RealmKey receives the name of the zone's realm.
	// +optional
	RealmKey string `json:"realmKey,omitempty"`
	// ZoneKindKey receives "kernel" for a component served in the kernel zone
	// and "tenant" otherwise. A component whose behavior differs between the
	// platform's own zone and a customer's decides that from this, rather
	// than from a list of capabilities the operator composes for it.
	// +optional
	ZoneKindKey string `json:"zoneKindKey,omitempty"`

	// DefaultLanguageKey receives the tenant's own language, as an ISO 639-1
	// code (AD-15). It is what a person sees before they have chosen one and
	// before any settings template has given them one — a German tenant's
	// people get a German desktop on their first sign-in rather than whatever
	// their browser happens to ask for.
	//
	// The tenant's language is the FIRST of the languages it declares, because
	// the order is the preference: a tenant listing de then en is saying it is
	// German-speaking and also serves English.
	// +optional
	DefaultLanguageKey string `json:"defaultLanguageKey,omitempty"`

	// CountryKey receives the tenant's country (spec.country), an ISO 3166-1
	// alpha-2 code in upper case, and the empty string while the tenant names
	// none.
	// +optional
	CountryKey string `json:"countryKey,omitempty"`

	// OrganizationKey receives who the tenant is, as one object: displayName,
	// legalName, country, languages (the first is the tenant's own),
	// currency, timeZone, fiscalYearStartMonth (1 when unset), address
	// (street, postalCode, city, region), website, email, phone, taxId and
	// registrationNumber. A field the tenant has not filled in is the empty
	// string, and complete is false until legal name, country, currency, time
	// zone and languages are all given. An app sets itself up from it; a
	// later change re-renders the values but should not rewrite what the app
	// already holds.
	// +optional
	OrganizationKey string `json:"organizationKey,omitempty"`

	// TimeZoneKey receives the tenant's time zone (spec.organization.timeZone),
	// an IANA name, for a chart that takes only the zone, such as a TZ
	// variable. While the tenant names none the key is not set, so the
	// profile's own value there stands.
	// +optional
	TimeZoneKey string `json:"timeZoneKey,omitempty"`

	// TenantUIDKey receives the tenant's unique id, its metadata.uid: the id
	// the usage statistics report names it by, and the one the store keys
	// its sign-in through the tenant's realm by. It never changes.
	// +optional
	TenantUIDKey string `json:"tenantUIDKey,omitempty"`

	// HostKey receives the host this component answers on in its zone: the
	// host of its first gateway entry, as the operator routes it. A component
	// that has to spell its own address -- a redirect address it states to a
	// service outside the cluster -- is told it rather than left to assemble
	// it from the tenant and the domain, which differs by tenancy mode.
	// +optional
	HostKey string `json:"hostKey,omitempty"`

	// StoreURLKey receives the base address of the App Store API this cluster
	// names (the Cluster claim's `spec.catalogue.storeUrl`), and the empty
	// string while the cluster offers no App Store: none is named, or license
	// reporting is off.
	//
	// Like the URL keys above it is more than a fact. A store is outside the
	// cluster, and so are the addresses its own metadata names, so naming this
	// key is what opens the component's pods a way out: TCP 443 to public
	// addresses, and only while a store is offered. That is why only a
	// platform-trust profile may name it.
	// +optional
	StoreURLKey string `json:"storeUrlKey,omitempty"`

	// DesktopURLKey receives the in-cluster address of the API of the
	// desktop in the component's own namespace, from the desktop profile's
	// "api" entry: http://<its Service>:<its port>. The component calls it
	// with the person's own token, and the desktop decides; what the App
	// Store app stores there is a tile the tenant chose.
	//
	// Like the URL keys above it is more than a fact. A tenant's namespace is
	// closed between pods too, so naming this key is what opens the
	// component's pods a way to the desktop's pods on that one port, and the
	// desktop's pods admit them on it. Nothing else of the desktop is opened,
	// and no other component. That is why only a platform-trust profile may
	// name it.
	// +optional
	DesktopURLKey string `json:"desktopUrlKey,omitempty"`

	// DesktopHostKey receives the host the desktop answers on in the
	// component's zone, from the desktop profile's first gateway entry, and
	// the empty string where there is no desktop. A component sends a person
	// back there after something it started for them in the desktop, at an
	// address the platform states rather than one a request names.
	//
	// Like the URL keys above it is more than a fact: naming it is also what
	// lets the desktop's API reach the component, in-cluster, on the ports of
	// the component's own gateway entries, so the desktop can call it with
	// the person's own token. Only a platform-trust profile may name it.
	// +optional
	DesktopHostKey string `json:"desktopHostKey,omitempty"`
}

// IntegrationValueMapping maps integration credentials to Helm chart keys.
type IntegrationValueMapping struct {
	// EndpointKey is the Helm value key for the integration's service endpoint URL.
	// +optional
	EndpointKey string `json:"endpointKey,omitempty"`
	// UserKey is the Helm value key for the integration username.
	// +optional
	UserKey string `json:"userKey,omitempty"`
	// PasswordKey is the Helm value key for the integration password.
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
	// ClientKey is the Helm value key for the id of the realm client a
	// program signs people in through, for a contract its provider answers
	// at a token entry (spec.provides[].entry). A name, not a credential.
	// +optional
	ClientKey string `json:"clientKey,omitempty"`
	// HomeScopeKey is the Helm value key for the scope the component asks
	// the tenant's realm a person's token for the home with, for a contract
	// it calls as the person (spec.integrations[].asPerson). The operator
	// sets it while the tenant's administrator grants the contract, and
	// leaves it out otherwise. A name, not a credential.
	// +optional
	HomeScopeKey string `json:"homeScopeKey,omitempty"`
}

// OIDCValueMapping maps OIDC provider values to Helm chart keys.
// All fields are dot-notation Helm value paths (e.g., "oidc.clientId").
// Deeply nested paths with special characters in keys must use bracket notation
// (e.g., `appsuite.core-mw.secretProperties["com.openexchange.oidc.clientSecret"]`).
type OIDCValueMapping struct {
	// IssuerKey is the Helm value key for the OIDC issuer URL.
	// +optional
	IssuerKey string `json:"issuerKey,omitempty"`
	// ClientIDKey is the Helm value key for the OIDC client ID.
	// +optional
	ClientIDKey string `json:"clientIdKey,omitempty"`
	// ClientSecretKey is the Helm value key for the OIDC client secret.
	// +optional
	ClientSecretKey string `json:"clientSecretKey,omitempty"`
	// ClientSecretOpenbaoPath overrides the default per-tenant OpenBao secret
	// path (gentian-os/tenants/{tenant}/apps/{app}/oidc) for reading the OIDC
	// client secret. Use this for apps that share a kernel-realm OIDC client
	// whose secret is stored at a fixed, non-per-tenant location.
	// Example: "gentian-os/kernel/apps/ox"
	// +optional
	ClientSecretOpenbaoPath string `json:"clientSecretOpenbaoPath,omitempty"`
	// ClientSecretOpenbaoProperty overrides the property name within the
	// OpenBao secret (default: "client-secret"). Only used together with
	// ClientSecretOpenbaoPath.
	// +optional
	ClientSecretOpenbaoProperty string `json:"clientSecretOpenbaoProperty,omitempty"`
}

// DatabaseValueMapping maps database connection values to Helm chart keys.
type DatabaseValueMapping struct {
	// HostKey is the Helm value key for the database host.
	// +optional
	// SecretNameKey receives the NAME of the Secret the platform wrote the
	// database credentials into, as a plain string, for a chart that consumes
	// it with envFrom or a secretKeyRef rather than taking each value apart.
	// This is the Pattern A shape the desktop and the app template use:
	// credentials are never chart values, and the chart is told only where
	// they are. HostKey below receives a structured reference instead, for
	// charts that take a host with a valueFrom; the two are not the same and
	// a chart wants one or the other.
	// +optional
	SecretNameKey string `json:"secretNameKey,omitempty"`
	HostKey       string `json:"hostKey,omitempty"`
	// PortKey is the Helm value key for the database port.
	// +optional
	PortKey string `json:"portKey,omitempty"`
	// NameKey is the Helm value key for the database name.
	// +optional
	NameKey string `json:"nameKey,omitempty"`
	// ReadNameKey is the Helm value key for the read-replica database name.
	// Useful for charts that expose separate read and write connection endpoints
	// (e.g. OX App Suite's global.mysql.readDatabase).
	// +optional
	ReadNameKey string `json:"readNameKey,omitempty"`
	// UserKey is the Helm value key for the database user.
	// +optional
	UserKey string `json:"userKey,omitempty"`
	// ReadUserKey is the Helm value key for the read-replica database user.
	// Useful for charts that expose separate read and write connection endpoints
	// (e.g. OX App Suite's global.mysql.auth.readUser).
	// +optional
	ReadUserKey string `json:"readUserKey,omitempty"`
	// PasswordKey is the Helm value key for the database password.
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
	// SchemaRoles hand the chart the further accounts the profile declares
	// (requires.services.database.schemaRoles). Host, port and database name
	// are the database's own, above.
	// +optional
	// +listType=map
	// +listMapKey=name
	SchemaRoles []SchemaRoleValueMapping `json:"schemaRoles,omitempty"`
}

// SchemaRoleValueMapping maps one schema role's values to Helm chart keys.
type SchemaRoleValueMapping struct {
	// Name is the schema role's name in requires.services.database.schemaRoles.
	Name string `json:"name"`
	// UserKey is the Helm value key for the account's name.
	// +optional
	UserKey string `json:"userKey,omitempty"`
	// PasswordKey is the Helm value key for the account's password.
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
	// SchemaKey is the Helm value key for the name of the schema the account
	// owns.
	// +optional
	SchemaKey string `json:"schemaKey,omitempty"`
}

// S3ValueMapping maps S3 object storage values to Helm chart keys.
type S3ValueMapping struct {
	// EndpointKey is the Helm value key for the S3 endpoint URL.
	// +optional
	EndpointKey string `json:"endpointKey,omitempty"`
	// BucketKey is the Helm value key for the bucket name.
	// +optional
	BucketKey string `json:"bucketKey,omitempty"`
	// AccessKeyKey is the Helm value key for the S3 access key ID.
	// +optional
	AccessKeyKey string `json:"accessKeyKey,omitempty"`
	// SecretKeyKey is the Helm value key for the S3 secret access key.
	// +optional
	SecretKeyKey string `json:"secretKeyKey,omitempty"`
	// RegionKey is the Helm value key for the S3 region.
	// +optional
	RegionKey string `json:"regionKey,omitempty"`
}

// CacheValueMapping maps caching backend connection values to Helm chart keys.
type CacheValueMapping struct {
	// HostKey is the Helm value key for the cache host.
	// +optional
	HostKey string `json:"hostKey,omitempty"`
	// PortKey is the Helm value key for the cache port.
	// +optional
	PortKey string `json:"portKey,omitempty"`
	// UserKey is the Helm value key for the cache ACL username. The kernel
	// provisions a per-app user and records it alongside the password, so profiles
	// should map this key rather than reconstructing the naming rule themselves.
	// Engines without per-app users (memcached) leave it unset.
	// +optional
	UserKey string `json:"userKey,omitempty"`
	// PasswordKey is the Helm value key for the cache password/ACL token.
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
}

// LLMValueMapping maps the model gateway's values to Helm chart keys.
type LLMValueMapping struct {
	// BaseURLKey is the Helm value key for the gateway's OpenAI-compatible
	// base address (it ends in /v1).
	// +optional
	BaseURLKey string `json:"baseUrlKey,omitempty"`
	// APIKeyKey is the Helm value key for the key the component presents.
	// For an app a tenant installs, which is given the key from the vault
	// through the Secret its sensitive values are read from. A component the
	// platform places on tenants itself is given its values inline in the
	// release, which is not a place for a key: such a profile names
	// SecretNameKey instead, and is refused if it names this.
	// +optional
	APIKeyKey string `json:"apiKeyKey,omitempty"`
	// SecretNameKey receives the NAME of the Secret the component's model
	// credentials are in (llm-credentials-<component>, in the component's
	// namespace; the key is under OPENAI_API_KEY), as a plain string, for a
	// chart that reads the key with a secretKeyRef or envFrom. The same shape
	// as database.secretNameKey: the key is never a chart value. Empty while
	// an optional requirement is not met. For a component the platform
	// places on tenants itself.
	// +optional
	SecretNameKey string `json:"secretNameKey,omitempty"`
	// AvailableKey receives true when the gateway's address and the
	// component's key are delivered, and false while an optional requirement
	// (requires.services.llm.optional) is not met. For a component the
	// platform places on tenants itself.
	// +optional
	AvailableKey string `json:"availableKey,omitempty"`
}

// BrandingValueMapping tells a chart where its key to the brand's images is.
// The key is never a chart value: the chart is told the NAME of the Secret it
// is in (branding-reader-<component>, in the component's namespace), whose
// keys are the BRANDING_S3_* names a chart takes with envFrom.
type BrandingValueMapping struct {
	// SecretNameKey receives the Secret's name, empty until it is there.
	// +optional
	SecretNameKey string `json:"secretNameKey,omitempty"`
	// AvailableKey receives true once the Secret is there, false before.
	// +optional
	AvailableKey string `json:"availableKey,omitempty"`
}

// SMTPValueMapping maps SMTP submission values to Helm chart keys.
type SMTPValueMapping struct {
	// HostKey is the Helm value key for the SMTP host.
	// +optional
	HostKey string `json:"hostKey,omitempty"`
	// PortKey is the Helm value key for the SMTP port.
	// +optional
	PortKey string `json:"portKey,omitempty"`
	// UserKey is the Helm value key for the SMTP username.
	// +optional
	UserKey string `json:"userKey,omitempty"`
	// PasswordKey is the Helm value key for the SMTP password.
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
}

// IMAPValueMapping maps IMAP access values to Helm chart keys.
type IMAPValueMapping struct {
	// HostKey is the Helm value key for the IMAP host.
	// +optional
	HostKey string `json:"hostKey,omitempty"`
	// PortKey is the Helm value key for the IMAP port.
	// +optional
	PortKey string `json:"portKey,omitempty"`
}

// SidecarValueMapping maps what the platform granted a sidecar to keys of the
// sidecar's chart.
type SidecarValueMapping struct {
	// OIDC maps the sidecar's OIDC client to Helm keys, as the app's own
	// valueMapping.oidc does.
	// +optional
	OIDC *OIDCValueMapping `json:"oidc,omitempty"`
}

// AppSidecarSpec declares a companion service deployed alongside the primary
// app by a purpose-built composition (for example a sidecar with its own ingress).
type AppSidecarSpec struct {
	// Name identifies the sidecar (e.g. "sidecar-meet"). OpenBao paths and OIDC jobs
	// use the synthetic app key {parentProfile}-{name} (e.g. "catalogue-test-app-sidecar-meet").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	Name string `json:"name"`

	// Chart references the sidecar Helm chart.
	Chart ChartRef `json:"chart"`

	// ServiceRequirements declares kernel services the sidecar needs.
	// +optional
	ServiceRequirements *ServiceRequirements `json:"kernelRequirements,omitempty"`

	// ValueMapping places what the platform granted the sidecar into its
	// chart's values, as package.valueMapping does for the app. Only OIDC: the
	// client kernelRequirements.identity.oidc asks for, read from
	// gentian-os/tenants/{tenant}/apps/{parent}-{name}/oidc.
	// +optional
	ValueMapping *SidecarValueMapping `json:"valueMapping,omitempty"`

	// AppSecrets are sidecar-internal secrets stored at
	// gentian-os/tenants/{tenant}/apps/{parent}-{name}/internal/{secret}.
	// +optional
	AppSecrets []AppSecret `json:"appSecrets,omitempty"`

	// ExtraValues are merged into the sidecar Helm release values.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraValues *runtime.RawExtension `json:"extraValues,omitempty"`

	// StableServiceName is the Kubernetes Service name the tenant ingress
	// reconciler routes to (e.g. "sidecar-web"). When set, the composition emits
	// a stable ClusterIP alias pointing at the sidecar release.
	// +optional
	StableServiceName string `json:"stableServiceName,omitempty"`

	// StableServicePort is the port on StableServiceName. Consumers (e.g. the
	// odoo-cb-base composition template) already apply their own `default 80`
	// fallback when this is omitted — left undefaulted at the schema level so
	// profiles that omit it don't permanently diff against GitOps tooling that
	// applies CRD defaults server-side.
	// +optional
	StableServicePort int32 `json:"stableServicePort,omitempty"`
}

// BackupSpec tells the platform how this app must be captured and put back.
// spec.requires.services already declares *which* stores the app has; this
// declares how to pause it, what on its volumes is worth keeping, and what has
// to run after a restore before the app is usable again — knowledge only the
// app's author has.
//
// Every field is optional, and a profile that declares nothing gets the safe
// default: scale the app to zero, dump every store in spec.requires.services,
// and archive every PersistentVolumeClaim its Helm release owns. That is
// correct for most apps, so the section exists for the ones that deviate.
//
// Schedule, retention, encryption and destination are deliberately absent: they
// are platform and tenant policy, and an app author must not be able to weaken
// them.
type BackupSpec struct {
	// Quiesce controls how writes are paused while the app is captured.
	// +optional
	Quiesce *BackupQuiesce `json:"quiesce,omitempty"`

	// Volumes narrows what is captured from the app's PersistentVolumeClaims.
	// +optional
	Volumes *BackupVolumes `json:"volumes,omitempty"`

	// BoundSecrets lists secrets this app's data is welded to: not derived, held
	// outside the app's own captured data, and required to make sense of that
	// data again. They travel inside the encrypted bundle.
	//
	// Most apps need none. Values under spec.appSecrets are HMAC-derived from
	// the master password and reproduce byte-identically, and a secret an app
	// writes into its own config file on a captured volume already travels with
	// that volume.
	// +optional
	BoundSecrets []BackupBoundSecret `json:"boundSecrets,omitempty"`

	// Restore declares what must run after this app's data is loaded and before
	// it is resumed.
	// +optional
	Restore *BackupRestore `json:"restore,omitempty"`
}

// BackupQuiesce declares how to pause an app's writes for the duration of a
// capture. Pausing is the only way to get a consistent view across an app's
// database, buckets and volumes: nothing else coordinates independent stores.
// +kubebuilder:validation:XValidation:rule="self.mode != 'command' || (has(self.pre) && size(self.pre) > 0)",message="quiesce.pre is required when mode is command"
type BackupQuiesce struct {
	// Mode selects how writes are paused. Defaults to scaleDown, which works
	// for every app; command is better where the app has a real maintenance
	// mode, because it keeps the app reachable while it is captured.
	// +optional
	// +kubebuilder:default=scaleDown
	Mode BackupQuiesceMode `json:"mode,omitempty"`

	// Pre is the command that pauses writes, required when mode is command.
	// This is an argv, not a shell line: the first element is the binary and
	// the rest are its arguments, so nothing is word-split or glob-expanded.
	// +optional
	Pre []string `json:"pre,omitempty"`

	// Post is the command that resumes writes. It must be safe to run when Pre
	// never ran or already resumed — it also runs on the failure path, and an
	// app left paused is an outage.
	// +optional
	Post []string `json:"post,omitempty"`

	// Container names the container to run Pre and Post in. Defaults to the
	// first container in the app's pod.
	// +optional
	Container string `json:"container,omitempty"`
}

// BackupVolumes narrows what is captured from an app's volumes.
type BackupVolumes struct {
	// Include names the PersistentVolumeClaims to capture. When empty, every
	// claim the app's Helm release owns is captured.
	// +optional
	Include []string `json:"include,omitempty"`

	// ExcludePaths drops matching paths from the captured archive, as glob
	// patterns relative to each volume root. Use it for data the app rebuilds
	// by itself — thumbnails, search indexes, caches — which is often most of
	// an app's disk.
	//
	// Never exclude a path holding app configuration. An app that keeps the key
	// its data was encrypted with in its own config file becomes unrestorable
	// the moment that file is excluded, and nothing detects it until a restore.
	// +optional
	ExcludePaths []string `json:"excludePaths,omitempty"`
}

// BackupBoundSecret references a secret in the tenant's OpenBao tree that must
// travel with the app's data.
type BackupBoundSecret struct {
	// OpenBaoPath is relative to this tenant's own prefix
	// (gentian-os/tenants/{tenant}/), so a profile can only ever name secrets
	// belonging to the tenant being captured.
	//
	// The pattern enforces that containment: it accepts slash-separated segments
	// that each begin with an alphanumeric, which rejects a leading slash and
	// any ".." segment — the only forms that escape the prefix. Expressing it as
	// a pattern rather than a CEL rule is deliberate. CEL here costs more than
	// it is worth: Kubernetes bounds the estimated cost of every rule in a CRD,
	// and one rule over an unbounded string inside an unbounded list put the
	// whole profile schema over budget, so the API server refused to install
	// it at all. The pattern is also the more precise statement, since a name
	// like "my..app" traverses nothing and should be allowed.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9._-]*(/[a-zA-Z0-9][a-zA-Z0-9._-]*)*$`
	OpenBaoPath string `json:"openBaoPath"`

	// Keys selects individual keys at that path. When empty, every key there is
	// captured.
	// +optional
	Keys []string `json:"keys,omitempty"`
}

// BackupRestore declares what runs after an app's data is put back.
type BackupRestore struct {
	// Post lists commands run in order once the app's data is loaded and before
	// it is resumed — cache invalidation, re-indexing, fingerprinting, and
	// rewriting what the app cached of where it ran. Each entry is an argv,
	// for the same reason as BackupQuiesce.Pre, run through env(1) with
	// GENTIAN_RESTORE_* variables that say where the data was written and
	// where it is now: tenant, domain, platform version, cluster, the app's
	// chart versions and its stores' names. None of them is a secret.
	// +optional
	Post [][]string `json:"post,omitempty"`

	// Verify is a single command that must exit zero before the restore is
	// reported successful. Without one, a restore can only report that the data
	// was written, not that the app can read it.
	// +optional
	Verify []string `json:"verify,omitempty"`

	// DomainBound says the app's data cannot be moved to another domain: it
	// names the tenant's domain in a way the app refuses to run with another
	// (a server name baked into every id it stores, for one). When the domain
	// a restore puts a bundle onto is not the one the bundle was taken on,
	// this app's data is not restored: the app stays as it is installed
	// there, and the restore names it among the apps it did not put back,
	// with that reason. On the same domain it is restored as any app is. A
	// bundle that does not say its domain is restored as on the same one,
	// and the restore says it could not tell.
	// +optional
	DomainBound bool `json:"domainBound,omitempty"`
}

// QuiesceMode returns how this app's writes should be paused, resolving the
// default for a profile that declares no backup block.
func (b *BackupSpec) QuiesceMode() BackupQuiesceMode {
	if b == nil || b.Quiesce == nil || b.Quiesce.Mode == "" {
		return BackupQuiesceScaleDown
	}
	return b.Quiesce.Mode
}

// QuiesceCommands returns the commands that pause and resume writes. Both are
// empty unless the mode is command.
func (b *BackupSpec) QuiesceCommands() (pre, post []string) {
	if b.QuiesceMode() != BackupQuiesceCommand || b.Quiesce == nil {
		return nil, nil
	}
	return b.Quiesce.Pre, b.Quiesce.Post
}

// QuiesceContainer returns the container to run quiesce commands in. Empty
// means the first container in the app's pod.
func (b *BackupSpec) QuiesceContainer() string {
	if b == nil || b.Quiesce == nil {
		return ""
	}
	return b.Quiesce.Container
}

// IncludedVolumes returns the claims to capture. Empty means every
// PersistentVolumeClaim the app's Helm release owns, which is the default.
func (b *BackupSpec) IncludedVolumes() []string {
	if b == nil || b.Volumes == nil {
		return nil
	}
	return b.Volumes.Include
}

// ExcludedPaths returns the glob patterns to drop from captured volumes.
func (b *BackupSpec) ExcludedPaths() []string {
	if b == nil || b.Volumes == nil {
		return nil
	}
	return b.Volumes.ExcludePaths
}

// BoundSecretRefs returns the secrets that must travel with this app's data.
func (b *BackupSpec) BoundSecretRefs() []BackupBoundSecret {
	if b == nil {
		return nil
	}
	return b.BoundSecrets
}

// RestoreCommands returns the commands to run once this app's data is loaded,
// and the single command that must succeed before the restore is reported
// successful.
func (b *BackupSpec) RestoreCommands() (post [][]string, verify []string) {
	if b == nil || b.Restore == nil {
		return nil, nil
	}
	return b.Restore.Post, b.Restore.Verify
}

// IsDomainBound reports whether this app's data cannot be restored onto
// another domain than the one it was written on (BackupRestore.DomainBound).
func (b *BackupSpec) IsDomainBound() bool {
	return b != nil && b.Restore != nil && b.Restore.DomainBound
}

// AppPostInstallJob configures a Kubernetes Job the operator runs in the
// tenant namespace to bootstrap app-specific state (typically via the app's
// own admin API) that Helm values alone can't express. Kept
// deliberately narrow — not a general PodSpec pass-through — so this stays a
// safe, generic platform feature rather than an arbitrary-workload escape
// hatch. See gentian-apps docs/app-profile-guide.md §9.
type AppPostInstallJob struct {
	// Image is the container image the Job runs.
	// +kubebuilder:validation:Required
	Image string `json:"image"`

	// Script is the shell script body, run via `/bin/sh -c`.
	// +kubebuilder:validation:Required
	Script string `json:"script"`

	// EnvFrom names Secrets already present in the tenant namespace to
	// inject wholesale (matches how this app's own secrets already land —
	// e.g. llm-credentials-{app}, {app}-sensitive-values).
	// +optional
	EnvFrom []string `json:"envFrom,omitempty"`

	// ServiceAccountName runs the Job under an existing ServiceAccount in
	// the tenant namespace (e.g. one already granted an OpenBao Kubernetes-
	// auth role by another part of this app's composition), instead of the
	// namespace default. The composition does not create this account or
	// its RBAC — the profile/composition that needs it is responsible for
	// both, same as any other Kubernetes-native RBAC setup.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// ReadOnlyPVC optionally mounts an existing PersistentVolumeClaim
	// read-only, for the rare case a bootstrap script needs information only
	// available in the app's own persisted data and not obtainable over the
	// network. Requires a storage class that supports concurrent multi-pod
	// mounts even for RWO-labeled claims (e.g. NFS-backed) — most profiles
	// won't need this.
	// +optional
	ReadOnlyPVC *PostInstallJobPVCMount `json:"readOnlyPVC,omitempty"`
}

// PostInstallJobPVCMount is a read-only PVC mount for AppPostInstallJob.
type PostInstallJobPVCMount struct {
	// ClaimName is the PersistentVolumeClaim name in the tenant namespace.
	// +kubebuilder:validation:Required
	ClaimName string `json:"claimName"`

	// MountPath is where the claim is mounted read-only in the Job container.
	// +kubebuilder:validation:Required
	MountPath string `json:"mountPath"`
}

// SidecarAppName returns the synthetic app key used for sidecar OpenBao paths
// and OIDC client jobs ({parent}-{sidecar}).
func SidecarAppName(parentProfile, sidecarName string) string {
	return parentProfile + "-" + sidecarName
}

// AppSecret declares an app-internal secret the orchestrator must generate
// and inject. These are credentials the app needs (admin passwords, session
// signing keys, cluster tokens) that are not provided by any kernel service.
type AppSecret struct {
	// Name is the logical identifier for this secret (e.g., "admin_password").
	// Used as the suffix in the OpenBao path:
	// gentian-os/tenants/{tenant}/apps/{app}/internal/{name}
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9_]+$`
	Name string `json:"name"`

	// ValuePath is the dot-notation (or bracket-notation) Helm value key that
	// should receive the generated secret value.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ValuePath string `json:"valuePath"`

	// Format is what the value is. Left out, it is a random string of 40 hex
	// characters. ec-p256 makes it a private key instead: an EC P-256 key as
	// PKCS #8 in PEM, for a component that signs what it issues and has to
	// keep signing with the same key across upgrades. A key is held,
	// delivered, kept and destroyed exactly as any other generated secret.
	// +optional
	// +kubebuilder:validation:Enum=ec-p256
	Format AppSecretFormat `json:"format,omitempty"`
}

// AppSecretFormat is what a generated secret's value is.
type AppSecretFormat string

// AppSecretFormatECP256 is an EC P-256 private key, PKCS #8 in PEM.
const AppSecretFormatECP256 AppSecretFormat = "ec-p256"

// SuppliedSecret declares a credential an app needs that only a person can
// provide: a payment provider's keys, an API token of a service outside the
// cluster. The platform cannot make it, so it asks for it: each entry is a
// CredentialRequirement of the tenant the app is installed in, shown in that
// tenant's Admin Console under Credentials and set there, and the app's
// values carry the fields once they are. Until then the app waits, with the
// requirement listed as unsatisfied. An action is not Ready until then, and
// a run of it reads the credential as a file.
//
// Stored at gentian-os/tenants/{tenant}/apps/{app}/supplied/{name}, one
// property per field, with the app's other credentials: purging the app
// removes it. Not in a tenant's bundle, like every credential a person typed
// in (docs/security/design.md §6.4): the issuer has it, and a restore asks for it again.
type SuppliedSecret struct {
	// Name identifies the credential within the app: the last part of its
	// vault path and of the requirement's name, app-{tenant}-{app}-{name}.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	Name string `json:"name"`

	// DisplayName is the label the form renders.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	DisplayName string `json:"displayName"`

	// Description says what the credential is for and where to obtain it,
	// for a tenant administrator who did not write the profile.
	// +optional
	Description string `json:"description,omitempty"`

	// Fields are the values the form collects, set together.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinItems=1
	Fields []SuppliedField `json:"fields"`

	// Optional marks a credential the app goes without until a person sets
	// it. The release does not wait for it: its fields are read by an
	// ExternalSecret of their own and reach the chart as optional values,
	// which the release takes on its next reconcile once they are set. Not
	// for an action, which reads its credentials as files and waits for
	// each one.
	// +optional
	Optional bool `json:"optional,omitempty"`
}

// SuppliedField is one value of a supplied credential and where it goes.
type SuppliedField struct {
	// Key is the property's name at the vault path and in the form.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-z0-9_]+$`
	Key string `json:"key"`

	// ValuePath is the Helm value key that receives the value, as for a
	// generated secret. For an action, which has no chart, it is the name
	// the value has in the credential's file, /run/credentials/{name}.env
	// in a run's pod: letters, digits and underscores. For the client a
	// bridge's sign-in names (signIn.oauth.client) it is id for the
	// client's id and secret for its secret.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	ValuePath string `json:"valuePath"`

	// Format hints at how the form renders and checks the field.
	// +kubebuilder:validation:Enum=string;password;token;email;url;hostname;port
	// +kubebuilder:default=string
	// +optional
	Format string `json:"format,omitempty"`

	// Public marks a value that is not secret -- a publishable key, an
	// account id -- which the form then shows as typed. For an action, the
	// components that start its runs are told the value as well, to offer it
	// to a person who may use the action. Every other field is secret: never
	// displayed or logged once set.
	// +optional
	Public bool `json:"public,omitempty"`

	// Example is a non-secret illustration of the expected shape.
	// +optional
	Example string `json:"example,omitempty"`
}

// DerivedSecretKey names one value the platform makes for an app and adds to
// the credentials Secret it manages for it.
//
// The value is a secret of this tenant, app and key, made once and kept in
// the vault as the app's other credentials are. How it is made follows the
// cluster's secretMode: derived from the master password, so that a cluster
// rebuilt from the same master password and salt arrives at it again, or
// drawn at random, and then the stored copy is the only one. It is never
// made again while it is stored: an app signs sessions with such a key and
// may encrypt what it keeps with it.
type DerivedSecretKey struct {
	// Key is the Secret key, and therefore the environment variable name when
	// the app consumes the Secret with envFrom (e.g. "WEBUI_SECRET_KEY").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Key string `json:"key"`
}

// VolumeValueMapping names the values paths a chart uses for extra volumes.
//
// The platform writes extraVolumes/extraVolumeMounts regardless, since that is
// the common convention and an unrecognized value is inert. These paths are
// written *in addition*, so declaring them cannot remove a mount the chart was
// already receiving.
type VolumeValueMapping struct {
	// VolumesPath is the dot-separated values path holding a list of pod volumes
	// (e.g. "volumes").
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	VolumesPath string `json:"volumesPath,omitempty"`

	// VolumeMountsPath is the dot-separated values path holding a list of
	// container volume mounts (e.g. "volumeMounts.container").
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	VolumeMountsPath string `json:"volumeMountsPath,omitempty"`
}

// ComponentNeed is a contract a component needs another component of its
// tenant to provide (ComponentProfile spec.needs).
type ComponentNeed struct {
	// Contract is the contract's name, as its providers list it under
	// spec.provides.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	Contract string `json:"contract"`
}

// ContractRef identifies an integration contract this app provides.
// +kubebuilder:validation:XValidation:rule="!has(self.files) || self.name == 'file-store'",message="files is for the contract file-store"
// +kubebuilder:validation:XValidation:rule="!(has(self.endpoint) && has(self.entry))",message="a contract is answered at an endpoint in the namespace or at the component's token entry, not both"
type ContractRef struct {
	// Name is the contract name (e.g., "file-store", "project-management").
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	Name string `json:"name"`

	// Protocol is the technical protocol used (e.g., "http-json", "webdav").
	// +optional
	Protocol string `json:"protocol,omitempty"`

	// Endpoint is where this component answers the contract in the tenant's
	// namespace. The platform knows nothing of what is asked there; it only
	// tells a granted consumer the address, and opens the way to that one
	// port. Without it a granted consumer is told no address, and the way is
	// to the provider's pods as a whole.
	// +optional
	Endpoint *ContractEndpoint `json:"endpoint,omitempty"`

	// Entry says the contract is answered at the component's own token
	// entry, for a consumer whose program calls it as the person signed in
	// there. A granted consumer is told the entry's public address and the
	// realm client programs sign people in through for it, while the entry
	// is served. Nothing is opened between the two components' pods: the
	// consumer goes through the edge like any other program, and the entry
	// takes nothing but a token the realm made out to it for a person.
	// +optional
	Entry *ContractEntry `json:"entry,omitempty"`

	// Files is what a provider of file-store says about itself beyond
	// WebDAV, so that the platform's file dialog (the porter) can show a
	// person their files and name one of them. Without it the dialog does
	// not offer this provider.
	// +optional
	Files *FileHomeFacts `json:"files,omitempty"`
}

// FileHomeFacts are the three things WebDAV leaves open and a file home
// declares: where a person's files start, which property holds a file's id,
// and the address that opens a file by that id.
type FileHomeFacts struct {
	// Root is where a person's files start, as a path below the contract's
	// endpoint. "{principal}" stands for the last part of the address the
	// home names as the person's principal (DAV:current-user-principal).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._~/-]*(\{principal\}[A-Za-z0-9._~/-]*)?$`
	Root string `json:"root"`

	// IDProperty is the WebDAV property that holds a file's id: one that
	// stays the same when the file is moved or renamed, and is the same for
	// everybody who may see the file. Written "{namespace}name".
	// +kubebuilder:validation:MinLength=3
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^\{[^{}\s]+\}[A-Za-z_][A-Za-z0-9._-]*$`
	IDProperty string `json:"idProperty"`

	// Open is the address that opens a file by its id in a browser.
	Open FileOpenAddress `json:"open"`
}

// FileOpenAddress is where a file home opens a file by its id: one of the
// provider's own gateway entries and a path on it. Whoever follows it is
// asked by the home, signed in as themselves.
type FileOpenAddress struct {
	// Entry is the name of the provider's gateway entry (expose[].name).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Entry string `json:"entry"`

	// Path is the path on that entry, with "{id}" where the id goes. It
	// carries the id and nothing else of the file.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9._~/?=&-]*\{id\}[A-Za-z0-9._~/?=&-]*$`
	Path string `json:"path"`
}

// FileDialogUse is one thing an app asks the platform's file dialog for.
// +kubebuilder:validation:Enum=pick;open;save
type FileDialogUse string

const (
	// FileDialogPick has the person choose a file; the app is told its
	// name, its id and the address that opens it.
	FileDialogPick FileDialogUse = "pick"
	// FileDialogOpen has the person choose a file the app's page then reads,
	// and writes back to.
	FileDialogOpen FileDialogUse = "open"
	// FileDialogSave has the person choose where the app's page writes a
	// file.
	FileDialogSave FileDialogUse = "save"
)

// ContractEndpoint is the Service and port a provider answers a contract on.
type ContractEndpoint struct {
	// Service is the provider's Service, in the namespace it is installed in.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Service string `json:"service"`

	// Port is the Service's port, and must be the port the provider's pods
	// listen on: a network policy matches the port a pod listens on, and
	// the way it opens is to this port and no other.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// Path is appended to the address the consumer is told, for an API
	// served below the root.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Path string `json:"path,omitempty"`
}

// ContractEntry is the token entry a provider answers a contract at.
type ContractEntry struct {
	// Name is the name of the provider's gateway entry (expose[].name) that
	// takes a token in place of a session.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Path is appended to the address the consumer is told, for an API
	// served below the root.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Path string `json:"path,omitempty"`
}

// IntegrationRef identifies an optional integration contract this app can consume.
// +kubebuilder:validation:XValidation:rule="!has(self.asPerson) || !self.asPerson || self.contract in ['file-store', 'calendar-store', 'contacts-store']",message="asPerson is for a home's contract: file-store, calendar-store or contacts-store"
// +kubebuilder:validation:XValidation:rule="!has(self.dialog) || self.dialog.size() == 0 || self.contract == 'file-store'",message="dialog is for the contract file-store"
type IntegrationRef struct {
	// Contract is the name of the contract to consume.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	Contract string `json:"contract"`

	// Provider is the expected provider app by profile name.
	// +optional
	Provider string `json:"provider,omitempty"`

	// Capabilities lists the specific capabilities required from the contract.
	// +optional
	Capabilities []string `json:"capabilities,omitempty"`

	// AsPerson says the app calls the contract's provider -- the tenant's
	// home for that kind of data -- as the person it acts for, with that
	// person's rights there, for as long as the tenant's administrator
	// grants the contract. The tenant's realm gives it a token valid at that
	// provider and nowhere else, in one of two ways.
	//
	// An app that acts while the person is away signs statements as a
	// vouching component does (requires.services.vouching.keys). A person is
	// linked when they sign in to the app, and the app obtains their token
	// from then on.
	//
	// An app that acts only while the person is present names no keys
	// (requires.services.vouching.exchange): it exchanges the token the edge
	// hands it for that person. Nobody is linked, and it obtains a token for
	// nobody who is not signed in at its address at that moment.
	//
	// For file-store, calendar-store and contacts-store only.
	// +optional
	AsPerson bool `json:"asPerson,omitempty"`

	// Dialog says the app's pages ask the platform's file dialog (the
	// porter) for files, and what for: pick, open, save. The person chooses
	// in a window of the platform's, and the page is handed what they chose
	// and nothing else: a picked file's name, id and address, or a handle
	// for the one file to read or write. The app is given no token for the
	// home and its server reaches no file. It holds while the tenant's
	// administrator grants the contract.
	//
	// For file-store only.
	// +optional
	// +kubebuilder:validation:MaxItems=3
	// +listType=set
	Dialog []FileDialogUse `json:"dialog,omitempty"`
}
