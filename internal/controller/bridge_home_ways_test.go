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
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/componentkeys"
)

// driveBridge is a certified bridge to the home: a person's files and
// calendars at an outside service, each by a way of its own.
func driveBridge(name string) *gentianov1alpha1.ComponentProfile {
	way := func(wayName string, protocol gentianov1alpha1.BridgeProtocolName, scope string) gentianov1alpha1.BridgeWay {
		return gentianov1alpha1.BridgeWay{
			Name: wayName, Caller: gentianov1alpha1.BridgeCallerOutside, Callee: gentianov1alpha1.BridgeCalleeHome,
			Protocol: protocol, SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson,
			SignIn: &gentianov1alpha1.OutsideSignIn{OAuth: &gentianov1alpha1.OutsideOAuth{
				Issuer: "https://sign-in.example/common", Scopes: []string{"offline", scope}, Client: "app",
				Parameters:    []gentianov1alpha1.SignInParameter{{Name: "prompt", Value: "consent"}},
				EndpointHosts: []string{"tokens.example"},
			}},
		}
	}
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	p.Spec.Classes = []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}
	p.Spec.TrustTier = gentianov1alpha1.TrustTierCertified
	p.Spec.Package.Chart = &gentianov1alpha1.ChartRef{Name: "sync"}
	p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Vouching: &gentianov1alpha1.VouchingRequirement{Keys: &gentianov1alpha1.VouchingKeys{}, Consent: "liaison"},
	}}
	p.Spec.Secrets = &gentianov1alpha1.ComponentSecrets{Supplied: []gentianov1alpha1.SuppliedSecret{{
		Name: "app", Fields: []gentianov1alpha1.SuppliedField{{Key: "client_id", ValuePath: "id"}, {Key: "client_secret", ValuePath: "secret"}},
	}}}
	p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{
		Ways: []gentianov1alpha1.BridgeWay{
			way("files", gentianov1alpha1.BridgeProtocolWebDAV, "files.read"),
			way("calendars", gentianov1alpha1.BridgeProtocolCalDAV, "calendars.read"),
		},
		Homes: []gentianov1alpha1.BridgeHome{
			{Contract: "file-store", EndpointKey: "homes.files.url", ScopeKey: "homes.files.scope"},
			{Contract: "calendar-store", EndpointKey: "homes.calendars.url", ScopeKey: "homes.calendars.scope"},
		},
	}
	return p
}

// davHome is an app that is the tenant's home for the contracts named.
func davHome(name string, contracts ...string) *gentianov1alpha1.ComponentProfile {
	p := fileHome(name)
	p.Spec.Provides = nil
	for _, c := range contracts {
		p.Spec.Provides = append(p.Spec.Provides, gentianov1alpha1.ContractRef{
			Name: c, Endpoint: &gentianov1alpha1.ContractEndpoint{Service: name, Port: 8080, Path: "/dav/"},
		})
	}
	return p
}

func wayApproval(install, way string) gentianov1alpha1.TenantExposure {
	return gentianov1alpha1.TenantExposure{Install: install, ExposureName: way, Kind: gentianov1alpha1.ExposureKindBridgeWay}
}

func installOf(ns, name string, class gentianov1alpha1.ComponentClass) *gentianov1alpha1.Component {
	c := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	c.Spec.ProfileRef.Name = name
	c.Spec.Class = class
	return c
}

// A bridge to the home is told the home of a way, and the scope to ask a
// person's token with, only while that way is approved.
func TestABridgeIsToldTheHomesOfItsApprovedWays(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	bridge := driveBridge("drive")
	comp := installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		bridge, comp,
		davHome("nextcloud", "file-store", "calendar-store"), installOf(ns, "nextcloud", gentianov1alpha1.ComponentClassApp),
	).Build()
	told := func() map[string]interface{} {
		t.Helper()
		out, err := homeWayValues(context.Background(), c, comp, bridge, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := told(); len(got) != 0 {
		t.Fatalf("no way is approved, and the bridge is told %v", got)
	}
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{wayApproval("drive", "files"), wayApproval("other", "calendars")}
	want := map[string]interface{}{"homes": map[string]interface{}{"files": map[string]interface{}{
		"url": "http://nextcloud." + ns + ".svc.cluster.local:8080/dav/", "scope": "home-nextcloud",
	}}}
	if got := told(); !reflect.DeepEqual(got, want) {
		t.Fatalf("with the files way approved: %v, want %v", got, want)
	}
	// An approval that ran out is none.
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	tenant.Spec.Exposures[0].ExpiresAt = &past
	if got := told(); len(got) != 0 {
		t.Fatalf("the approval ran out, and the bridge is told %v", got)
	}
	// A home the tenant names and has not installed is nobody's.
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{wayApproval("drive", "files")}
	tenant.Spec.Homes = map[string]string{"file-store": "elsewhere"}
	if got := told(); len(got) != 0 {
		t.Fatalf("the tenant's file home is not installed, and the bridge is told %v", got)
	}
}

// The bridge's client at the realm is given the scope of the home of each
// approved way and no app's, whatever else is installed.
func TestABridgesClientIsGivenTheHomesOfItsApprovedWays(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		tenant.DeepCopy(),
		driveBridge("drive"), installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge),
		davHome("nextcloud", "file-store"), installOf(ns, "nextcloud", gentianov1alpha1.ComponentClassApp),
		davHome("groupware", "calendar-store"), installOf(ns, "groupware", gentianov1alpha1.ComponentClassApp),
	).Build()
	r := &TileProjectionReconciler{Client: c, Cluster: "c1"}
	line := func() string {
		t.Helper()
		if err := r.projectZoneHosts(context.Background()); err != nil {
			t.Fatal(err)
		}
		for _, l := range vouchingProfilesOf(t, r, tenant.Name) {
			if strings.HasPrefix(l, "drive ") {
				return l
			}
		}
		t.Fatal("the bridge has no line: it vouches, and the realm must know it")
		return ""
	}
	extras := func(l string) string {
		fields := strings.Split(l, " ")
		if len(fields) < 5 {
			return ""
		}
		return fields[4]
	}
	if got := extras(line()); got != vouchingNarrowWord {
		t.Fatalf("with no way approved the client is given %q, want nothing but %q", got, vouchingNarrowWord)
	}
	approve := func(ways ...string) {
		t.Helper()
		live := &gentianov1alpha1.Tenant{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: tenant.Name}, live); err != nil {
			t.Fatal(err)
		}
		live.Spec.Exposures = nil
		for _, w := range ways {
			live.Spec.Exposures = append(live.Spec.Exposures, wayApproval("drive", w))
		}
		if err := c.Update(context.Background(), live); err != nil {
			t.Fatal(err)
		}
	}
	approve("files")
	if got := extras(line()); got != vouchingNarrowWord+","+vouchingHomePrefix+"nextcloud" {
		t.Fatalf("with the files way approved: %q", got)
	}
	approve("files", "calendars")
	if got := extras(line()); got != vouchingNarrowWord+","+vouchingHomePrefix+"groupware,"+vouchingHomePrefix+"nextcloud" {
		t.Fatalf("with both ways approved: %q", got)
	}
	approve()
	if got := extras(line()); got != vouchingNarrowWord {
		t.Fatalf("with the approvals withdrawn: %q", got)
	}
}

// The liaison is told a bridge to the home once one of its ways is approved
// and its key is written: the hash of the key, the one connection, and the
// scopes of the approved ways alone. It reaches the hosts the sign-in names
// from then on, and not before.
func TestTheLiaisonIsToldTheBridgesToTheHome(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	liaison := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: liaisonProfile}}
	liaisonComp := installOf(ns, liaisonProfile, gentianov1alpha1.ComponentClassApp)
	key := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: rightsCheckSecretName("drive"), Namespace: ns},
		Data:       map[string][]byte{rightsCheckKeyKey: []byte("the-bridge's-key")},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		liaison, liaisonComp,
		driveBridge("drive"), installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge),
	).Build()
	consumers := func() map[string]interface{} {
		t.Helper()
		out, err := liaisonConsumers(context.Background(), c, liaison, liaisonComp, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return out[liaisonConsumersKey].(map[string]interface{})
	}
	hosts := func() []string {
		t.Helper()
		out, err := bridgeHosts(context.Background(), c, liaison, liaisonComp, tenant)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := consumers(); len(got) != 0 {
		t.Fatalf("no way is approved, and the liaison is told %v", got)
	}
	if got := hosts(); len(got) != 0 {
		t.Fatalf("no way is approved, and the liaison reaches %v", got)
	}
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{wayApproval("drive", "calendars")}
	if got := consumers(); len(got) != 0 {
		t.Fatalf("the bridge holds no key yet, and the liaison is told %v", got)
	}
	if err := c.Create(context.Background(), key); err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{"drive": map[string]interface{}{
		"profile": "drive", "keyHash": componentkeys.Hash("the-bridge's-key"), "issuer": "https://sign-in.example/common",
		"scopes": []interface{}{"calendars.read", "offline"}, "parameters": map[string]interface{}{"prompt": "consent"},
		"ways": []interface{}{"calendars"},
	}}
	if got := consumers(); !reflect.DeepEqual(got, want) {
		t.Fatalf("consumers = %v\nwant %v", got, want)
	}
	if got := hosts(); !reflect.DeepEqual(got, []string{"sign-in.example", "tokens.example"}) {
		t.Fatalf("the liaison reaches %v", got)
	}
	// The client its administrator set is handed to the liaison as well.
	clients, err := signInClients(context.Background(), c, liaison, liaisonComp, tenant)
	if err != nil || len(clients) != 1 || clients[0].Bridge != "drive" || clients[0].Credential != "app" {
		t.Fatalf("clients = %+v, %v", clients, err)
	}
	// Any other component is told nothing.
	other := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "other"}}
	if out, err := liaisonConsumers(context.Background(), c, other, liaisonComp, tenant); err != nil || out != nil {
		t.Fatalf("another component is told %v, %v", out, err)
	}
}

// A way approved to go both ways is asked for with the scopes the profile
// names for that, in place of its own, and the liaison is told which ways
// go both ways. A way approved one way, or with no direction, keeps its own
// scopes. An approval both ways of a way whose profile names no scopes to
// write with stands as an approval of the way one way: the way stays
// approved, and nothing is asked for or told beyond that.
func TestTheLiaisonIsToldWhichWaysGoBothWays(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	liaison := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: liaisonProfile}}
	liaisonComp := installOf(ns, liaisonProfile, gentianov1alpha1.ComponentClassApp)
	// The files can go both ways; the calendars cannot.
	bridge := driveBridge("drive")
	bridge.Spec.Bridge.Ways[0].SignIn.OAuth.ScopesBothWays = []string{"offline", "files.write"}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		liaison, liaisonComp, bridge, installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: rightsCheckSecretName("drive"), Namespace: ns},
			Data:       map[string][]byte{rightsCheckKeyKey: []byte("the-bridge's-key")},
		},
	).Build()
	approved := func(way string, direction gentianov1alpha1.ExposureDirection) gentianov1alpha1.TenantExposure {
		on := wayApproval("drive", way)
		on.Direction = direction
		return on
	}
	consumer := func(approvals ...gentianov1alpha1.TenantExposure) map[string]interface{} {
		t.Helper()
		tenant.Spec.Exposures = approvals
		out, err := liaisonConsumers(context.Background(), c, liaison, liaisonComp, tenant)
		if err != nil {
			t.Fatal(err)
		}
		drive, _ := out[liaisonConsumersKey].(map[string]interface{})["drive"].(map[string]interface{})
		if drive == nil {
			t.Fatalf("the liaison is not told the bridge: %v", out)
		}
		return drive
	}
	list := func(v ...string) []interface{} {
		out := make([]interface{}, 0, len(v))
		for _, s := range v {
			out = append(out, s)
		}
		return out
	}
	both := gentianov1alpha1.ExposureDirectionTwoWay
	one := gentianov1alpha1.ExposureDirectionOneWay
	for _, tc := range []struct {
		name      string
		approvals []gentianov1alpha1.TenantExposure
		scopes    []interface{}
		ways      []interface{}
		both      interface{}
	}{
		{"no direction named", []gentianov1alpha1.TenantExposure{approved("files", "")}, list("files.read", "offline"), list("files"), nil},
		{"one way", []gentianov1alpha1.TenantExposure{approved("files", one)}, list("files.read", "offline"), list("files"), nil},
		{"both ways", []gentianov1alpha1.TenantExposure{approved("files", both)}, list("files.write", "offline"), list("files"), list("files")},
		{"one of two ways both ways", []gentianov1alpha1.TenantExposure{approved("files", both), approved("calendars", "")},
			list("calendars.read", "files.write", "offline"), list("files", "calendars"), list("files")},
		{"both ways of a way that cannot", []gentianov1alpha1.TenantExposure{approved("calendars", both)},
			list("calendars.read", "offline"), list("calendars"), nil},
	} {
		got := consumer(tc.approvals...)
		if !reflect.DeepEqual(got["scopes"], tc.scopes) || !reflect.DeepEqual(got["ways"], tc.ways) || !reflect.DeepEqual(got["both"], tc.both) {
			t.Errorf("%s: scopes %v, ways %v, both %v", tc.name, got["scopes"], got["ways"], got["both"])
		}
	}

	// An approval both ways that has run out is no approval at all.
	gone := approved("files", both)
	past := metav1.NewTime(time.Now().Add(-time.Hour))
	gone.ExpiresAt = &past
	if got := consumer(gone, approved("calendars", "")); !reflect.DeepEqual(got["ways"], list("calendars")) || got["both"] != nil {
		t.Errorf("after the approval ran out: %v", got)
	}

	// The homes a bridge is given do not turn on the direction: the way
	// that cannot go both ways is as approved as it was.
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{approved("calendars", both)}
	if ways := approvedHomeWays(tenant, "drive", bridge, time.Now()); len(ways) != 1 || ways[0].Name != "calendars" {
		t.Errorf("approved ways = %v", ways)
	}
	if bridge.BridgeWayBothWays("drive", "calendars", tenant.Spec.Exposures, time.Now()) {
		t.Error("a way whose profile names no scopes to write with goes both ways")
	}
}

// A change of direction alone is a change to what a tenant's bridges to the
// home are given: the liaison is rendered again for it. No direction and
// one way are the same.
func TestAChangeOfDirectionRendersTheLiaisonAgain(t *testing.T) {
	with := func(direction gentianov1alpha1.ExposureDirection) *gentianov1alpha1.Tenant {
		tenant := acmeTenantFixture()
		on := wayApproval("drive", "files")
		on.Direction = direction
		tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{on}
		return tenant
	}
	changed := func(before, after gentianov1alpha1.ExposureDirection) bool {
		return homeWaysChanged().Update(event.UpdateEvent{ObjectOld: with(before), ObjectNew: with(after)})
	}
	if !changed("", gentianov1alpha1.ExposureDirectionTwoWay) || !changed(gentianov1alpha1.ExposureDirectionTwoWay, gentianov1alpha1.ExposureDirectionOneWay) {
		t.Error("a change of direction is not taken as a change")
	}
	if changed("", gentianov1alpha1.ExposureDirectionOneWay) || changed(gentianov1alpha1.ExposureDirectionTwoWay, gentianov1alpha1.ExposureDirectionTwoWay) {
		t.Error("the same direction is taken as a change")
	}
	if got := bridgeWayApprovals(with(gentianov1alpha1.ExposureDirectionTwoWay)); !reflect.DeepEqual(got, []string{"drive/files@@twoWay"}) {
		t.Errorf("the approvals = %v", got)
	}
}
