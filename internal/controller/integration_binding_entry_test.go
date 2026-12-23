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
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
)

// A contract answered at the provider's token entry tells a granted consumer
// the entry's public address and the realm client programs sign people in
// through, for exactly as long as the entry is served, and opens nothing
// between the two components' pods.
func TestAContractAtATokenEntryTellsItsPublicAddressWhileTheEntryIsServed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)
	const ns = "tenant-demo"
	path := secrets.ContractPath("demo", "agent-tools")

	ib := &gentianov1alpha1.IntegrationBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: "demo--chat--agent-tools", Namespace: ns,
			Labels: map[string]string{tenantLabel: "demo"},
		},
		Spec: gentianov1alpha1.IntegrationBindingSpec{
			Contract: "agent-tools",
			Provider: gentianov1alpha1.AppEndpoint{App: "tools", Namespace: ns},
			Consumer: gentianov1alpha1.AppEndpoint{App: "chat", Namespace: ns},
			Auth:     &gentianov1alpha1.BindingAuth{VaultPath: path},
			Entry:    &gentianov1alpha1.ContractEntry{Name: "mcp", Path: "/mcp"},
		},
	}
	grant := &gentianov1alpha1.AppGrant{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: ns},
		Spec: gentianov1alpha1.AppGrantSpec{
			App:     "chat",
			Consume: []gentianov1alpha1.ConsumeGrantSpec{{Contract: "agent-tools", Granted: []string{"read"}}},
		},
	}
	edge := gatewayv1.Namespace(servicesNamespace)
	route := &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name: tokenEntryRouteName("tools", "mcp"), Namespace: ns,
			Labels: map[string]string{tokenEntryRouteLabel: "true", componentLabel: "tools", managedByLabel: managedByValue},
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{
				Name: gatewayv1.ObjectName(AuthenticatedGatewayName), Namespace: &edge,
			}}},
			Hostnames: []gatewayv1.Hostname{"mcp.demo.example.org"},
		},
	}
	if !routeOnEdge(route) {
		t.Fatal("the test's route is not on the edge")
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ib, grant).WithStatusSubresource(ib).Build()
	vault := memVault{path: {"password": "shared", "endpoint": "", "client": "", "user": secrets.ContractUser("agent-tools")}}
	r := &IntegrationBindingReconciler{Client: c, Scheme: scheme, Seeder: secrets.NewSeeder(vault, nil)}
	pass := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(ib)}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
	}

	// Not served: nobody is told an address.
	pass()
	if got := vault[path]; got["endpoint"] != "" || got["client"] != "" {
		t.Fatalf("an entry that is not served told %q and %q", got["endpoint"], got["client"])
	}

	// Served: the public address, and the client of the provider's entry.
	if err := c.Create(ctx, route); err != nil {
		t.Fatal(err)
	}
	pass()
	if got := vault[path]; got["endpoint"] != "https://mcp.demo.example.org/mcp" || got["client"] != "token-entry-tools" {
		t.Fatalf("a served entry told %q and %q", got["endpoint"], got["client"])
	}
	if got := vault[path]["password"]; got != "shared" {
		t.Fatalf("the contract's password became %q", got)
	}

	// No way is opened between the pods.
	if p := netpolicy.ContractNetworkPolicies("demo", ib, grant, nil); len(p) != 0 {
		t.Fatalf("a contract at a token entry opened %d policies", len(p))
	}

	// Approval withdrawn: the route goes, and the address with it.
	if err := c.Delete(ctx, route); err != nil {
		t.Fatal(err)
	}
	pass()
	if got := vault[path]; got["endpoint"] != "" || got["client"] != "" {
		t.Fatalf("an entry no longer served still told %q and %q", got["endpoint"], got["client"])
	}
}

// Only a gateway entry that takes a token is a contract's entry.
func TestAContractsEntryIsATokenEntryOfTheProvider(t *testing.T) {
	t.Parallel()
	profile := &gentianov1alpha1.ComponentProfile{}
	profile.Spec.Expose = []gentianov1alpha1.ExposureSpec{
		{Name: "web", Surface: gentianov1alpha1.SurfaceGateway, AuthMode: gentianov1alpha1.AuthModeOIDC},
		{Name: "mcp", Surface: gentianov1alpha1.SurfaceGateway, AuthMode: gentianov1alpha1.AuthModeBearer},
	}
	profile.Spec.Provides = []gentianov1alpha1.ContractRef{
		{Name: "agent-tools", Entry: &gentianov1alpha1.ContractEntry{Name: "mcp", Path: "/mcp"}},
		{Name: "pages", Entry: &gentianov1alpha1.ContractEntry{Name: "web"}},
		{Name: "gone", Entry: &gentianov1alpha1.ContractEntry{Name: "missing"}},
	}
	if e := contractEntryOf(profile, "agent-tools"); e == nil || e.Name != "mcp" || e.Path != "/mcp" {
		t.Fatalf("agent-tools: %+v", e)
	}
	for _, c := range []string{"pages", "gone", "other"} {
		if e := contractEntryOf(profile, c); e != nil {
			t.Fatalf("%s: %+v", c, e)
		}
	}
}
