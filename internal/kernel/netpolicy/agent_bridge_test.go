/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy_test

import (
	"strings"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/meta"
)

const instanceLabel = "app.kubernetes.io/instance"

func agentBridgeProfile(connects string, api bool) *gentianov1alpha1.ComponentProfile {
	way := gentianov1alpha1.BridgeWay{Name: "tools", Caller: gentianov1alpha1.BridgeCallerAgents,
		Callee: gentianov1alpha1.BridgeCalleeApp, Protocol: gentianov1alpha1.BridgeProtocolMCP,
		SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson}
	p := &gentianov1alpha1.ComponentProfile{Spec: gentianov1alpha1.ComponentProfileSpec{
		Classes: []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge},
		Launch:  gentianov1alpha1.ComponentLaunchNone,
		Bridge:  &gentianov1alpha1.BridgeSpec{},
	}}
	if connects != "" {
		p.Spec.Bridge.App = &gentianov1alpha1.BridgedApp{Profile: connects}
	} else {
		way.Callee = gentianov1alpha1.BridgeCalleeOutside
	}
	p.Spec.Bridge.Ways = []gentianov1alpha1.BridgeWay{way}
	if api {
		p.Spec.Package.API = &gentianov1alpha1.APIIntegration{BaseURL: "https://tools.example"}
	}
	return p
}

// syncBridgeProfile is a bridge with no way from the agents.
func syncBridgeProfile(connects string) *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{Spec: gentianov1alpha1.ComponentProfileSpec{
		Classes: []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge},
		Launch:  gentianov1alpha1.ComponentLaunchNone,
		Bridge: &gentianov1alpha1.BridgeSpec{App: &gentianov1alpha1.BridgedApp{Profile: connects},
			Ways: []gentianov1alpha1.BridgeWay{{Name: "files", Caller: gentianov1alpha1.BridgeCallerDevice,
				Callee: gentianov1alpha1.BridgeCalleeApp, Protocol: gentianov1alpha1.BridgeProtocolWebDAV,
				SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson, Paths: []string{"/dav"}}}},
	}}
}

func appProfile() *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{Spec: gentianov1alpha1.ComponentProfileSpec{
		Classes: []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassApp},
		Launch:  gentianov1alpha1.ComponentLaunchNone,
	}}
}

// chaperoneProfile is a caller of agent bridges: it provides the contract
// tool calls are asked through and may speak as a person.
func chaperoneProfile() *gentianov1alpha1.ComponentProfile {
	p := vouchingProfile()
	p.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}}
	return p
}

// vouchingProfile is a component that may speak as a person and calls no
// tool: one that opens a person's files, say.
func vouchingProfile() *gentianov1alpha1.ComponentProfile {
	p := appProfile()
	p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Vouching: &gentianov1alpha1.VouchingRequirement{},
	}}
	return p
}

func byName(policies []*networkingv1.NetworkPolicy) map[string]*networkingv1.NetworkPolicy {
	out := map[string]*networkingv1.NetworkPolicy{}
	for _, np := range policies {
		out[np.Name] = np
	}
	return out
}

func tenantWith(profiles map[string]*gentianov1alpha1.ComponentProfile, operatorInstalled ...string) netpolicy.BuildInput {
	in := netpolicy.BuildInput{
		TenantName:   "demo",
		Namespace:    "tenant-demo",
		Config:       netpolicy.DefaultConfig(),
		Profiles:     profiles,
		PodSelectors: map[string]map[string]string{},
	}
	for name := range profiles {
		in.Apps = append(in.Apps, gentianov1alpha1.TenantApp{Profile: name})
	}
	for _, name := range operatorInstalled {
		in.PodSelectors[name] = map[string]string{instanceLabel: "tenant-demo-" + name}
	}
	return in
}

// An agent bridge is reached by the component that calls tools for a person and by
// nothing else: out of the baseline, which admits the edge, the identity
// provider and the operator to every pod, and into a floor of its own.
func TestAgentBridgeIsReachedOnlyByTheComponentThatSpeaksAsAPerson(t *testing.T) {
	t.Parallel()
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"openproject":         appProfile(),
		"openproject-adapter": agentBridgeProfile("openproject", false),
		"chaperone":           chaperoneProfile(),
	}, "openproject-adapter")
	got := byName(netpolicy.BuildDesired(in))

	baseline := got["tenant-isolation"]
	want := []metav1.LabelSelectorRequirement{{
		Key: instanceLabel, Operator: metav1.LabelSelectorOpNotIn, Values: []string{"tenant-demo-openproject-adapter"},
	}}
	if len(baseline.Spec.PodSelector.MatchExpressions) != 1 ||
		baseline.Spec.PodSelector.MatchExpressions[0].Key != want[0].Key ||
		baseline.Spec.PodSelector.MatchExpressions[0].Operator != want[0].Operator ||
		baseline.Spec.PodSelector.MatchExpressions[0].Values[0] != want[0].Values[0] {
		t.Fatalf("the baseline must leave the bridge's pods out, got %+v", baseline.Spec.PodSelector)
	}

	floor := got["agent-bridge-openproject-adapter"]
	if floor == nil {
		t.Fatal("the bridge has no policy of its own")
	}
	if floor.Labels[meta.NetPolicyTypeLabel] != meta.NetPolicyAgentBridge {
		t.Fatalf("labeled %q", floor.Labels[meta.NetPolicyTypeLabel])
	}
	if floor.Spec.PodSelector.MatchLabels[instanceLabel] != "tenant-demo-openproject-adapter" {
		t.Fatalf("selects %+v", floor.Spec.PodSelector)
	}
	if len(floor.Spec.Ingress) != 1 || len(floor.Spec.Ingress[0].From) != 1 ||
		floor.Spec.Ingress[0].From[0].PodSelector.MatchLabels[meta.AppLabel] != "chaperone" ||
		floor.Spec.Ingress[0].From[0].NamespaceSelector != nil {
		t.Fatalf("only the chaperone's pods may reach the bridge, got %+v", floor.Spec.Ingress)
	}
	// Its way out: the cluster's DNS, and the app it connects.
	reachesApp := false
	for _, rule := range floor.Spec.Egress {
		for _, peer := range rule.To {
			if peer.PodSelector != nil && peer.PodSelector.MatchLabels[meta.AppLabel] == "openproject" {
				reachesApp = true
			}
		}
	}
	if !reachesApp {
		t.Fatalf("the bridge must reach the app it connects, got %+v", floor.Spec.Egress)
	}

	target := got["agent-bridge-target-openproject-adapter"]
	if target == nil || target.Spec.PodSelector.MatchLabels[meta.AppLabel] != "openproject" ||
		target.Spec.Ingress[0].From[0].PodSelector.MatchLabels[instanceLabel] != "tenant-demo-openproject-adapter" {
		t.Fatalf("the app must admit its bridge, got %+v", target)
	}

	callers := got["agent-bridge-callers-chaperone"]
	if callers == nil || callers.Spec.PodSelector.MatchLabels[meta.AppLabel] != "chaperone" ||
		callers.Spec.Egress[0].To[0].PodSelector.MatchLabels[instanceLabel] != "tenant-demo-openproject-adapter" {
		t.Fatalf("the chaperone must reach the bridge, got %+v", callers)
	}

	names := netpolicy.ManagedPolicyNames(in)
	for _, name := range []string{"agent-bridge-openproject-adapter", "agent-bridge-target-openproject-adapter", "agent-bridge-callers-chaperone"} {
		if _, ok := names[name]; !ok {
			t.Errorf("%s is built and not kept: it would be deleted on the next pass", name)
		}
	}
}

// With no caller installed, nothing reaches an agent bridge.
func TestAgentBridgeWithNobodyToCallItAdmitsNobody(t *testing.T) {
	t.Parallel()
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"openproject-adapter": agentBridgeProfile("openproject", false),
	})
	got := byName(netpolicy.BuildDesired(in))
	floor := got["agent-bridge-openproject-adapter"]
	if floor == nil || len(floor.Spec.Ingress) != 0 {
		t.Fatalf("an agent bridge with no caller must admit nothing, got %+v", floor)
	}
	// The app it connects is not installed: no way is opened to it.
	if _, ok := got["agent-bridge-target-openproject-adapter"]; ok {
		t.Fatal("a way into an app that is not installed")
	}
	if len(floor.Spec.Egress) != len(got["tenant-isolation"].Spec.Egress) {
		t.Fatalf("an agent bridge whose app is absent reaches only what every pod does, got %+v", floor.Spec.Egress)
	}
}

// Speaking as a person does not make a caller: a component that vouches for
// people to open their files, and one that provides the contract and cannot
// speak as anybody, are nobody to an agent bridge.
func TestOnlyAComponentThatCallsToolsForAPersonIsACaller(t *testing.T) {
	t.Parallel()
	named := appProfile()
	named.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}}
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"openproject":         appProfile(),
		"openproject-adapter": agentBridgeProfile("openproject", false),
		"editor":              vouchingProfile(),
		"named":               named,
	})
	got := byName(netpolicy.BuildDesired(in))
	floor := got["agent-bridge-openproject-adapter"]
	if floor == nil || len(floor.Spec.Ingress) != 0 {
		t.Fatalf("the bridge must admit neither, got %+v", floor)
	}
	for _, name := range []string{"agent-bridge-callers-editor", "agent-bridge-callers-named"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s: a component that is no caller was given the way to the bridge", name)
		}
	}
	if bridges, callers := netpolicy.AgentBridgeRoles(in); len(bridges) != 1 || len(callers) != 0 {
		t.Errorf("roles = %v, %v, want the one bridge and no caller", bridges, callers)
	}
}

// A tenant with no agent bridge keeps its baseline exactly as it was; a sync
// bridge, which has no way from the agents, changes nothing of it.
func TestNoAgentBridgeLeavesTheBaselineAlone(t *testing.T) {
	t.Parallel()
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"openproject": appProfile(),
		"chaperone":   chaperoneProfile(),
		"sync":        syncBridgeProfile("openproject"),
	})
	got := byName(netpolicy.BuildDesired(in))
	if exprs := got["tenant-isolation"].Spec.PodSelector.MatchExpressions; len(exprs) != 0 {
		t.Fatalf("no agent bridge, and the baseline leaves pods out: %+v", exprs)
	}
	for name := range got {
		if strings.HasPrefix(name, "agent-bridge-") {
			t.Errorf("%s built for a tenant with no agent bridge", name)
		}
	}
}

// An agent bridge that is an API runs nothing in the tenant. It is reached where it
// is, and the way out is the chaperone's: whatever egress a person granted the
// bridge, and nothing nobody granted.
func TestAnAPIAgentBridgeIsReachedThroughTheChaperonesGrantedEgress(t *testing.T) {
	t.Parallel()
	tools := agentBridgeProfile("", true)
	tools.Spec.Requires = &gentianov1alpha1.RequirementSpec{Privileges: &gentianov1alpha1.PrivilegeRequest{
		Egress: []gentianov1alpha1.EgressRequest{{
			Name:   "tool-server",
			Rule:   &networkingv1.NetworkPolicyEgressRule{To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "203.0.113.10/32"}}}},
			Reason: "the tool server this bridge offers",
		}},
	}}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{
		"web-tools": tools,
		"chaperone": chaperoneProfile(),
	}

	in := tenantWith(profiles)
	got := byName(netpolicy.BuildDesired(in))
	if _, ok := got["agent-bridge-web-tools"]; ok {
		t.Fatal("an API agent bridge runs no pods, and gets no floor")
	}
	if exprs := got["tenant-isolation"].Spec.PodSelector.MatchExpressions; len(exprs) != 0 {
		t.Fatalf("an API agent bridge has no pods to leave out: %+v", exprs)
	}
	if _, ok := got["agent-bridge-callers-chaperone"]; ok {
		t.Fatal("egress nobody granted reached the chaperone")
	}

	in.BridgeGrants = []gentianov1alpha1.TenantPrivilegeGrant{{
		Install: "web-tools", Privilege: "egress/tool-server", Approver: "perimeter-approver",
		ApprovedAt: metav1.Now(), Reason: "the team uses this search service",
	}}
	got = byName(netpolicy.BuildDesired(in))
	callers := got["agent-bridge-callers-chaperone"]
	if callers == nil || len(callers.Spec.Egress) != 1 || callers.Spec.Egress[0].To[0].IPBlock.CIDR != "203.0.113.10/32" {
		t.Fatalf("the chaperone must reach the granted tool server, got %+v", callers)
	}
	if _, ok := netpolicy.ManagedPolicyNames(in)["agent-bridge-callers-chaperone"]; !ok {
		t.Error("agent-bridge-callers-chaperone is built and not kept: it would be deleted on the next pass")
	}
	// The grants reach the callers and nothing else: an installed app's own
	// granted egress is its component policy's, not a second policy here.
	for name := range got {
		if strings.HasPrefix(name, "app-egress-") {
			t.Errorf("%s was built from the bridges' grants", name)
		}
	}
}

// A component the platform places that calls tools for a person is a caller
// like an installed one: admitted by the bridge and given the way to it,
// selected by the labels its release carries. A placed component that does
// not is nobody to an agent bridge.
func TestAPlacedComponentThatSpeaksAsAPersonIsACallerToo(t *testing.T) {
	t.Parallel()
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"openproject":         appProfile(),
		"openproject-adapter": agentBridgeProfile("openproject", false),
	})
	in.Profiles["usher"] = chaperoneProfile()
	in.Profiles["desktop"] = appProfile()
	in.Placed = []string{"usher", "desktop"}
	in.PodSelectors["usher"] = map[string]string{instanceLabel: "tenant-demo-usher"}
	in.PodSelectors["desktop"] = map[string]string{instanceLabel: "tenant-demo-desktop"}
	got := byName(netpolicy.BuildDesired(in))

	floor := got["agent-bridge-openproject-adapter"]
	if floor == nil || len(floor.Spec.Ingress) != 1 || len(floor.Spec.Ingress[0].From) != 1 ||
		floor.Spec.Ingress[0].From[0].PodSelector.MatchLabels[instanceLabel] != "tenant-demo-usher" {
		t.Fatalf("the bridge must admit the placed caller and nobody else, got %+v", floor)
	}
	callers := got["agent-bridge-callers-usher"]
	if callers == nil || callers.Spec.PodSelector.MatchLabels[instanceLabel] != "tenant-demo-usher" ||
		callers.Spec.Egress[0].To[0].PodSelector.MatchLabels[meta.AppLabel] != "openproject-adapter" {
		t.Fatalf("the placed caller must reach the bridge, got %+v", callers)
	}
	if _, ok := got["agent-bridge-callers-desktop"]; ok {
		t.Fatal("a placed component that calls no tool was given the way to the bridge")
	}
	if _, ok := netpolicy.ManagedPolicyNames(in)["agent-bridge-callers-usher"]; !ok {
		t.Error("agent-bridge-callers-usher is built and not kept: it would be deleted on the next pass")
	}
	// Nothing else is derived from a placed component here.
	for name := range got {
		if strings.Contains(name, "desktop") {
			t.Errorf("%s was built for a placed component", name)
		}
	}
}

// The tenant's home sync reaches the apps that declare homeSync and the
// providers of the homes, and they admit it; a tenant without one opens
// nothing for it.
func TestTheHomeSyncReachesTheAppsItKeepsEqual(t *testing.T) {
	t.Parallel()
	odoo := appProfile()
	odoo.Spec.HomeSync = &gentianov1alpha1.HomeSyncSpec{}
	home := appProfile()
	home.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: "calendar-store"}}
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"odoo": odoo, "nextcloud": home, "wiki": appProfile(),
	})
	in.Profiles[gentianov1alpha1.HomeSyncProfile] = chaperoneProfile()
	in.Placed = []string{gentianov1alpha1.HomeSyncProfile}
	got := byName(netpolicy.BuildDesired(in))
	out := got["homesync"]
	if out == nil || len(out.Spec.Egress) != 1 || len(out.Spec.Egress[0].To) != 2 {
		t.Fatalf("the home sync's way out: %+v", out)
	}
	for _, target := range []string{"nextcloud", "odoo"} {
		if got["homesync-target-"+target] == nil {
			t.Errorf("%s does not admit the home sync", target)
		}
	}
	if got["homesync-target-wiki"] != nil {
		t.Error("an app the home sync does not call admits it")
	}
	if _, ok := netpolicy.ManagedPolicyNames(in)["homesync"]; !ok {
		t.Error("the home sync's policy is built and not kept")
	}
	in.Placed = nil
	for name := range byName(netpolicy.BuildDesired(in)) {
		if strings.HasPrefix(name, "homesync") {
			t.Errorf("%s built for a tenant without a home sync", name)
		}
	}
}

// The porter reaches the file homes that say where a person's files are,
// and those admit it; a tenant with no porter placed, or no such home, has
// none of these policies.
func TestThePorterReachesTheFileHomes(t *testing.T) {
	home := &gentianov1alpha1.ComponentProfile{}
	home.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: "file-store", Files: &gentianov1alpha1.FileHomeFacts{Root: "/"}}}
	plain := &gentianov1alpha1.ComponentProfile{}
	plain.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: "file-store"}}
	in := netpolicy.BuildInput{
		TenantName: "acme", Namespace: "tenant-acme",
		Apps:     []gentianov1alpha1.TenantApp{{Profile: "nextcloud"}, {Profile: "plain"}},
		Placed:   []string{gentianov1alpha1.PorterProfile},
		Profiles: map[string]*gentianov1alpha1.ComponentProfile{"nextcloud": home, "plain": plain},
	}
	got := netpolicy.PorterNetworkPolicies(in)
	if len(got) != 2 || got[0].Name != "porter-target-nextcloud" || got[1].Name != "porter" {
		t.Fatalf("policies: %v", len(got))
	}
	if from := got[0].Spec.Ingress[0].From[0].PodSelector.MatchLabels[meta.AppLabel]; from != gentianov1alpha1.PorterProfile {
		t.Fatalf("the home admits %q", from)
	}
	if to := got[1].Spec.Egress[0].To; len(to) != 1 || to[0].PodSelector.MatchLabels[meta.AppLabel] != "nextcloud" {
		t.Fatalf("the porter reaches %v", to)
	}
	in.Placed = nil
	if len(netpolicy.PorterNetworkPolicies(in)) != 0 {
		t.Fatal("a tenant with no porter has its policies")
	}
}

// A bridge that names a home it works in reaches that home while the app it
// connects is granted it as the person, on the port the home answers on, and
// the home admits it. Without the grant, for an app that does not ask as the
// person, and for a bridge that names no home, no way is opened.
func TestABridgeReachesTheHomeItsAppIsGranted(t *testing.T) {
	t.Parallel()
	editor := appProfile()
	editor.Spec.Integrations = []gentianov1alpha1.IntegrationRef{{Contract: "file-store", AsPerson: true}}
	bridge := agentBridgeProfile("editor", false)
	bridge.Spec.Bridge.Homes = []gentianov1alpha1.BridgeHome{{Contract: "file-store", EndpointKey: "home.url"}}
	in := tenantWith(map[string]*gentianov1alpha1.ComponentProfile{
		"editor":        editor,
		"editor-bridge": bridge,
		"nextcloud":     appProfile(),
		"chaperone":     chaperoneProfile(),
	})
	binding := &gentianov1alpha1.IntegrationBinding{}
	binding.Name, binding.Namespace = "demo--editor--file-store", "tenant-demo"
	binding.Spec = gentianov1alpha1.IntegrationBindingSpec{
		Contract: "file-store",
		Consumer: gentianov1alpha1.AppEndpoint{App: "editor"},
		Provider: gentianov1alpha1.AppEndpoint{App: "nextcloud"},
		Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "nextcloud", Port: 8080},
	}
	in.Bindings = []*gentianov1alpha1.IntegrationBinding{binding}
	const home = "agent-bridge-home-file-store-editor-bridge"

	// Not granted: the bridge reaches its app and nothing of the home.
	got := byName(netpolicy.BuildDesired(in))
	if _, ok := got[home]; ok {
		t.Fatal("a way into a home nobody granted")
	}
	ungranted := len(got["agent-bridge-editor-bridge"].Spec.Egress)

	grant := &gentianov1alpha1.AppGrant{}
	grant.Spec.App = "editor"
	grant.Spec.Consume = []gentianov1alpha1.ConsumeGrantSpec{{Contract: "file-store", Granted: []string{"webdav:read", "webdav:write"}}}
	in.Grants = map[string]*gentianov1alpha1.AppGrant{"editor": grant}
	got = byName(netpolicy.BuildDesired(in))

	admits := got[home]
	if admits == nil || admits.Spec.PodSelector.MatchLabels[meta.AppLabel] != "nextcloud" ||
		len(admits.Spec.Ingress) != 1 || len(admits.Spec.Ingress[0].From) != 1 ||
		admits.Spec.Ingress[0].From[0].PodSelector.MatchLabels[meta.AppLabel] != "editor-bridge" ||
		len(admits.Spec.Ingress[0].Ports) != 1 || admits.Spec.Ingress[0].Ports[0].Port.IntValue() != 8080 {
		t.Fatalf("the home must admit the bridge on the contract's port, got %+v", admits)
	}
	floor := got["agent-bridge-editor-bridge"]
	if len(floor.Spec.Egress) != ungranted+1 {
		t.Fatalf("the bridge must reach the home and nothing more, got %+v", floor.Spec.Egress)
	}
	way := floor.Spec.Egress[len(floor.Spec.Egress)-1]
	if way.To[0].PodSelector.MatchLabels[meta.AppLabel] != "nextcloud" || way.Ports[0].Port.IntValue() != 8080 {
		t.Fatalf("the bridge's way to the home, got %+v", way)
	}
	if _, ok := netpolicy.ManagedPolicyNames(in)[home]; !ok {
		t.Errorf("%s is built and not kept: it would be deleted on the next pass", home)
	}

	// The app does not ask as the person: its grant is not the bridge's.
	editor.Spec.Integrations[0].AsPerson = false
	if _, ok := byName(netpolicy.BuildDesired(in))[home]; ok {
		t.Fatal("a way into a home by a grant that is not made as the person")
	}
	editor.Spec.Integrations[0].AsPerson = true

	// The bridge names no home: whatever its app is granted, it reaches none.
	bridge.Spec.Bridge.Homes = nil
	if _, ok := byName(netpolicy.BuildDesired(in))[home]; ok {
		t.Fatal("a way into a home for a bridge that names none")
	}
}
