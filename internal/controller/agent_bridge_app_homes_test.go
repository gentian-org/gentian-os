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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
)

// editorApp is a certified app that works on a person's files in the
// tenant's home while the person is at its page.
func editorApp(name string) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	p.Spec.TrustTier = gentianov1alpha1.TrustTierCertified
	p.Spec.Integrations = []gentianov1alpha1.IntegrationRef{{Contract: "file-store", AsPerson: true}}
	p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Vouching: &gentianov1alpha1.VouchingRequirement{Exchange: true},
	}}
	return p
}

// editorBridge is an agent bridge to an editor that works in the file home
// by the editor's grant.
func editorBridge(name, app string) *gentianov1alpha1.ComponentProfile {
	p := agentBridgeTo(name, app)
	p.Spec.Bridge.Homes = []gentianov1alpha1.BridgeHome{{Contract: "file-store", EndpointKey: "home.url"}}
	return p
}

// fileGrant is the binding of an app to the tenant's file home.
func fileGrant(ns, app, home string, granted bool) *gentianov1alpha1.IntegrationBinding {
	ib := &gentianov1alpha1.IntegrationBinding{ObjectMeta: metav1.ObjectMeta{Name: app + "-file-store", Namespace: ns}}
	ib.Spec.Contract = "file-store"
	ib.Spec.Consumer.App = app
	ib.Spec.Provider.App = home
	ib.Spec.Endpoint = &gentianov1alpha1.ContractEndpoint{Service: home, Port: 8080, Path: "/remote.php/dav"}
	status := metav1.ConditionFalse
	if granted {
		status = metav1.ConditionTrue
	}
	ib.Status.Conditions = []metav1.Condition{{Type: conditionBindingGranted, Status: status, Reason: "x"}}
	return ib
}

// A bridge works in a home only by all of: its profile naming the home, its
// app asking for it as the person, and the grant standing.
func TestABridgeWorksInAHomeOnlyByItsAppsGrant(t *testing.T) {
	editor, bridge := editorApp("editor"), editorBridge("editor-bridge", "editor")
	granted := []gentianov1alpha1.IntegrationBinding{*fileGrant("tenant-acme", "editor", "nextcloud", true)}

	if got := bridgeHomeScopes(bridge, "editor", editor, granted); !reflect.DeepEqual(got, []string{"home-nextcloud"}) {
		t.Fatalf("scopes = %v, want the home's", got)
	}
	for name, tc := range map[string]struct {
		bridge, app *gentianov1alpha1.ComponentProfile
		bindings    []gentianov1alpha1.IntegrationBinding
	}{
		"the grant was not given":  {bridge, editor, []gentianov1alpha1.IntegrationBinding{*fileGrant("tenant-acme", "editor", "nextcloud", false)}},
		"no binding":               {bridge, editor, nil},
		"another app's grant":      {bridge, editor, []gentianov1alpha1.IntegrationBinding{*fileGrant("tenant-acme", "sheets", "nextcloud", true)}},
		"the bridge names no home": {agentBridgeTo("editor-bridge", "editor"), editor, granted},
		"the app is not installed": {bridge, nil, granted},
		"the app does not ask as the person": {bridge, func() *gentianov1alpha1.ComponentProfile {
			p := editorApp("editor")
			p.Spec.Integrations[0].AsPerson = false
			return p
		}(), granted},
	} {
		if got := bridgeHomeScopes(tc.bridge, "editor", tc.app, tc.bindings); got != nil {
			t.Errorf("%s: scopes = %v, want none", name, got)
		}
	}
}

// The list entry of such a bridge names the home's scope beside nothing
// else, and only while the grant stands.
func TestTheListEntryNamesTheHomeAnAppIsGranted(t *testing.T) {
	profiles := map[string]*gentianov1alpha1.ComponentProfile{
		"editor":        editorApp("editor"),
		"editor-bridge": editorBridge("editor-bridge", "editor"),
		"odoo":          {ObjectMeta: metav1.ObjectMeta{Name: "odoo"}},
		"odoo-bridge":   agentBridgeTo("odoo-bridge", "odoo"),
	}
	scopes := func(bindings []gentianov1alpha1.IntegrationBinding) map[string][]string {
		t.Helper()
		raw, err := agentBridgeList("tenant-acme", []string{"editor-bridge", "odoo-bridge"}, profiles, false, bindings)
		if err != nil {
			t.Fatal(err)
		}
		var list map[string]agentBridgeListEntry
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatal(err)
		}
		out := map[string][]string{}
		for name, e := range list {
			out[name] = e.Scopes
		}
		return out
	}
	got := scopes([]gentianov1alpha1.IntegrationBinding{*fileGrant("tenant-acme", "editor", "nextcloud", true)})
	if !reflect.DeepEqual(got["editor-bridge"], []string{"home-nextcloud"}) || got["odoo-bridge"] != nil {
		t.Fatalf("scopes = %v, want the home's for the editor's bridge alone", got)
	}
	got = scopes([]gentianov1alpha1.IntegrationBinding{*fileGrant("tenant-acme", "editor", "nextcloud", false)})
	if got["editor-bridge"] != nil {
		t.Fatalf("without the grant: %v", got)
	}
}

// While an agent bridge works in a home by its app's grant, the bridges'
// callers are given the home's scope; the grant taken back, or the bridge
// naming no home, they are not. The app keeps its own either way.
func TestTheCallersAreGivenTheHomeABridgesAppIsGranted(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)

	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	chaperone := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "chaperone"}}
	chaperone.Spec.TrustTier = gentianov1alpha1.TrustTierPlatform
	chaperone.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}}
	chaperone.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Vouching: &gentianov1alpha1.VouchingRequirement{Exchange: true},
	}}
	comp := func(name string) *gentianov1alpha1.Component {
		c := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
		c.Spec.ProfileRef.Name = name
		c.Spec.Class = gentianov1alpha1.ComponentClassApp
		return c
	}
	ib := fileGrant(ns, "editor", "nextcloud", true)
	bridge := editorBridge("editor-bridge", "editor")
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&gentianov1alpha1.IntegrationBinding{}).WithObjects(
		tenant.DeepCopy(),
		chaperone, comp("chaperone"),
		editorApp("editor"), comp("editor"),
		fileHome("nextcloud"), comp("nextcloud"),
		bridge, comp("editor-bridge"),
		ib,
	).Build()
	r := &TileProjectionReconciler{Client: c, Cluster: "c1"}
	project := func() []string {
		t.Helper()
		if err := r.projectZoneHosts(context.Background()); err != nil {
			t.Fatal(err)
		}
		return vouchingProfilesOf(t, r, tenant.Name)
	}

	want := []string{"chaperone - 0 - exchange,home=nextcloud", "editor - 0 - exchange,narrow,home=nextcloud"}
	if got := project(); !reflect.DeepEqual(got, want) {
		t.Fatalf("vouching profiles = %q, want %q", got, want)
	}
	if got := homeScopeProfilesOf(t, r, tenant.Name); !reflect.DeepEqual(got, []string{"nextcloud"}) {
		t.Fatalf("home scopes = %v, want [nextcloud]", got)
	}

	// The grant is taken back: neither has the home.
	ib.Status.Conditions[0].Status = metav1.ConditionFalse
	if err := c.Status().Update(context.Background(), ib); err != nil {
		t.Fatal(err)
	}
	want = []string{"chaperone - 0 - exchange", "editor - 0 - exchange,narrow"}
	if got := project(); !reflect.DeepEqual(got, want) {
		t.Fatalf("without the grant: %q, want %q", got, want)
	}

	// Granted again, and the bridge names no home: the app has it, the
	// callers do not.
	ib.Status.Conditions[0].Status = metav1.ConditionTrue
	if err := c.Status().Update(context.Background(), ib); err != nil {
		t.Fatal(err)
	}
	bridge.Spec.Bridge.Homes = nil
	if err := c.Update(context.Background(), bridge); err != nil {
		t.Fatal(err)
	}
	want = []string{"chaperone - 0 - exchange", "editor - 0 - exchange,narrow,home=nextcloud"}
	if got := project(); !reflect.DeepEqual(got, want) {
		t.Fatalf("a bridge that names no home: %q, want %q", got, want)
	}
}

// The bridge's chart is told the home's address while the grant stands, and
// nothing without it.
func TestABridgeIsToldTheAddressOfTheHomeItsAppIsGranted(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	ns := "tenant-acme"
	bridge := editorBridge("editor-bridge", "editor")
	comp := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "editor-bridge", Namespace: ns}}
	ib := fileGrant(ns, "editor", "nextcloud", true)
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&gentianov1alpha1.IntegrationBinding{}).
		WithObjects(editorApp("editor"), ib).Build()

	got, err := bridgeHomeValues(context.Background(), c, comp, bridge)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{"home": map[string]interface{}{"url": "http://nextcloud.tenant-acme.svc.cluster.local:8080/remote.php/dav"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("values = %v, want %v", got, want)
	}

	ib.Status.Conditions[0].Status = metav1.ConditionFalse
	if err := c.Status().Update(context.Background(), ib); err != nil {
		t.Fatal(err)
	}
	if got, err = bridgeHomeValues(context.Background(), c, comp, bridge); err != nil || len(got) != 0 {
		t.Fatalf("without the grant: %v, %v", got, err)
	}
	// A bridge that names no home is told nothing, granted or not.
	if got, err = bridgeHomeValues(context.Background(), c, comp, agentBridgeTo("editor-bridge", "editor")); err != nil || len(got) != 0 {
		t.Fatalf("a bridge that names no home: %v, %v", got, err)
	}
}
