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
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func tokenEntryRoute(namespace, name, component, host, gateway string, entry bool) *gatewayv1.HTTPRoute {
	ns := gatewayv1.Namespace(servicesNamespace)
	labels := map[string]string{managedByLabel: managedByValue, componentLabel: component}
	if entry {
		labels[tokenEntryRouteLabel] = "true"
	}
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: labels},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{{Name: gatewayv1.ObjectName(gateway), Namespace: &ns}}},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(host)},
		},
	}
}

// An app is given the hosts of the token entries served in its own tenant,
// each once, and no other host the edge serves: not another tenant's, not
// one behind sign-in, and not its own.
func TestAnAppIsGivenTheHostsOfItsTenantsTokenEntries(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		tokenEntryRoute("tenant-acme", "door-mcp", "door", "mcp.acme.k.example", AuthenticatedGatewayName, true),
		tokenEntryRoute("tenant-acme", "door-mcp-metadata", "door", "mcp.acme.k.example", AuthenticatedGatewayName, true),
		tokenEntryRoute("tenant-acme", "files-web", "files", "files.acme.k.example", AuthenticatedGatewayName, false),
		tokenEntryRoute("tenant-acme", "chat-api", "chat", "chat-api.acme.k.example", AuthenticatedGatewayName, true),
		tokenEntryRoute("tenant-acme", "odd", "odd", "odd.acme.k.example", "another", true),
		tokenEntryRoute("tenant-other", "door-mcp", "door", "mcp.other.k.example", AuthenticatedGatewayName, true),
	).Build()
	chat := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "tenant-acme"}}
	got, err := tokenEntryHosts(context.Background(), c, chat)
	if err != nil || !slices.Equal(got, []string{"mcp.acme.k.example"}) {
		t.Fatalf("hosts = %v (%v), want the one of the door", got, err)
	}
}

// Only an app that signs people in itself is given them: one behind the
// platform's sign-in, or with no identity, has no way to the edge.
func TestOnlyAnAppThatSignsPeopleInReachesTokenEntries(t *testing.T) {
	with := func(id *gentianov1alpha1.IdentityRequirement) *gentianov1alpha1.ComponentProfile {
		p := &gentianov1alpha1.ComponentProfile{}
		p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{Identity: id}}
		return p
	}
	for name, tc := range map[string]struct {
		profile *gentianov1alpha1.ComponentProfile
		want    bool
	}{
		"OIDC":        {with(&gentianov1alpha1.IdentityRequirement{OIDC: &gentianov1alpha1.OIDCClientSpec{}}), true},
		"SAML":        {with(&gentianov1alpha1.IdentityRequirement{SAML: &gentianov1alpha1.SAMLClientSpec{}}), true},
		"no identity": {with(nil), false},
		"nothing":     {&gentianov1alpha1.ComponentProfile{}, false},
	} {
		if got := reachesTokenEntries(tc.profile); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// The apps are woken when an entry's route comes, goes or moves, and by no
// other route.
func TestTheRouteOfATokenEntryWakesTheAppsBesideIt(t *testing.T) {
	entry := tokenEntryRoute("tenant-acme", "door-mcp", "door", "mcp.acme.k.example", AuthenticatedGatewayName, true)
	moved := entry.DeepCopy()
	moved.Spec.Hostnames = []gatewayv1.Hostname{"tools.acme.k.example"}
	other := tokenEntryRoute("tenant-acme", "files-web", "files", "files.acme.k.example", AuthenticatedGatewayName, false)
	p := tokenEntryHostsChanged()
	if !p.Create(event.CreateEvent{Object: entry}) || !p.Delete(event.DeleteEvent{Object: entry}) ||
		!p.Update(event.UpdateEvent{ObjectOld: entry, ObjectNew: moved}) {
		t.Error("a token entry's route that came, went or moved wakes nobody")
	}
	if p.Create(event.CreateEvent{Object: other}) || p.Delete(event.DeleteEvent{Object: client.Object(other)}) ||
		p.Update(event.UpdateEvent{ObjectOld: entry, ObjectNew: entry.DeepCopy()}) {
		t.Error("a route that changes no token entry's host wakes the apps")
	}
}
