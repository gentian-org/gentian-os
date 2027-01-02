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
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ComponentClass is who a component serves, and therefore who is responsible
// for it. It was called ComponentTenancy, with the values system, shared and
// tenant: a placement word, a bare adjective and a scope word for one
// question. "system" named the namespace rather than the role, while its own
// description -- serves contracts to other components, serves no human -- is
// the definition of a service.
//
// +kubebuilder:validation:Enum=service;app;shared-app;action;bridge
type ComponentClass string

const (
	// ComponentClassService serves other components over contracts, and
	// operators at its own console. One instance, in system-<function>,
	// the platform administrator's.
	ComponentClassService ComponentClass = "service"
	// ComponentClassApp serves the people of one tenant, from a dedicated
	// release in tenant-<t>.
	ComponentClassApp ComponentClass = "app"
	// ComponentClassSharedApp is one backend in shared-<app> serving several
	// tenants, each of which still installs the app for itself.
	ComponentClassSharedApp ComponentClass = "shared-app"
	// ComponentClassAction is a step another component runs: one pinned
	// image, started per run by the dispatcher. Installing it deploys nothing.
	ComponentClassAction ComponentClass = "action"
	// ComponentClassBridge connects, for a person or for the tenant, across
	// the boundary of the browser's session, in the ways it declares. It is
	// installed in tenant-<t>, nobody opens it, and what the platform opens
	// for it is read from its ways (bridge_types.go).
	ComponentClassBridge ComponentClass = "bridge"
)

// ComponentLaunch is how a person reaches a component. It exists because the
// schema could not otherwise tell a component that is deliberately
// unadvertised from one whose tile was forgotten, and an app nobody can open
// is installed and lost rather than refused.
//
// +kubebuilder:validation:Enum=tile;from;none
type ComponentLaunch string

const (
	// ComponentLaunchTile means at least one exposure carries a tile.
	ComponentLaunchTile ComponentLaunch = "tile"
	// ComponentLaunchFrom means another component opens it: Collabora from
	// Nextcloud, a viewer from a file manager.
	ComponentLaunchFrom ComponentLaunch = "from"
	// ComponentLaunchNone means nothing opens it: either it is the launcher
	// itself, which is the desktop, or it has no human surface at all.
	ComponentLaunchNone ComponentLaunch = "none"
)

// PlacementTenants are the tenants a placeable component goes to.
//
// +kubebuilder:validation:Enum=every;platform;users
type PlacementTenants string

const (
	// PlacementEvery is every tenant, the platform tenant included.
	PlacementEvery PlacementTenants = "every"
	// PlacementPlatform is the platform tenant alone: something the cluster
	// has one of and that runs with a tenant's authority rather than the
	// kernel's.
	PlacementPlatform PlacementTenants = "platform"
	// PlacementUsers is every tenant except the platform tenant, where
	// nobody installs apps.
	PlacementUsers PlacementTenants = "users"
)

// PlacementCondition is what a placement lasts for.
//
// +kubebuilder:validation:Enum=storeOffered;llm;credentialSet
type PlacementCondition string

const (
	// PlacementWhileStoreOffered is for as long as the cluster offers an App
	// Store: usage statistics are on and the Cluster claim names a store
	// (`spec.catalogue.storeUrl`).
	PlacementWhileStoreOffered PlacementCondition = "storeOffered"
	// PlacementWhileLLM is for as long as the cluster serves models
	// (spec.llm.enabled). The catalog's index repeats it as placedWith: llm,
	// which is how the platform finds the entry before it is on the cluster.
	PlacementWhileLLM PlacementCondition = "llm"
	// PlacementWhileCredentialSet is from the moment the platform tenant
	// holds a set credential of a repository declared for this component
	// (the Repository's spec.app). It is one way: a component placed under
	// it stays when the credential goes, as what it keeps may not be taken
	// away by a credential lapsing.
	PlacementWhileCredentialSet PlacementCondition = "credentialSet"
)

// PinnedImage is one image repository and the build of it a component runs.
type PinnedImage struct {
	// Repository is the image's address without a tag.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+$`
	Repository string `json:"repository"`

	// Digest is the build.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest"`
}

// ComponentPlacement is where the platform places a component.
type ComponentPlacement struct {
	// Tenants are the tenants that get the component.
	Tenants PlacementTenants `json:"tenants"`

	// While names the condition the placement lasts for; absent, it lasts
	// for the life of each tenant. A conditional placement is also taken
	// away, so a profile placed under one must own no data; credentialSet,
	// which never takes it away, is the exception.
	// +optional
	While PlacementCondition `json:"while,omitempty"`
}

// ComponentProfileSpec is one catalog entry: what a component is, what it
// needs from the platform, and what it may expose. The presentation of a
// catalog listing stays the store's, outside the cluster. The one piece of
// presentation an entry carries here is the tile on an exposure, because the
// portal has to be able to show what the cluster routes without asking the
// store, and because an app that cannot appear on the portal until a service
// outside the cluster answers is an app a person cannot reach. Nothing in it
// grants anything: every permissive statement here is a request that a named
// person answers on the Component.
//
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('service' in self.classes) || self.classes.size() == 1",message="service is exclusive: a component may not be both a service and an app"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('shared-app' in self.classes) || self.trustTier == 'platform'",message="shared-app requires trustTier platform"
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || self.expose.all(e, !(has(e.forwardToken) && e.forwardToken) || self.trustTier == 'platform')",message="forwardToken requires trustTier platform: the edge token is valid at the director and at every sibling"
// One policy carries a component's session on every host it has, and that
// policy either hands the edge's token over in the Authorization header or
// leaves the header to the app. It cannot do both.
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || !self.expose.exists(e, (has(e.forwardToken) && e.forwardToken) || (has(e.exchangeToken) && e.exchangeToken)) || !self.expose.exists(e, has(e.clientAuthorization))",message="clientAuthorization excludes forwardToken and exchangeToken across a component's entries: the Authorization header toward the app is either the app's own or a token the platform puts there, and one policy carries the session for all of a component's entries"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('service' in self.classes) || !has(self.expose) || self.expose.all(e, !has(e.clientAuthorization))",message="a service does not declare clientAuthorization: it is approved in a tenant's registry by that tenant's perimeter approver, and a service runs in no tenant"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.rights) || self.trustTier == 'platform'",message="requires.services.rights requires trustTier platform: the answer says who in the tenant may use what"
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || self.expose.all(e, !(has(e.exchangeToken) && e.exchangeToken) || (e.surface == 'gateway' && e.authMode == 'oidc'))",message="exchangeToken is for a gateway entry behind a session (authMode oidc): there is a session's token to exchange only there"
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || !(self.expose.exists(e, has(e.forwardToken) && e.forwardToken) && self.expose.exists(e, has(e.exchangeToken) && e.exchangeToken))",message="a component asks for forwardToken or for exchangeToken, not both: its entries share one host, and a host's backends are handed one token or the other"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.logDestination) || self.trustTier == 'platform'",message="requires.services.logDestination requires trustTier platform: the component is sent every record the platform writes"
// A token entry lets a program reach the component as a person of the tenant,
// with no browser session in front. That its host is no other entry's is the
// operator's to hold (ConditionTokenEntry, HostShared): the entries' hosts
// are known only in a tenant's zone.
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || !self.expose.exists(e, e.surface == 'gateway' && e.authMode == 'bearer') || self.trustTier == 'platform'",message="a token entry (a gateway entry with authMode bearer) requires trustTier platform: the component is handed a person's token and speaks for them"
// +kubebuilder:validation:XValidation:rule="!has(self.expose) || self.expose.filter(e, e.surface == 'gateway' && e.authMode == 'bearer').size() <= 1",message="a profile declares at most one token entry"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || ('app' in self.classes) || !has(self.expose) || !self.expose.exists(e, e.surface == 'gateway' && e.authMode == 'bearer')",message="a token entry is for class app: it is approved in a tenant's registry by that tenant's perimeter approver, and its tokens are that tenant's realm's"
// Vouching at trustTier platform yields a person's token for any app of the
// tenant. A certified component may vouch only to call the homes it consumes
// as the person (integrations[].asPerson): its client is given the scopes of
// the homes granted to it and no other. It does so in one of two ways. With
// keys of its own and no exchange, it signs statements and acts for a person
// who is away. With exchange and no keys, it swaps the token the edge hands
// it for a person who is present (an entry that says exchangeToken), and can
// do nothing for anybody else. A platform component that names no keys and
// calls a home as the person is held to the same: the platform's file
// dialog is one.
// A certified bridge to the home (a way whose callee is home) vouches with
// keys as well, for the homes of its approved ways.
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.vouching) || self.trustTier == 'platform' || (self.trustTier == 'certified' && has(self.bridge) && self.bridge.ways.exists(w, w.callee == 'home')) || (self.trustTier == 'certified' && has(self.integrations) && self.integrations.exists(i, has(i.asPerson) && i.asPerson) && !(has(self.requires.services.vouching.director) && self.requires.services.vouching.director.size() > 0) && !(has(self.requires.services.vouching.homes) && self.requires.services.vouching.homes) && (has(self.requires.services.vouching.keys) ? !(has(self.requires.services.vouching.exchange) && self.requires.services.vouching.exchange) : (has(self.expose) && self.expose.exists(e, has(e.exchangeToken) && e.exchangeToken))))",message="requires.services.vouching requires trustTier platform, or trustTier certified for a component that calls a home as the person (integrations[].asPerson): with keys of its own and no exchange, or with exchange, no keys and an entry that says exchangeToken; never director or homes. A certified bridge to the home vouches too, as its own rule says"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.personSecrets) || self.trustTier == 'platform'",message="requires.services.personSecrets requires trustTier platform: a secret kept for a person opens what that person may reach elsewhere"
// +kubebuilder:validation:XValidation:rule="!has(self.integrations) || !self.integrations.exists(i, has(i.asPerson) && i.asPerson) || (has(self.requires) && has(self.requires.services) && has(self.requires.services.vouching) && (has(self.requires.services.vouching.keys) || (has(self.requires.services.vouching.exchange) && self.requires.services.vouching.exchange && has(self.expose) && self.expose.exists(e, has(e.exchangeToken) && e.exchangeToken))))",message="integrations[].asPerson needs requires.services.vouching: keys, for a component that signs the statements a person's token is asked with, or exchange without keys and an entry that says exchangeToken, for one that acts only while the person is present"
// A service may expose -- a console is not a contract surface -- but only on
// the gateway. The perimeter has no session, and a service console published
// there is never what anybody meant.
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('service' in self.classes) || !has(self.expose) || self.expose.all(e, e.surface == 'gateway')",message="a service exposes on the gateway only: the perimeter has no session"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('service' in self.classes) || !has(self.expose) || self.expose.all(e, !has(e.tile) || e.tile.object == 'cluster')",message="a service's tile asks on the cluster: it has no app object and runs in no tenant"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || ('app' in self.classes) || !has(self.defaultForTenants) || !self.defaultForTenants",message="defaultForTenants is for class app: a service and a shared-app have one instance"
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || ('app' in self.classes) || !has(self.defaultWhereStoreOffered) || !self.defaultWhereStoreOffered",message="defaultWhereStoreOffered is for class app: a service and a shared-app have one instance"
// +kubebuilder:validation:XValidation:rule="!has(self.__package__.valueMapping) || !has(self.__package__.valueMapping.platform) || !has(self.__package__.valueMapping.platform.storeUrlKey) || self.__package__.valueMapping.platform.storeUrlKey.size() == 0 || self.trustTier == 'platform'",message="storeUrlKey requires trustTier platform: naming it opens the component a way out of the cluster"
// +kubebuilder:validation:XValidation:rule="!has(self.__package__.valueMapping) || !has(self.__package__.valueMapping.platform) || self.trustTier == 'platform' || [has(self.__package__.valueMapping.platform.directorUrlKey) ? self.__package__.valueMapping.platform.directorUrlKey : '', has(self.__package__.valueMapping.platform.usherUrlKey) ? self.__package__.valueMapping.platform.usherUrlKey : '', has(self.__package__.valueMapping.platform.custodianUrlKey) ? self.__package__.valueMapping.platform.custodianUrlKey : '', has(self.__package__.valueMapping.platform.registrarUrlKey) ? self.__package__.valueMapping.platform.registrarUrlKey : ''].all(k, k.size() == 0)",message="directorUrlKey, usherUrlKey, custodianUrlKey and registrarUrlKey require trustTier platform: naming one opens the component a way into the control namespace"
// +kubebuilder:validation:XValidation:rule="!has(self.__package__.valueMapping) || !has(self.__package__.valueMapping.platform) || !has(self.__package__.valueMapping.platform.desktopUrlKey) || self.__package__.valueMapping.platform.desktopUrlKey.size() == 0 || self.trustTier == 'platform'",message="desktopUrlKey requires trustTier platform: naming it opens the component a way to the desktop's API"
// +kubebuilder:validation:XValidation:rule="!has(self.__package__.valueMapping) || !has(self.__package__.valueMapping.platform) || !has(self.__package__.valueMapping.platform.desktopHostKey) || self.__package__.valueMapping.platform.desktopHostKey.size() == 0 || self.trustTier == 'platform'",message="desktopHostKey requires trustTier platform: naming it opens the desktop's API a way to the component"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.identity) || !has(self.requires.services.identity.sidecar) || !has(self.requires.services.identity.sidecar.database) || !self.requires.services.identity.sidecar.database || has(self.requires.services.database)",message="requires.services.identity.sidecar.database needs requires.services.database: the database the handler is given is the app's own"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.mail) || !has(self.requires.services.mail.imap) || !has(self.requires.services.mail.imap.tokenSignIn) || !self.requires.services.mail.imap.tokenSignIn || has(self.bridge) || (has(self.requires.services.identity) && has(self.requires.services.identity.oidc))",message="requires.services.mail.imap.tokenSignIn needs requires.services.identity.oidc: the sign-in client whose tokens the mail server is to accept (a bridge has none, and is handed the token)"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.llm) || !((has(self.defaultForTenants) && self.defaultForTenants) || (has(self.defaultForPlatform) && self.defaultForPlatform) || (has(self.defaultWhereStoreOffered) && self.defaultWhereStoreOffered)) || self.trustTier == 'platform'",message="a component the platform places on tenants declares requires.services.llm only at trustTier platform: it is given a key at the model gateway without a tenant having installed it"
// The address the realm posts a logout token to is built from an entry's
// backend, so the entry has to be this profile's, has to route to this
// component's own Service, and that Service's name has to be a name and
// nothing else: it becomes the host of the address.
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.identity) || !has(self.requires.services.identity.oidc) || !has(self.requires.services.identity.oidc.backchannelLogout) || (has(self.expose) && self.expose.exists(e, e.name == self.requires.services.identity.oidc.backchannelLogout.exposure && (!has(e.backend.component) || e.backend.component.size() == 0) && e.backend.service.matches('^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$')))",message="requires.services.identity.oidc.backchannelLogout.exposure must name an entry of this profile that routes to this component's own Service (no backend.component), whose backend.service is a plain Service name: the realm is told to call that Service and no other address"
// An extension's client is not told of a sign-out: nothing builds an address
// for it, and a declaration that did nothing would read as one that works.
// +kubebuilder:validation:XValidation:rule="!has(self.extensions) || self.extensions.all(x, !has(x.kernelRequirements) || !has(x.kernelRequirements.identity) || !has(x.kernelRequirements.identity.oidc) || !has(x.kernelRequirements.identity.oidc.backchannelLogout))",message="backchannelLogout is served for the component's own client (requires.services.identity.oidc), not for an extension's"
// +kubebuilder:validation:XValidation:rule="!has(self.extensions) || self.extensions.all(x, !has(x.kernelRequirements) || !has(x.kernelRequirements.authorization))",message="an authorization store is the component's own (requires.services.authorization), not an extension's"
// One delivery, and nothing outside package to reach for. The OR this replaces
// admitted a chart beside an API integration, and deploymentMethod could
// contradict whichever was set.
//
// chart and composition together are the one legal pair, because they answer
// different halves of one question: the chart is WHAT is installed, and the
// composition is WHAT ELSE is created beside it. Two catalog entries are
// like this -- Odoo and Element each render their chart through a
// Composition that also emits an SSO sidecar or a stable service alias.
// Refusing the pair sent that fact into an annotation, where nothing
// validated it.
//
// Every other pairing is still refused, and composition alone is still a
// delivery of its own: a component the Composition creates entirely.
// +kubebuilder:validation:XValidation:rule="has(self.action) || [has(self.__package__.chart) || (has(self.__package__.composition) && self.__package__.composition.size() > 0), has(self.__package__.api), has(self.__package__.addon)].exists_one(x, x)",message="a package is a chart, a composition, the two together, an api, or an addon -- and nothing else beside them"
// +kubebuilder:validation:XValidation:rule="!has(self.customization) || !has(self.customization.addon)",message="an addon is package.addon on this kind, not customization.addon"
// A tile is on an exposure, or on package.api for a component that is only a
// link to a service hosted elsewhere -- it has no exposure to carry one, and
// counting exposures alone refused every such profile. `package` is a CEL
// reserved word, so the API server names the field __package__.
// +kubebuilder:validation:XValidation:rule="self.launch != 'tile' || (has(self.expose) && self.expose.exists(e, has(e.tile))) || (has(self.__package__.api) && has(self.__package__.api.tile))",message="launch tile needs a tile on an exposure or on package.api: an app nobody can open is installed and lost"
// +kubebuilder:validation:XValidation:rule="self.launch == 'tile' || ((!has(self.expose) || !self.expose.exists(e, has(e.tile))) && !(has(self.__package__.api) && has(self.__package__.api.tile)))",message="a tile means launch tile: say how a person reaches this"
// A bridge is reached, or reaches out, only as its ways say, through what the
// platform opens for them: no person opens it, it exposes nothing of its
// own, no other app is handed a contract to call it, and it holds no
// credential of the app it connects. An agent bridge -- a way whose caller is
// the tenant's agents -- is reached by the component that speaks as a person
// and by nothing else.
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('bridge' in self.classes) || self.classes.size() == 1",message="bridge is exclusive: a bridge is a component of its own, never also the app it connects"
// +kubebuilder:validation:XValidation:rule="(has(self.classes) && 'bridge' in self.classes) == has(self.bridge)",message="spec.bridge is for class bridge, and class bridge needs it"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || self.launch == 'none'",message="a bridge has launch none: nobody opens it"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || ((!has(self.expose) || self.expose.size() == 0) && (has(self.provides) ? self.provides.size() : 0) == self.bridge.ways.filter(w, has(w.contract)).size() && (!has(self.integrations) || self.integrations.size() == 0))",message="a bridge exposes and integrates nothing, and provides only the contract of each way from the tenant's apps: its callers reach it only as its ways say, through the platform's door, from the component that checks every call for a person, or by the grant of such a contract"
// A bridge to the home works while the person is away: it reads their data
// at an outside service and writes it to the tenant's home as that person.
// It alone among bridges vouches, with keys of its own, and its client is
// given the scopes of the homes of its approved ways and nothing else.
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !has(self.requires) || !has(self.requires.services) || !has(self.requires.services.vouching) || (self.bridge.ways.exists(w, w.callee == 'home') && has(self.requires.services.vouching.keys) && !(has(self.requires.services.vouching.exchange) && self.requires.services.vouching.exchange) && !(has(self.requires.services.vouching.director) && self.requires.services.vouching.director.size() > 0) && !(has(self.requires.services.vouching.homes) && self.requires.services.vouching.homes))",message="a bridge does not vouch for people: the door hands it the person's own credential for the app. Only a bridge to the home does (a way whose callee is home), with keys and nothing else: no exchange, director or homes"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !self.bridge.ways.exists(w, w.callee == 'home') || (has(self.__package__.chart) && has(self.requires) && has(self.requires.services) && has(self.requires.services.vouching) && has(self.requires.services.vouching.keys))",message="a bridge to the home runs pods of its own (package.chart) and vouches with keys (requires.services.vouching.keys): it writes to the home as a person who is away"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !has(self.__package__.addon)",message="a bridge is deployed or routed to: a chart, a composition, or an api -- not an addon inside another component"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !has(self.__package__.api) || ((has(self.__package__.api.backend) || self.bridge.ways.all(w, w.caller == 'agents' && w.callee == 'outside')) && !has(self.__package__.api.tile))",message="a bridge packaged as an api names the Service of the app it connects (package.api.backend), or, for an agent bridge to an outside service, that service's baseUrl; it carries no tile"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !self.bridge.ways.exists(w, has(w.outside)) || (has(self.__package__.api) && has(self.__package__.api.baseUrl) && self.__package__.api.baseUrl.startsWith('https://'))",message="a way to an outside tool server needs the server's address: package.api.baseUrl, over https"
// +kubebuilder:validation:XValidation:rule="has(self.bridge) || !has(self.__package__.api) || !has(self.__package__.api.backend)",message="package.api.backend is for a bridge: every other entry packaged as an api names a baseUrl"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !self.bridge.ways.exists(w, w.callee == 'partner') || (has(self.requires) && has(self.requires.services) && has(self.requires.services.partners) && has(self.requires.services.partners.call) && self.requires.services.partners.call.size() > 0)",message="a way to a partner's service needs the partner named: requires.services.partners.call"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !((has(self.defaultForTenants) && self.defaultForTenants) || (has(self.defaultForPlatform) && self.defaultForPlatform) || (has(self.defaultWhereStoreOffered) && self.defaultWhereStoreOffered))",message="a bridge is never placed by default: a tenant's administrator installs it"
// +kubebuilder:validation:XValidation:rule="!has(self.bridge) || !has(self.placement)",message="a bridge is never placed: a tenant's administrator installs it"
// An action is run and never deployed, opened or reached: it is one image at
// one build, and a run of it speaks to the component that started it and to
// nothing the platform provides.
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || !('action' in self.classes) || self.classes.size() == 1",message="action is exclusive: an action is a component of its own, never also the app that runs it"
// +kubebuilder:validation:XValidation:rule="(has(self.classes) && 'action' in self.classes) == has(self.action)",message="spec.action is for class action, and class action needs it"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || self.launch == 'none'",message="an action has launch none: nobody opens it"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || ((!has(self.expose) || self.expose.size() == 0) && (!has(self.provides) || self.provides.size() == 0) && (!has(self.integrations) || self.integrations.size() == 0))",message="an action exposes, provides and integrates nothing: a run reaches the component that started it and nothing else"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || (!has(self.__package__.chart) && !has(self.__package__.composition) && !has(self.__package__.api) && !has(self.__package__.addon) && has(self.__package__.images) && self.__package__.images.size() == 1)",message="an action's package is exactly one pinned image (package.images) and nothing else: no chart, composition, api or addon"
// +kubebuilder:validation:XValidation:rule="self.trustTier != 'workspace-built' || has(self.action)",message="trustTier workspace-built is for an action: one image its tenant built and signed, and nothing else"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || !has(self.requires) || !has(self.requires.services)",message="an action requires no service: what a run needs it asks of the component that started it"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || !has(self.requires) || !has(self.requires.privileges) || ((!has(self.requires.privileges.podSecurity) || self.requires.privileges.podSecurity.size() == 0) && (!has(self.requires.privileges.clusterRoles) || self.requires.privileges.clusterRoles.size() == 0) && (!has(self.requires.privileges.apiExtensions) || self.requires.privileges.apiExtensions.size() == 0))",message="an action asks for egress and no other privilege: a run holds no right at the Kubernetes API and runs under the restricted pod security standard"
// +kubebuilder:validation:XValidation:rule="!has(self.action) || (!has(self.placement) && !((has(self.defaultForTenants) && self.defaultForTenants) || (has(self.defaultForPlatform) && self.defaultForPlatform) || (has(self.defaultWhereStoreOffered) && self.defaultWhereStoreOffered)))",message="an action is never placed: a tenant's administrator installs it"
// Runs are started for a component whose entry was reviewed. That a run of
// its own names an image the entry pins is held at reconcile (runsRefusal):
// the rule costs more than a schema may spend.
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.runs) || self.trustTier in ['certified', 'platform']",message="requires.services.runs requires trustTier certified or platform: an entry nobody reviewed starts no runs"
// +kubebuilder:validation:XValidation:rule="!has(self.placement) || !has(self.classes) || ('app' in self.classes)",message="placement is for class app: a service and a shared-app have one instance"
// +kubebuilder:validation:XValidation:rule="!has(self.placement) || !has(self.placement.while) || self.placement.while != 'credentialSet' || (self.placement.tenants == 'platform' && self.trustTier == 'platform' && has(self.__package__.images) && self.__package__.images.size() > 0)",message="placement while credentialSet is for the platform tenant, at trustTier platform, with package.images naming what may be pulled"
// +kubebuilder:validation:XValidation:rule="!has(self.requires) || !has(self.requires.services) || !has(self.requires.services.llm) || !has(self.placement) || (has(self.placement.while) && self.placement.while == 'llm') || self.trustTier == 'platform'",message="a component the platform places on tenants declares requires.services.llm only at trustTier platform: it is given a key at the model gateway without a tenant having installed it"
// A wayDirection holds a way the approver can have go both ways.
// +kubebuilder:validation:XValidation:rule="!has(self.settings) || self.settings.all(s, !has(s.way) || (has(self.bridge) && self.bridge.ways.exists(w, w.name == s.way && w.callee == 'home' && has(w.signIn) && has(w.signIn.oauth.scopesBothWays))))",message="a setting of type wayDirection names a way to the home that can go both ways: one of bridge.ways whose signIn names scopesBothWays"
type ComponentProfileSpec struct {
	// Classes lists the modes this component may be deployed under. It is a
	// certification claim, not a choice: whether a component *can* serve
	// several tenants safely is reviewed with the entry, while running it
	// shared is a decision a named person makes on the Component.
	// "service" is exclusive.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=2
	// +listType=set
	Classes []ComponentClass `json:"classes"`

	// Launch is how a person reaches this component. Required, with no
	// default, for the reason authMode, surface and trustTier are: an app
	// nobody can open should be refused at admission, and "nobody opens this"
	// has to be a word somebody wrote rather than a field they omitted.
	Launch ComponentLaunch `json:"launch"`

	// TrustTier is the review level of this entry. "platform" is required
	// before "shared-app" may appear in Classes. Required, with no default:
	// the tier is a statement a reviewer made, not an absence.
	TrustTier TrustTier `json:"trustTier"`

	// Version is the catalog entry's version, not the upstream project's.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Version string `json:"version"`

	// Package is how the component is deployed.
	Package PackageSpec `json:"package"`

	// Requires is what the platform is obliged to provide before this component
	// may run. Unmet means it does not start, and the platform is at fault.
	// +optional
	Requires *RequirementSpec `json:"requires,omitempty"`

	// Upgrade is which builds of this profile an install may come to this
	// one from. Absent means any: every build upgrades from every other.
	// +optional
	Upgrade *UpgradeSpec `json:"upgrade,omitempty"`

	// Integrations are opportunistic relationships with peer components. An
	// absent peer is normal. Each binding is subject to the tenant's grant.
	// +optional
	Integrations []IntegrationRef `json:"integrations,omitempty"`

	// Provides lists the contracts this component supplies. The class decides
	// the audience: cluster-wide for a service and a shared-app, within the
	// tenant otherwise.
	// +optional
	Provides []ContractRef `json:"provides,omitempty"`

	// Needs are contracts another component of the tenant has to provide for
	// this one to be worth keeping. Unlike an integration, whose absent peer
	// is normal, a need is a reason to be there: once no installed component
	// of the tenant provides a need's contract, the director uninstalls this
	// component, whatever installed it. A bridge needs the app it connects
	// besides (spec.bridge.app), which is not written here.
	// +optional
	// +listType=map
	// +listMapKey=contract
	// +kubebuilder:validation:MaxItems=8
	Needs []ComponentNeed `json:"needs,omitempty"`

	// Bridge is what a bridge connects and the ways its calls go. Present
	// exactly when the class is bridge.
	// +optional
	Bridge *BridgeSpec `json:"bridge,omitempty"`

	// Action is what an action takes, returns and runs. Present exactly when
	// the class is action.
	// +optional
	Action *ActionSpec `json:"action,omitempty"`

	// HomeSync is how an app that keeps calendars or contacts of its own
	// keeps them, so that the platform keeps them equal to the tenant's home.
	// +optional
	HomeSync *HomeSyncSpec `json:"homeSync,omitempty"`

	// Secrets are values the platform generates and holds that have no external
	// counterparty. Credentials that arrive with a granted requirement are not
	// declared here; they come with the grant.
	// +optional
	Secrets *ComponentSecrets `json:"secrets,omitempty"`

	// Expose declares entry points. A service may have them -- a console is
	// not a contract surface -- but only on the gateway, never the perimeter,
	// which has no session. Every entry states its authMode; there is no
	// default.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Expose []ExposureSpec `json:"expose,omitempty"`

	// SessionMaxAge caps, at the realm, how long a sign-in through the app's
	// own OIDC clients lasts: the operator sets it as the clients' session
	// lifespan, and past that age from sign-in the realm refuses their
	// refresh, so the app cannot renew its tokens for that person without a
	// new sign-in, which reads the person's roles again. It does not end a
	// session the app keeps in its own cookie: an app that does not go back
	// to the realm once a person is signed in keeps that session for as long
	// as the app itself allows. Unset, the clients keep the realm's limits.
	// +optional
	SessionMaxAge *metav1.Duration `json:"sessionMaxAge,omitempty"`

	// Extensions are containers shipped inside the component's own pod: the
	// only escape hatch, and one that cannot create a cluster-scoped object.
	// +optional
	Extensions []AppSidecarSpec `json:"extensions,omitempty"`

	// Hooks are lifecycle actions at install, upgrade and resync.
	// +optional
	Hooks *HookSpec `json:"hooks,omitempty"`

	// Backup declares what a consistent copy of this component consists of.
	// +optional
	Backup *BackupSpec `json:"backup,omitempty"`

	// Customization declares what a tenant may change about this component.
	// +optional
	Customization *CustomizationSurface `json:"customization,omitempty"`

	// Upstream says where the app comes from upstream: each source the
	// catalog builds or packages it from, where the catalog pins that
	// source's version, and how a new release of it is verified and adopted.
	// It is what tells a catalog how far it is behind upstream, as the update
	// report (docs/concepts/versioning.md §4.2) tells a cluster how far it is
	// behind its catalog. The platform does not read it; the catalog's own
	// tools do.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Upstream []UpstreamSource `json:"upstream,omitempty"`

	// Placement makes this a component the platform places, and says where.
	// A profile with a placement is placeable: the platform writes it into
	// the tenants it names, as an entry of their spec.apps, and takes it out
	// again when they no longer qualify; no tenant installs, moves or removes
	// it. A profile without one is installable: a tenant's administrator
	// installs it, and the platform never places it.
	// Only a profile of class "app" is placed: a service and a shared-app
	// have one instance, so there is nothing to give each tenant.
	// +optional
	Placement *ComponentPlacement `json:"placement,omitempty"`

	// ComesWith names the profiles of the apps this app is installed
	// together with. Installing the app also installs each of them the
	// tenant does not have yet, from a catalog the tenant sees, and
	// uninstalling it removes those again unless another installed app
	// comes with them too. An app the tenant installed itself is left as it
	// is, on install and on uninstall. An install is refused as a whole
	// when one of them cannot be found or may not be installed in the
	// tenant. A move to a build installs what that build comes with and
	// the tenant does not have, and is refused the same way; a tenant
	// already at a build is brought what the build comes with.
	//
	// Each of them is an app of its own for everything else: its own
	// requirements, entries, privileges and approvals, its own builds and
	// moves, and its own data, which is kept when it is removed and
	// destroyed when it is purged.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ComesWith []string `json:"comesWith,omitempty"`

	// Roles are the roles people hold on this app: user and admin, which
	// every app has, and the further ones it declares, each with what it is
	// called inside the app. What a person holds is in the rights store; the
	// app reads it from the sign-in token (roles.claim), in its own names.
	// An add-on declares its own, and they reach the token of the app it is
	// activated in.
	// +optional
	Roles *ProfileRoles `json:"roles,omitempty"`

	// DefaultForTenants is placement {tenants: every}.
	//
	// Superseded by placement: read for one release so that catalogs
	// published before it keep working.
	// +optional
	DefaultForTenants bool `json:"defaultForTenants,omitempty"`

	// DefaultForPlatform is placement {tenants: platform}.
	//
	// Superseded by placement: read for one release so that catalogs
	// published before it keep working.
	// +optional
	DefaultForPlatform bool `json:"defaultForPlatform,omitempty"`

	// DefaultWhereStoreOffered is placement {tenants: users, while:
	// storeOffered}.
	//
	// Superseded by placement: read for one release so that catalogs
	// published before it keep working.
	// +optional
	DefaultWhereStoreOffered bool `json:"defaultWhereStoreOffered,omitempty"`

	// Settings are the choices a tenant's administrator makes for an install
	// of this profile, in the tenant's Admin Console: each a boolean, one of
	// a few options, a bounded whole number, or the direction of a way to
	// the home. What an administrator chose is the install's
	// (Tenant.spec.apps[].config.settings); a setting nobody set has its
	// default.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	Settings []ProfileSetting `json:"settings,omitempty"`
}

// UpstreamSourceKind is where an upstream source publishes its releases.
// +kubebuilder:validation:Enum=github-releases;github-tags;oci;helm
type UpstreamSourceKind string

const (
	// UpstreamGitHubReleases is the releases of a GitHub repository, read
	// with an asset of each release.
	UpstreamGitHubReleases UpstreamSourceKind = "github-releases"
	// UpstreamGitHubTags is the tags of a GitHub repository.
	UpstreamGitHubTags UpstreamSourceKind = "github-tags"
	// UpstreamOCI is the tags of an image repository.
	UpstreamOCI UpstreamSourceKind = "oci"
	// UpstreamHelm is the versions of a chart in a Helm repository, over
	// https or OCI.
	UpstreamHelm UpstreamSourceKind = "helm"
)

// UpstreamScheme is how an upstream numbers its releases, which says which
// of them break what came before.
// +kubebuilder:validation:Enum=semver;semver-0
type UpstreamScheme string

const (
	// UpstreamSemver is semantic versioning: a new major breaks.
	UpstreamSemver UpstreamScheme = "semver"
	// UpstreamSemver0 is semantic versioning where a new minor of 0.x breaks
	// as well, as it does for most projects before 1.0.
	UpstreamSemver0 UpstreamScheme = "semver-0"
)

// UpstreamChecksum is how a new release of a source is verified before the
// catalog adopts it.
// +kubebuilder:validation:Enum=sha256-of-asset;upstream-checksum-file;cosign;digest;commit
type UpstreamChecksum string

const (
	// UpstreamSHA256OfAsset is the SHA-256 of the release asset, or of the
	// packaged chart, computed when the update is proposed and pinned beside
	// the version.
	UpstreamSHA256OfAsset UpstreamChecksum = "sha256-of-asset"
	// UpstreamChecksumFile is the release's own checksum file (such as
	// SHA256SUMS), which the asset must match.
	UpstreamChecksumFile UpstreamChecksum = "upstream-checksum-file"
	// UpstreamCosign is upstream's cosign signature on the release.
	UpstreamCosign UpstreamChecksum = "cosign"
	// UpstreamDigest is the content digest of an image or chart, pinned
	// beside its tag.
	UpstreamDigest UpstreamChecksum = "digest"
	// UpstreamCommit is the commit the tag names, pinned beside it; a tag
	// moved to another commit fails the build.
	UpstreamCommit UpstreamChecksum = "commit"
)

// UpstreamSource is one source an app is built or packaged from: an
// application release, an add-on of it, the chart it is installed with.
// +kubebuilder:validation:XValidation:rule="!has(self.asset) || self.source in ['github-releases', 'helm']",message="asset is for source github-releases or helm: a release's asset, or the chart's name in its repository"
// +kubebuilder:validation:XValidation:rule="self.checksum != 'sha256-of-asset' || self.source in ['github-releases', 'helm']",message="checksum sha256-of-asset verifies a release asset or a packaged chart: it needs source github-releases or helm"
// +kubebuilder:validation:XValidation:rule="self.checksum != 'upstream-checksum-file' || self.source == 'github-releases'",message="checksum upstream-checksum-file verifies a release asset: it needs source github-releases"
// +kubebuilder:validation:XValidation:rule="self.checksum != 'digest' || self.source in ['oci', 'helm']",message="checksum digest is for source oci or helm: only an image or a chart has a content digest"
// +kubebuilder:validation:XValidation:rule="self.checksum != 'commit' || self.source in ['github-releases', 'github-tags']",message="checksum commit is for source github-releases or github-tags: only a tag names a commit"
// +kubebuilder:validation:XValidation:rule="!(self.checksum in ['sha256-of-asset', 'upstream-checksum-file', 'commit']) || has(self.checksumKey)",message="checksum sha256-of-asset, upstream-checksum-file and commit are pinned beside the version: name where, in checksumKey"
type UpstreamSource struct {
	// Name is what the source is called in the catalog, such as
	// wordcraft-web or nextcloud-calendar. Unique within the profile.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Source is where the releases are published.
	Source UpstreamSourceKind `json:"source"`

	// Repository is where, for that source: owner/name on GitHub, an image
	// repository for oci, a chart repository for helm (oci://... or
	// https://...), with the chart in it or named by asset.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Repository string `json:"repository"`

	// Asset is the release asset that is fetched, a glob over its file name
	// in which {version} stands for the release's version, such as
	// wordcraft-web-{version}.zip. For helm it is the chart's name in the
	// repository. Only for github-releases and helm.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Asset string `json:"asset,omitempty"`

	// VersionFile is the file of the catalog's repository the version is
	// pinned in, relative to its root, such as images/wordcraft/versions.env.
	// A version is written in one place, and this names it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^[^/].*$`
	VersionFile string `json:"versionFile"`

	// Key is where in that file: a variable of an env file (CRAFT_VERSION),
	// or a dotted path in a YAML file (spec.package.chart.version).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Key string `json:"key"`

	// Series limits what is followed to one line of releases: 18.x follows
	// every 18 release and only reports 19; 0.20.x follows patches of 0.20.
	// Absent, every release is followed, within what scheme says breaks.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*))?\.x$`
	Series string `json:"series,omitempty"`

	// Scheme is how the source numbers its releases. A release that breaks
	// by its scheme is reported and never adopted without a person.
	// +optional
	// +kubebuilder:default=semver
	Scheme UpstreamScheme `json:"scheme,omitempty"`

	// Checksum is how a new release is verified before it is adopted.
	Checksum UpstreamChecksum `json:"checksum"`

	// ChecksumKey is where in versionFile the checksum is pinned, beside the
	// version: the asset's SHA-256 (CRAFT_WEB_SHA256) or the commit the tag
	// names (OPEN_WEBUI_COMMIT). Required for sha256-of-asset,
	// upstream-checksum-file and commit; a digest is part of the pinned value
	// itself, and cosign pins nothing.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ChecksumKey string `json:"checksumKey,omitempty"`

	// Maintainer is who reviews an update of this source: a person or a
	// team of the catalog's repository, as its code owners name them.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=100
	Maintainer string `json:"maintainer"`

	// Hold stops updates of this source until it is removed. A new release
	// is still reported, with the reason.
	// +optional
	Hold *UpstreamHold `json:"hold,omitempty"`
}

// UpstreamHold stops the updates of one upstream source.
type UpstreamHold struct {
	// Reason is why, for whoever reads the report: what breaks, which issue
	// tracks it.
	// +kubebuilder:validation:MinLength=10
	// +kubebuilder:validation:MaxLength=500
	Reason string `json:"reason"`
}

// PackageSpec is the chart, the deployment method, and the mapping from granted
// requirements onto chart values.
// PackageSpec is what this entry is made of, and it is exactly one thing.
// Delivery -- whether the platform runs the component or only routes to it --
// is read from here rather than stated beside it, because a second statement
// of one fact is a second statement that can be wrong. There was one:
// deploymentMethod could say "api" beside a chart, and nothing refused it.
type PackageSpec struct {
	// Chart is the Helm chart or OCI artifact. Delivery: workload.
	// +optional
	Chart *ChartRef `json:"chart,omitempty"`

	// Images are the private images the component runs, each at the one
	// build it may run. Admission refuses a pod in the component's namespace
	// that names one of these repositories at any other build, whoever asks.
	// +optional
	// +listType=map
	// +listMapKey=repository
	Images []PinnedImage `json:"images,omitempty"`

	// Composition names a Crossplane composition, for a component that is not
	// a single chart. Used only when the install is pinned to a bundle that
	// brings it as app-<profile>, and only for a profile of trustTier
	// platform: below that the component is held. Otherwise the operator
	// renders the chart. Delivery: workload.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Composition string `json:"composition,omitempty"`

	// API describes a component the platform routes to rather than runs. It
	// does not mean external: the catalog's own example points at a Service
	// inside the cluster, and a bridge names the Service of the app it
	// connects (api.backend). Delivery: api.
	// +optional
	API *APIIntegration `json:"api,omitempty"`

	// Addon describes a component the platform does not deploy at all: it
	// flips a switch inside another component's own addon system. Delivery:
	// addon. It lived under customization.addon, which is why the one-of rule
	// had to reach out of this struct to finish itself.
	// +optional
	Addon *PackageAddon `json:"addon,omitempty"`

	// ValueMapping places what the platform granted into the chart's values.
	// +optional
	ValueMapping *ValueMapping `json:"valueMapping,omitempty"`

	// ExtraValues are static chart values.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraValues *runtime.RawExtension `json:"extraValues,omitempty"`

	// Sizes are chart values per tenant size, merged over ExtraValues: what
	// the component requests for a small, a medium and a large tenant. The
	// block of the tenant's size applies; a size the profile leaves out adds
	// nothing, so the requests in ExtraValues stand.
	// +optional
	Sizes *PackageSizes `json:"sizes,omitempty"`
}

// PackageSizes holds a component's chart values for each tenant size.
type PackageSizes struct {
	// Small are the values for a tenant of size small.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Small *runtime.RawExtension `json:"small,omitempty"`
	// Medium are the values for a tenant of size medium.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Medium *runtime.RawExtension `json:"medium,omitempty"`
	// Large are the values for a tenant of size large.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Large *runtime.RawExtension `json:"large,omitempty"`
}

// For returns the values of a size, or nil when the profile states none.
func (s *PackageSizes) For(size string) *runtime.RawExtension {
	if s == nil {
		return nil
	}
	switch size {
	case "small":
		return s.Small
	case "medium":
		return s.Medium
	case "large":
		return s.Large
	}
	return nil
}

// PackageAddon is a component that rides on another component's addon system.
type PackageAddon struct {
	// ID is what the hosting component's own addon system calls this addon:
	// an Odoo module name, a Nextcloud app id, an XWiki extension.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`
	ID string `json:"id"`

	// Of is the ComponentProfile this addon activates into.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Of string `json:"of"`
}

// UpgradeSpec is which builds of a profile one build upgrades from.
type UpgradeSpec struct {
	// From is the oldest version of this profile an install must have run
	// before this build may run, as ">=<version>": ">=0.5.17-dev". For an app
	// that upgrades its data one step at a time, such as one that refuses to
	// start on data more than one major release behind its own. An install
	// on an older build is moved through the newest build that it may move
	// to first, and on from there.
	// +kubebuilder:validation:Pattern=`^>=[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`
	// +kubebuilder:validation:MaxLength=64
	From string `json:"from"`
}

// RequirementSpec is everything the platform must provide or permit.
type RequirementSpec struct {
	// Services are what the platform must fulfill before this component runs:
	// identity, database, object storage, cache, mail, MCP. Each is fulfilled
	// by a component of class "service", or by something outside the cluster
	// entirely -- a relay, a bucket at a cloud provider. It was called
	// kernelRequirements, which named a fulfiller that is not the fulfiller,
	// and then contracts, which is the word the open named set in Provides
	// already holds.
	// +optional
	Services *ServiceRequirements `json:"services,omitempty"`

	// Platform is the oldest platform version line this build runs on, as a
	// floor: ">=0.5", or "0.5" which means the same. It is compared with the
	// line of the platform that would install it -- the major and minor of
	// the release, never a patch -- and a cluster on an older line refuses
	// the install and lists the entry with the reason. There is no upper
	// bound: what a later platform stops reading, the platform says, by
	// deprecating it one line ahead. Absent means ">=0.0", a build that
	// claims nothing.
	// +optional
	// +kubebuilder:validation:Pattern=`^(>=)?v?[0-9]+\.[0-9]+$`
	// +kubebuilder:validation:MaxLength=16
	Platform string `json:"platform,omitempty"`

	// Privileges escape the default posture. Declaring one is asking, never
	// receiving: each is granted per install, by a named person, and recorded
	// on the Component.
	// +optional
	Privileges *PrivilegeRequest `json:"privileges,omitempty"`
}

// PrivilegeRequest is what a profile asks for beyond the default posture. Who
// approves follows from the kind of privilege, never from a field, or a profile
// could ask for the cheaper approver.
type PrivilegeRequest struct {
	// PodSecurity waives a named admission policy for a named part of the
	// component. Cluster scope: it weakens a rule that protects the node.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	PodSecurity []PodSecurityWaiver `json:"podSecurity,omitempty"`

	// Egress opens outbound network beyond the tenant baseline. Tenant scope:
	// the traffic leaves the tenant's own namespace. A profile names all its
	// hosts in one request, so that they are answered once.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:XValidation:rule="self.filter(e, has(e.hosts)).size() <= 1",message="a profile names its hosts in one egress request"
	Egress []EgressRequest `json:"egress,omitempty"`

	// ClusterRoles the component's ServiceAccount needs. Cluster scope, and the
	// rarest: an app that needs the Kubernetes API is most of the way to being
	// a controller. Each entry asks, by name, for one of the roles the
	// platform defines; a profile never states the rules of a role.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	ClusterRoles []ClusterRoleRequest `json:"clusterRoles,omitempty"`

	// APIExtensions are resource types the component adds to the cluster's
	// API. Cluster scope, and approved by break-glass alone: a type is there
	// for every tenant, and outlives the install that brought it.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=4
	APIExtensions []APIExtensionRequest `json:"apiExtensions,omitempty"`
}

// PodSecurityWaiver asks for one admission policy to be waived.
type PodSecurityWaiver struct {
	// Name is what a PrivilegeGrant refers to. Unique within the profile.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Policy is the ClusterPolicy this waives.
	// +kubebuilder:validation:MinLength=1
	Policy string `json:"policy"`
	// Scope is the container or composition part it is waived for.
	// +kubebuilder:validation:MinLength=1
	Scope string `json:"scope"`
	// Reason is what the approver reads.
	// +kubebuilder:validation:MinLength=10
	Reason string `json:"reason"`
}

// EgressRequest asks for outbound network beyond the tenant baseline: hosts
// outside the cluster by name, or a network rule by address.
//
// Hosts is the form for a destination that has a name. The connections pass
// the gateway for outgoing connections, which lets through the hosts that
// were granted and records each connection. HostsAtApproval is the same way
// for a component whose destinations its installation chooses: the approver
// names the hosts, and the grant carries them. Rule is for what that gateway
// cannot carry, a protocol that names no host, and the approver reads it as
// addresses and ports.
// +kubebuilder:validation:XValidation:rule="[has(self.rule), has(self.hosts), has(self.hostsAtApproval) && self.hostsAtApproval].filter(f, f).size() == 1",message="an egress request states hosts, hostsAtApproval or a rule, one of the three"
type EgressRequest struct {
	// Name is what a PrivilegeGrant refers to. Unique within the profile.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// Hosts are the hosts outside the cluster the component connects to, each
	// one name, lower case, with a port where it is not 443:
	// "graph.microsoft.com", "example.org:8443". A pattern is not a host. The
	// connection is TLS and opens with the host's name.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=259
	// +kubebuilder:validation:items:Pattern=`^([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?(:[1-9][0-9]{0,4})?$`
	Hosts []string `json:"hosts,omitempty"`
	// HostsAtApproval says the hosts are named by whoever approves the
	// request, for this install: for a component whose destinations its
	// installation chooses, such as the operator's own ERP or a storage
	// bucket. The grant carries the hosts the approver named, and the
	// connections pass the gateway for outgoing connections like those of
	// Hosts. No trusted domain answers such a request: no host is known
	// before somebody names it.
	// +optional
	HostsAtApproval bool `json:"hostsAtApproval,omitempty"`
	// Rule is the egress to allow by address.
	// +optional
	Rule *networkingv1.NetworkPolicyEgressRule `json:"rule,omitempty"`
	// Reason is what the approver reads.
	// +kubebuilder:validation:MinLength=10
	Reason string `json:"reason"`
}

// ClusterRoleRequest asks for one of the cluster roles the platform defines.
//
// The role is bound to ServiceAccount, in the component's own namespace, when
// three things hold: Name is one of the platform's roles, the cluster's
// PlatformSecurityPolicy permits it for this profile, and it was granted on
// the install. Otherwise nothing is bound and the Component says why.
type ClusterRoleRequest struct {
	// Name is the platform's name of the role, and what a PrivilegeGrant
	// refers to (clusterRoles/<name>). Unique within the profile.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`
	// ServiceAccount is the ServiceAccount the component's chart runs its
	// pods under, in the component's namespace. The role is bound to it and
	// to nothing else. An entry without one binds nothing, and so does one
	// that names "default", which every pod without an account of its own
	// runs under.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	ServiceAccount string `json:"serviceAccount,omitempty"`
	// Rules is not used. A profile used to state the rules of the role it
	// wanted; no role is ever made from them. An entry that still carries
	// rules stays installable, binds nothing, and the Component says so.
	// +optional
	Rules []rbacv1.PolicyRule `json:"rules,omitempty"`
	// Reason is what the approver reads.
	// +kubebuilder:validation:MinLength=10
	Reason string `json:"reason"`
}

// APIExtensionRequest asks for resource types of the component's own.
//
// The definitions are the CustomResourceDefinitions themselves, so that what
// an approver reads is what is installed: a chart's CRDs are never installed
// (app charts render with skipCRDs, and a tenant chart may not write one).
// The operator installs them once a live grant for apiExtensions/<name> is on
// the install, and only as new types of a group no other definition on the
// cluster is in: every definition is in Group, names a resource of its own,
// and has no conversion webhook. They are never removed by the operator --
// removing a type deletes every object of it -- and the component's
// ServiceAccount reads them, and writes their status, only while the grant
// lives.
type APIExtensionRequest struct {
	// Name is what a PrivilegeGrant refers to (apiExtensions/<name>). Unique
	// within the profile.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// Group is the API group every definition is in: the add-on's own,
	// never one of Kubernetes' or the platform's.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`
	// +kubebuilder:validation:MaxLength=200
	// +kubebuilder:validation:XValidation:rule="!(self == 'gentianos.io' || self.endsWith('.gentianos.io') || self == 'k8s.io' || self.endsWith('.k8s.io') || self == 'kubernetes.io' || self.endsWith('.kubernetes.io'))",message="the group is the add-on's own, never Kubernetes' or the platform's"
	Group string `json:"group"`
	// ServiceAccount is the account the component's chart runs its pods
	// under, in the component's namespace: the one that reads the types and
	// writes their status. Not "default", which every pod without an account
	// of its own runs under.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self != 'default'",message="the component's own ServiceAccount, not default"
	ServiceAccount string `json:"serviceAccount"`
	// Definitions are the CustomResourceDefinitions, apiextensions.k8s.io/v1,
	// as they are installed.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:pruning:PreserveUnknownFields
	Definitions []runtime.RawExtension `json:"definitions"`
	// Reason is what the approver reads.
	// +kubebuilder:validation:MinLength=10
	Reason string `json:"reason"`
}

// ComponentSecrets are the secrets a component declares.
type ComponentSecrets struct {
	// Generated secrets are random, created once and held in the vault. The
	// robust default.
	// +optional
	Generated []AppSecret `json:"generated,omitempty"`

	// Derived secrets are keys the platform adds to the credentials Secret it
	// manages for the component, under the names given. Each is made once per
	// tenant, component and key, the way the cluster's secretMode says, and
	// kept in the vault.
	// +optional
	Derived []DerivedSecretKey `json:"derived,omitempty"`

	// Supplied secrets are credentials only a person can provide. Each is
	// asked for in the tenant's Admin Console once the app is installed,
	// and the app waits for it.
	// +optional
	Supplied []SuppliedSecret `json:"supplied,omitempty"`
}

// SurfaceKind is where an exposure entry is published.
// +kubebuilder:validation:Enum=gateway;perimeter;inside
type SurfaceKind string

const (
	// SurfaceGateway is the authenticated tenant gateway. Always on: the entry
	// carries the session.
	SurfaceGateway SurfaceKind = "gateway"
	// SurfacePerimeter is a publishing proxy in tenant-<t>-dmz with its own
	// credential. Off until a perimeter approver enables it on the Component.
	SurfacePerimeter SurfaceKind = "perimeter"
	// SurfaceInside is a perimeter entry the internet cannot reach: the same
	// publishing proxy in tenant-<t>-dmz, enabled the same way, behind a
	// Gateway with a cluster-internal address only and a name that only the
	// cluster's own DNS answers. A caller is a pod of this cluster that was
	// granted the host as egress. Only authMode app.
	SurfaceInside SurfaceKind = "inside"
	// SurfaceBridgeWay is no surface a profile declares, and the schema
	// holds none of the name: it marks the platform's reading of a bridge's
	// way to the outside as an entry an approver decides on
	// (ComponentProfile.BridgeOutsideWayEntries). Nothing is published for
	// it anywhere.
	SurfaceBridgeWay SurfaceKind = "bridgeWay"
)

// AuthMode is how a caller of an exposure entry is authenticated.
//
// The values the platform acts on are four. oidc is the zone's session, on a
// gateway entry. bearer, on a gateway entry, is a token entry: its callers
// are programs that present a token the tenant's realm made out to this
// entry alone, and the edge verifies it in place of a session. none and app
// are for a perimeter entry: none publishes the declared paths to anyone and
// passes no credential on; app passes the caller's own Authorization header
// to the app, which alone checks it. An inside entry is authMode app.
//
// jwt, basic and signature remain values of the field, and no entry may
// declare them: they named a check at the edge that nothing makes. Nor may a
// perimeter entry declare bearer.
// +kubebuilder:validation:Enum=oidc;app;jwt;bearer;basic;signature;none
type AuthMode string

const (
	AuthModeOIDC AuthMode = "oidc"
	// AuthModeApp is a perimeter or inside entry whose callers present a
	// credential the app itself issued -- an app password, an API key, a
	// token of the app's own -- in the Authorization header. The publishing
	// proxy passes that one header on and checks nothing; the app checks
	// every caller.
	// It takes effect once the tenant's perimeter approver has approved the
	// entry as that.
	AuthModeApp AuthMode = "app"
	AuthModeJWT AuthMode = "jwt"
	// AuthModeBearer is a gateway entry that takes a token in place of a
	// session, on a host of its own. The edge holds the token against the
	// entry's address and the tenant's realm, and asks whether the person
	// may use the component, as on any gateway entry. Only a profile of
	// trustTier platform declares one, and it takes effect once the
	// tenant's perimeter approver has approved the entry as that.
	AuthModeBearer    AuthMode = "bearer"
	AuthModeBasic     AuthMode = "basic"
	AuthModeSignature AuthMode = "signature"
	// AuthModeNone is explicit so that it is a word someone wrote and a
	// reviewer can find.
	AuthModeNone AuthMode = "none"
)

// ClientAuthorization says whose the Authorization header is on an entry
// behind the zone's session.
// +kubebuilder:validation:Enum=app
type ClientAuthorization string

const (
	// ClientAuthorizationApp: the header is the app's own. Its pages put a
	// token the app issued there, and the edge neither replaces nor removes
	// it. Sign-in and the question who may use the app stay as on any entry
	// behind the session.
	ClientAuthorizationApp ClientAuthorization = "app"
)

// ExposureKind is what approving one entry of a profile allows. The registry
// records it with the approval, and an approval is in force only for an entry
// that still declares the kind it was approved as.
// +kubebuilder:validation:Enum=public;publicAppCredential;publicAppSignIn;publicAppSession;insideAppCredential;signInAppAuthorization;tokenEntry;bridgeWay
type ExposureKind string

const (
	// ExposureKindPublic is a public address: the declared paths of a
	// perimeter entry, reachable by anyone, with no credential passed on
	// (authMode none). An approval that names no kind is this one.
	ExposureKindPublic ExposureKind = "public"
	// ExposureKindPublicAppCredential is a public address that passes the
	// caller's Authorization header to the app (authMode app).
	ExposureKindPublicAppCredential ExposureKind = "publicAppCredential"
	// ExposureKindPublicAppSignIn is a public address that passes the
	// caller's Authorization header to the app and, on the paths of the
	// app's own sign-in, the cookies the entry names (authMode app with
	// signInCookies).
	ExposureKindPublicAppSignIn ExposureKind = "publicAppSignIn"
	// ExposureKindPublicAppSession is a public address that passes no
	// credential, and on the paths the entry names the app's own session
	// cookies, both ways (authMode none with signInCookies): a guest's
	// session in the app, which nobody signed in to.
	ExposureKindPublicAppSession ExposureKind = "publicAppSession"
	// ExposureKindInsideAppCredential is no public address. It is an address
	// only this cluster's pods reach, and only those granted its host as
	// egress, that passes the caller's Authorization header to the app (an
	// inside entry, authMode app).
	ExposureKindInsideAppCredential ExposureKind = "insideAppCredential"
	// ExposureKindSignInAppAuthorization is no public address. It is an
	// entry behind sign-in on which the Authorization header is the app's
	// own (clientAuthorization app).
	ExposureKindSignInAppAuthorization ExposureKind = "signInAppAuthorization"
	// ExposureKindTokenEntry is an entry that takes a token in place of a
	// session (a gateway entry with authMode bearer): a program reaches the
	// component as a person of the tenant, with a token the tenant's realm
	// made out to that entry.
	ExposureKindTokenEntry ExposureKind = "tokenEntry"
	// ExposureKindBridgeWay is no address at all. It is a way of a bridge on
	// which the bridge's own pods carry the tenant's calls to the outside
	// (BridgeWay.OutsideWay): from the tenant's apps that are granted the
	// way's contract, or from the tenant's agents. ExposureName is the
	// way's name.
	ExposureKindBridgeWay ExposureKind = "bridgeWay"
)

// PassesAppCookies reports a kind whose approval carries the app's own
// cookies (SignInCookies): they pass on the paths it names, both ways.
func (k ExposureKind) PassesAppCookies() bool {
	return k == ExposureKindPublicAppSignIn || k == ExposureKindPublicAppSession
}

// Normalized reads an approval that names no kind as the one every approval
// was before kinds existed: a public address.
func (k ExposureKind) Normalized() ExposureKind {
	if k == "" {
		return ExposureKindPublic
	}
	return k
}

// RequestKind is what this entry asks a perimeter approver for, or "" for an
// entry that asks for nothing: one behind the session that leaves the
// Authorization header to the platform, and any entry in a mode the platform
// does not act on.
func (e *ExposureSpec) RequestKind() ExposureKind {
	if e == nil {
		return ""
	}
	switch e.Surface {
	case SurfaceBridgeWay:
		return ExposureKindBridgeWay
	case SurfacePerimeter:
		switch e.AuthMode {
		case AuthModeNone:
			if e.SignInCookies != nil {
				return ExposureKindPublicAppSession
			}
			return ExposureKindPublic
		case AuthModeApp:
			if e.SignInCookies != nil {
				return ExposureKindPublicAppSignIn
			}
			return ExposureKindPublicAppCredential
		}
	case SurfaceInside:
		if e.AuthMode == AuthModeApp {
			return ExposureKindInsideAppCredential
		}
	case SurfaceGateway:
		if e.AuthMode == AuthModeOIDC && e.ClientAuthorization == ClientAuthorizationApp {
			return ExposureKindSignInAppAuthorization
		}
		if e.AuthMode == AuthModeBearer {
			return ExposureKindTokenEntry
		}
	}
	return ""
}

// ApprovedAs reports whether an approval recorded as approved covers what
// this entry declares now. An entry whose profile changed what it asks for
// after the approval is not covered until it is approved again.
func (e *ExposureSpec) ApprovedAs(approved ExposureKind) bool {
	want := e.RequestKind()
	return want != "" && want == approved.Normalized()
}

// ExposureSpec declares one entry point.
//
// +kubebuilder:validation:XValidation:rule="!(self.surface in ['perimeter', 'inside'] && has(self.forwardToken) && self.forwardToken)",message="forwardToken is meaningless on a perimeter or inside entry: it has no session"
// +kubebuilder:validation:XValidation:rule="self.surface != 'perimeter' || self.authMode != 'oidc'",message="a perimeter entry cannot use authMode oidc: the session lives on the gateway"
// +kubebuilder:validation:XValidation:rule="!has(self.apex) || !self.apex || (self.surface == 'perimeter' && !has(self.subDomain))",message="apex is for a perimeter entry and names the whole host: it takes no subDomain"
// +kubebuilder:validation:XValidation:rule="self.surface != 'perimeter' || self.authMode in ['none', 'app', 'oidc']",message="authMode jwt, bearer, basic and signature are not available on a perimeter entry yet: the platform verifies no token, password or signature there. Declare authMode app if the app itself checks the credential its callers send in the Authorization header, or authMode none if the paths are for anyone"
// +kubebuilder:validation:XValidation:rule="self.surface != 'inside' || (has(self.subDomain) && self.subDomain.size() > 0)",message="an inside entry names a subDomain: it answers on a host of its own, which the cluster's DNS gives the inside Gateway's address"
// +kubebuilder:validation:XValidation:rule="self.surface != 'inside' || self.authMode == 'app'",message="an inside entry is authMode app: the app checks the credential its callers send in the Authorization header, and the platform checks nothing there"
// +kubebuilder:validation:XValidation:rule="self.authMode != 'app' || self.surface in ['perimeter', 'inside']",message="authMode app is for a perimeter or inside entry: it passes the caller's Authorization header to the app with no sign-in in front. Behind sign-in, declare authMode oidc with clientAuthorization app"
// +kubebuilder:validation:XValidation:rule="!has(self.clientAuthorization) || (self.surface == 'gateway' && self.authMode == 'oidc')",message="clientAuthorization is for a gateway entry behind the session (authMode oidc): it says whose the Authorization header is once a person has signed in"
// +kubebuilder:validation:XValidation:rule="!has(self.clientAuthorization) || ((!has(self.forwardToken) || !self.forwardToken) && (!has(self.exchangeToken) || !self.exchangeToken))",message="clientAuthorization excludes forwardToken and exchangeToken: the Authorization header toward the app is either the app's own or a token the platform puts there"
// +kubebuilder:validation:XValidation:rule="!has(self.apex) || !self.apex || self.authMode == 'none'",message="an apex entry is a website for anyone (authMode none): the cluster's main address passes no credential to an app"
// +kubebuilder:validation:XValidation:rule="self.surface != 'gateway' || self.authMode in ['oidc', 'bearer']",message="a gateway entry is behind the zone's session (authMode oidc) or takes a token the tenant's realm made out to it (authMode bearer). What needs neither is a perimeter surface"
// +kubebuilder:validation:XValidation:rule="self.surface != 'gateway' || self.authMode != 'bearer' || (has(self.subDomain) && self.subDomain.size() > 0)",message="a token entry (authMode bearer) names a subDomain: it answers on a host of its own, where no session's cookie is sent"
// +kubebuilder:validation:XValidation:rule="self.surface != 'gateway' || self.authMode != 'bearer' || ((!has(self.forwardToken) || !self.forwardToken) && (!has(self.exchangeToken) || !self.exchangeToken) && !has(self.tile))",message="a token entry (authMode bearer) declares no forwardToken, exchangeToken or tile: there is no session whose token could be passed on, and nobody opens it in a browser"
// +kubebuilder:validation:XValidation:rule="!has(self.clientRedirectURIs) || (self.surface == 'gateway' && self.authMode == 'bearer')",message="clientRedirectURIs is for a token entry (a gateway entry with authMode bearer): no other entry has a client of its own"
// +kubebuilder:validation:XValidation:rule="!has(self.exchangedBy) || (self.surface == 'gateway' && self.authMode == 'bearer')",message="exchangedBy is for a token entry (a gateway entry with authMode bearer): no other entry's tokens are made out by a client of its own"
// +kubebuilder:validation:XValidation:rule="!has(self.signInCookies) || (self.surface == 'perimeter' && self.authMode in ['app', 'none'])",message="signInCookies is for a perimeter entry with authMode app or none: it names the cookies of the app's own sign-in or guest session that pass on a public address where no cookie passes otherwise"
// +kubebuilder:validation:XValidation:rule="!has(self.redirectWithoutSession) || (self.surface == 'perimeter' && self.authMode == 'none' && (!has(self.apex) || !self.apex))",message="redirectWithoutSession is for a perimeter entry with authMode none on a host of its own: it sends a browser with no session from an entry behind sign-in to this entry's public address"
type ExposureSpec struct {
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	Name string `json:"name"`

	// Surface selects where this entry is published.
	Surface SurfaceKind `json:"surface"`

	// AuthMode is mandatory and has no default.
	AuthMode AuthMode `json:"authMode"`

	// SubDomain is the host label of this entry in the tenant's zone. Empty
	// means the component's own name.
	// +optional
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	SubDomain string `json:"subDomain,omitempty"`

	// Apex publishes this entry on a bare name instead of a host under the
	// zone's domain. Only a perimeter entry may say it. For the platform
	// tenant that is the cluster's bare domain. For the tenant that may hold
	// the cluster's main address -- the tenant the Cluster claim names
	// (mainAddress.tenant), or the user tenant of a single-tenancy cluster --
	// it is the cluster's bare domain too. For every other tenant it is the
	// tenant's own bare name: its zone (<tenant>.<cluster's domain>) or a
	// domain bound to it. Either way only when the tenant's approver published
	// the entry for it (apex on the enablement) and no other surface of the
	// tenant holds it. Elsewhere an apex entry has no host and is not
	// published.
	// +optional
	Apex bool `json:"apex,omitempty"`

	// Paths this entry serves. Empty means the whole host.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=512
	Paths []string `json:"paths,omitempty"`

	// DenyPaths are refused even where Paths admits them. Deny wins regardless
	// of specificity, so a broad allow with narrow denials stays readable.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=512
	DenyPaths []string `json:"denyPaths,omitempty"`

	// ForwardToken asks the gateway to pass the edge access token to this
	// backend. A backend otherwise gets identity headers, not a bearer that is
	// also valid at the director and at every sibling.
	// +optional
	ForwardToken bool `json:"forwardToken,omitempty"`

	// ExchangeToken asks the front door to hand this backend a token of the
	// person that is valid at this app and nowhere else: the session's token
	// exchanged at the tenant's realm for one whose audience is the app. The
	// backend verifies it -- signature, issuer, audience, expiry -- and need
	// not trust the identity headers, which anything that can reach it could
	// set.
	//
	// Not forwardToken: that passes the session's own token, which is valid
	// at the director and at every sibling, and so is for a component of
	// platform trust. An exchanged token is worth nothing outside the app it
	// names, and any app may ask for it.
	// +optional
	ExchangeToken bool `json:"exchangeToken,omitempty"`

	// ClientAuthorization says whose the Authorization header is on this
	// entry. Unset, it is the platform's: the edge replaces whatever a
	// client sent there and removes it before the app. "app" says the app's
	// pages send a token of the app's own in that header, and asks that it
	// be left alone.
	//
	// It is a request. It takes effect once the tenant's perimeter approver
	// has approved this entry; until then the entry is served like any other
	// behind sign-in and the header is removed. Approved, a person still has
	// to be signed in and still has to be allowed to use the app, exactly as
	// before; the edge puts no token of its own in the header and removes
	// none, and no platform token reaches the app.
	//
	// The session's cookies belong to a host, so what one entry declares
	// holds for every entry of the component on the same host.
	// +optional
	ClientAuthorization ClientAuthorization `json:"clientAuthorization,omitempty"`

	// ClientRedirectURIs are, on a token entry, the addresses a program may
	// be sent back to once the person has signed in: the redirect addresses
	// of the realm client the platform registers for the entry. Each is
	// exact, with no wildcard: an https address, or a loopback address
	// (http://127.0.0.1 or http://localhost) for a program on the person's
	// own computer. A loopback address written without a port admits any
	// port, which is what a program that listens on a free one needs; its
	// path is still exact, and 127.0.0.1 does not stand for localhost. The
	// host of an https address may be, or end in, ${TENANT_DOMAIN}, for a
	// program every tenant serves on its own domain: the platform puts the
	// tenant's domain there. The tenant's perimeter approver approves the
	// entry with them, and a program sent anywhere else is refused by the
	// realm.
	//
	// An entry that names none has no client, and nobody can obtain a token
	// for it.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=200
	// +kubebuilder:validation:items:Pattern=`^(https://([A-Za-z0-9.-]+|([A-Za-z0-9-]+\.)*\$\{TENANT_DOMAIN\})(:[0-9]{1,5})?/[A-Za-z0-9._~:/-]*|http://(127\.0\.0\.1|localhost)(:[0-9]{1,5})?/[A-Za-z0-9._~/-]*)$`
	ClientRedirectURIs []string `json:"clientRedirectURIs,omitempty"`

	// ExchangedBy names, on a token entry, the profiles of the components
	// that exchange the entry's tokens for one per app
	// (requires.services.vouching.exchange): the entry's tokens then name
	// each one's client, which is what lets the realm exchange them for it.
	// A component not named here can exchange none of them.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	ExchangedBy []string `json:"exchangedBy,omitempty"`

	// Annotations are gateway policy for this host. The one key read is
	// gentianos.io/gateway-escaped-slashes-action: KeepUnchanged passes
	// percent-encoded slashes in a path through to the backend unaltered.
	//
	// Here rather than on the object, because they are per HOST and a profile
	// may publish several. Who may embed this host in a frame is not set
	// here: the operator gives every exposure the same frame policy, its
	// tenant's desktop and the component's own other hosts.
	//
	// Not a free-form passthrough: body size, read and send timeouts are the
	// gateway's own policy and are not read from here.
	// +optional
	// +kubebuilder:validation:MaxProperties=16
	Annotations map[string]string `json:"annotations,omitempty"`

	// Tile is how this entry appears on the portal, for an entry a person is
	// meant to open. An entry that declares none is reachable and unadvertised,
	// which is what an API or a callback endpoint should be, so the absence is
	// the default and nothing has to opt out.
	// +optional
	Tile *ExposureTile `json:"tile,omitempty"`

	// SignInCookies are cookies of the app's own that pass on a perimeter
	// entry, and the paths they pass on. Two kinds of app need them:
	//
	//   - On an entry of authMode app, the cookies of the app's own browser
	//     sign-in: an app whose callers present its own token in the
	//     Authorization header, but which signs a person in with a redirect
	//     to the identity provider and keeps the state of that redirect in a
	//     cookie of its own (approved as publicAppSignIn).
	//   - On an entry of authMode none, the cookies of a guest's session in
	//     the app: a guest in a call, a visitor who entered a share's
	//     password, whom the app keeps apart from a stranger by a cookie and
	//     a request token tied to it (approved as publicAppSession).
	//
	// On these paths alone the publishing proxy passes the named cookies to
	// the app and the cookies the app sets back to the browser; everywhere
	// else on the entry no cookie passes, as on any perimeter entry. The
	// tenant's perimeter approver approves the entry with them.
	// +optional
	SignInCookies *SignInCookies `json:"signInCookies,omitempty"`

	// RedirectWithoutSession sends a browser that has no session from some
	// paths of an entry behind sign-in to the same paths on this entry's
	// public address. An app hands out links to its guest pages on its own
	// host, which is behind sign-in; a guest who opens one would otherwise
	// meet the realm's sign-in page. A person with a session stays where
	// they are and is themselves.
	//
	// Only while this entry is published: withdrawn or expired, the paths
	// are behind sign-in again. Only for paths this entry publishes, and only
	// a page load (GET); the redirect reaches no backend and grants nothing.
	// +optional
	RedirectWithoutSession *RedirectWithoutSession `json:"redirectWithoutSession,omitempty"`

	// Backend is the Service the entry routes to.
	Backend BackendRef `json:"backend"`
}

// RedirectWithoutSession names the entry behind sign-in a perimeter entry
// takes browsers without a session from, and the paths.
type RedirectWithoutSession struct {
	// From is a gateway entry of the same profile behind the zone's session
	// (authMode oidc), whose host the app's links name.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=40
	From string `json:"from"`

	// Paths are the path prefixes, by whole segments, redirected. Each lies
	// within one of this entry's own paths: a redirect to a path it does not
	// publish would be a redirect to a 404.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=512
	// +kubebuilder:validation:items:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Paths []string `json:"paths"`
}

// SignInCookies are the cookies an app's own sign-in or guest session keeps
// on a public address, and the paths where they pass.
type SignInCookies struct {
	// Names are the cookies passed to the app, by exact name. Every other
	// cookie the browser holds for the domain is removed, the session of
	// the tenant's own sign-in among them.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4
	// A name may hold a hyphen, so that a __Host- cookie can be named.
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`
	Names []string `json:"names"`

	// Paths are the path prefixes, by whole segments, where the cookies
	// pass: the app's sign-in and its return from the identity provider, or
	// the pages and calls of a guest's session.
	// A path outside the entry's own paths publishes nothing. Up to 16: a
	// guest's pages and the calls they make are more than one sign-in's.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=512
	// +kubebuilder:validation:items:Pattern=`^/[A-Za-z0-9._~/-]*$`
	Paths []string `json:"paths"`
}

// ExposureTile is what a component says about itself on the portal.
//
// It is here rather than in the store because the portal must be able to show
// an app the moment the cluster routes it, and because the operator already
// holds everything else a tile needs: the host it wrote the route for, and the
// tenant the component runs in. What the store adds is the catalog listing a
// person browses before installing, which is a different page with a different
// audience.
//
// Nothing here grants anything. Relation names the question the director asks
// the graph about the caller before the tile is put on their page, so a tile
// nobody may open is a tile nobody is shown.
type ExposureTile struct {
	// DisplayName is the label under the icon. A few words, in the language of
	// the person using it rather than of the chart that installs it.
	//
	// Required, and it is also the fallback: a viewer whose locale is not in
	// DisplayNames below sees this. A profile that ships no translations needs
	// nothing else.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	DisplayName string `json:"displayName"`

	// DisplayNames are translations of DisplayName, keyed by locale
	// ("de_DE", "en_US").
	//
	// Optional and additive, which is the shape this needs: the common case is
	// one language and stays one line, and a profile that has translations does
	// not have to restate the fallback in a map.
	//
	// Thirty tiles across the catalog are genuinely translated --
	// "Automatisierung", "Dateien", "Präsentation", every Odoo module -- and
	// this map is where those strings live.
	// +optional
	// +kubebuilder:validation:MaxProperties=32
	DisplayNames map[string]string `json:"displayNames,omitempty"`

	// Description is the sentence the portal shows beside the label.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`

	// Logo is the tile's default image: a square PNG, 128x128, inline as a
	// data URI. Every component brings its own -- an app, an API entry and an
	// addon alike -- because a tile is how a person recognizes the thing
	// before they can read the label. Where a component has no art of its
	// own, it is a rendering of a platform glyph.
	//
	// It is the default and nothing more: the desktop shows a tile the tenant
	// chose, or one the person uploaded, in its place. Those are the
	// desktop's to keep, not the profile's.
	//
	// PNG and nothing else. An SVG is a document a browser runs, with
	// scripts, links and fetches of its own; a PNG is pixels. An SVG is only
	// ever the template a PNG is rendered from before commit. The schema
	// checks the media type and the PNG signature.
	//
	// Inline rather than a URL: the portal renders the desktop from one
	// ConfigMap and must not fetch an image per tile from wherever a profile
	// pointed, which is a request per tile to a third party on every login.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=65536
	// +kubebuilder:validation:Pattern=`^data:image/png;base64,iVBORw0KGgo[A-Za-z0-9+/]*=*$`
	Logo string `json:"logo"`

	// Image is the profile-relative path the PNG lives at in git, e.g.
	// assets/tile.png. It is the author's copy: gentian-apps'
	// scripts/sync-profile-tile.py inlines it into Logo before commit, so the
	// cluster reads one field and a reviewer still sees a real file in the
	// diff rather than a wall of base64.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Image string `json:"image,omitempty"`

	// Path is where within the host the tile leads. Empty means the front page.
	// It exists because an app's front page is not always its entry: a tool
	// whose front page is a login form is better entered past it, since the
	// person following the tile already holds the zone's session.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path,omitempty"`

	// Relation is what the caller must hold, on the object Object names, for the
	// tile to be on their page: a permission of the authorization model
	// (authz/model/v1/model.fga). It is required: a tile with no question is a
	// link shown to everyone, and the portal is not where that is decided.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^can_[a-z0-9_]+$`
	Relation string `json:"relation"`

	// Object is what Relation is checked against. "app", the default, is
	// this component's own app object, app:<tenant>/<profile>, where an
	// installed app's permissions live. "tenant" is the tenant the component
	// runs in, tenant:<tenant>, which is where the model keeps the permissions
	// that are about administering the tenant rather than using an app in it.
	// The model says it in one line: admin tiles are tenant#can_administer.
	// A component that exists to administer the tenant it runs in has no app
	// object worth asking about, and asking one would be answered no.
	//
	// "cluster" is the third, for a service's own console: a service has no
	// app object and runs in no tenant, and the relations that govern it --
	// can_operate_system, can_configure, can_audit -- are all on cluster.
	// An app whose tile is held there is the cluster's, wherever it runs:
	// its routes ask the same relation on the cluster, not on the tenant.
	//
	// Not called "on": YAML 1.1 reads a bare on as the boolean true, so a
	// profile written by hand would carry a key named true and be refused by
	// the schema, and the same goes for off, yes and no.
	// +optional
	// +kubebuilder:default=app
	// +kubebuilder:validation:Enum=app;tenant;cluster
	Object TileObject `json:"object,omitempty"`
}

// TileObject is the kind of object a tile's relation is checked against.
type TileObject string

const (
	// TileObjectApp checks the relation on app:<tenant>/<profile>.
	TileObjectApp TileObject = "app"
	// TileObjectTenant checks the relation on tenant:<tenant>.
	TileObjectTenant TileObject = "tenant"
	// TileObjectCluster checks the relation on cluster:<cluster>, which is
	// where a service's console is governed from.
	TileObjectCluster TileObject = "cluster"
)

// BackendRef is the Service an exposure routes to. It defaults to this
// component's own namespace, and may name another component's instead.
//
// Three cases need the second form and only one of them is new: an addon has
// no Service of its own and its tile points into its base; a shared-app
// binding routes into shared-<app>, which is required today and is implied by
// fulfillment rather than declared; and everything else routes to itself.
type BackendRef struct {
	// Component names another component whose Service this entry routes to.
	// Empty means this component's own. Admission bounds it to a component
	// this one is already bound to -- its addon base, or the shared instance
	// it is bound to -- so publishing is never a way to reach a component
	// there is no relationship with.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Component string `json:"component,omitempty"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Service string `json:"service"`
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// HookSpec are lifecycle actions.
type HookSpec struct {
	// PostInstall runs once after the component is first ready.
	// +optional
	PostInstall *AppPostInstallJob `json:"postInstall,omitempty"`

	// Provisioning configures the component through its own API after install
	// and on resync.
	// +optional
	Provisioning *ProvisioningSpec `json:"provisioning,omitempty"`
}

// ComponentProfileStatus is the observed state of a ComponentProfile.
type ComponentProfileStatus struct {
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// Delivery is read from the package: workload for a chart or a
	// composition, api for a component the platform routes to, addon for one
	// it does not deploy at all. It is status and not spec on purpose -- a
	// second settable statement of one fact is a second statement that can be
	// wrong, and deploymentMethod was exactly that. Here so a person can see
	// at a glance which entries the platform runs and which it merely routes
	// to, which is the question behind the exposure register.
	// +optional
	Delivery ComponentDelivery `json:"delivery,omitempty"`
}

// ComponentDelivery is how the platform realizes a component, derived from
// which member of the package union is set.
// +kubebuilder:validation:Enum=workload;api;addon
type ComponentDelivery string

const (
	// ComponentDeliveryWorkload is a chart or a composition: the platform runs it.
	ComponentDeliveryWorkload ComponentDelivery = "workload"
	// ComponentDeliveryAPI is a component already running elsewhere, which the
	// platform routes to. It does not mean external: the catalog's own
	// example points at a Service inside the cluster.
	ComponentDeliveryAPI ComponentDelivery = "api"
	// ComponentDeliveryAddon is a switch inside another component's own addon
	// system. Nothing is run and nothing is routed.
	ComponentDeliveryAddon ComponentDelivery = "addon"
)

// Delivery reads the package union. It is the one place that mapping lives.
func (s ComponentProfileSpec) Delivery() ComponentDelivery {
	switch {
	case s.Package.API != nil:
		return ComponentDeliveryAPI
	case s.Package.Addon != nil:
		return ComponentDeliveryAddon
	default:
		return ComponentDeliveryWorkload
	}
}

// ComponentProfile is a catalog entry for a system service, an app or an
// agent. The cluster holds only the profiles something installed refers to.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cprof
// +kubebuilder:printcolumn:name="Classes",type=string,JSONPath=`.spec.classes`
// +kubebuilder:printcolumn:name="Delivery",type=string,JSONPath=`.status.delivery`
// +kubebuilder:printcolumn:name="Tier",type=string,JSONPath=`.spec.trustTier`
// +kubebuilder:printcolumn:name="Version",type=string,JSONPath=`.spec.version`
// +kubebuilder:validation:XValidation:rule="!has(self.spec.requires) || !has(self.spec.requires.services) || !has(self.spec.requires.services.identity) || !has(self.spec.requires.services.identity.oidc) || !has(self.spec.requires.services.identity.oidc.audiences) || self.spec.requires.services.identity.oidc.audiences.all(a, a.startsWith(self.metadata.name + '-') && size(a) > size(self.metadata.name) + 1)",message="an audience of requires.services.identity.oidc is the profile's own: its name, a dash and a label"
// A bridge signs nobody in and asks the realm for nothing: the token a call
// to it carries is obtained by the component that vouches for the person, so
// a bridge has no client of its own.
// +kubebuilder:validation:XValidation:rule="!has(self.spec.bridge) || !has(self.spec.requires) || !has(self.spec.requires.services) || !has(self.spec.requires.services.identity) || !has(self.spec.requires.services.identity.oidc)",message="a bridge has no client of its own (requires.services.identity.oidc): the token a call to it carries is obtained for it"
type ComponentProfile struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ComponentProfileSpec   `json:"spec,omitempty"`
	Status ComponentProfileStatus `json:"status,omitempty"`
}

// ComponentProfileList contains a list of ComponentProfile.
//
// +kubebuilder:object:root=true
type ComponentProfileList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ComponentProfile `json:"items"`
}

func init() {
	SchemeBuilder.Register(&ComponentProfile{}, &ComponentProfileList{})
}

// Services are the platform services this component requires, or nil.
//
// An accessor because `requires` is optional and `requires.services` is
// optional within it, so every reader would otherwise write the same two nil
// checks — and the one that forgets panics on a profile that asks for
// nothing, which is most of them.
func (p *ComponentProfile) Services() *ServiceRequirements {
	if p == nil || p.Spec.Requires == nil {
		return nil
	}
	return p.Spec.Requires.Services
}

// Privileges are what this component asks for beyond the default posture, or
// nil. Asking is not receiving: each is granted per install (AD-5).
func (p *ComponentProfile) Privileges() *PrivilegeRequest {
	if p == nil || p.Spec.Requires == nil {
		return nil
	}
	return p.Spec.Requires.Privileges
}

// GeneratedSecrets are the secrets this component has created for it, or nil.
func (p *ComponentProfile) GeneratedSecrets() []AppSecret {
	if p == nil || p.Spec.Secrets == nil {
		return nil
	}
	return p.Spec.Secrets.Generated
}

// Chart is the chart this component is delivered as, or nil when it is
// delivered some other way — a composition, an API entry, or an addon that
// runs nothing of its own.
func (p *ComponentProfile) Chart() *ChartRef {
	if p == nil {
		return nil
	}
	return p.Spec.Package.Chart
}

// Provisioning is what this component needs done inside itself after install,
// or nil. On this kind it lives under hooks, beside the post-install job it
// sits with.
func (p *ComponentProfile) Provisioning() *ProvisioningSpec {
	if p == nil || p.Spec.Hooks == nil {
		return nil
	}
	return p.Spec.Hooks.Provisioning
}

// PostInstall is the job to run once the release is up, or nil.
func (p *ComponentProfile) PostInstall() *AppPostInstallJob {
	if p == nil || p.Spec.Hooks == nil {
		return nil
	}
	return p.Spec.Hooks.PostInstall
}

// DerivedSecrets are the keys the profile declares under secrets.derived, or
// nil.
func (p *ComponentProfile) DerivedSecrets() []DerivedSecretKey {
	if p == nil || p.Spec.Secrets == nil {
		return nil
	}
	return p.Spec.Secrets.Derived
}

// SuppliedSecrets are the credentials the profile asks a person for under
// secrets.supplied, or nil.
func (p *ComponentProfile) SuppliedSecrets() []SuppliedSecret {
	if p == nil || p.Spec.Secrets == nil {
		return nil
	}
	return p.Spec.Secrets.Supplied
}

// IsAPI reports whether this entry is delivered as an external API rather than
// something the platform runs. Read from the package, which is the one place
// that says how a component is delivered — spec.deploymentMethod is gone, so
// delivery can no longer contradict it.
func (p *ComponentProfile) IsAPI() bool {
	return p != nil && p.Spec.Package.API != nil
}

// RequiresCapabilityAnnotation is how a catalog published before placement
// said a profile comes with a capability of the cluster.
//
// Superseded by placement: read for one release, with the flags
// PlacementOf reads.
const RequiresCapabilityAnnotation = "gentianos.io/requires-capability"

// PlacementOf is where the platform places this component, or nil for one a
// tenant installs. spec.placement when the profile has one; otherwise what a
// catalog published before it said with the deprecated flags, or with the
// requires-capability annotation.
func (p *ComponentProfile) PlacementOf() *ComponentPlacement {
	if p == nil {
		return nil
	}
	s := &p.Spec
	switch {
	case s.Placement != nil:
		return s.Placement
	case s.DefaultForTenants:
		return &ComponentPlacement{Tenants: PlacementEvery}
	case s.DefaultForPlatform:
		return &ComponentPlacement{Tenants: PlacementPlatform}
	case s.DefaultWhereStoreOffered:
		return &ComponentPlacement{Tenants: PlacementUsers, While: PlacementWhileStoreOffered}
	case p.Annotations[RequiresCapabilityAnnotation] == string(PlacementWhileLLM):
		return &ComponentPlacement{Tenants: PlacementUsers, While: PlacementWhileLLM}
	}
	return nil
}

// Placeable reports whether the platform places this component, rather than
// a tenant installing it.
func (p *ComponentProfile) Placeable() bool { return p.PlacementOf() != nil }

// DeploysWorkload reports whether installing this creates something that runs.
// An API entry contributes a tile and an integration; an addon flips a switch
// inside another component. Neither is a workload of its own.
func (p *ComponentProfile) DeploysWorkload() bool {
	return p != nil && !p.IsAPI() && p.Spec.Package.Addon == nil
}

// GatewayExposures are the entries published on the tenant gateway, in the
// profile's own order.
//
// The first is what spec.ingress was — the component's own host — and any
// further one is what an additionalIngress was. A perimeter entry is not here:
// it is reached through the tenant's DMZ and has no route in the tenant zone.
func (p *ComponentProfile) GatewayExposures() []*ExposureSpec {
	if p == nil {
		return nil
	}
	var out []*ExposureSpec
	for i := range p.Spec.Expose {
		if p.Spec.Expose[i].Surface == SurfaceGateway {
			out = append(out, &p.Spec.Expose[i])
		}
	}
	return out
}
