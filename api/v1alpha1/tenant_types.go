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
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// TenantSpec defines the desired state of a Tenant.
// TenantAdmin is the handover of a tenant's administrator account.
type TenantAdmin struct {
	// RequireMFA makes enrolling a second factor part of activating the
	// account. Defaults to true.
	// +optional
	// +kubebuilder:default=true
	RequireMFA *bool `json:"requireMFA,omitempty"`
	// Account false says the tenant has no administrator account of its
	// own: no account is made in its realm and nobody is given the position
	// Tenant administrator at creation. Its administrators are the
	// cluster's, who enter through spec.platformAccess.adminsEnter, until
	// they give the position to a person of the tenant. Written for the
	// user tenant of a single-tenancy cluster, by the installer and by the
	// director alike. Defaults to true.
	// +optional
	Account *bool `json:"account,omitempty"`
}

// TenantSignUp is whether people make their own accounts in the tenant's
// realm.
type TenantSignUp struct {
	// Enabled opens the realm's registration page: anybody on the internet
	// may make an account, with an e-mail address as the login, a message to
	// that address to confirm it, and a proof-of-work check against scripted
	// sign-ups. An account made that way holds the positions Positions names
	// and nothing else: without user or all-apps among them it has no
	// desktop and is not counted as a user of the tenant. It is for a tenant
	// whose apps serve the public -- customers with accounts -- and not for a
	// workspace, whose people are invited. Off by default; off, every account is made by an
	// invitation.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Positions are the positions of this tenant an account is given when
	// the person made it themself on the registration page: user, all-apps
	// or a name of spec.positions, e.g. customer. Only with Enabled. An
	// account that came in through an identity provider is not given them. A position
	// that holds admin on the tenant or on an app, itself or through a
	// position it includes, is never given this way, and a tenant that
	// names one is refused.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.all(p, !(p in ['app-administrator', 'tenant-administrator']))",message="an administrator's position is not given at sign-up"
	Positions []string `json:"positions,omitempty"`
	// Home is where the people of such a tenant are sent instead of its
	// desktop: the page of the app they made their account for, e.g. a
	// website's account page. The tenant's bare domain redirects there, and
	// a browser refused at the tenant's desktop -- a signed-up account has
	// none -- is sent there rather than shown the refusal. Only with
	// Enabled; unset, both lead to the desktop as for any tenant.
	// +optional
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[^?#\s]*)?$`
	Home string `json:"home,omitempty"`
	// Expiry removes, every night, the accounts people made on the
	// registration page: the tenant is a demo whose visitors come for a
	// day. Only with Enabled. A tenant with an expiry takes no scheduled
	// backup: its people are gone every morning, and nothing of theirs is
	// worth keeping. Unset, accounts stay until somebody removes them.
	// +optional
	Expiry *TenantSignUpExpiry `json:"expiry,omitempty"`
	// Notify names a component of this tenant that is told of every
	// account whose address was confirmed: the address, the account and
	// the consents it recorded, once, retried until the component answers.
	// The component's profile declares it takes these calls
	// (requires.services.signUps); one that does not is told nothing. Only
	// with Enabled.
	// +optional
	Notify *TenantSignUpNotify `json:"notify,omitempty"`
	// Admission is how a confirmed account comes in: open (the default)
	// gives it Positions at once; capped gives them while fewer than Seats
	// accounts hold them and puts the rest in a queue that gets its seats
	// at the nightly removal (Expiry); approval leaves it pending until an
	// administrator of the tenant approves or refuses it, unless its
	// address is approved already. A queued or
	// pending account holds no position, signs in to a page that says why
	// (Texts), and is not removed at night. Only with Enabled.
	// +optional
	// +kubebuilder:validation:Enum=open;capped;approval
	Admission string `json:"admission,omitempty"`
	// Seats is how many accounts made on the registration page hold
	// Positions at once in capped admission.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100000
	Seats int32 `json:"seats,omitempty"`
	// Approval is who is asked in approval admission.
	// +optional
	Approval *TenantSignUpApproval `json:"approval,omitempty"`
	// Texts are the tenant's wording of the waiting pages and the mails,
	// per language; the platform's own wording stands in for what is not
	// set. See TenantSignUpTexts.
	// +optional
	Texts *TenantSignUpTexts `json:"texts,omitempty"`
	// Consents are what a person must agree to before the account is made:
	// one checkbox each on the registration page, with the tenant's own
	// text, and the form is refused unless every one is ticked. The account
	// records each as the attribute gentianConsent.<id>, holding the version
	// and the time it was given (<version>@<RFC 3339 time>). A changed
	// wording is a new version; accounts keep the version they agreed to.
	// The platform carries no text of its own. Only with Enabled.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +listType=map
	// +listMapKey=id
	Consents []TenantSignUpConsent `json:"consents,omitempty"`
	// PasswordByLink asks for the address alone on the registration page:
	// no password field. The realm's one mail confirms the address, asks
	// for a password and leaves the person signed in at the application
	// they registered from, in whichever browser the link is opened. Only
	// with Enabled; off, the form asks for the password as before.
	// +optional
	PasswordByLink bool `json:"passwordByLink,omitempty"`
}

// TenantSignUpApproval is who decides on pending accounts.
type TenantSignUpApproval struct {
	// Notify are the addresses mailed for every new pending account. Unset,
	// the tenant administrator's address (status.adminEmail).
	// +optional
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=254
	// +kubebuilder:validation:items:Pattern=`^[^@\s]+@[^@\s]+$`
	Notify []string `json:"notify,omitempty"`
}

// TenantSignUpTexts are a sign-up tenant's own wording, per language (en,
// de, ...). Placeholders are filled in: {position} the place in the queue,
// counted with the seats (the first queued account of a tenant with 50
// seats is 51); {date} and {time} when that place gets its seat, in the
// tenant's time zone; {address} the account's address; {link} the
// tenant's desktop, or for the approver, where accounts are decided.
type TenantSignUpTexts struct {
	// Queued is the page a queued account signs in to.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Queued map[string]string `json:"queued,omitempty"`
	// SeatReady is the mail a queued account gets with its seat.
	// +optional
	SeatReady *TenantSignUpMail `json:"seatReady,omitempty"`
	// Pending is the page an account waiting for approval signs in to.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Pending map[string]string `json:"pending,omitempty"`
	// ToApprover is the mail to Approval.Notify for a new pending account.
	// +optional
	ToApprover *TenantSignUpMail `json:"toApprover,omitempty"`
	// Approved is the mail an approved account gets.
	// +optional
	Approved *TenantSignUpMail `json:"approved,omitempty"`
}

// TenantSignUpMail is one mail's subject and body, per language.
type TenantSignUpMail struct {
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Subject map[string]string `json:"subject,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Body map[string]string `json:"body,omitempty"`
}

// The admission modes of spec.signUp.admission.
const (
	SignUpAdmissionOpen     = "open"
	SignUpAdmissionCapped   = "capped"
	SignUpAdmissionApproval = "approval"
)

// SignUpAdmission is how a confirmed account comes in: open, capped or
// approval; open for a tenant that does not say, and for capped without
// seats.
func (t *Tenant) SignUpAdmission() string {
	if !t.SignUpEnabled() {
		return SignUpAdmissionOpen
	}
	switch t.Spec.SignUp.Admission {
	case SignUpAdmissionCapped:
		if t.Spec.SignUp.Seats > 0 {
			return SignUpAdmissionCapped
		}
	case SignUpAdmissionApproval:
		return SignUpAdmissionApproval
	}
	return SignUpAdmissionOpen
}

// TenantSignUpNotify is the component told of confirmed sign-ups.
type TenantSignUpNotify struct {
	// Component is the component's name in the tenant.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Component string `json:"component"`
}

// TenantSignUpConsent is one consent a person gives to register.
type TenantSignUpConsent struct {
	// ID names the consent; it is the form field and the account
	// attribute (gentianConsent.<id>).
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`
	ID string `json:"id"`
	// Version is the version of the wording, e.g. 2026-12. Change it with
	// the text.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]{1,32}$`
	Version string `json:"version"`
	// Text is the wording per language (en, de, ...): the page shows the
	// one of its language, else English, else any.
	// +kubebuilder:validation:MinProperties=1
	// +kubebuilder:validation:MaxProperties=16
	Text map[string]string `json:"text"`
}

// TenantSignUpExpiry is when a tenant's signed-up accounts are removed.
type TenantSignUpExpiry struct {
	// At is the time of day, HH:MM on a 24-hour clock, in the tenant's
	// time zone (spec.organization.timeZone; UTC when it names none).
	// 03:00 when unset.
	// +optional
	// +kubebuilder:validation:Pattern=`^([01][0-9]|2[0-3]):[0-5][0-9]$`
	At string `json:"at,omitempty"`
}

// TenantSignUpStatus is what the operator last did about the accounts
// people made themselves.
type TenantSignUpStatus struct {
	// LastExpiry is when the nightly removal last ran, or when the operator
	// first saw the expiry: the next run is the first time of day after it.
	// +optional
	LastExpiry *metav1.Time `json:"lastExpiry,omitempty"`
	// Removed is how many accounts that run removed.
	// +optional
	Removed int `json:"removed,omitempty"`
}

// TenantPartner is another realm -- usually of another cluster -- this
// tenant's realm has a declared relation with (docs/guides/identity-brokering.md,
// AD-17). Per direction it is one switch: Issue, this tenant's people towards
// the partner; Accept, the partner's people here. A person links their two
// accounts once, by signing in at the partner through this realm; apps then
// call each other on that person's behalf with assertions that carry a
// pairwise subject and nothing else about the person. No secret crosses
// between the clusters, and no group or role.
//
// Only an issuer the Cluster claim allows (spec.partners.allowedIssuers) is
// composed.
// +kubebuilder:validation:XValidation:rule="!has(self.accept) || self.accept.accounts != 'organization' || has(self.accept.domain)",message="an organization names its domain"
type TenantPartner struct {
	// Name is the partner's name here: the realm's scope and identity
	// provider for it are partner-<name>.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Issuer is the partner's realm, https://<host>/<path to the realm>.
	// Its endpoints and keys are read under it.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=500
	// +kubebuilder:validation:Pattern=`^https://[^/:\s]+(:[0-9]+)?/[^\s?#]*[^/\s?#]$`
	Issuer string `json:"issuer"`

	// As is the name the partner gives this realm: its broker endpoint for
	// this realm is <issuer>/broker/partner-<as>/endpoint, the one address
	// the partner client sends a person back to. Default: the tenant's
	// metadata.uid, which the usage statistics report tells a store.
	// +optional
	// +kubebuilder:validation:MaxLength=40
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	As string `json:"as,omitempty"`

	// Issue lets this tenant's people sign in at the partner and its apps ask
	// for assertions towards it: the partner client (client ID = Issuer) and
	// the scope partner-<name>, with a pairwise subject and the partner's
	// issuer as the only audience. Which apps may ask is what their profiles
	// declare (requires.services.partners.call).
	// +optional
	Issue bool `json:"issue,omitempty"`

	// Accept lets the partner's people arrive here: the identity provider
	// partner-<name>, with the JWT authorization grant. Unset: they do not.
	// +optional
	Accept *TenantPartnerAccept `json:"accept,omitempty"`
}

// PartnerAccounts is what a person's first arrival from a partner becomes.
// +kubebuilder:validation:Enum=link;create;organization
type PartnerAccounts string

const (
	// PartnerAccountsLink links an account that exists here, once its owner
	// signed in to it; no account is made.
	PartnerAccountsLink PartnerAccounts = "link"
	// PartnerAccountsCreate makes the account at the first arrival, or links
	// an existing one as PartnerAccountsLink does.
	PartnerAccountsCreate PartnerAccounts = "create"
	// PartnerAccountsOrganization makes every arrival a member of an
	// organization of this realm for the partner, with Domain.
	PartnerAccountsOrganization PartnerAccounts = "organization"
)

// TenantPartnerAccept is the receiving side of a partner.
type TenantPartnerAccept struct {
	// Accounts is what a first arrival becomes; see PartnerAccounts.
	// +kubebuilder:validation:Required
	Accounts PartnerAccounts `json:"accounts"`

	// Domain is the organization's domain (organization only): the domain
	// of its people's addresses.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?\.)+[a-z]{2,}$`
	Domain string `json:"domain,omitempty"`

	// DisplayName is the organization's name as people read it
	// (organization only). Default: the partner's name.
	// +optional
	// +kubebuilder:validation:MaxLength=120
	DisplayName string `json:"displayName,omitempty"`
}

// TenantComponentRef names a component of a tenant by the profile it runs.
type TenantComponentRef struct {
	// Tenant is the tenant the component runs in.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Tenant string `json:"tenant"`

	// Profile is the profile it runs.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Profile string `json:"profile"`
}

// TenantPosition is a position of the tenant: a named set of roles a kind of
// person holds, "Sales intern" or "Engineering manager". What it is, is
// declared here; who holds it is not, and lives in the rights store.
//
// Every tenant has four positions it does not declare: user, a person of
// the tenant, who enters its desktop and uses no app; all-apps, who
// includes user and uses every installed app and add-on; app-administrator,
// who administers every installed app; and tenant-administrator, who
// administers the tenant and holds no role on any app.
type TenantPosition struct {
	// Name is the position's name in the tenant. Not one of the four every
	// tenant has.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!(self in ['user', 'all-apps', 'app-administrator', 'tenant-administrator'])",message="user, all-apps, app-administrator and tenant-administrator are positions every tenant has"
	Name string `json:"name"`

	// Title is the position as people read it.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	Title string `json:"title,omitempty"`

	// Description says who the position is for.
	// +optional
	// +kubebuilder:validation:MaxLength=400
	Description string `json:"description,omitempty"`

	// Includes are other positions of the tenant whose roles the holders of
	// this one hold too: executive includes sales-manager. A circle of
	// positions including each other is refused.
	// +optional
	// +kubebuilder:validation:MaxItems=20
	// +listType=set
	Includes []string `json:"includes,omitempty"`

	// Roles are the roles the position holds itself.
	// +optional
	// +kubebuilder:validation:MaxItems=200
	Roles []TenantPositionRole `json:"roles,omitempty"`
}

// TenantPositionRole is one role a position holds: on an app of the tenant,
// or on the tenant itself.
type TenantPositionRole struct {
	// App is the profile name of the app, or of the add-on, the role is
	// held on. Empty for a role on the tenant itself.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	App string `json:"app,omitempty"`

	// Role is user, admin, or a role the app's profile declares. On the
	// tenant itself: user or admin.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Role string `json:"role"`
}

// TenantTeam is a team of the tenant: people who work together, whatever
// position each holds, "CRM" or "Project Alpine". Its members hold the
// roles named here beside what their positions hold, so two people with
// one position differ by their teams. What a team is, is declared here; who
// is in it and who leads it is not, and lives in the rights store.
//
// A team's lead adds and removes its members without administering the
// tenant. So a team holds no role on the tenant itself and never admin, on
// anything: administering is given through a position, or to a person.
type TenantTeam struct {
	// Name is the team's name in the tenant.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Title is the team as people read it.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	Title string `json:"title,omitempty"`

	// Description says what the team is for.
	// +optional
	// +kubebuilder:validation:MaxLength=400
	Description string `json:"description,omitempty"`

	// Roles are the roles the team's members hold.
	// +optional
	// +kubebuilder:validation:MaxItems=200
	Roles []TenantTeamRole `json:"roles,omitempty"`
}

// TenantTeamRole is one role a team's members hold, on an app of the
// tenant.
// +kubebuilder:validation:XValidation:rule="self.role != 'admin'",message="a team does not administer: admin is given through a position, or to a person"
type TenantTeamRole struct {
	// App is the profile name of the app, or of the add-on, the role is
	// held on.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	App string `json:"app"`

	// Role is user, or a role the app's profile declares.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Role string `json:"role"`
}

// TenantSignInFrom is another tenant of this cluster whose people sign in to
// this one with their account there, and the positions of this tenant they
// are given for it. It takes both tenants: this one names the other here, and the
// other names this one in its spec.signInTo. Either alone opens nothing.
//
// The platform makes, in the other tenant's realm, the client this realm
// signs in with (authenticated by a JWT this realm signs: no secret), and in
// this realm an identity provider, tenant-<other>, that trusts the other
// realm's verified addresses; the operator gives each person who arrives
// the positions named. An account that is already here under the same
// address is linked only once its owner proves it.
type TenantSignInFrom struct {
	// Tenant is the other tenant.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Tenant string `json:"tenant"`

	// Positions are the positions of this tenant its people are given when
	// they arrive: user (a person of the tenant, who may enter it), all-apps
	// (user, and every installed app) or a name of spec.positions. A
	// position that holds admin on the tenant or on an app, itself or
	// through a position it includes, is never given this way, and a tenant
	// that names one is refused.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.all(p, !(p in ['app-administrator', 'tenant-administrator']))",message="an administrator's position is not given by a sign-in"
	Positions []string `json:"positions,omitempty"`

	// Holding narrows who is given Positions: a person who, in the other
	// tenant, holds one of these positions of that tenant -- given to them
	// directly, or held through a position that includes it. Asked at every
	// arrival: a person who holds none of them then is not given Positions,
	// and what Positions names is taken from them, whoever gave it; a person
	// who should hold it without the position at home is given a position
	// of this tenant's own for it. Unset, everybody who arrives from the
	// other tenant is given Positions and nothing is taken.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Holding []string `json:"holding,omitempty"`
}

// TenantPositionGiver is a component of a tenant, this one or another, that
// may give the people of this tenant some of its positions, and take them
// again. The component presents its own key at the registrar, and is
// admitted for exactly these positions of this tenant: nothing else of the
// tenant is opened by it. This tenant, whose positions are given, is the one
// that consents; the component's tenant is not asked.
type TenantPositionGiver struct {
	// Tenant is the tenant the component runs in.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Tenant string `json:"tenant"`

	// Component is the profile the component runs.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Component string `json:"component"`

	// Positions are the positions of this tenant the component gives and
	// takes: user, all-apps or a name of spec.positions. A position that
	// holds admin on the tenant or on an app, itself or through a position
	// it includes, is never given this way, and a tenant that names one is
	// refused.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self.all(p, !(p in ['app-administrator', 'tenant-administrator']))",message="an administrator's position is not given by a component"
	Positions []string `json:"positions"`
}

// SignUpEnabled reports whether people make their own accounts in this
// tenant's realm (spec.signUp.enabled); off unless the tenant says so.
func (t *Tenant) SignUpEnabled() bool {
	return t.Spec.SignUp != nil && t.Spec.SignUp.Enabled
}

// SignUpPositions are the positions an account made on the registration
// page is given (spec.signUp.positions); none unless sign-up is enabled.
func (t *Tenant) SignUpPositions() []string {
	if !t.SignUpEnabled() {
		return nil
	}
	return t.Spec.SignUp.Positions
}

// SignUpHome is where this tenant's people are sent instead of its desktop
// (spec.signUp.home); empty unless sign-up is enabled and a home is set.
func (t *Tenant) SignUpHome() string {
	if !t.SignUpEnabled() {
		return ""
	}
	return t.Spec.SignUp.Home
}

// DefaultSignUpExpiryAt is when signed-up accounts are removed when the
// tenant does not say.
const DefaultSignUpExpiryAt = "03:00"

// SignUpNotifies names the component told of confirmed sign-ups
// (spec.signUp.notify), or "" for none.
func (t *Tenant) SignUpNotifies() string {
	if !t.SignUpEnabled() || t.Spec.SignUp.Notify == nil {
		return ""
	}
	return t.Spec.SignUp.Notify.Component
}

// SignUpExpires reports whether the accounts people made on the
// registration page are removed every night (spec.signUp.expiry).
func (t *Tenant) SignUpExpires() bool {
	return t.SignUpEnabled() && t.Spec.SignUp.Expiry != nil
}

// TenantConditionEstablished says the tenant has been Ready since it was made
// or last woken. Unlike the phase it stays while a change of the tenant is
// being carried out.
const TenantConditionEstablished = "Established"

// Serves reports whether what the tenant has on a bare name answers there:
// from the first time it is Ready until it is put to sleep or deleted. A
// tenant goes back to Provisioning for every change that makes a stage run
// again, and what it has published does not go away for that.
func (t *Tenant) Serves() bool {
	if t.DeletionTimestamp != nil {
		return false
	}
	switch t.Status.Phase {
	case TenantPhaseReady:
		return true
	case TenantPhaseHibernated, TenantPhaseDeleting:
		return false
	}
	return apimeta.IsStatusConditionTrue(t.Status.Conditions, TenantConditionEstablished)
}

// SignUpExpiryLocation is the time zone the expiry's time of day is read
// in: the organization's, or UTC when it names none or an unknown one.
func (t *Tenant) SignUpExpiryLocation() *time.Location {
	if org := t.Spec.Organization; org != nil && org.TimeZone != "" && org.TimeZone != "Local" {
		if loc, err := time.LoadLocation(org.TimeZone); err == nil {
			return loc
		}
	}
	return time.UTC
}

// SignUpExpiryAfter is the first time the nightly removal is due after
// since, or the zero time for a tenant without an expiry.
func (t *Tenant) SignUpExpiryAfter(since time.Time) time.Time {
	if !t.SignUpExpires() {
		return time.Time{}
	}
	at := t.Spec.SignUp.Expiry.At
	if at == "" {
		at = DefaultSignUpExpiryAt
	}
	clock, err := time.Parse("15:04", at)
	if err != nil {
		clock, _ = time.Parse("15:04", DefaultSignUpExpiryAt)
	}
	local := since.In(t.SignUpExpiryLocation())
	due := time.Date(local.Year(), local.Month(), local.Day(), clock.Hour(), clock.Minute(), 0, 0, local.Location())
	if !due.After(since) {
		due = time.Date(local.Year(), local.Month(), local.Day()+1, clock.Hour(), clock.Minute(), 0, 0, local.Location())
	}
	return due
}

// TenantHibernation says whether a tenant sleeps, and until when it does not.
type TenantHibernation struct {
	// Asleep puts the tenant to sleep. The platform tenant is never asleep,
	// whatever it says here.
	// +optional
	Asleep bool `json:"asleep,omitempty"`

	// AwakeUntil keeps a tenant that is asleep awake until this time; when
	// it has passed the tenant sleeps again, with nothing written. Without
	// asleep it says nothing.
	// +optional
	AwakeUntil *metav1.Time `json:"awakeUntil,omitempty"`

	// SetBy names who last put the tenant to sleep or woke it. It is what
	// the tenant's usage history records beside the change.
	// +optional
	SetBy string `json:"setBy,omitempty"`
}

// Asleep reports whether the tenant sleeps at a given time: it is asleep
// (spec.hibernation.asleep) and not kept awake until later
// (spec.hibernation.awakeUntil). The platform tenant never sleeps: the
// cluster is administered through it.
func (t *Tenant) Asleep(now time.Time) bool {
	h := t.Spec.Hibernation
	if h == nil || !h.Asleep || t.Name == PlatformTenantName {
		return false
	}
	return h.AwakeUntil == nil || !now.Before(h.AwakeUntil.Time)
}

// FallsAsleepAt is when a tenant that is kept awake sleeps again, and whether
// it is kept awake at all at the given time.
func (t *Tenant) FallsAsleepAt(now time.Time) (time.Time, bool) {
	h := t.Spec.Hibernation
	if h == nil || !h.Asleep || h.AwakeUntil == nil || t.Name == PlatformTenantName || !now.Before(h.AwakeUntil.Time) {
		return time.Time{}, false
	}
	return h.AwakeUntil.Time, true
}

// TenantHibernationStatus is what the operator last did about a tenant's
// sleep.
type TenantHibernationStatus struct {
	// Asleep is true from when the tenant was put to sleep until it has
	// been woken.
	// +optional
	Asleep bool `json:"asleep,omitempty"`

	// Since is when it was put to sleep, or woken.
	// +optional
	Since *metav1.Time `json:"since,omitempty"`

	// Recorded is true once the tenant's usage history carries this change.
	// +optional
	Recorded bool `json:"recorded,omitempty"`
}

// TenantDeletion is what a purge (deletionPolicy: Delete) leaves behind.
type TenantDeletion struct {
	// KeepBundles keeps the tenant's backup bucket and the bundles in it
	// when everything else is deleted: the offboarding case, where the
	// tenant was handed a copy and a provider keeps one under contract.
	// Off by default -- a purge that leaves the backups behind has not
	// purged.
	// +optional
	KeepBundles bool `json:"keepBundles,omitempty"`
}

// KeepsBundles reports whether a Delete spares the backup bucket.
func (t *Tenant) KeepsBundles() bool {
	return t.Spec.Deletion != nil && t.Spec.Deletion.KeepBundles
}

// HasAdminAccount reports whether the tenant gets an administrator account
// of its own; true unless spec.admin.account says false.
func (t *Tenant) HasAdminAccount() bool {
	return t.Spec.Admin == nil || t.Spec.Admin.Account == nil || *t.Spec.Admin.Account
}

// AdminRequiresMFA reports whether the administrator must enrol a second
// factor; true unless the tenant says otherwise.
func (t *Tenant) AdminRequiresMFA() bool {
	if t.Spec.Admin == nil || t.Spec.Admin.RequireMFA == nil {
		return true
	}
	return *t.Spec.Admin.RequireMFA
}

type TenantSpec struct {
	// DisplayName is a human-readable name for this tenant/organization.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	DisplayName string `json:"displayName"`

	// Size is how much what runs once for this tenant asks the scheduler to
	// set aside: its apps and the platform's own components in its
	// namespace. A profile that states requests per size
	// (spec.package.sizes) is rendered with the block this names. Unset, the
	// cluster's default applies (the Cluster claim's tenantDefaults.size).
	// +optional
	// +kubebuilder:validation:Enum=small;medium;large
	Size string `json:"size,omitempty"`

	// Admin is how the tenant's administrator account is handed over. The
	// account is created with no password: its holder sets one through a
	// single-use, expiring link, mailed to a recovery address when the person
	// activating it gives one and otherwise shown, once, to them. The address
	// is not here: a person's address committed to git outlives the account.
	// +optional
	Admin *TenantAdmin `json:"admin,omitempty"`

	// SignUp is whether people make their own accounts in the realm. Unset
	// or off, they are invited; see TenantSignUp.
	// +optional
	SignUp *TenantSignUp `json:"signUp,omitempty"`

	// Partners are realms outside this tenant it has a relation with; see
	// TenantPartner. Written by the director, as the patch partners.yaml
	// beside the tenant. The Cluster claim's spec.partners.defaults are
	// partners of every tenant besides these; an entry here of the same
	// name replaces one.
	// +optional
	// +kubebuilder:validation:MaxItems=1000
	// +listType=map
	// +listMapKey=name
	Partners []TenantPartner `json:"partners,omitempty"`

	// PartnerCommissioners are the components, of this tenant or another,
	// that may ask the director to add a receiving partner (accept only) or
	// take one away. A component is admitted only when its profile declares
	// requires.services.partners.commission as well: the administrator who
	// names it here grants, and the profile asks. Declared by hand in git;
	// nothing writes it.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	PartnerCommissioners []TenantComponentRef `json:"partnerCommissioners,omitempty"`

	// AccountCommissioners are the components, of this tenant or another,
	// that may make an account in this tenant's realm for an address they
	// vouch for, and are handed a single-use link that sets its password.
	// The account holds spec.signUp.positions and nothing else. A component
	// is admitted only when its profile declares
	// requires.services.accounts.commission as well, and only while the
	// tenant takes sign-ups and has a realm to itself. Declared by hand in
	// git; nothing writes it.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	AccountCommissioners []TenantComponentRef `json:"accountCommissioners,omitempty"`

	// Positions are the tenant's own positions, beside the four every
	// tenant has (user, all-apps, app-administrator, tenant-administrator);
	// see TenantPosition.
	// +optional
	// +kubebuilder:validation:MaxItems=100
	// +listType=map
	// +listMapKey=name
	Positions []TenantPosition `json:"positions,omitempty"`

	// Teams are the tenant's teams; see TenantTeam.
	// +optional
	// +kubebuilder:validation:MaxItems=200
	// +listType=map
	// +listMapKey=name
	Teams []TenantTeam `json:"teams,omitempty"`

	// SignInTo are other tenants of this cluster this tenant's people may
	// sign in to with their account here: this tenant's half of the other's
	// spec.signInFrom.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	SignInTo []string `json:"signInTo,omitempty"`

	// SignInFrom are other tenants of this cluster whose people sign in here;
	// see TenantSignInFrom.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=tenant
	SignInFrom []TenantSignInFrom `json:"signInFrom,omitempty"`

	// PositionGivers are the components, of this tenant or another, that may
	// give this tenant's people some of its positions and take them again;
	// see TenantPositionGiver.
	// +optional
	// +kubebuilder:validation:MaxItems=16
	// +listType=map
	// +listMapKey=tenant
	// +listMapKey=component
	PositionGivers []TenantPositionGiver `json:"positionGivers,omitempty"`

	// Isolation describes the workload isolation boundaries for this tenant.
	// +optional
	Isolation *TenantIsolation `json:"isolation,omitempty"`

	// Mail configures the mail mode and settings for this tenant.
	// +optional
	Mail *TenantMail `json:"mail,omitempty"`

	// StoreTerms records that the tenant accepted the App Store's terms:
	// which version, and when. Written by the director when a person who
	// may install apps accepts them in the App Store, and carried in the
	// usage statistics report. Recorded, not enforced: nothing on the
	// cluster turns on it.
	// +optional
	StoreTerms *TenantStoreTerms `json:"storeTerms,omitempty"`

	// Quotas sets resource limits for this tenant.
	// +optional
	Quotas *TenantQuotas `json:"quotas,omitempty"`

	// LLM is what the tenant's apps may use at the platform's model gateway:
	// which external providers' models, and how much. Unset, they use the
	// models every tenant may use, without a cap. Written by the director
	// for the cluster's administrator, and for the tenant's own
	// administrator while it delegates the providers to them.
	// +optional
	LLM *TenantLLM `json:"llm,omitempty"`

	// Security is the realm policy this tenant runs under: how strong a
	// password has to be, how long a session lasts, what happens after
	// repeated failures. Unset leaves Keycloak's own defaults.
	//
	// Declared here rather than set through Keycloak's admin API, which is
	// what the console used to do. The composition turns this into the
	// realm's fields, so the policy is reviewable in git, survives a realm
	// being rebuilt, and needs no credential anywhere: the thing that changes
	// it is a commit, and the thing that applies it is the reconciler that
	// owns the realm.
	// +optional
	Security *TenantSecurity `json:"security,omitempty"`

	// DeletionPolicy controls behavior when the Tenant CR is deleted.
	// Defaults to Retain.
	// +optional
	// +kubebuilder:default=Retain
	DeletionPolicy DeletionPolicy `json:"deletionPolicy,omitempty"`

	// Deletion refines what a Delete leaves behind.
	// +optional
	Deletion *TenantDeletion `json:"deletion,omitempty"`

	// Hibernation puts the tenant to sleep: no pod of it runs, and its
	// namespaces, volumes, databases, buckets, realm and routes are kept, so
	// that waking it is a matter of its pods starting.
	// +optional
	Hibernation *TenantHibernation `json:"hibernation,omitempty"`

	// Apps lists the applications to install for this tenant.
	// +optional
	Apps []TenantApp `json:"apps,omitempty"`

	// Homes names, per contract, the installed app that is the tenant's home
	// for that kind of data (file-store, calendar-store, contacts-store):
	// the provider every consumer of the contract is bound to. A contract
	// not named here is bound to an installed provider of it, the first by
	// name; one named here whose app is not installed binds nobody.
	// +optional
	// +kubebuilder:validation:MaxProperties=3
	// +kubebuilder:validation:XValidation:rule="self.all(k, k in ['file-store', 'calendar-store', 'contacts-store'])",message="homes names file-store, calendar-store or contacts-store"
	Homes map[string]string `json:"homes,omitempty"`

	// ContactsBook is whose address book at the home the contacts an app
	// keeps are kept equal to: each person's own, or one the tenant shares.
	// +optional
	// +kubebuilder:validation:Enum=person;shared
	// +kubebuilder:default=person
	ContactsBook string `json:"contactsBook,omitempty"`

	// TokenEntries is how this tenant's token entries come to be served: a
	// component's address that takes a token of the tenant's realm in place
	// of a session. Unset, each waits for the perimeter approver's approval.
	// +optional
	TokenEntries *TenantTokenEntries `json:"tokenEntries,omitempty"`

	// Catalogue is where this tenant may install from beside the catalogs
	// the whole cluster offers: the catalogs only this tenant sees, and
	// whether its own administrators may add them.
	//
	// The director reads and writes it, in the tenant's manifest in git.
	// Nothing in the cluster acts on it: what an install may use is decided
	// when the director resolves a coordinate, and what a tenant may roll out
	// is decided by the origin a materialized profile carries.
	// +optional
	Catalogue *TenantCatalogue `json:"catalogue,omitempty"`

	// PlatformAccess is what the tenant opens to the platform's own people
	// beyond the director: whether the platform's administrators may sign in
	// to the tenant. The tenant's own administrators write it, through the
	// director, in the tenant's manifest in git; it is not the tenant's
	// operated_by consent and is set and withdrawn on its own.
	// +optional
	PlatformAccess *TenantPlatformAccess `json:"platformAccess,omitempty"`

	// Locales are the languages this tenant's realm renders its login and
	// account pages in, as ISO 639-1 codes (AD-15). Empty means the
	// platform's own set.
	//
	// Languages rather than locales: Keycloak serves de-CH from its German
	// catalog, and a realm listing regional codes offers a picker full of
	// entries that render identically.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Pattern=`^[a-z]{2}(-[A-Za-z0-9]{2,8})?$`
	Locales []string `json:"locales,omitempty"`

	// Country is the country the tenant is in, as an ISO 3166-1 alpha-2 code
	// in upper case (CH, DE). A component whose profile names
	// valueMapping.platform.countryKey is told it; the App Store app asks a
	// store for the support offered there. Unset: no country is assumed.
	// +optional
	// +kubebuilder:validation:Pattern=`^[A-Z]{2}$`
	Country string `json:"country,omitempty"`

	// Organization is who the tenant is: the facts an app needs to set itself
	// up for this organization rather than a placeholder (its company, its
	// currency, its clock). Its administrators fill it in under Tenant
	// Settings; a component whose profile names
	// valueMapping.platform.organizationKey is told it. An app reads it when
	// it sets itself up, so a later change does not rewrite what the app
	// already holds.
	// +optional
	Organization *TenantOrganization `json:"organization,omitempty"`

	// Privileges are the privilege requests a person granted for this
	// tenant's components (AD-5). They live here because a grant has to
	// survive the thing it applies to: a Component is rebuilt from its
	// profile and can be deleted and recreated, while the record that a named
	// person said yes on a named date must not be. The Tenant comes from git,
	// so this is also what makes an approval a commit rather than an edit
	// somebody made to a live object.
	//
	// The operator copies each entry onto the Component named by Install. A
	// grant for a component that does not exist is kept and ignored, because
	// an app can be uninstalled and reinstalled and re-asking for an approval
	// that was already given is how approvals become a formality.
	// +optional
	// +listType=map
	// +listMapKey=install
	// +listMapKey=privilege
	// +kubebuilder:validation:MaxItems=256
	Privileges []TenantPrivilegeGrant `json:"privileges,omitempty"`

	// TrustedDomains are domains outside the cluster trusted for this
	// tenant alone, beside those the cluster trusts
	// (PlatformSecurityPolicy spec.trustedDomains).
	// +optional
	TrustedDomains *TenantTrustedDomains `json:"trustedDomains,omitempty"`

	// Builds is the key the tenant's own build server signs its actions
	// with, and the repository they come from: what a profile at trustTier
	// workspace-built is held to before it runs.
	// +optional
	Builds *TenantBuilds `json:"builds,omitempty"`

	// Grants are what each app of the tenant may consume from the others,
	// and which of them may consume from it, as the tenant's administrators
	// granted it (can_grant). The director writes them as the patch
	// grants.yaml beside the tenant; the operator makes each the AppGrant of
	// its app in the tenant's namespace, and removes an AppGrant it made
	// whose entry is gone.
	// +optional
	// +listType=map
	// +listMapKey=app
	// +kubebuilder:validation:MaxItems=256
	Grants []TenantAppGrant `json:"grants,omitempty"`

	// Exposures are the perimeter surfaces a perimeter approver published
	// (AD-6): what this tenant has on the internet, from when, until when,
	// and who said so.
	//
	// Here for the same reason the grants are: the decision has to outlive
	// the thing it applies to, and it has to be a commit rather than an edit
	// somebody made to a live object. The operator copies each entry onto the
	// Component it names, and the Component's reconcile is what stands the
	// proxy up in the tenant's DMZ.
	//
	// It is also the registry. Every URL this tenant publishes is one of
	// these, which is what lets "what of ours is on the internet" be answered
	// by the thing that put it there.
	// +optional
	// +listType=map
	// +listMapKey=install
	// +listMapKey=exposureName
	// +kubebuilder:validation:MaxItems=256
	Exposures []TenantExposure `json:"exposures,omitempty"`
}

// ExposureDirection is which way an approved way to the home carries a
// person's data.
// +kubebuilder:validation:Enum=oneWay;twoWay
type ExposureDirection string

const (
	// ExposureDirectionOneWay: from the outside service into the home.
	ExposureDirectionOneWay ExposureDirection = "oneWay"
	// ExposureDirectionTwoWay: into the home, and back to the outside
	// service what the person changes in the home.
	ExposureDirectionTwoWay ExposureDirection = "twoWay"
)

// TenantExposure is one published surface, against one of the tenant's
// components.
//
// The fields are spelled out rather than embedded so the two list map keys can
// be the component and the entry: together they are what makes a published
// surface unique, and letting the API server enforce that is better than a
// controller finding two answers to how long something is on the internet.
// +kubebuilder:validation:XValidation:rule="!has(self.direction) || (has(self.kind) && self.kind == 'bridgeWay')",message="direction is for an approval of kind bridgeWay: no other approval has a direction"
type TenantExposure struct {
	// Install names the Component this publishes from.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	Install string `json:"install"`

	// ExposureName names an entry of that component's profile that asks for
	// approval: one whose surface is perimeter or inside, or one behind
	// sign-in that declares the Authorization header the app's own. Only a
	// perimeter or inside entry is ever published: the operator checks the
	// entry's surface, because enabling a gateway entry by name would
	// otherwise put the component's authenticated surface on the internet.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	ExposureName string `json:"exposureName"`

	// Kind is what was approved, set by the director from what the profile's
	// entry declared when the approver said yes: a public address, a public
	// address that passes the caller's Authorization header to the app, an
	// address only the cluster's pods reach that does the same, or an entry
	// behind sign-in whose Authorization header is the app's own.
	// Empty is a public address, which is all an approval was before kinds
	// were recorded. The operator acts on an approval only while the entry
	// still declares this kind, so a profile that later asks for more is
	// not given it on the strength of an earlier yes.
	// +optional
	Kind ExposureKind `json:"kind,omitempty"`

	// SignInCookies are, for an approval of kind publicAppSignIn, the
	// cookies and paths of the app's own sign-in the approver approved, set
	// by the director from what the profile's entry declared then. The
	// proxy passes only those the entry still declares among them, so a
	// profile that later names more is not given them on this approval.
	// +optional
	SignInCookies *SignInCookies `json:"signInCookies,omitempty"`

	// ClientRedirectURIs are, for an approval of kind tokenEntry, further
	// addresses a program may be sent back to once the person has signed in,
	// beside those the profile's entry declares: the approver's own word,
	// for a program that runs as a website under an address the profile
	// cannot know, such as one of the tenant's own apps. Each is an exact
	// https address, with no wildcard. The realm client of the entry accepts
	// them for as long as the approval is in force.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:Pattern=`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?/[A-Za-z0-9._~:/-]*$`
	ClientRedirectURIs []string `json:"clientRedirectURIs,omitempty"`

	// Direction is, for an approval of kind bridgeWay of a way to the home,
	// which way the approver has the person's data go: oneWay from the
	// outside service into the home, or twoWay, where the bridge also writes
	// back to the service what the person changes in the home, with the
	// scopes the profile's way names for that (scopesBothWays). The
	// approver's own word, set by the director for a way that declares those
	// scopes. Empty is oneWay. The operator acts on twoWay only while the
	// profile's way still declares those scopes; otherwise the approval
	// stands as oneWay.
	// +optional
	Direction ExposureDirection `json:"direction,omitempty"`

	// Owner is the subject that published it, set by the director from the
	// caller's token.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Owner string `json:"owner"`

	// ExpiresAt is when it stops answering, for a surface published for a
	// while. Optional: one meant to stay has none.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// ReviewAt is when the owner and the approver look at it again. Always
	// set; overdue is reported and takes nothing down.
	ReviewAt metav1.Time `json:"reviewAt"`

	// Reason is why this is public, in the approver's words.
	// +optional
	// +kubebuilder:validation:MaxLength=2000
	Reason string `json:"reason,omitempty"`

	// PublishedAt is when it was first published. It does not change when
	// the entry is reviewed.
	// +optional
	PublishedAt *metav1.Time `json:"publishedAt,omitempty"`

	// LastReviewedBy is the subject that last confirmed this should stay
	// public, and LastReviewedAt when. Publishing is the first review, and
	// the owner may well be the reviewer every time: what is asked for is a
	// regular look, not a second person.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	LastReviewedBy string `json:"lastReviewedBy,omitempty"`
	// +optional
	LastReviewedAt *metav1.Time `json:"lastReviewedAt,omitempty"`

	// Apex is the approver saying that this surface is for the tenant's
	// bare name: the cluster's main address for the one tenant that may hold
	// it -- the one the Cluster claim names, or the user tenant of a
	// single-tenancy cluster -- and the tenant's own zone or domain for any
	// other. The profile's entry must say apex too; neither alone publishes
	// anything. One surface per tenant at a time.
	// +optional
	Apex bool `json:"apex,omitempty"`

	// ApexAcknowledgedBy is the subject that acknowledged the rule for a
	// website on a bare name, and ApexAcknowledgedAt when: only a site
	// whose scripts the organization itself controls. A script on a bare
	// name can set cookies the browser sends to the sign-in addresses, and
	// the platform cannot check what a site loads, so the approver is told
	// and says so. Set by the director from the caller's token, on an apex
	// entry only. It is a record: the operator publishes by Apex, and an
	// entry approved before the rule was asked carries neither.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	ApexAcknowledgedBy string `json:"apexAcknowledgedBy,omitempty"`
	// +optional
	ApexAcknowledgedAt *metav1.Time `json:"apexAcknowledgedAt,omitempty"`

	// Alias is a second address for this surface, directly under the
	// cluster's own domain: the one label of <alias>.<kernelDomain>. The
	// surface answers there as well as at its own address, with the same
	// paths and held to the same limits. It is the cluster administrator's
	// to set, not the approver's, on a surface that is already published:
	// a name under the cluster's domain is the cluster's to give. A label
	// the platform keeps, or one a tenant is named, publishes nothing.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Alias string `json:"alias,omitempty"`

	// AliasSetBy is the subject that set the alias, and AliasSetAt when.
	// Set by the director from the caller's token. A record: the operator
	// publishes by Alias.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	AliasSetBy string `json:"aliasSetBy,omitempty"`
	// +optional
	AliasSetAt *metav1.Time `json:"aliasSetAt,omitempty"`
}

// Enablement is this entry as the Component carries it.
func (e *TenantExposure) Enablement() ExposureEnablement {
	return ExposureEnablement{
		ExposureName:  e.ExposureName,
		Kind:          e.Kind,
		SignInCookies: e.SignInCookies,
		// A copy: the Component's list is its own.
		ClientRedirectURIs: append([]string(nil), e.ClientRedirectURIs...),
		Direction:          e.Direction,
		Owner:              e.Owner,
		ExpiresAt:          e.ExpiresAt,
		ReviewAt:           e.ReviewAt,
		Apex:               e.Apex,
		Alias:              e.Alias,
	}
}

// TenantPrivilegeGrant is one grant, against one of the tenant's components.
//
// The fields of PrivilegeGrant are spelled out rather than embedded so that
// this is one flat object in the CRD and the two list map keys can be the
// component and the privilege -- together they are what makes a grant unique,
// and letting the API server enforce that is better than a controller
// discovering two answers to the same question.
// TenantAppGrant is one app's grant, with who gave it and when.
type TenantAppGrant struct {
	AppGrantSpec `json:",inline"`

	// GrantedBy is the Keycloak subject who granted it, set by the director
	// from the caller's token, never supplied by a caller. Empty only on a
	// grant carried over from before grants were recorded here; its commit
	// still names who made it.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	GrantedBy string `json:"grantedBy,omitempty"`

	// GrantedAt is when.
	// +optional
	GrantedAt *metav1.Time `json:"grantedAt,omitempty"`

	// Reason in the granter's words, where they gave one.
	// +optional
	// +kubebuilder:validation:MaxLength=2000
	Reason string `json:"reason,omitempty"`
}

type TenantPrivilegeGrant struct {
	// Install names the Component this grant is for, which is the component's
	// object name in the tenant's namespace.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	Install string `json:"install"`

	// Privilege names one entry of the profile's request, as <kind>/<name>.
	// +kubebuilder:validation:Pattern=`^(podSecurity|egress|clusterRoles|apiExtensions)/[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=80
	Privilege string `json:"privilege"`

	// Approver is the Keycloak subject who said yes, set by the director from
	// the caller's token. Never supplied by a caller: a grant that could name
	// its own approver would record nothing.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Approver string `json:"approver"`

	ApprovedAt metav1.Time `json:"approvedAt"`

	// Reason is a comment the approver may leave, in their own words. The
	// profile already said why it wants the privilege.
	// +optional
	// +kubebuilder:validation:MaxLength=2000
	Reason string `json:"reason,omitempty"`

	// ExpiresAt bounds the grant. A waiver with no expiry is a waiver nobody
	// reviews.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`

	// Digest pins a grant to what it approved: for apiExtensions, sha256 of
	// the request as the approver read it (security.APIExtensionDigest); for
	// an egress request by address, sha256 of its rule
	// (security.EgressRuleDigest). A request whose definitions or rule
	// changed is not answered by it, and the install waits for a new
	// approval.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest,omitempty"`

	// Hosts are the hosts an egress grant answered, each one name, lower
	// case, with a port where it is not 443: for a request by host, its
	// hosts as the approver read them; for a request whose hosts are named
	// at approval (hostsAtApproval), the hosts the approver named. The grant
	// opens those the request still names; a host the request adds waits
	// for a new approval.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=259
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?(:[1-9][0-9]{0,4})?$`
	Hosts []string `json:"hosts,omitempty"`
}

// Grant is this entry as the Component carries it.
func (g *TenantPrivilegeGrant) Grant() PrivilegeGrant {
	return PrivilegeGrant{
		Privilege:  g.Privilege,
		Approver:   g.Approver,
		ApprovedAt: g.ApprovedAt,
		Reason:     g.Reason,
		ExpiresAt:  g.ExpiresAt,
		Digest:     g.Digest,
		Hosts:      g.Hosts,
	}
}

// TenantIsolation describes the namespace and identity boundaries.
type TenantIsolation struct {
	// Mode selects the isolation strategy. Defaults to namespace.
	// +optional
	// +kubebuilder:default=namespace
	Mode IsolationMode `json:"mode,omitempty"`

	// Namespace overrides the target namespace name.
	// Defaults to "tenant-{tenant-name}" when not set.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9\-]*[a-z0-9]$`
	Namespace string `json:"namespace,omitempty"`

	// KeycloakRealm is the Keycloak realm name for this tenant.
	// Defaults to the tenant name. A DNS label: the identity Jobs pass it to
	// shell scripts and Keycloak URLs.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9\-]*[a-z0-9])?$`
	KeycloakRealm string `json:"keycloakRealm,omitempty"`

	// DatabasePrefix is the prefix for all database names belonging to this tenant.
	// Defaults to "{tenant-name}_".
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9_]*$`
	DatabasePrefix string `json:"databasePrefix,omitempty"`

	// S3Prefix is the prefix for all S3 bucket names belonging to this tenant.
	// Defaults to "{tenant-name}-".
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9\-]*$`
	S3Prefix string `json:"s3Prefix,omitempty"`
}

// TenantStoreTerms is one acceptance of a store's terms.
type TenantStoreTerms struct {
	// Version is the version of the terms the store named when they were
	// accepted.
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9._-]{1,64}$`
	Version string `json:"version"`

	// AcceptedAt is when they were accepted.
	AcceptedAt metav1.Time `json:"acceptedAt"`
}

// TenantMail configures the mail stack for this tenant.
type TenantMail struct {
	// Mode selects the mail delivery strategy. Defaults to selfhosted.
	// +optional
	// +kubebuilder:default=selfhosted
	Mode MailMode `json:"mode,omitempty"`

	// SmtpCredentialsSecret is the name of an existing Kubernetes Secret in the
	// kernel namespace that contains SMTP relay credentials for external mail
	// delivery. Required when mode=external.
	// The Secret must provide keys: host, port, username, password.
	// +optional
	SmtpCredentialsSecret string `json:"smtpCredentialsSecret,omitempty"`
}

// TenantLLM is what a tenant's apps may use at the model gateway.
//
// Every tenant may use the models the cluster serves itself (the Cluster
// claim's spec.llm.instances). A provider's models are the tenant's only
// when Providers names the provider: a prompt sent to one leaves the
// cluster.
type TenantLLM struct {
	// Providers are the external providers, by their name in the Cluster
	// claim's spec.llm.providers, whose models this tenant's apps may use. A
	// name the claim does not list gives nothing.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:items:MaxLength=40
	Providers []string `json:"providers,omitempty"`

	// Budget caps the tenant's use of the gateway, all its apps together.
	// Unset, nothing is capped for the tenant as a whole. Set by the
	// cluster's administrator only.
	// +optional
	Budget *TenantLLMBudget `json:"budget,omitempty"`

	// Delegated says the tenant's own administrators may change Providers
	// as well. Off unless the cluster's administrator turns it on; a
	// tenant's administrator cannot, nor change Budget.
	// +optional
	Delegated bool `json:"delegated,omitempty"`
}

// TenantLLMBudget is a tenant's cap at the model gateway. Each field is
// optional; a field left out caps nothing. The gateway refuses a request of
// the tenant's apps once a limit is reached.
type TenantLLMBudget struct {
	// MaxBudget is what the tenant may spend per period, in whole US dollars
	// at the gateway's prices. A model the cluster serves itself costs
	// nothing; the limits per minute hold for it.
	// +optional
	// +kubebuilder:validation:Minimum=0
	MaxBudget *int64 `json:"maxBudget,omitempty"`

	// BudgetDuration is the period after which spend starts again from
	// nothing, e.g. 30d or 1mo. Unset, it never does.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9]+(s|m|h|d|w|mo)$`
	BudgetDuration string `json:"budgetDuration,omitempty"`

	// RPMLimit is the requests per minute.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RPMLimit *int64 `json:"rpmLimit,omitempty"`

	// TPMLimit is the tokens per minute.
	// +optional
	// +kubebuilder:validation:Minimum=1
	TPMLimit *int64 `json:"tpmLimit,omitempty"`
}

// TenantQuotas defines resource consumption limits for this tenant.
type TenantQuotas struct {
	// Storage is the total storage quota (PVCs + S3 buckets).
	// +optional
	Storage *resource.Quantity `json:"storage,omitempty"`

	// CPU caps the sum of container CPU **limits** in the namespace.
	//
	// A limit is a burst ceiling, not a reservation: it is what a container may
	// spike to, and the scheduler does not set anything aside for it. Chart
	// defaults are generous with limits — one tenant running Nextcloud, an
	// office suite and the App Store sums to roughly six cores of limits while
	// reserving one — so this number does not correspond to hardware and must
	// not be the one a plan is sold on. It exists to bound the blast radius of
	// a runaway container. Sell RequestsCPU.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory caps the sum of container memory **limits** in the namespace.
	// The burst ceiling, for the same reason as CPU. Sell RequestsMemory.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`

	// RequestsCPU caps the sum of container CPU **requests** in the namespace.
	//
	// Requests are what the scheduler actually reserves, so this is the number
	// that maps one-to-one onto purchased capacity: two cores of requests is
	// two cores of a node that nothing else can schedule into. It is therefore
	// the quantity a ResourcePlan is priced on.
	//
	// Safe to impose on a namespace that already has pods: the tenant
	// LimitRange sets defaultRequest (100m / 128Mi), so a container that
	// declares no request still has one and the quota cannot reject it.
	// +optional
	RequestsCPU *resource.Quantity `json:"requestsCpu,omitempty"`

	// RequestsMemory caps the sum of container memory **requests** in the
	// namespace — reserved capacity, priced, as RequestsCPU is.
	// +optional
	RequestsMemory *resource.Quantity `json:"requestsMemory,omitempty"`

	// MaxPods caps the number of pods in the tenant namespace (init Jobs + app workloads).
	// +optional
	// +kubebuilder:validation:Minimum=1
	MaxPods int32 `json:"maxPods,omitempty"`

	// RunsMaxPods caps the number of pods in the tenant's namespace for
	// runs. Runs have a quota of their own, so that they cannot take the
	// capacity of the tenant's apps, nor the apps theirs.
	// +optional
	// +kubebuilder:validation:Minimum=1
	RunsMaxPods int32 `json:"runsMaxPods,omitempty"`

	// RunsCPU caps the sum of container CPU in the tenant's namespace for
	// runs. A run reserves what it may use, so this is both.
	// +optional
	RunsCPU *resource.Quantity `json:"runsCpu,omitempty"`

	// RunsMemory caps the sum of container memory in the tenant's namespace
	// for runs.
	// +optional
	RunsMemory *resource.Quantity `json:"runsMemory,omitempty"`
}

// TenantOrganization is who a tenant is, as its apps are told it. Its
// country and languages are the Tenant's own spec.country and spec.locales.
type TenantOrganization struct {
	// LegalName is the name the organization is registered under (Example AG),
	// beside the tenant's display name, which is what its people call it.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	LegalName string `json:"legalName,omitempty"`

	// Currency is the organization's currency, ISO 4217 (CHF, EUR).
	// +optional
	// +kubebuilder:validation:Pattern=`^[A-Z]{3}$`
	Currency string `json:"currency,omitempty"`

	// TimeZone is the organization's time zone, an IANA name (Europe/Zurich).
	// +optional
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`
	TimeZone string `json:"timeZone,omitempty"`

	// FiscalYearStartMonth is the month the organization's fiscal year begins
	// in, 1 to 12. Unset: January.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=12
	FiscalYearStartMonth int32 `json:"fiscalYearStartMonth,omitempty"`

	// Address is where the organization is. Its country is spec.country.
	// +optional
	Address *TenantAddress `json:"address,omitempty"`

	// Website is the organization's public site, an http(s) address.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^https?://[^\s]+$`
	Website string `json:"website,omitempty"`

	// Email is the organization's contact address.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:Pattern=`^[^@\s]+@[^@\s]+$`
	Email string `json:"email,omitempty"`

	// Phone is the organization's phone number, preferably international
	// (+41 44 123 45 67).
	// +optional
	// +kubebuilder:validation:MaxLength=40
	Phone string `json:"phone,omitempty"`

	// TaxID is the organization's VAT number (CHE-123.456.789 MWST,
	// DE123456789).
	// +optional
	// +kubebuilder:validation:MaxLength=40
	TaxID string `json:"taxId,omitempty"`

	// RegistrationNumber is its number in the commercial register
	// (CHE-123.456.789, HRB 12345).
	// +optional
	// +kubebuilder:validation:MaxLength=40
	RegistrationNumber string `json:"registrationNumber,omitempty"`
}

// TenantAddress is a postal address without its country.
type TenantAddress struct {
	// Street is the street and number, a line per line of the address.
	// +optional
	// +kubebuilder:validation:MaxLength=200
	Street string `json:"street,omitempty"`
	// PostalCode is the postal code.
	// +optional
	// +kubebuilder:validation:MaxLength=20
	PostalCode string `json:"postalCode,omitempty"`
	// City is the city or town.
	// +optional
	// +kubebuilder:validation:MaxLength=100
	City string `json:"city,omitempty"`
	// Region is the state, canton or province, where the address has one.
	// +optional
	// +kubebuilder:validation:MaxLength=100
	Region string `json:"region,omitempty"`
}

// TenantPlatformAccess is what a tenant opens to the platform's own people.
type TenantPlatformAccess struct {
	// AdminsEnter says the cluster's administrators (the Cluster claim's
	// role holders admin) may sign in to this tenant, through the kernel
	// realm, and are given its position tenant-administrator, which is taken
	// again when this goes off: the tenant's realm composes the identity
	// provider "kernel" while this is on. Off unless the tenant's own
	// administrators turn it on, or the cluster's administrator did when
	// creating the tenant.
	// +optional
	AdminsEnter bool `json:"adminsEnter,omitempty"`

	// SetBy names who turned adminsEnter on, and SetAt says when. They are
	// what a console tells the tenant's administrators, who may not have
	// turned it on themselves (setAtCreation).
	// +optional
	// +kubebuilder:validation:MaxLength=320
	SetBy string `json:"setBy,omitempty"`
	// +optional
	SetAt *metav1.Time `json:"setAt,omitempty"`

	// SetAtCreation says the cluster's administrator turned adminsEnter on
	// when creating the tenant, the one time it is theirs to turn on. The
	// tenant's own administrators turn it off, and on again, as ever.
	// +optional
	SetAtCreation bool `json:"setAtCreation,omitempty"`
}

// PlatformAdminsEnter says whether the platform's administrators may sign in
// to this tenant (spec.platformAccess.adminsEnter).
func (t *Tenant) PlatformAdminsEnter() bool {
	return t.Spec.PlatformAccess != nil && t.Spec.PlatformAccess.AdminsEnter
}

// TenantTokenEntries is a tenant's choice for its token entries.
type TenantTokenEntries struct {
	// Approval says whether a token entry needs the perimeter approver's
	// approval before it is served. "required", and unset, it does. "waived"
	// serves a token entry as soon as its component is installed, and takes
	// effect only on a cluster whose claim allows tenants the choice
	// (spec.tokenEntries.tenantsMayWaiveApproval); elsewhere it changes
	// nothing. Only a profile of trustTier platform declares a token entry,
	// and a person still needs the right to use the component.
	// +optional
	// +kubebuilder:validation:Enum=required;waived
	Approval string `json:"approval,omitempty"`

	// SessionMaxHours is how long a sign-in through one of this tenant's
	// token entries lasts before the person signs in again. Unset, it is 4
	// hours (DefaultTokenEntrySessionHours). Longer takes effect only on a
	// cluster whose claim allows tenants the choice
	// (spec.tokenEntries.tenantsMayExtendSessions), and never past the
	// tenant's own sign-in (spec.session.maxHours); a profile that states a
	// shorter sessionMaxAge keeps it. A program keeps what renews its tokens
	// on the person's computer, so this bounds what a copy of it is worth.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=24
	SessionMaxHours *int32 `json:"sessionMaxHours,omitempty"`
}

// DefaultTokenEntrySessionHours is how long a sign-in through a token entry
// lasts when the tenant states nothing, or the cluster does not let it.
const DefaultTokenEntrySessionHours int32 = 4

// TokenEntryApprovalWaived is spec.tokenEntries.approval of a tenant whose
// token entries need no approval.
const TokenEntryApprovalWaived = "waived"

// TenantBuilds is the tenant's trust in its own builds. The tenant's
// administrator proposes a key; it is trusted only once the tenant's
// perimeter approver approved exactly that key, because a trusted key lets
// whatever it signs run as the tenant's actions.
type TenantBuilds struct {
	// Trusted is the key and repository an action at trustTier
	// workspace-built is checked against. Unset, no such action runs.
	// +optional
	Trusted *TenantBuildKey `json:"trusted,omitempty"`

	// Proposed is a key the tenant's administrator set that waits for the
	// perimeter approver. It is trusted for nothing.
	// +optional
	Proposed *TenantBuildKey `json:"proposed,omitempty"`
}

// TenantBuildKey is one public key and the repository the builds it signs
// are pushed to.
type TenantBuildKey struct {
	// Repository is the name of an OCI repository declared for this
	// tenant. An action's image must lie inside its address, and its
	// signature is read with its credential.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Repository string `json:"repository"`

	// PublicKey is the PEM-encoded public key (ECDSA, Ed25519 or RSA) the
	// signatures are made with, as cosign's key pair writes it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	PublicKey string `json:"publicKey"`
}

// TenantTrustedDomains is a tenant's own list of trusted domains and whether
// the tenant may keep one.
type TenantTrustedDomains struct {
	// Delegated says the tenant's perimeter approver may add and remove
	// domains for this tenant. Off unless the cluster's administrator turns
	// it on; a tenant's administrator cannot. While it is off, Domains
	// answers nothing.
	// +optional
	Delegated bool `json:"delegated,omitempty"`

	// Domains are trusted for this tenant: an egress request of one of its
	// installs that names hosts is granted without a further answer when
	// every host is in a domain listed here or in the cluster's list, or
	// under one.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`
	Domains []string `json:"domains,omitempty"`
}

// TenantCatalogue is a tenant's own catalogs and who may add them.
type TenantCatalogue struct {
	// Delegated says the tenant's own administrators may add and remove
	// catalogs for this tenant. Off unless the cluster's administrator
	// turns it on; a tenant's administrator cannot.
	// +optional
	Delegated bool `json:"delegated,omitempty"`

	// Sources are the catalogs only this tenant sees.
	// +optional
	// +listType=map
	// +listMapKey=name
	Sources []TenantCatalogueSource `json:"sources,omitempty"`
}

// TenantCatalogueSource is one catalog of a tenant: an address that serves
// index.yaml and profiles/<name>.yaml, or an OCI artifact that holds them,
// read with the credential of a repository the tenant declared. A catalog
// is never kept in the cluster's deployments repository, which holds the
// cluster's state only: there is no field for a directory of it, and a
// source that names one where an address or an artifact belongs is refused.
//
// +kubebuilder:validation:XValidation:rule="(has(self.url) ? 1 : 0) + (has(self.oci) ? 1 : 0) == 1",message="a catalogue states where it is read from once: url or oci (a directory of the deployments repository, path, is not a catalogue source)"
type TenantCatalogueSource struct {
	// Name is the catalog's name: the first half of a coordinate,
	// <name>/<app>. It is not the name of a catalog of the whole cluster,
	// nor of another catalog of this tenant.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// URL is the https address the catalog is served from.
	// +kubebuilder:validation:Pattern=`^https://`
	// +kubebuilder:validation:MaxLength=2048
	// +optional
	URL string `json:"url,omitempty"`

	// OCI is an OCI artifact the catalog is kept as, in place of an
	// address: read with the credential of a repository declared for this
	// tenant, and with no other.
	// +optional
	OCI *CatalogueOCISource `json:"oci,omitempty"`

	// AddedBy says who added it: the cluster's administrator, or the
	// tenant's own under delegation. A tenant's administrator removes only
	// what the tenant added.
	// +kubebuilder:validation:Enum=cluster;tenant
	// +kubebuilder:default=cluster
	// +optional
	AddedBy string `json:"addedBy,omitempty"`
}

// CatalogueOCISource is a catalog kept as an OCI artifact: one layer, a
// gzip'd tar of index.yaml and profiles/<name>.yaml, of the artifact type
// application/vnd.gentianos.catalogue.v1.
type CatalogueOCISource struct {
	// Repository is the name of the repository whose credential the
	// artifact is read with: one declared for the tenant, for a tenant's
	// catalog; one declared for the cluster, for a catalog of the whole
	// cluster. The artifact must lie inside its address.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Repository string `json:"repository"`

	// Artifact is the reference, without a scheme:
	// <registry host>/<repository>:<tag>, or @sha256:<digest> in place of
	// or after the tag. It is pulled over https, on port 443, from a public
	// host.
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+(:443)?/[a-z0-9._/-]+(:[A-Za-z0-9_][A-Za-z0-9._-]{0,127})?(@sha256:[a-f0-9]{64})?$`
	// +kubebuilder:validation:MaxLength=1024
	Artifact string `json:"artifact"`
}

// Who added a tenant's catalog.
const (
	CatalogueAddedByCluster = "cluster"
	CatalogueAddedByTenant  = "tenant"
)

// TenantApp specifies a desired application installation for a tenant.
//
// +kubebuilder:validation:XValidation:rule="has(self.profile) || has(self.profileRef)",message="either profile or profileRef is required"
type TenantApp struct {
	// Profile is the name of the ComponentProfile to install.
	// When profileRef is set, the operator resolves it to a concrete profile name
	// and may populate this field for observability.
	// +optional
	Profile string `json:"profile,omitempty"`

	// ProfileRef selects a ComponentProfile by catalog identity (family, version, edition,
	// offering tier). Takes precedence over profile when resolving installs.
	// +optional
	ProfileRef *ProfileReference `json:"profileRef,omitempty"`

	// Digest pins the profile bundle this app was installed from: the build
	// the install asked for. It is a field of the install and not part of the
	// profile's name, so the same app keeps one name across builds.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest,omitempty"`

	// UpdateMode overrides, for this tenant and this app, how the app moves
	// to newer builds: latest (the platform moves it), manual (the
	// cluster's administrator does) or tenant (the tenant's administrator
	// may). Written by the cluster's administrator through the director;
	// absent, the cluster's policy for the app applies.
	// +optional
	// +kubebuilder:validation:Enum=latest;manual;tenant
	UpdateMode string `json:"updateMode,omitempty"`

	// MovedAt is when the pin was last moved to another build, RFC 3339,
	// and MovedBy who or what moved it: a person's id, or the policy that
	// did ("policy:latest"). Written by the director with the digest; the
	// Component carries both onto its rollout record, and a move the
	// platform rolled back is tried again only when a later MovedAt asks.
	// +optional
	// +kubebuilder:validation:MaxLength=40
	MovedAt string `json:"movedAt,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	MovedBy string `json:"movedBy,omitempty"`

	// Catalogue is the catalog the pinned build was fetched from: the first
	// half of its coordinate, <catalogue>/<profile>. It is written with the
	// digest by an install that fetched the bundle from that catalog's
	// source, and is absent on every other entry.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Catalogue string `json:"catalogue,omitempty"`

	// Config provides per-tenant overrides for this app installation.
	// Values here are merged over the profile's package.extraValues.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Config *TenantAppConfig `json:"config,omitempty"`

	// Addons lists the addon profiles activated inside this app for this tenant —
	// customization-ladder rung L3. Each entry names a ComponentProfile carrying
	// gentianos.io/deployment-role: addon in the same family as this app.
	//
	// Addons are activation state *inside* the installed app, not separate
	// installs: they never appear as their own entries in spec.apps, get no App
	// claim of their own, and are applied through the app's native mechanism
	// (Odoo `-i`, Nextcloud `occ app:enable`).
	//
	// The App Store writes this list — pre-filled from an AppPackage preset when
	// one is chosen, then editable afterwards. Every entry that resolves is
	// activated, whatever its edition: the platform gates none, and a paid
	// addon arrives only where the tenant holds a credential for the
	// repository it is pulled from. See gentian-os/docs/guides/app-customization.md §4.2.
	// +optional
	// +listType=set
	Addons []string `json:"addons,omitempty"`

	// AddonPins pins addons of this app to the build each was installed
	// from, like digest and catalog do for the app itself. It is keyed by
	// the addon's name and stands beside addons rather than inside it: addons
	// stays the list of names every reader walks, and an addon with no entry
	// here is activated unpinned, as before.
	//
	// A pinned addon is rolled out only from a profile shown to be that
	// build. Until it is, the base it activates inside is held as it runs.
	// An entry naming an addon that is not in addons pins nothing.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	AddonPins []AddonPin `json:"addonPins,omitempty"`

	// DefaultGrant is accepted and has no effect. An app reaches people
	// through the positions it is given to (positions) and through the
	// position all-apps, which uses every installed app.
	// +optional
	DefaultGrant bool `json:"defaultGrant,omitempty"`

	// Positions names the positions of the tenant whose holders use this
	// app: each holds the app's role user. A name is one of the positions
	// every tenant has or one the tenant declares (spec.positions); a name
	// that is neither gives nothing, and neither does user, the position
	// that enters the desktop and uses no app.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Positions []string `json:"positions,omitempty"`

	// Placed says the platform put this app here, because its profile is
	// placeable (ComponentProfile spec.placement). The director's placement
	// worker writes and removes such an entry and nobody else changes it:
	// it is not uninstalled, moved, purged or given add-ons by hand. An
	// export leaves it out, and the cluster an import lands on places its
	// own.
	// +optional
	Placed bool `json:"placed,omitempty"`

	// CameWith names the app this one was installed together with: that
	// app's profile names this one (ComponentProfile spec.comesWith), and
	// the tenant did not have it. The director writes the key and removes
	// the entry with the app it names; it is not uninstalled by hand. In
	// every other respect the entry is an installed app.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	CameWith string `json:"cameWith,omitempty"`

	// AddonGrants is accepted and has no effect, as defaultGrant has none.
	// An add-on reaches people through the position all-apps, a position
	// that names a role on it, and the administration of its base app.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=128
	AddonGrants []AddonGrant `json:"addonGrants,omitempty"`
}

// AddonGrant is an entry of addonGrants, which has no effect.
type AddonGrant struct {
	// Name is the addon's profile name, as addons lists it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// DefaultGrant is accepted and has no effect.
	// +optional
	DefaultGrant bool `json:"defaultGrant,omitempty"`
}

// AddonPin is the build one addon was installed from.
type AddonPin struct {
	// Name is the addon's profile name, as addons lists it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Digest pins the addon's profile bundle: the build the install asked
	// for.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest"`

	// Catalogue is the catalog the pinned build was fetched from: the first
	// half of its coordinate, <catalogue>/<name>.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Catalogue string `json:"catalogue,omitempty"`
}

// PinOf answers the digest an addon of this app is pinned to, or "" for an
// addon that is not pinned.
func (a TenantApp) PinOf(addon string) string {
	for _, pin := range a.AddonPins {
		if pin.Name == addon {
			return pin.Digest
		}
	}
	return ""
}

// TenantAppConfig holds per-tenant application overrides.
type TenantAppConfig struct {
	// Replicas overrides the default replica count.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// ExtraValues deep-merges Helm values over the profile's defaults.
	// Must not contain secrets — use valueMapping for credentials.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraValues *runtime.RawExtension `json:"extraValues,omitempty"`

	// DropIns supply tenant-authored files into drop-in directories the target
	// ComponentProfile declares as tenantEditable. This is rung L1 at tenant scope —
	// the highest rung a tenant admin may reach unaided, and the only one where
	// self-service makes sense: content, never code.
	//
	// Each entry must name a declared, tenantEditable drop-in; filenames are
	// restricted to the 90-99 range so platform and profile files keep priority.
	// Content lands in a ConfigMap and is therefore not secret material.
	// See docs/guides/app-customization.md §2.2.1.
	// +optional
	// +listType=map
	// +listMapKey=name
	DropIns []TenantAppDropIn `json:"dropIns,omitempty"`

	// Settings are the values the tenant's administrator set for settings
	// the installed profile declares (ComponentProfile.spec.settings), by
	// the setting's name. Written by the director when an administrator
	// changes a setting in the Admin Console. A setting with no entry has
	// its default; an entry the installed build does not declare, or whose
	// value it does not admit, is ignored.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Settings []TenantAppSetting `json:"settings,omitempty"`
}

// TenantAppDropIn is tenant-authored content for one declared drop-in directory.
type TenantAppDropIn struct {
	// Name must match a ComponentProfile.spec.customization.dropIns[].name entry that
	// sets tenantEditable: true. Tenants cannot invent mount paths — that would be
	// repackaging (L4) at tenant scope.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9-]*$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Files maps filename to content. Filenames are validated against the
	// tenant-reserved 90-99 numeric prefix range, and total content is capped by
	// the drop-in's maxBytes.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinProperties=1
	Files map[string]string `json:"files"`
}

// TenantSecurity is the realm policy a tenant administrator may set.
//
// Every field maps to something the Keycloak realm already has. Nothing here
// is a Gentian invention on top: the console shows the realm's own controls,
// and the composition is what carries them across.
type TenantSecurity struct {
	// Password is how strong a password must be.
	// +optional
	Password *PasswordPolicy `json:"password,omitempty"`

	// Session is how long one lasts.
	// +optional
	Session *SessionPolicy `json:"session,omitempty"`

	// BruteForce is what happens after repeated failures.
	// +optional
	BruteForce *BruteForcePolicy `json:"bruteForce,omitempty"`
}

// PasswordPolicy becomes Keycloak's own password policy string.
//
// Split into fields rather than carried as that string, because a screen has
// to offer the parts and a reviewer has to read the diff. The composition
// assembles it; "length(12) and digits(1)" is not something anybody should
// have to write by hand into a tenant manifest.
type PasswordPolicy struct {
	// MinLength is the shortest password accepted. Zero leaves it unstated.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	MinLength int32 `json:"minLength,omitempty"`

	// RequireDigits, RequireLowercase, RequireUppercase and
	// RequireSpecialChars each demand at least one of that kind.
	// +optional
	RequireDigits bool `json:"requireDigits,omitempty"`
	// +optional
	RequireLowercase bool `json:"requireLowercase,omitempty"`
	// +optional
	RequireUppercase bool `json:"requireUppercase,omitempty"`
	// +optional
	RequireSpecialChars bool `json:"requireSpecialChars,omitempty"`

	// HistoryCount refuses a password the person has used in their last N.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=64
	HistoryCount int32 `json:"historyCount,omitempty"`

	// MaxAgeDays forces a change after that many days. Zero means never,
	// which is what current guidance actually recommends: rotation on a
	// timer makes people choose worse passwords, and it is here because
	// some compliance regimes still demand it.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3650
	MaxAgeDays int32 `json:"maxAgeDays,omitempty"`
}

// DefaultSessionMaxHours is how long a sign-in lasts when the tenant states
// nothing: the twelve hours crossplane/compositions/tenant-default.yaml
// writes into a tenant's realm, and the kernel realm's, which the installer
// sets (scripts/lib/portal-login-bootstrap.sh).
const DefaultSessionMaxHours int32 = 12

// SessionMaxHours is how long this tenant's sign-ins last at most.
func (t *Tenant) SessionMaxHours() int32 {
	if t.Spec.Security != nil && t.Spec.Security.Session != nil && t.Spec.Security.Session.MaxHours > 0 {
		return t.Spec.Security.Session.MaxHours
	}
	return DefaultSessionMaxHours
}

// SessionPolicy is how long a sign-in lasts.
type SessionPolicy struct {
	// IdleMinutes ends a session that has done nothing for this long.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=43200
	IdleMinutes int32 `json:"idleMinutes,omitempty"`

	// MaxHours ends it regardless of activity.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=8760
	MaxHours int32 `json:"maxHours,omitempty"`

	// RememberMe offers the longer session the realm is configured for.
	// +optional
	RememberMe bool `json:"rememberMe,omitempty"`
}

// BruteForcePolicy is what happens after repeated failures.
type BruteForcePolicy struct {
	// Enabled turns detection on. Off is Keycloak's default and is worth
	// stating deliberately: without it, a password can be guessed at the
	// speed of the network.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MaxLoginFailures before the account is locked out.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1000
	MaxLoginFailures int32 `json:"maxLoginFailures,omitempty"`

	// LockoutDurationSeconds is how long a lockout lasts.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=604800
	LockoutDurationSeconds int32 `json:"lockoutDurationSeconds,omitempty"`
}

// TenantStatus holds the observed state of a Tenant.
type TenantStatus struct {
	// Phase summarizes the overall lifecycle state.
	// +optional
	Phase TenantPhase `json:"phase,omitempty"`

	// Conditions provides detailed status conditions using the standard
	// metav1.Condition type.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Hibernation is what the operator last did about the tenant's sleep;
	// absent for a tenant that never slept.
	// +optional
	Hibernation *TenantHibernationStatus `json:"hibernation,omitempty"`

	// SignUp is what the operator last did about the accounts people made
	// on the registration page; absent for a tenant without an expiry.
	// +optional
	SignUp *TenantSignUpStatus `json:"signUp,omitempty"`

	// ProvisionedApps lists apps that have been successfully provisioned.
	// +optional
	ProvisionedApps []string `json:"provisionedApps,omitempty"`

	// AppCount is the total number of apps requested in spec.
	// +optional
	AppCount int `json:"appCount,omitempty"`

	// ReadyApps is the number of apps that have been successfully provisioned.
	// +optional
	ReadyApps int `json:"readyApps,omitempty"`
	// Namespace is the resolved tenant namespace name.
	// +optional
	Namespace string `json:"namespace,omitempty"`

	// AdminEmail is the resolved contact address for this tenant, and the
	// administrator's login: admin@<effectiveDomain>.
	//
	// Reported here because it is derived — there is no spec field to read it
	// back from — so a consumer that needs the address reads status, and a
	// tenant whose domain changes shows the new one here once reconciled.
	// +optional
	AdminEmail string `json:"adminEmail,omitempty"`

	// Domain is the custom domain a TenantDomain binds this tenant to, copied
	// here by the operator so every consumer of EffectiveDomain reads it from
	// the tenant itself. Empty when no TenantDomain names this tenant.
	// +optional
	Domain string `json:"domain,omitempty"`
	// ObservedGeneration is the last processed generation of the spec.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Mail holds the observed DNS record data produced by the mail reconciler.
	// Operators must publish these values in the tenant's DNS zone.
	// +optional
	Mail *TenantMailStatus `json:"mail,omitempty"`

	// MailboxDomain is the domain this tenant's people have mailboxes under
	// on the cluster's own mail server. Empty when the tenant has none: the
	// cluster runs no mail server of its own, or the tenant's mail is not
	// hosted on it. It is what tells whoever removes a person that there is
	// a mailbox to decide about.
	// +optional
	MailboxDomain string `json:"mailboxDomain,omitempty"`

	// ResourcePlan is the plan whose selection was last recorded in the
	// tenant's usage history: the value of the resource-plan annotation at
	// the time the plan event was written. It differing from the annotation
	// is what tells the reconciler a change has landed that the billing
	// record does not know about yet.
	// +optional
	ResourcePlan string `json:"resourcePlan,omitempty"`
}

// TenantMailStatus holds DNS record data emitted by the mail reconciler for
// the selfhosted mail mode. Operators must publish these in the tenant's DNS zone.
type TenantMailStatus struct {
	// DKIMPublicKey is the RSA public key for DKIM signing, base64-encoded (PKIX DER).
	// Publish as a TXT record: v=DKIM1; k=rsa; p=<DKIMPublicKey>
	// under mail._domainkey.<mail domain>.
	// +optional
	DKIMPublicKey string `json:"dkimPublicKey,omitempty"`

	// SPFRecord is the suggested SPF TXT record value for the mail domain.
	// +optional
	SPFRecord string `json:"spfRecord,omitempty"`

	// DMARCRecord is the suggested DMARC TXT record value for _dmarc.<mail domain>.
	// +optional
	DMARCRecord string `json:"dmarcRecord,omitempty"`
}

// Tenant is the Schema for the tenants API.
//
// Tenant is cluster-scoped and represents a customer organization. Creating a
// Tenant CR triggers the orchestrator's full provisioning pipeline: namespace
// creation, Keycloak realm, per-app databases/buckets/cache, and
// ArgoCD Application (or Crossplane App claim) CRs for each requested app.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=tenant;tenants
// +kubebuilder:printcolumn:name="STATUS",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="APPS",type=integer,JSONPath=`.status.appCount`
// +kubebuilder:printcolumn:name="READY",type=integer,JSONPath=`.status.readyApps`
// +kubebuilder:printcolumn:name="ADMIN",type=string,JSONPath=`.status.adminEmail`
// +kubebuilder:printcolumn:name="AGE",type=date,JSONPath=`.metadata.creationTimestamp`
type Tenant struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TenantSpec   `json:"spec,omitempty"`
	Status TenantStatus `json:"status,omitempty"`
}

// TenantList contains a list of Tenant.
// +kubebuilder:object:root=true
type TenantList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Tenant `json:"items"`
}

// AdminEmailOrDefault returns the tenant's contact address: spec.adminEmail
// when set, otherwise `admin@<effectiveDomain>`.
//
// One rule, here rather than at each call site: the address goes into the
// provisioning Job and into the XTenant, whose XRD requires it, and two copies
// of a derivation are two things to keep in step.
//
// The local part is `admin`, not the generated login. The login carries the
// tenant name so it stays unique across realms (admin-corp); inside the
// tenant's own domain that reads as admin-corp@corp.example, naming the tenant
// twice. The mailbox belongs to the domain, so the domain says whose it is.
// TenantAdminLocalPart is the local part of every tenant administrator's
// address, and of the Keycloak username, which are the same string.
const TenantAdminLocalPart = "admin"

// AdminEmailOrDefault is the tenant administrator's address — and its login.
//
// admin@<tenant-domain>: admin@corp.gtn.host for a tenant with a domain of
// its own, the custom domain when a TenantDomain binds one. The tenant's own
// domain is what makes `admin` unambiguous, so no tenant name appears in the
// local part; it would name the tenant twice.
//
// One tenant has no domain of its own: the user tenant of a single-tenancy
// cluster lives on the cluster's domain, where admin@<kernelDomain> is
// already the platform administrator, in the kernel realm. Its administrator
// is user-admin@<kernelDomain> (SingleUserAdminLocalPart): another realm, and
// an address that is not the platform administrator's.
//
// Derived, never configured. spec.adminEmail is gone: an address an operator
// could type is an address pointing outside the tenant, and this account is
// recovered by the cluster administrator rather than by mail to a third party.
// Every tenant definition that carried one carried a hand-written value that
// had to be kept in step with the domain, and none of them were.
//
// The address IS the username — see TenantAdminUsername — so there is one
// identifier here, not two that can disagree.
func (t *Tenant) AdminEmailOrDefault(kernelDomain, tenancyMode string) string {
	domain := t.EffectiveDomain(kernelDomain, tenancyMode)
	if domain == "" {
		// No domain configured at all: .invalid is reserved by RFC 2606 and can
		// never resolve, which is the honest representation of "unknown".
		domain = t.Name + ".invalid"
	}
	if kernelDomain != "" && domain == kernelDomain {
		return SingleUserAdminLocalPart + "@" + domain
	}
	return TenantAdminLocalPart + "@" + domain
}

// TenantAdminUsername is the Keycloak login for that account.
//
// The same string as the address, deliberately. It was admin-<tenant>, which
// made the login and the contact address two identifiers for one account that
// had to be derived in two places and could disagree — and did: the login
// carried the tenant name while the address did not.
//
// One string also states the recovery model. A login that is an address the
// tenant's own mail stack delivers to is an account whose password reset goes
// to the tenant, not to whoever typed a contact address into a definition once.
func (t *Tenant) TenantAdminUsername(kernelDomain, tenancyMode string) string {
	return t.AdminEmailOrDefault(kernelDomain, tenancyMode)
}

// EffectiveDomain returns the domain to use for ingress and mail routing
// for this tenant: the custom domain a TenantDomain bound it to (status.domain)
// when there is one; otherwise "<tenant-name>.<kernelDomain>", except for the
// one user tenant of a single-tenancy cluster (OnClusterDomain), whose domain
// is "<kernelDomain>" itself (flat app hostnames). The platform tenant is
// "platform.<kernelDomain>" under either mode. An empty kernelDomain without
// a custom domain returns the empty string — callers must treat that as a
// configuration error and skip ingress provisioning.
//
// See docs/concepts/multi-tenancy.md §3.
func (t *Tenant) EffectiveDomain(kernelDomain, tenancyMode string) string {
	if t.Status.Domain != "" {
		return t.Status.Domain
	}
	if kernelDomain == "" {
		return ""
	}
	if t.OnClusterDomain(tenancyMode) {
		return kernelDomain
	}
	return t.Name + "." + kernelDomain
}

func init() {
	SchemeBuilder.Register(&Tenant{}, &TenantList{})
}
