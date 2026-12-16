/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// agentBridgeTo is an agent bridge named name to the app app, called by the
// tenant's agents at its own endpoint.
func agentBridgeTo(name, app string) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	p.Spec.Classes = []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}
	p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{
		App: &gentianov1alpha1.BridgedApp{Profile: app},
		Ways: []gentianov1alpha1.BridgeWay{{
			Name: "tools", Caller: gentianov1alpha1.BridgeCallerAgents, Callee: gentianov1alpha1.BridgeCalleeApp,
			Protocol: gentianov1alpha1.BridgeProtocolMCP, SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson,
			Endpoint: &gentianov1alpha1.ContractEndpoint{Service: name, Port: 8765, Path: "/mcp"},
		}},
	}
	return p
}

// fileHome is an app with a sign-in client of its own that provides the
// tenant's file home.
func fileHome(name string) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	p.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: "file-store"}}
	p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Identity: &gentianov1alpha1.IdentityRequirement{OIDC: &gentianov1alpha1.OIDCClientSpec{ClientID: "gentian-" + name}},
	}}
	return p
}

// The homes the tenant's agent bridges connect are the bridges' apps that
// provide a home's contract: a bridge to another app, or to none, adds none.
func TestTheHomesOfTheAgentBridgesAreTheirAppsThatAreHomes(t *testing.T) {
	providers := map[string][]string{"file-store": {"nextcloud"}, "calendar-store": {"nextcloud"}}
	toItself := agentBridgeTo("recorder", "")
	got := agentBridgeHomes([]*gentianov1alpha1.ComponentProfile{
		agentBridgeTo("nextcloud-bridge", "nextcloud"),
		agentBridgeTo("files-bridge", "nextcloud"),
		agentBridgeTo("paperless-bridge", "paperless"),
		toItself,
		fileHome("nextcloud"),
		nil,
	}, providers, nil)
	if !reflect.DeepEqual(got, []string{"nextcloud"}) {
		t.Fatalf("agentBridgeHomes = %v, want [nextcloud]", got)
	}
	if got := agentBridgeHomes([]*gentianov1alpha1.ComponentProfile{agentBridgeTo("nextcloud-bridge", "nextcloud")}, nil, nil); got != nil {
		t.Fatalf("without the home installed: %v", got)
	}
}

// A bridge to a home is listed with the home's scope, which its callers ask
// for beside the app's; a bridge to an app that is no home is not.
func TestABridgeToAHomeIsListedWithTheHomesScope(t *testing.T) {
	profiles := map[string]*gentianov1alpha1.ComponentProfile{
		"nextcloud-bridge": agentBridgeTo("nextcloud-bridge", "nextcloud"),
		"paperless-bridge": agentBridgeTo("paperless-bridge", "paperless"),
		"nextcloud":        fileHome("nextcloud"),
		"paperless":        {ObjectMeta: metav1.ObjectMeta{Name: "paperless"}},
	}
	raw, err := agentBridgeList("tenant-acme", []string{"nextcloud-bridge", "paperless-bridge"}, profiles, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	var list map[string]agentBridgeListEntry
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatal(err)
	}
	if got := list["nextcloud-bridge"].Scopes; !reflect.DeepEqual(got, []string{"home-nextcloud"}) {
		t.Errorf("the bridge to the home asks for %v, want [home-nextcloud]\n%s", got, raw)
	}
	if got := list["paperless-bridge"].Scopes; got != nil {
		t.Errorf("the bridge to an app that is no home asks for %v\n%s", got, raw)
	}
}

// A home is named once on a vouching line, however often it is added.
func TestAVouchingLineNamesAHomeOnce(t *testing.T) {
	line := withVouchingHome("chaperone - 0 - exchange", "nextcloud")
	if line != "chaperone - 0 - exchange,home=nextcloud" {
		t.Fatalf("line = %q", line)
	}
	if got := withVouchingHome(line, "nextcloud"); got != line {
		t.Fatalf("added again: %q", got)
	}
	if got := withVouchingHome("scribe keys 0 abc", "nextcloud"); got != "scribe keys 0 abc home=nextcloud" {
		t.Fatalf("line = %q", got)
	}
}

// While the tenant has an agent bridge to its home, the callers of its agent
// bridges that vouch with the platform's trust are given the home's scope,
// and the realm holds it. A caller that vouches narrowly is not, and neither
// is a component that vouches with the platform's trust and calls no bridge.
// Without the bridge, nobody is.
func TestTheVouchersAreGivenTheHomeOfAnAgentBridge(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	vouching := func(name string, tier gentianov1alpha1.TrustTier) *gentianov1alpha1.ComponentProfile {
		p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
		p.Spec.TrustTier = tier
		p.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}}
		p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
			Vouching: &gentianov1alpha1.VouchingRequirement{Exchange: true},
		}}
		return p
	}
	comp := func(name string) *gentianov1alpha1.Component {
		c := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		c.Spec.ProfileRef.Name = name
		c.Spec.Class = gentianov1alpha1.ComponentClassApp
		return c
	}
	scribe := vouching("scribe", gentianov1alpha1.TrustTierPlatform)
	scribe.Spec.Provides = nil
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		tenant.DeepCopy(),
		vouching("chaperone", gentianov1alpha1.TrustTierPlatform), comp("chaperone"),
		vouching("helper", gentianov1alpha1.TrustTierCertified), comp("helper"),
		scribe, comp("scribe"),
		fileHome("nextcloud"), comp("nextcloud"),
		agentBridgeTo("nextcloud-bridge", "nextcloud"), comp("nextcloud-bridge"),
	).Build()
	r := &TileProjectionReconciler{Client: c, Cluster: "c1"}
	if err := r.projectZoneHosts(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"chaperone - 0 - exchange,home=nextcloud", "helper - 0 - exchange,narrow", "scribe - 0 - exchange"}
	if got := vouchingProfilesOf(t, r, tenant.Name); !reflect.DeepEqual(got, want) {
		t.Fatalf("vouching profiles = %q, want %q", got, want)
	}
	if got := homeScopeProfilesOf(t, r, tenant.Name); !reflect.DeepEqual(got, []string{"nextcloud"}) {
		t.Fatalf("home scopes = %v, want [nextcloud]", got)
	}

	// The bridge is removed: nobody has the home, and the realm holds no
	// scope for it.
	if err := c.Delete(context.Background(), comp("nextcloud-bridge")); err != nil {
		t.Fatal(err)
	}
	if err := r.projectZoneHosts(context.Background()); err != nil {
		t.Fatal(err)
	}
	want = []string{"chaperone - 0 - exchange", "helper - 0 - exchange,narrow", "scribe - 0 - exchange"}
	if got := vouchingProfilesOf(t, r, tenant.Name); !reflect.DeepEqual(got, want) {
		t.Fatalf("without the bridge: %q, want %q", got, want)
	}
	if got := homeScopeProfilesOf(t, r, tenant.Name); got != nil {
		t.Fatalf("without the bridge, home scopes = %v", got)
	}
}

// homeScopeProfilesOf are the homes whose scope the tenant's realm is told
// to hold.
func homeScopeProfilesOf(t *testing.T, r *TileProjectionReconciler, tenant string) []string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: zoneHostsConfigMapName(tenant), Namespace: layout.Namespace(layout.Control)}
	if err := r.Get(context.Background(), key, cm); err != nil {
		t.Fatalf("no projection for %s: %v", tenant, err)
	}
	raw := cm.Data[zoneHomeScopesKey]
	if raw == "" {
		return nil
	}
	var doc bridgeScopesDoc
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range doc.Scopes {
		out = append(out, s.Profile)
	}
	return out
}
