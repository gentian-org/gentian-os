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

// A bridge connects, for a person or for the tenant, across the boundary of
// the browser's session, in either direction. It is a component of its own,
// never part of an app's entry, and a class of its own: nobody opens it, and
// it is reached, or reaches out, only as its ways say. What the platform opens
// for a bridge -- an entry at a door, a host outside, a credential -- is read
// from its ways, and nothing else is opened for it.

package v1alpha1

import (
	"slices"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// BridgeCaller is who opens the calls of a way.
// +kubebuilder:validation:Enum=device;outside;agents;app;apps
type BridgeCaller string

const (
	// BridgeCallerDevice is a program on a person's own device: a file sync
	// program, a calendar, an address book.
	BridgeCallerDevice BridgeCaller = "device"
	// BridgeCallerOutside is a service outside the platform.
	BridgeCallerOutside BridgeCaller = "outside"
	// BridgeCallerAgents are the tenant's agents.
	BridgeCallerAgents BridgeCaller = "agents"
	// BridgeCallerApp is the app of the tenant the bridge connects (spec.bridge.app).
	BridgeCallerApp BridgeCaller = "app"
	// BridgeCallerApps are the tenant's other apps: each one that asks for
	// the contract the way serves (spec.integrations) and is granted it.
	BridgeCallerApps BridgeCaller = "apps"
)

// BridgeCallee is who answers the calls of a way.
// +kubebuilder:validation:Enum=app;agents;outside;partner;platform;home
type BridgeCallee string

const (
	// BridgeCalleeApp is the app of the tenant the bridge connects (spec.bridge.app).
	BridgeCalleeApp BridgeCallee = "app"
	// BridgeCalleeAgents are the tenant's agents, started by the call.
	BridgeCalleeAgents BridgeCallee = "agents"
	// BridgeCalleeOutside is a service outside the platform.
	BridgeCalleeOutside BridgeCallee = "outside"
	// BridgeCalleePartner is a service of one of the platform's partners.
	BridgeCalleePartner BridgeCallee = "partner"
	// BridgeCalleePlatform is a service the platform itself runs for the
	// tenant's people, such as the mail server, reached as the person with
	// what the component's own requirements provide (requires.services).
	BridgeCalleePlatform BridgeCallee = "platform"
	// BridgeCalleeHome is the tenant's home for one kind of data: the
	// provider of file-store, calendar-store or contacts-store the tenant's
	// consumers are bound to (Tenant spec.homes), whichever app that is. The
	// way's protocol says which: webdav the files, caldav the calendars,
	// carddav the contacts.
	BridgeCalleeHome BridgeCallee = "home"
)

// BridgeProtocolName is the protocol the calls of a way are made in.
// +kubebuilder:validation:Enum=mcp;webdav;caldav;carddav;http
type BridgeProtocolName string

const (
	BridgeProtocolMCP     BridgeProtocolName = "mcp"
	BridgeProtocolWebDAV  BridgeProtocolName = "webdav"
	BridgeProtocolCalDAV  BridgeProtocolName = "caldav"
	BridgeProtocolCardDAV BridgeProtocolName = "carddav"
	// BridgeProtocolHTTP is a plain HTTP API, as the contract a way from the
	// tenant's apps serves describes it.
	BridgeProtocolHTTP BridgeProtocolName = "http"
)

// BridgeSpeaker is whom the calls of a way are made for.
// +kubebuilder:validation:Enum=person;tenant
type BridgeSpeaker string

const (
	// BridgeSpeakerPerson: each call is made as one person, with that
	// person's rights.
	BridgeSpeakerPerson BridgeSpeaker = "person"
	// BridgeSpeakerTenant: calls are made for the tenant as a whole, and
	// only for what every member of the tenant may see.
	BridgeSpeakerTenant BridgeSpeaker = "tenant"
)

// BridgeSpec is what a bridge connects, and the ways its calls go.
// +kubebuilder:validation:XValidation:rule="self.ways.all(w, self.ways.filter(x, x.name == w.name).size() == 1)",message="a way's name is its own within the bridge: it names the way in the tenant's approvals"
// +kubebuilder:validation:XValidation:rule="has(self.app) == self.ways.exists(w, w.caller == 'app' || w.callee == 'app')",message="spec.bridge.app names the app of the tenant a way calls or is called by: present exactly when a way's caller or callee is app"
// +kubebuilder:validation:XValidation:rule="self.ways.filter(w, has(w.root) && w.protocol == 'caldav').size() <= 1 && self.ways.filter(w, has(w.root) && w.protocol == 'carddav').size() <= 1",message="a protocol has one discovery address: at most one way per protocol names a root"
// +kubebuilder:validation:XValidation:rule="self.ways.filter(w, w.caller == 'agents').size() <= 1",message="an agent bridge has one way from the tenant's agents: the tool server its callers are told of"
// +kubebuilder:validation:XValidation:rule="self.ways.all(w, !has(w.contract) || self.ways.filter(x, has(x.contract) && x.contract == w.contract).size() == 1)",message="a contract is served by one way of the bridge"
// +kubebuilder:validation:XValidation:rule="!has(self.addonsValuesPath) || has(self.app)",message="addonsValuesPath tells the bridge the add-ons of the app it connects: it needs spec.bridge.app"
// +kubebuilder:validation:XValidation:rule="!has(self.homes) || self.ways.exists(w, (w.caller == 'agents' && w.callee == 'app') || w.callee == 'home')",message="homes are worked in by the grant of the app an agent bridge connects, or by the approval of a way to the home: they need a way from agents to app, or a way whose callee is home"
// +kubebuilder:validation:XValidation:rule="!self.ways.exists(w, w.callee == 'home') || self.ways.all(w, w.callee == 'home')",message="a bridge to the home has ways to the home only: what it is given, it is given for them"
// +kubebuilder:validation:XValidation:rule="self.ways.filter(w, w.callee == 'home' && w.protocol == 'webdav').size() <= 1 && self.ways.filter(w, w.callee == 'home' && w.protocol == 'caldav').size() <= 1 && self.ways.filter(w, w.callee == 'home' && w.protocol == 'carddav').size() <= 1",message="a kind of data has one home: at most one way to the home per protocol"
// +kubebuilder:validation:XValidation:rule="self.ways.all(w, w.callee != 'home' || (has(self.homes) && self.homes.exists(h, h.contract == (w.protocol == 'webdav' ? 'file-store' : (w.protocol == 'caldav' ? 'calendar-store' : 'contacts-store')))))",message="a way to the home needs the home named under homes, by the contract of its protocol (webdav file-store, caldav calendar-store, carddav contacts-store): where the bridge is told the home's address"
// +kubebuilder:validation:XValidation:rule="self.ways.all(w, w.callee != 'home' || !has(w.signIn) || self.ways.all(x, x.callee != 'home' || !has(x.signIn) || (x.signIn.oauth.issuer == w.signIn.oauth.issuer && has(x.signIn.oauth.client) == has(w.signIn.oauth.client) && (!has(x.signIn.oauth.client) || x.signIn.oauth.client == w.signIn.oauth.client))))",message="a person signs in at the outside service once for all ways of a bridge to the home: they name one authorization server and one client"
// +kubebuilder:validation:XValidation:rule="!has(self.homes) || self.homes.all(h, !has(h.scopeKey)) || self.ways.exists(w, w.callee == 'home')",message="scopeKey is where a bridge to the home is told the scope it asks a person's token with: an agent bridge is handed the token with each call"
type BridgeSpec struct {
	// App is the app of the tenant the bridge connects: the app's
	// ComponentProfile, which must be installed in the same tenant. A way
	// whose caller or callee is app means this app. A person a call is made
	// for is asked the question a person opening the app is asked.
	// +optional
	App *BridgedApp `json:"app,omitempty"`

	// Ways are the directions the bridge's calls go, each in one protocol
	// and each approved on its own. A bridge in both directions declares
	// two ways.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=16
	Ways []BridgeWay `json:"ways"`

	// AddonsValuesPath is the dot-separated Helm values path at which the
	// bridge is told which add-ons are selected into the app it connects in
	// its tenant: a list of their IDs (package.addon.id), empty while none is
	// selected or the app is not installed. The bridge is rendered again
	// when that selection changes. Absent, it is told nothing about them.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	AddonsValuesPath string `json:"addonsValuesPath,omitempty"`

	// Homes are the homes of the tenant an agent bridge works in, as the
	// person a call is made for and by the grant of the app it connects:
	// each only while that app is granted the home's contract as the person
	// (its integration marked asPerson, granted by the tenant's
	// administrator). While it is, the bridge's entry on its callers' list
	// names the home's scope, the bridge is told the home's address, and its
	// pods reach the home's. Without the grant, and once it is withdrawn or
	// the app uninstalled, none of the three. Absent, the bridge works in no
	// home, whatever its app is granted.
	//
	// A bridge to the home (a way whose callee is home) names here, for each
	// of its ways, the home of the way's kind: by the tenant's perimeter
	// approver's approval of that way, and for as long as it stands, the
	// bridge is told the home's address and the scope to ask a person's
	// token with, its client at the realm may ask for that scope, and its
	// pods reach the home's.
	// +optional
	// +listType=map
	// +listMapKey=contract
	// +kubebuilder:validation:MaxItems=3
	Homes []BridgeHome `json:"homes,omitempty"`
}

// BridgeHome is one home a bridge works in: an agent bridge by its app's
// grant, a bridge to the home by the approval of its way of that kind.
type BridgeHome struct {
	// Contract is the home's contract.
	// +kubebuilder:validation:Enum=file-store;calendar-store;contacts-store
	Contract string `json:"contract"`

	// EndpointKey is the dot-separated Helm values path at which the bridge
	// is told the home's address inside the tenant, while the grant stands.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	EndpointKey string `json:"endpointKey"`

	// ScopeKey is the dot-separated Helm values path at which a bridge to
	// the home (a way whose callee is home) is told the scope it asks the
	// tenant's realm for a person's token with, while its way of that kind
	// is approved. A name, not a credential. An agent bridge names none: it
	// is handed the token with each call.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	ScopeKey string `json:"scopeKey,omitempty"`
}

// BridgedApp names the app a bridge connects, and which of its versions.
type BridgedApp struct {
	// Profile is the ComponentProfile of the app.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Profile string `json:"profile"`

	// Versions are the catalog versions of the app this bridge was reviewed
	// against. Empty means the reviewer named none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=64
	Versions []string `json:"versions,omitempty"`
}

// BridgeWay is one direction of a bridge's calls: who opens them, who answers
// them, in which protocol, and for whom.
// +kubebuilder:validation:XValidation:rule="self.caller != self.callee",message="a way connects two different sides: its caller and its callee differ"
// +kubebuilder:validation:XValidation:rule="self.caller != 'device' || self.speaksAs == 'person'",message="a program on a person's device speaks as that person"
// +kubebuilder:validation:XValidation:rule="has(self.paths) == (self.callee == 'app' && (self.caller == 'device' || self.caller == 'outside'))",message="paths are where a caller from outside the platform reaches the app: present exactly for a way from a device or an outside service to the app"
// +kubebuilder:validation:XValidation:rule="!has(self.root) || ((self.protocol == 'caldav' || self.protocol == 'carddav') && has(self.paths) && self.paths.exists(p, self.root == p || self.root.startsWith(p.endsWith('/') ? p : p + '/')))",message="root is where a calendar or contact program is sent from the discovery address: only for a way in caldav or carddav, and under one of its paths"
// +kubebuilder:validation:XValidation:rule="!has(self.outside) || (self.caller == 'agents' && self.callee == 'outside' && self.protocol == 'mcp')",message="outside describes a tool server outside the platform that the tenant's agents call: only for a way from agents to outside in mcp"
// +kubebuilder:validation:XValidation:rule="!has(self.outside) || !has(self.endpoint)",message="a way names where its tool server answers once: endpoint inside the tenant, or outside with the entry's baseUrl"
// +kubebuilder:validation:XValidation:rule="!has(self.endpoint) || self.caller == 'agents'",message="endpoint is where the tenant's agents reach the bridge's tool server: only for a way whose caller is agents"
// +kubebuilder:validation:XValidation:rule="!has(self.tools) || has(self.endpoint)",message="tools are the tools of the bridge's tool server inside the tenant: only for a way with an endpoint; a tool server outside the platform lists its tools under outside"
// +kubebuilder:validation:XValidation:rule="has(self.contract) == (self.caller == 'apps')",message="contract is what a way from the tenant's apps serves: present exactly for a way whose caller is apps"
// +kubebuilder:validation:XValidation:rule="self.caller != 'apps' || (self.callee == 'outside' && self.protocol == 'http' && self.speaksAs == 'tenant')",message="a way from the tenant's apps is served to the outside, in http, for the tenant as a whole"
// +kubebuilder:validation:XValidation:rule="self.protocol != 'http' || self.caller == 'apps'",message="http is the protocol of a way from the tenant's apps"
// +kubebuilder:validation:XValidation:rule="self.callee != 'home' || (self.caller == 'outside' && self.speaksAs == 'person' && (self.protocol == 'webdav' || self.protocol == 'caldav' || self.protocol == 'carddav'))",message="a way to the home carries a person's data from an outside service: its caller is outside, it speaks as the person, in webdav, caldav or carddav"
// +kubebuilder:validation:XValidation:rule="has(self.signIn) == (self.callee == 'home')",message="signIn is where a person signs in at the outside service a way to the home reads from: present exactly for a way whose callee is home"
// +kubebuilder:validation:XValidation:rule="!has(self.outside) || !has(self.outside.signIn) || !has(self.outside.signIn.oauth.scopesBothWays)",message="scopesBothWays are the scopes of a way to the home that goes both ways: only on the signIn of a way whose callee is home"
type BridgeWay struct {
	// Name names the way within the bridge, and in the tenant's approvals.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Caller is who opens the calls.
	Caller BridgeCaller `json:"caller"`

	// Callee is who answers them.
	Callee BridgeCallee `json:"callee"`

	// Protocol is what the calls are made in.
	Protocol BridgeProtocolName `json:"protocol"`

	// SpeaksAs is whom the calls are made for.
	SpeaksAs BridgeSpeaker `json:"speaksAs"`

	// Paths are the path prefixes of the app a caller from outside the
	// platform reaches. A caller asks for them as they are written here and
	// the app is asked for the same: answers of these protocols name paths
	// of their own, and a path rewritten on the way in would not match them.
	// Nothing outside these paths is reached through the way, and none of
	// them is the app's root: a way opens what its protocol needs and no
	// more.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=128
	// +kubebuilder:validation:items:Pattern=`^/[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9][A-Za-z0-9._~-]*)*/?$`
	Paths []string `json:"paths,omitempty"`

	// Root is where a calendar or contact program that found the door by
	// its discovery address (RFC 6764: /.well-known/caldav,
	// /.well-known/carddav) is sent, to ask there who the person is and
	// where their calendars or address books are. Under one of Paths, and
	// only for a way in caldav or carddav. The door answers the discovery
	// address with a redirect to it, before anybody is asked who is
	// calling: the redirect names a path and grants nothing.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^/[A-Za-z0-9][A-Za-z0-9._~-]*(/[A-Za-z0-9][A-Za-z0-9._~-]*)*/?$`
	Root string `json:"root,omitempty"`

	// Endpoint is where the bridge's tool server answers inside the tenant,
	// for a way whose caller is the tenant's agents: its Service, the port
	// and the path. With it the platform tells the tenant's components that
	// call tools for a person that this bridge is there (the ConfigMap
	// agent-bridges-<component>). Absent, the bridge is installed and its callers
	// are not told of it; an agent bridge packaged as an api is reached at
	// its baseUrl instead.
	// +optional
	Endpoint *ContractEndpoint `json:"endpoint,omitempty"`

	// Tools are the tools of the tool server at Endpoint, each with its
	// class, as they were when the profile was reviewed. The server is still
	// asked for its tools, their descriptions and their inputs; what a tool
	// is allowed to be called as, whether it reads, changes or changes what
	// cannot be undone, is what is written here. The callers are handed the
	// list beside the endpoint. A tool the server offers and the list does
	// not name has no class, which its callers take as the strictest.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +listMapKey=version
	// +kubebuilder:validation:MaxItems=256
	Tools []BridgeTool `json:"tools,omitempty"`

	// Contract is the contract a way from the tenant's apps serves: the
	// bridge lists it under spec.provides with the endpoint its pods answer
	// at, and an app of the tenant that asks for it (spec.integrations) is
	// bound to the bridge, granted and told the address as with any
	// provider, once the way is approved.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9-]+$`
	Contract string `json:"contract,omitempty"`

	// Outside describes a tool server outside the platform, for a way from
	// the tenant's agents to the outside in mcp, on a bridge packaged as an
	// api whose baseUrl is the server's address. With it the platform tells
	// the tenant's components that call tools for a person that this bridge
	// is there, as it does for an endpoint, and hands them what is written
	// here: the tools that may be called and where a person signs in.
	// +optional
	Outside *OutsideToolServer `json:"outside,omitempty"`

	// SignIn is how a person is known to the outside service a way to the
	// home reads from. The person signs in there once, in their own
	// settings; the component that keeps people's connections holds what the
	// service hands back and gives the bridge a short credential for each
	// round, for as long as the way is approved. The scopes named here are
	// asked for only while this way is approved: its scopes while it goes one
	// way, its scopesBothWays while the approver has it go both ways.
	// +optional
	SignIn *OutsideSignIn `json:"signIn,omitempty"`
}

// BridgeToolClass says what a call of a tool does to the app's data.
// +kubebuilder:validation:Enum=read;change;irreversible
type BridgeToolClass string

// BridgeTool is one tool of a bridge's tool server inside the tenant, as the
// profile classes it.
type BridgeTool struct {
	// Name is the tool's name without its version: the server lists the
	// tool as <name>.v<version>.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Version is the tool's version.
	// +kubebuilder:validation:Minimum=1
	Version int32 `json:"version"`

	// Class is read for a tool that changes nothing, change for one whose
	// change can be taken back, and irreversible for one whose change
	// cannot.
	Class BridgeToolClass `json:"class"`
}

// OutsideToolServer is what an entry says of a tool server the platform does
// not run. The server is not asked what its tools are: the entry lists the
// ones that may be called, as they were when the entry was reviewed, and no
// other tool of the server is called.
type OutsideToolServer struct {
	// Tools are the tools that may be called.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Tools []OutsideTool `json:"tools"`

	// SignIn is how a person the calls are made for is known to the server.
	// Absent, the server is called without a credential of a person.
	// +optional
	SignIn *OutsideSignIn `json:"signIn,omitempty"`
}

// OutsideToolClass says whether a tool reads or changes.
// +kubebuilder:validation:Enum=read;change
type OutsideToolClass string

// OutsideTool is one tool of an outside tool server.
// +kubebuilder:validation:XValidation:rule="!has(self.gitPush) || (self.class == 'change' && !has(self.tool))",message="gitPush makes the tool a push to a git host: it is of class change and names no tool of the server"
type OutsideTool struct {
	// Name is the tool's name on the platform: with the bridge's name and
	// Version it is what a person allows and what a call names.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Tool is the name the server knows the tool by. Absent, it is Name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9_.-]+$`
	Tool string `json:"tool,omitempty"`

	// GitPush is the https address of a git host. A tool that names one is
	// no tool of the server: a call pushes one commit to a new branch of a
	// repository at that host, with the person's credential as any call
	// carries it, and moves or deletes no branch that is there. The host is
	// the service's own, where the person's sign-in holds too; the bridge
	// asks for the way out to it as for the server's.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^https://[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	GitPush string `json:"gitPush,omitempty"`

	// Version is the version of what is written here: raised when the tool
	// is reviewed again because its inputs or what it does changed.
	// +kubebuilder:validation:Minimum=1
	Version int32 `json:"version"`

	// Class is read for a tool that changes nothing at the service, and
	// change for one that does.
	Class OutsideToolClass `json:"class"`

	// Description is what a person who builds with the tool reads.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description"`

	// InputSchema is the JSON Schema of the tool's arguments. Absent, the
	// tool takes none.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	InputSchema *apiextensionsv1.JSON `json:"inputSchema,omitempty"`
}

// OutsideSignIn is how a person signs in at an outside service.
type OutsideSignIn struct {
	// OAuth is a sign-in by OAuth 2.0 authorization code with PKCE: the
	// person is sent to the service, and the component that keeps people's
	// connections is handed a credential it presents for them afterwards.
	OAuth *OutsideOAuth `json:"oauth"`
}

// OutsideOAuth names the authorization server of an outside service.
// +kubebuilder:validation:XValidation:rule="!has(self.scopesBothWays) || (has(self.scopes) && self.scopes.size() > 0)",message="scopesBothWays are asked for in place of scopes: a way that can go both ways names the scopes it asks for when it goes one way"
// +kubebuilder:validation:XValidation:rule="!(has(self.client) && has(self.deviceClient))",message="people sign in as a client registered by hand (client) or as a public one by device code (deviceClient), not both"
type OutsideOAuth struct {
	// Issuer is the authorization server: its metadata is read at
	// /.well-known/oauth-authorization-server below it (RFC 8414).
	// +kubebuilder:validation:Pattern=`^https://[^\s/]+(/[^\s]*)?$`
	// +kubebuilder:validation:MaxLength=512
	Issuer string `json:"issuer"`

	// Scopes are the scopes asked for.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=128
	// +kubebuilder:validation:items:Pattern=`^[\x21\x23-\x5B\x5D-\x7E]+$`
	Scopes []string `json:"scopes,omitempty"`

	// ScopesBothWays are, on a way to the home, the scopes asked for in
	// place of Scopes when the way goes both ways: when the tenant's
	// perimeter approver approved it to also write back to the outside
	// service what a person changes in the home (TenantExposure.Direction).
	// They name the rights to write there, so they are asked of nobody while
	// the way goes one way. Absent, the way can only go one way: from the
	// outside service into the home.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=128
	// +kubebuilder:validation:items:Pattern=`^[\x21\x23-\x5B\x5D-\x7E]+$`
	ScopesBothWays []string `json:"scopesBothWays,omitempty"`

	// Client names the client people sign in as at a server that registers
	// none (it publishes no registration_endpoint, RFC 7591): the supplied
	// credential of this profile (spec.secrets.supplied) that holds a client
	// registered at the service by hand, which the tenant's administrator
	// sets. Of its fields, the one whose valuePath is id is the client's id
	// and the one whose valuePath is secret its secret. The component that
	// keeps people's connections is handed both once the bridge's own
	// requests are answered, and signs people in as that client; until they
	// are set nobody signs in there. Absent, the server is asked to
	// register a client.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`
	Client string `json:"client,omitempty"`

	// DeviceClient is the id of a public client people sign in as by
	// device code (RFC 8628), at a server that registers no clients but
	// hands such a client a code without a secret: the component that
	// keeps people's connections shows the person a code, the person
	// confirms it at the service, and nothing comes back by redirect. The
	// id is no secret; whoever publishes the bridge registered the client
	// at the service once, for every tenant. The server's metadata has to
	// name a device_authorization_endpoint. Absent, people are sent to the
	// service to sign in.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[\x21\x23-\x5B\x5D-\x7E]+$`
	DeviceClient string `json:"deviceClient,omitempty"`

	// Parameters are sent with the request that sends a person to the
	// service, beside those the sign-in itself needs: what a service asks
	// for to hand out a credential that lasts while the person is away
	// (access_type and prompt at one, say). None of them may be a parameter
	// of the sign-in itself.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=8
	Parameters []SignInParameter `json:"parameters,omitempty"`

	// EndpointHosts are the hosts, beside the issuer's own, at which the
	// authorization server's metadata names its endpoints: a server that
	// takes the sign-in at one host and hands out tokens at another. The
	// component that keeps people's connections reaches them as it reaches
	// the issuer's, once the bridge's own requests are answered.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`
	EndpointHosts []string `json:"endpointHosts,omitempty"`
}

// SignInParameter is one parameter a service asks for with the request that
// sends a person to it.
// +kubebuilder:validation:XValidation:rule="!(self.name in ['response_type', 'client_id', 'redirect_uri', 'state', 'scope', 'code_challenge', 'code_challenge_method', 'resource', 'client_secret', 'code', 'code_verifier'])",message="the sign-in sets this parameter itself"
type SignInParameter struct {
	// Name is the parameter's name.
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9_]*$`
	Name string `json:"name"`

	// Value is its value: printable characters without spaces.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[\x21-\x7E]*$`
	Value string `json:"value"`
}

// BridgeDiscoveryPath is the discovery address of a protocol at the door
// (RFC 6764), or "" for a protocol that has none.
func BridgeDiscoveryPath(protocol BridgeProtocolName) string {
	switch protocol {
	case BridgeProtocolCalDAV, BridgeProtocolCardDAV:
		return "/.well-known/" + string(protocol)
	}
	return ""
}

// discovery is a door way's discovery address, when it names a root.
func (w BridgeWay) discovery() string {
	if w.Root == "" {
		return ""
	}
	return BridgeDiscoveryPath(w.Protocol)
}

// APIBackend is a Service inside the tenant that an entry packaged as an API
// is answered by.
type APIBackend struct {
	// Service is the Service's name in the tenant's namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Service string `json:"service"`

	// Port is the Service's port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

const (
	// BridgeDoorLabel is the host label of a tenant's door, where programs
	// on a person's devices reach the tenant's apps: <label>.<the tenant's
	// domain>.
	BridgeDoorLabel = "sync"

	// BridgeEntryName names the one route a bridge is served on at the
	// door. What is approved of it are its ways, each by its own name.
	BridgeEntryName = "bridge"
)

// bridgeRedirectURIs are where a program on a person's own computer is sent
// back to after the person signed in: a loopback address, on any port.
var bridgeRedirectURIs = []string{"http://127.0.0.1/", "http://localhost/"}

// DoorWay reports a way the tenant's door serves: from a program on a
// person's device to the app, in a protocol the app speaks itself over HTTP.
func (w BridgeWay) DoorWay() bool {
	if w.Caller != BridgeCallerDevice || w.Callee != BridgeCalleeApp || len(w.Paths) == 0 {
		return false
	}
	switch w.Protocol {
	case BridgeProtocolWebDAV, BridgeProtocolCalDAV, BridgeProtocolCardDAV:
		return true
	}
	return false
}

// BridgeWay is the profile's way of this name, or nil.
func (p *ComponentProfile) BridgeWay(name string) *BridgeWay {
	if p == nil || p.Spec.Bridge == nil {
		return nil
	}
	for i := range p.Spec.Bridge.Ways {
		if p.Spec.Bridge.Ways[i].Name == name {
			return &p.Spec.Bridge.Ways[i]
		}
	}
	return nil
}

// BridgeDoorWays are the ways of a bridge the tenant's door serves, in the
// profile's order. Nil for a profile that is no bridge, or for one the door
// cannot serve: not of class bridge, or not routed to a Service.
func (p *ComponentProfile) BridgeDoorWays() []BridgeWay {
	if p == nil || p.Spec.Bridge == nil || p.Spec.Bridge.App == nil {
		return nil
	}
	isBridge := false
	for _, c := range p.Spec.Classes {
		isBridge = isBridge || c == ComponentClassBridge
	}
	if api := p.Spec.Package.API; !isBridge || api == nil || api.Backend == nil {
		return nil
	}
	var out []BridgeWay
	for _, w := range p.Spec.Bridge.Ways {
		if w.DoorWay() {
			out = append(out, w)
		}
	}
	return out
}

// BridgePaths are the path prefixes of the named door ways, each once,
// without a trailing slash and in one order; of every door way when no name
// is given.
func (p *ComponentProfile) BridgePaths(ways ...string) []string {
	only := map[string]bool{}
	for _, w := range ways {
		only[w] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, w := range p.BridgeDoorWays() {
		if len(only) > 0 && !only[w.Name] {
			continue
		}
		for _, path := range append(append([]string{}, w.Paths...), w.discovery()) {
			path = strings.TrimSuffix(strings.TrimSpace(path), "/")
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// BridgeRedirects is, for the named ways (every door way when none is
// named), each discovery address the door answers with a redirect, and
// where to.
func (p *ComponentProfile) BridgeRedirects(ways ...string) map[string]string {
	only := map[string]bool{}
	for _, w := range ways {
		only[w] = true
	}
	out := map[string]string{}
	for _, w := range p.BridgeDoorWays() {
		if (len(only) > 0 && !only[w.Name]) || w.discovery() == "" {
			continue
		}
		out[w.discovery()] = w.Root
	}
	return out
}

// BridgePathWays is, for each prefix BridgePaths returns for the same ways,
// the ways that serve it, sorted. A prefix two ways share (a calendar's and
// an address book's principals) names both. The door lets a caller whose
// device password covers some ways reach a prefix only if one of them is
// among the prefix's.
func (p *ComponentProfile) BridgePathWays(ways ...string) map[string][]string {
	only := map[string]bool{}
	for _, w := range ways {
		only[w] = true
	}
	out := map[string][]string{}
	for _, w := range p.BridgeDoorWays() {
		if len(only) > 0 && !only[w.Name] {
			continue
		}
		for _, path := range append(append([]string{}, w.Paths...), w.discovery()) {
			path = strings.TrimSuffix(strings.TrimSpace(path), "/")
			if path == "" || slices.Contains(out[path], w.Name) {
				continue
			}
			out[path] = append(out[path], w.Name)
		}
	}
	for _, names := range out {
		sort.Strings(names)
	}
	return out
}

// bridgeEntry is an entry at the tenant's door: taking a token of the
// tenant's realm in place of a session, under paths and no other, to the
// Service the bridge names.
func (p *ComponentProfile) bridgeEntry(name string, paths []string) *ExposureSpec {
	backend := p.Spec.Package.API.Backend
	return &ExposureSpec{
		Name:               name,
		Surface:            SurfaceGateway,
		AuthMode:           AuthModeBearer,
		SubDomain:          BridgeDoorLabel,
		Paths:              paths,
		Backend:            BackendRef{Service: backend.Service, Port: backend.Port},
		ClientRedirectURIs: append([]string(nil), bridgeRedirectURIs...),
	}
}

// BridgeEntry is a bridge as the one route the edge serves at the tenant's
// door, under the paths of every door way. Nil for a profile with no door
// way. What is served of it are the paths of the ways approved
// (BridgeWayEntries); a program signs in once for all of them.
func (p *ComponentProfile) BridgeEntry() *ExposureSpec {
	paths := p.BridgePaths()
	if len(paths) == 0 {
		return nil
	}
	return p.bridgeEntry(BridgeEntryName, paths)
}

// BridgeWayEntries are a bridge's door ways as the entries a perimeter
// approver approves, one per way and named by it: each asks the approval a
// token entry asks for (ExposureKindTokenEntry), for its own paths.
//
// The profile declares no such exposure and may not (a bridge exposes
// nothing of its own): the entries are the platform's reading of
// spec.bridge, so that what is approved, routed and held against a token is
// one thing with what any token entry is.
func (p *ComponentProfile) BridgeWayEntries() []*ExposureSpec {
	var out []*ExposureSpec
	for _, w := range p.BridgeDoorWays() {
		out = append(out, p.bridgeEntry(w.Name, p.BridgePaths(w.Name)))
	}
	return out
}

// AgentWay is the way of an agent bridge from the tenant's agents, or nil
// for a profile that is no agent bridge. A bridge has at most one.
func (p *ComponentProfile) AgentWay() *BridgeWay {
	if p == nil || p.Spec.Bridge == nil {
		return nil
	}
	for i := range p.Spec.Bridge.Ways {
		if p.Spec.Bridge.Ways[i].Caller == BridgeCallerAgents {
			return &p.Spec.Bridge.Ways[i]
		}
	}
	return nil
}

// OutsideWay reports a way on which the bridge's own pods carry the
// tenant's calls to the outside: from the tenant's apps, from its agents
// to a tool server the bridge runs inside the tenant, or for a person's data
// at an outside service, to the home (HomeWay). The tenant's perimeter
// approver approves each such way on its own (ExposureKindBridgeWay); until
// then nobody is told of it and nothing is bound to it. A way to a tool
// server outside the platform (Outside) is not one: nothing runs for it, and
// what is decided there is its callers' way out.
func (w BridgeWay) OutsideWay() bool {
	if w.HomeWay() {
		return true
	}
	if w.Callee != BridgeCalleeOutside || w.Outside != nil {
		return false
	}
	return w.Caller == BridgeCallerApps || (w.Caller == BridgeCallerAgents && w.Endpoint != nil)
}

// BridgeOutsideWays are the ways of a bridge its perimeter approver approves
// one by one because its own pods carry calls to the outside (OutsideWay),
// in the profile's order. Nil for a profile that is no bridge.
func (p *ComponentProfile) BridgeOutsideWays() []BridgeWay {
	if p == nil || p.Spec.Bridge == nil {
		return nil
	}
	var out []BridgeWay
	for _, w := range p.Spec.Bridge.Ways {
		if w.OutsideWay() {
			out = append(out, w)
		}
	}
	return out
}

// BridgeOutsideWayEntries are those ways as the entries a perimeter approver
// approves, one per way and named by it: each asks the approval of kind
// ExposureKindBridgeWay. They have no address and no paths; the profile
// declares no such exposure, and the entries are the platform's reading of
// spec.bridge, as BridgeWayEntries are for the door.
func (p *ComponentProfile) BridgeOutsideWayEntries() []*ExposureSpec {
	var out []*ExposureSpec
	for _, w := range p.BridgeOutsideWays() {
		out = append(out, &ExposureSpec{Name: w.Name, Surface: SurfaceBridgeWay})
	}
	return out
}

// BridgeWayApproved reports whether the named way of a bridge may be acted
// on: a way that is no OutsideWay asks for nothing here and is; an
// OutsideWay is once the tenant approved it as one, and until that approval
// expires.
func (p *ComponentProfile) BridgeWayApproved(install, way string, approvals []TenantExposure, now time.Time) bool {
	w := p.BridgeWay(way)
	if w == nil {
		return false
	}
	if !w.OutsideWay() {
		return true
	}
	return bridgeWayApproval(install, way, approvals, now) != nil
}

// bridgeWayApproval is the tenant's approval of a bridge's way that is in
// force now, or nil.
func bridgeWayApproval(install, way string, approvals []TenantExposure, now time.Time) *TenantExposure {
	for i := range approvals {
		on := &approvals[i]
		if on.Install != install || on.ExposureName != way || on.Kind != ExposureKindBridgeWay {
			continue
		}
		if on.ExpiresAt != nil && !now.Before(on.ExpiresAt.Time) {
			continue
		}
		return on
	}
	return nil
}

// BridgeWayBothWays reports whether the named way of a bridge goes both ways
// now: the profile's way can (BridgeWay.BothWays), and the tenant's approval
// of it in force says so (TenantExposure.Direction). An approval that says so
// of a way whose profile names no scopes for it stands as an approval of the
// way one way: what was approved is held to what the profile declares.
func (p *ComponentProfile) BridgeWayBothWays(install, way string, approvals []TenantExposure, now time.Time) bool {
	w := p.BridgeWay(way)
	if w == nil || !w.BothWays() {
		return false
	}
	on := bridgeWayApproval(install, way, approvals, now)
	return on != nil && on.Direction == ExposureDirectionTwoWay
}

// AppsWay is the way of a bridge from the tenant's apps that serves the
// contract, or nil.
func (p *ComponentProfile) AppsWay(contract string) *BridgeWay {
	if p == nil || p.Spec.Bridge == nil {
		return nil
	}
	for i := range p.Spec.Bridge.Ways {
		if w := &p.Spec.Bridge.Ways[i]; w.Caller == BridgeCallerApps && w.Contract == contract {
			return w
		}
	}
	return nil
}

// BridgedAppName is the ComponentProfile of the app a bridge connects, or
// "" where it connects none.
func (p *ComponentProfile) BridgedAppName() string {
	if p == nil || p.Spec.Bridge == nil || p.Spec.Bridge.App == nil {
		return ""
	}
	return p.Spec.Bridge.App.Profile
}

// HomeWay reports a way that carries a person's data from an outside service
// to the tenant's home: the bridge's own pods read at the service with the
// person's credential there, and write to the home as that person. A way
// that goes both ways (BothWays) also writes back at the service what the
// person changes in the home.
func (w BridgeWay) HomeWay() bool {
	return w.Caller == BridgeCallerOutside && w.Callee == BridgeCalleeHome && w.HomeContract() != ""
}

// BothWays reports a way to the home that can go both ways: its sign-in
// names the scopes to write at the outside service with (ScopesBothWays).
// Whether it does is the approver's choice at the approval
// (ComponentProfile.BridgeWayBothWays).
func (w BridgeWay) BothWays() bool {
	o := w.OAuth()
	return w.HomeWay() && o != nil && len(o.ScopesBothWays) > 0
}

// ScopesFor are the scopes a person is asked for at the outside service of a
// way to the home: ScopesBothWays when the way goes both ways and names
// them, Scopes otherwise.
func (w BridgeWay) ScopesFor(bothWays bool) []string {
	o := w.OAuth()
	if o == nil {
		return nil
	}
	if bothWays && w.BothWays() {
		return o.ScopesBothWays
	}
	return o.Scopes
}

// HomeContract is the contract of the home a way to the home writes to, by
// its protocol, or "" for a protocol no home speaks.
func (w BridgeWay) HomeContract() string {
	switch w.Protocol {
	case BridgeProtocolWebDAV:
		return "file-store"
	case BridgeProtocolCalDAV:
		return "calendar-store"
	case BridgeProtocolCardDAV:
		return "contacts-store"
	}
	return ""
}

// OAuth is where a person signs in at the outside service the way names,
// whichever kind of way it is: a tool server outside the platform
// (Outside.SignIn) or the service a way to the home reads from (SignIn). Nil
// for a way that names no sign-in.
func (w BridgeWay) OAuth() *OutsideOAuth {
	switch {
	case w.Outside != nil && w.Outside.SignIn != nil:
		return w.Outside.SignIn.OAuth
	case w.SignIn != nil:
		return w.SignIn.OAuth
	}
	return nil
}

// BridgeHomeWays are the ways of a bridge to the tenant's home, in the
// profile's order. Nil for a profile that has none, or that runs no pods to
// carry them: such a bridge is delivered as a chart.
func (p *ComponentProfile) BridgeHomeWays() []BridgeWay {
	if p == nil || p.Spec.Bridge == nil || p.Spec.Package.Chart == nil {
		return nil
	}
	var out []BridgeWay
	for _, w := range p.Spec.Bridge.Ways {
		if w.HomeWay() {
			out = append(out, w)
		}
	}
	return out
}

// BridgeHomeFor is where a bridge is told of the home of one contract
// (spec.bridge.homes), or nil.
func (p *ComponentProfile) BridgeHomeFor(contract string) *BridgeHome {
	if p == nil || p.Spec.Bridge == nil {
		return nil
	}
	for i := range p.Spec.Bridge.Homes {
		if p.Spec.Bridge.Homes[i].Contract == contract {
			return &p.Spec.Bridge.Homes[i]
		}
	}
	return nil
}
