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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/apprender"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
)

func liaisonProfileForTest() *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: liaisonProfile}}
}

// signInBridgeProfile is a bridge from a catalog whose outside way names an
// authorization server and which asks to reach the tool server by host.
func signInBridgeProfile(name, issuer string) *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			profilebundle.OriginAnnotation: "cluster/shared",
			profilebundle.Annotation:       "bundle",
		}},
		Spec: gentianov1alpha1.ComponentProfileSpec{
			Bridge: &gentianov1alpha1.BridgeSpec{Ways: []gentianov1alpha1.BridgeWay{{
				Name: "tools",
				Outside: &gentianov1alpha1.OutsideToolServer{
					SignIn: &gentianov1alpha1.OutsideSignIn{OAuth: &gentianov1alpha1.OutsideOAuth{Issuer: issuer}},
				},
			}}},
			Requires: &gentianov1alpha1.RequirementSpec{Privileges: &gentianov1alpha1.PrivilegeRequest{
				Egress: []gentianov1alpha1.EgressRequest{{Name: "tools", Reason: "the tool server", Hosts: []string{"mcp.example.org"}}},
			}},
		},
	}
}

func signInComponent(ns, name, profile string, granted ...string) *gentianov1alpha1.Component {
	c := &gentianov1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       gentianov1alpha1.ComponentSpec{ProfileRef: gentianov1alpha1.ProfileRef{Name: profile}},
	}
	for _, g := range granted {
		c.Spec.Privileges = append(c.Spec.Privileges, gentianov1alpha1.PrivilegeGrant{
			Privilege: g, Approver: "ann", ApprovedAt: metav1.Now(),
		})
	}
	return c
}

func signInClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gentianov1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// The liaison reaches where the people of a tenant's bridge sign in once the
// bridge's own egress is granted: no person names the host for the liaison.
func TestTheLiaisonReachesTheSignInHostsOfItsTenantsGrantedBridges(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	liaison := signInComponent("tenant-acme", "liaison", liaisonProfile)
	c := signInClient(t,
		liaisonProfileForTest(),
		signInBridgeProfile("plaud", "https://mcp.plaud.ai"),
		signInBridgeProfile("waiting", "https://auth.waiting.example"),
		signInBridgeProfile("elsewhere", "https://auth.elsewhere.example"),
		liaison,
		signInComponent("tenant-acme", "plaud", "plaud", "egress/tools"),
		signInComponent("tenant-acme", "waiting", "waiting"),
		signInComponent("tenant-other", "elsewhere", "elsewhere", "egress/tools"),
	)
	got, err := bridgeHosts(context.Background(), c, liaisonProfileForTest(), liaison, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"mcp.plaud.ai"}) {
		t.Fatalf("the liaison reaches %v, want only the granted bridge's sign-in host mcp.plaud.ai", got)
	}

	// Any other component, and a liaison a catalog brought, reach none.
	other := signInBridgeProfile("plaud", "https://mcp.plaud.ai")
	if got, _ := bridgeHosts(context.Background(), c, other, signInComponent("tenant-acme", "plaud", "plaud"), tenant); got != nil {
		t.Fatalf("a bridge reaches %v through the liaison's rule", got)
	}
	brought := liaisonProfileForTest()
	brought.Annotations = map[string]string{profilebundle.OriginAnnotation: "cluster/shared", profilebundle.Annotation: "bundle"}
	if got, _ := bridgeHosts(context.Background(), c, brought, liaison, tenant); got != nil {
		t.Fatalf("a liaison a catalog brought reaches %v", got)
	}
}

// A bridge that changes wakes the liaison of its tenant; a component that
// names no sign-in does not.
func TestABridgeWakesTheLiaisonOfItsTenant(t *testing.T) {
	plain := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}
	c := signInClient(t,
		liaisonProfileForTest(), plain,
		signInBridgeProfile("plaud", "https://mcp.plaud.ai"),
		signInComponent("tenant-acme", "liaison", liaisonProfile),
		signInComponent("tenant-other", "liaison", liaisonProfile),
	)
	ctx := context.Background()
	got := liaisonsWokenBy(ctx, c, signInComponent("tenant-acme", "plaud", "plaud"))
	want := []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: "tenant-acme", Name: "liaison"}}}
	if !slices.Equal(got, want) {
		t.Fatalf("a bridge woke %v, want %v", got, want)
	}
	if got := liaisonsWokenBy(ctx, c, signInComponent("tenant-acme", "notes", "notes")); len(got) != 0 {
		t.Fatalf("a component without a sign-in woke %v", got)
	}
}

// outsideAgentBridge is an agent bridge to a tool server outside that runs
// nothing of its own, asking to reach host.
func outsideAgentBridge(name, host string, runsPods bool) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
			profilebundle.OriginAnnotation: "cluster/shared",
			profilebundle.Annotation:       "bundle",
		}},
		Spec: gentianov1alpha1.ComponentProfileSpec{
			Classes: []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge},
			Bridge: &gentianov1alpha1.BridgeSpec{Ways: []gentianov1alpha1.BridgeWay{{
				Name: "tools", Caller: gentianov1alpha1.BridgeCallerAgents,
			}}},
			Requires: &gentianov1alpha1.RequirementSpec{Privileges: &gentianov1alpha1.PrivilegeRequest{
				Egress: []gentianov1alpha1.EgressRequest{{Name: "tools", Reason: "the tool server", Hosts: []string{host}}},
			}},
		},
	}
	if !runsPods {
		p.Spec.Package.API = &gentianov1alpha1.APIIntegration{}
	}
	return p
}

// vouchingCaller is a caller of the tenant's agent bridges: it provides the
// contract tool calls are asked through and may speak as a person.
func vouchingCaller(name string) *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: gentianov1alpha1.ComponentProfileSpec{
			Provides: []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}},
			Requires: &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
				Vouching: &gentianov1alpha1.VouchingRequirement{},
			}},
		},
	}
}

// The caller of the tenant's agent bridges reaches the hosts granted to the
// bridges that run nothing of their own, and no others: not an ungranted
// bridge's, not one whose pods make their own calls, not another tenant's.
func TestTheCallerReachesTheHostsOfTheOutsideBridgesItCalls(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	chaperone := signInComponent("tenant-acme", "chaperone", "chaperone")
	c := signInClient(t,
		vouchingCaller("chaperone"),
		outsideAgentBridge("plaud", "mcp.plaud.ai", false),
		outsideAgentBridge("waiting", "mcp.waiting.example", false),
		outsideAgentBridge("runs-pods", "api.runs-pods.example", true),
		outsideAgentBridge("elsewhere", "mcp.elsewhere.example", false),
		chaperone,
		signInComponent("tenant-acme", "plaud", "plaud", "egress/tools"),
		signInComponent("tenant-acme", "waiting", "waiting"),
		signInComponent("tenant-acme", "runs-pods", "runs-pods", "egress/tools"),
		signInComponent("tenant-other", "elsewhere", "elsewhere", "egress/tools"),
	)
	got, err := bridgeHosts(context.Background(), c, vouchingCaller("chaperone"), chaperone, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"mcp.plaud.ai"}) {
		t.Fatalf("the caller reaches %v, want only the granted outside bridge's host mcp.plaud.ai", got)
	}

	// A change to an outside bridge wakes the tenant's callers.
	woken := liaisonsWokenBy(context.Background(), c, signInComponent("tenant-acme", "plaud", "plaud"))
	want := []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: "tenant-acme", Name: "chaperone"}}}
	if !slices.Equal(woken, want) {
		t.Fatalf("an outside bridge woke %v, want %v", woken, want)
	}
	// A bridge that runs its own pods wakes nobody: its calls are its own.
	if woken := liaisonsWokenBy(context.Background(), c, signInComponent("tenant-acme", "runs-pods", "runs-pods")); len(woken) != 0 {
		t.Fatalf("a bridge with pods woke %v", woken)
	}
}

// clientBridgeProfile is signInBridgeProfile whose sign-in names a client
// registered by hand, and which asks its tenant's administrator for it.
func clientBridgeProfile(name, issuer string) *gentianov1alpha1.ComponentProfile {
	p := signInBridgeProfile(name, issuer)
	p.Spec.Bridge.Ways[0].Outside.SignIn.OAuth.Client = "app"
	p.Spec.Secrets = &gentianov1alpha1.ComponentSecrets{Supplied: []gentianov1alpha1.SuppliedSecret{{
		Name: "app", DisplayName: "Registered app",
		Fields: []gentianov1alpha1.SuppliedField{
			{Key: "client_id", ValuePath: "id", Public: true},
			{Key: "client_secret", ValuePath: "secret"},
		},
	}}}
	return p
}

// The liaison is handed the client a bridge's administrator set once the
// bridge's own requests are answered, and no other: not that of a bridge
// that waits, of another tenant's, or a second one for the same server.
func TestTheLiaisonIsHandedTheClientsOfItsTenantsGrantedBridges(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	liaison := signInComponent("tenant-acme", "liaison", liaisonProfile)
	c := signInClient(t,
		liaisonProfileForTest(),
		clientBridgeProfile("tracker", "https://auth.tracker.example/login"),
		clientBridgeProfile("zebra", "https://auth.tracker.example/login/"),
		clientBridgeProfile("waiting", "https://auth.waiting.example"),
		clientBridgeProfile("elsewhere", "https://auth.elsewhere.example"),
		signInBridgeProfile("plaud", "https://mcp.plaud.ai"),
		liaison,
		signInComponent("tenant-acme", "zebra", "zebra", "egress/tools"),
		signInComponent("tenant-acme", "tracker", "tracker", "egress/tools"),
		signInComponent("tenant-acme", "waiting", "waiting"),
		signInComponent("tenant-acme", "plaud", "plaud", "egress/tools"),
		signInComponent("tenant-other", "elsewhere", "elsewhere", "egress/tools"),
	)
	got, err := signInClients(context.Background(), c, liaisonProfileForTest(), liaison, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("the liaison is handed %v, want the one client of the granted bridge first by name", got)
	}
	want := got[0]
	if want.Name != "tracker-tools" || want.Bridge != "tracker" || want.Credential != "app" ||
		want.IDKey != "client_id" || want.SecretKey != "client_secret" || want.Issuer != "https://auth.tracker.example/login" {
		t.Fatalf("the client handed: %+v", want)
	}

	// Any other component, and a liaison a catalog brought, are handed none.
	other := clientBridgeProfile("tracker", "https://auth.tracker.example/login")
	if got, _ := signInClients(context.Background(), c, other, signInComponent("tenant-acme", "tracker", "tracker"), tenant); got != nil {
		t.Fatalf("a bridge is handed %v", got)
	}
	brought := liaisonProfileForTest()
	brought.Annotations = map[string]string{profilebundle.OriginAnnotation: "cluster/shared", profilebundle.Annotation: "bundle"}
	if got, _ := signInClients(context.Background(), c, brought, liaison, tenant); got != nil {
		t.Fatalf("a liaison a catalog brought is handed %v", got)
	}
}

// A public client people sign in as by device code is handed to the liaison
// as the bridge names it, under the same rule: once the bridge's own
// requests are answered, and one client per authorization server.
func TestTheLiaisonIsHandedThePublicClientsOfItsTenantsGrantedBridges(t *testing.T) {
	device := func(name, issuer string) *gentianov1alpha1.ComponentProfile {
		p := signInBridgeProfile(name, issuer)
		p.Spec.Bridge.Ways[0].Outside.SignIn.OAuth.DeviceClient = "public-" + name
		return p
	}
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	liaison := signInComponent("tenant-acme", "liaison", liaisonProfile)
	c := signInClient(t,
		liaisonProfileForTest(),
		device("forge", "https://forge.example/login/oauth"),
		clientBridgeProfile("zebra", "https://forge.example/login/oauth"),
		device("waiting", "https://auth.waiting.example"),
		liaison,
		signInComponent("tenant-acme", "forge", "forge", "egress/tools"),
		signInComponent("tenant-acme", "zebra", "zebra", "egress/tools"),
		signInComponent("tenant-acme", "waiting", "waiting"),
	)
	got, err := signInClients(context.Background(), c, liaisonProfileForTest(), liaison, tenant)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "forge-tools" || got[0].DeviceID != "public-forge" ||
		got[0].Issuer != "https://forge.example/login/oauth" || got[0].Credential != "" {
		t.Fatalf("the liaison is handed %+v, want the public client of the granted bridge first by name", got)
	}
	values := apprender.DeviceClientValues(got)
	clients, _ := values["clients"].(map[string]interface{})
	entry, _ := clients["forge-tools"].(map[string]interface{})
	if len(clients) != 1 || entry["issuer"] != "https://forge.example/login/oauth" || entry["id"] != "public-forge" || entry["device"] != true {
		t.Fatalf("the chart is told %v", values)
	}
	// A client registered by hand is no plain value.
	if values := apprender.DeviceClientValues([]apprender.SignInClient{{Name: "tracker-tools", Issuer: "https://a.example", Credential: "app"}}); values != nil {
		t.Fatalf("a client with a secret is told as a plain value: %v", values)
	}
}

// A sign-in that names a client the profile does not ask for, or one
// without both fields, is said on the bridge and hands the liaison nothing.
func TestAClientTheProfileDoesNotAskForIsSaid(t *testing.T) {
	if problem := signInClientProblem(clientBridgeProfile("tracker", "https://auth.tracker.example")); problem != "" {
		t.Fatalf("a client the profile asks for: %s", problem)
	}
	if problem := signInClientProblem(signInBridgeProfile("plaud", "https://mcp.plaud.ai")); problem != "" {
		t.Fatalf("a sign-in that names no client: %s", problem)
	}
	missing := clientBridgeProfile("tracker", "https://auth.tracker.example")
	missing.Spec.Secrets = nil
	halved := clientBridgeProfile("tracker", "https://auth.tracker.example")
	halved.Spec.Secrets.Supplied[0].Fields = halved.Spec.Secrets.Supplied[0].Fields[:1]
	for name, p := range map[string]*gentianov1alpha1.ComponentProfile{"not asked for": missing, "without a secret": halved} {
		if signInClientProblem(p) == "" {
			t.Errorf("%s: nothing said", name)
		}
		tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
		liaison := signInComponent("tenant-acme", "liaison", liaisonProfile)
		c := signInClient(t, liaisonProfileForTest(), p, liaison, signInComponent("tenant-acme", "tracker", "tracker", "egress/tools"))
		if got, _ := signInClients(context.Background(), c, liaisonProfileForTest(), liaison, tenant); len(got) != 0 {
			t.Errorf("%s: the liaison is handed %v", name, got)
		}
	}
}

// A bridge to a service outside installs nothing and is still asked for the
// client its sign-in names: the requirement is kept for it, and goes with
// what the profile asks.
func TestABridgeOutsideIsAskedForItsClient(t *testing.T) {
	ctx := context.Background()
	scheme := perimeterScheme()
	profile, tenant := clientBridgeProfile("tracker", "https://auth.tracker.example"), acmeTenantFixture()
	comp := componentFor(profile.Name, "tenant-"+tenant.Name)
	comp.UID = "uid-tracker"
	comp.Spec.ProfileRef.Name = profile.Name
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(profile, comp).Build()
	r := &ComponentReconciler{Client: c, Scheme: scheme, KernelDomain: "k.example", KernelRealm: "kernel", TenancyMode: "multi", Cluster: "c1"}
	zone := r.zoneOf(tenant)

	req := &unstructured.Unstructured{}
	req.SetAPIVersion("gentianos.io/v1alpha1")
	req.SetKind("CredentialRequirement")
	key := client.ObjectKey{Name: "app-" + tenant.Name + "-tracker-app"}
	asked := func() bool {
		t.Helper()
		ready, message, err := r.ensureBridgeKept(ctx, comp, profile, tenant, zone, pullSecrets{}, nil, nil)
		if err != nil || !ready {
			t.Fatalf("kept: %v %q %v", ready, message, err)
		}
		return c.Get(ctx, key, req) == nil
	}
	if !asked() {
		t.Fatal("the bridge's client is not asked for")
	}
	path, _, _ := unstructured.NestedString(req.Object, "spec", "vaultPath")
	if path != "gentian-os/tenants/"+tenant.Name+"/apps/tracker/supplied/app" {
		t.Fatalf("asked for at %s", path)
	}
	profile.Spec.Secrets = nil
	if asked() {
		t.Fatal("the requirement outlived what the profile asks")
	}
}
