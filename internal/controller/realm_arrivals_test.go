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

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
)

// positionsOf are the entries that make the positions exist in a tenant: a
// position is given only when the tenant has it.
func declaredPositions(tenant string, names ...string) []authz.Tuple {
	out := make([]authz.Tuple, 0, len(names))
	for _, n := range names {
		out = append(out, authz.Tuple{User: authz.Tenant(tenant), Relation: "tenant", Object: authz.Position(tenant, n)})
	}
	return out
}

func userOf(t *testing.T, sub string) string {
	t.Helper()
	u, err := authz.User(sub)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func arrivalsFor(t *testing.T, store *fakeRights, tenants ...*gentianov1alpha1.Tenant) *RealmArrivals {
	t.Helper()
	b := fake.NewClientBuilder().WithScheme(appStoreScheme(t))
	for _, tenant := range tenants {
		b = b.WithObjects(tenant)
	}
	return &RealmArrivals{Client: b.Build(), Rights: store}
}

// An account a person made themself is given what spec.signUp.positions
// names, never an administrator's, and only where sign-up is open.
func TestSignUpPositionsAreGivenToWhoRegisters(t *testing.T) {
	ctx := context.Background()
	shop := &gentianov1alpha1.Tenant{}
	shop.Name = "shop"
	shop.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Enabled: true,
		Positions: []string{"customer", "tenant-administrator", "gone"}}
	closed := &gentianov1alpha1.Tenant{}
	closed.Name = "closed"
	closed.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Positions: []string{"customer"}}

	tuples := append(declaredPositions("shop", "customer", "tenant-administrator"), declaredPositions("closed", "customer")...)
	store := newFakeRights(tuples...)
	a := arrivalsFor(t, store, shop, closed)

	if err := a.PersonRegistered(ctx, "shop", "u-1"); err != nil {
		t.Fatal(err)
	}
	u := userOf(t, "u-1")
	if !store.has(u, "holder", authz.Position("shop", "customer")) {
		t.Error("a person who registered is not given the sign-up position")
	}
	if store.has(u, "holder", authz.Position("shop", "tenant-administrator")) {
		t.Error("a person who registered is given an administrator's position")
	}
	if err := a.PersonRegistered(ctx, "closed", "u-2"); err != nil {
		t.Fatal(err)
	}
	if store.has(userOf(t, "u-2"), "holder", authz.Position("closed", "customer")) {
		t.Error("a tenant whose sign-up is closed gives its sign-up positions")
	}
}

// An entry of spec.signInFrom with holding gives its positions to a person
// who holds one of the named positions in the source tenant, directly or
// through an inclusion; takes them from one who does not; and does neither
// when the realm did not say who the person is at the source. An entry
// without holding gives its positions to everybody and never takes them.
func TestSignInFromHoldingGivesAndTakesByWhatIsHeldAtHome(t *testing.T) {
	ctx := context.Background()
	shop := &gentianov1alpha1.Tenant{}
	shop.Name = "shop"
	shop.Spec.SignInFrom = []gentianov1alpha1.TenantSignInFrom{
		{Tenant: "team", Positions: []string{"editor", "app-administrator"}, Holding: []string{"sales"}},
		{Tenant: "partners", Positions: []string{"user"}},
	}

	tuples := declaredPositions("shop", "editor", "user", "app-administrator")
	tuples = append(tuples, declaredPositions("team", "sales", "executive")...)
	// executive includes sales.
	tuples = append(tuples, authz.Tuple{User: authz.Position("team", "executive"), Relation: "included_in",
		Object: authz.Position("team", "sales")})
	store := newFakeRights(tuples...)
	a := arrivalsFor(t, store, shop)
	var ended []string
	a.RightsTaken = func(_ context.Context, tenant string, subjects []string) error {
		for _, sub := range subjects {
			ended = append(ended, tenant+"/"+sub)
		}
		return nil
	}
	editor := authz.Position("shop", "editor")

	// At home: anna holds sales, ben is an executive, carl holds nothing.
	for sub, position := range map[string]string{"team-anna": "sales", "team-ben": "executive"} {
		store.tuples[authz.Tuple{User: userOf(t, sub), Relation: "holder", Object: authz.Position("team", position)}] = true
	}

	for _, c := range []struct{ sub, home string }{{"anna", "team-anna"}, {"ben", "team-ben"}} {
		if err := a.PersonEntered(ctx, "shop", c.sub, "tenant-team", c.home); err != nil {
			t.Fatal(err)
		}
		if !store.has(userOf(t, c.sub), "holder", editor) {
			t.Errorf("%s holds sales at home and is not given editor", c.sub)
		}
		if store.has(userOf(t, c.sub), "holder", authz.Position("shop", "app-administrator")) {
			t.Errorf("%s is given an administrator's position", c.sub)
		}
	}

	// carl holds nothing at home, but was given editor before.
	carl := userOf(t, "carl")
	store.tuples[authz.Tuple{User: carl, Relation: "holder", Object: editor}] = true
	if err := a.PersonEntered(ctx, "shop", "carl", "tenant-team", "team-carl"); err != nil {
		t.Fatal(err)
	}
	if store.has(carl, "holder", editor) {
		t.Error("a person who holds nothing at home keeps editor")
	}
	// The session that arrival made may carry editor: it ends.
	if !slices.Equal(ended, []string{"shop/carl"}) {
		t.Errorf("sessions ended: %v, want shop/carl alone", ended)
	}

	// anna leaves sales: at her next arrival, editor goes.
	delete(store.tuples, authz.Tuple{User: userOf(t, "team-anna"), Relation: "holder", Object: authz.Position("team", "sales")})
	if err := a.PersonEntered(ctx, "shop", "anna", "tenant-team", "team-anna"); err != nil {
		t.Fatal(err)
	}
	if store.has(userOf(t, "anna"), "holder", editor) {
		t.Error("a person who left sales keeps editor")
	}
	if !slices.Equal(ended, []string{"shop/carl", "shop/anna"}) {
		t.Errorf("sessions ended: %v, want carl and anna", ended)
	}

	// Nobody said who ben is at home: nothing given, nothing taken.
	if err := a.PersonEntered(ctx, "shop", "ben", "tenant-team", ""); err != nil {
		t.Fatal(err)
	}
	if !store.has(userOf(t, "ben"), "holder", editor) {
		t.Error("an arrival that does not say who the person is at home took editor")
	}
	if err := a.PersonEntered(ctx, "shop", "dora", "tenant-team", ""); err != nil {
		t.Fatal(err)
	}
	if store.has(userOf(t, "dora"), "holder", editor) {
		t.Error("an arrival that does not say who the person is at home gave editor")
	}

	// The entry without holding: everybody is given user, and an arrival
	// takes nothing from them.
	if err := a.PersonEntered(ctx, "shop", "eve", "tenant-partners", "partners-eve"); err != nil {
		t.Fatal(err)
	}
	eve := userOf(t, "eve")
	if !store.has(eve, "holder", authz.Position("shop", "user")) {
		t.Error("an entry without holding does not give its positions")
	}
	store.tuples[authz.Tuple{User: eve, Relation: "holder", Object: editor}] = true
	if err := a.PersonEntered(ctx, "shop", "eve", "tenant-partners", "partners-eve"); err != nil {
		t.Fatal(err)
	}
	if !store.has(eve, "holder", editor) || !store.has(eve, "holder", authz.Position("shop", "user")) {
		t.Error("an arrival through an entry without holding took a position")
	}
	// Nothing taken since anna's arrival: no further session ended.
	if len(ended) != 2 {
		t.Errorf("sessions ended where nothing was taken: %v", ended)
	}
}

// No arrival gives a position that administers the tenant or an app, itself
// or through a position it includes, and none takes one: not at sign-up,
// not by a plain sign-in, not by one that asks what is held at home.
func TestNoArrivalGivesOrTakesAPositionThatAdministers(t *testing.T) {
	ctx := context.Background()
	shop := &gentianov1alpha1.Tenant{}
	shop.Name = "shop"
	shop.Spec.Positions = []gentianov1alpha1.TenantPosition{
		{Name: "customer"},
		{Name: "editor"},
		{Name: "shopkeeper", Roles: []gentianov1alpha1.TenantPositionRole{{App: "shop", Role: "admin"}}},
		{Name: "owner", Roles: []gentianov1alpha1.TenantPositionRole{{Role: "admin"}}},
		{Name: "chief", Includes: []string{"shopkeeper"}},
	}
	// Written past the admission, which refuses each of these.
	shop.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Enabled: true, Positions: []string{"customer", "chief"}}
	shop.Spec.SignInFrom = []gentianov1alpha1.TenantSignInFrom{
		{Tenant: "team", Positions: []string{"editor", "owner"}, Holding: []string{"sales"}},
		{Tenant: "partners", Positions: []string{"customer", "shopkeeper"}},
	}
	store := newFakeRights(append(declaredPositions("shop", "customer", "editor", "shopkeeper", "owner", "chief"),
		declaredPositions("team", "sales")...)...)
	a := arrivalsFor(t, store, shop)
	holds := func(sub, position string) bool {
		return store.has(userOf(t, sub), "holder", authz.Position("shop", position))
	}

	if err := a.PersonRegistered(ctx, "shop", "u-1"); err != nil {
		t.Fatal(err)
	}
	if !holds("u-1", "customer") || holds("u-1", "chief") {
		t.Error("a sign-up gave a position that administers through an inclusion, or not customer")
	}
	if err := a.PersonEntered(ctx, "shop", "u-2", "tenant-partners", "p-2"); err != nil {
		t.Fatal(err)
	}
	if !holds("u-2", "customer") || holds("u-2", "shopkeeper") {
		t.Error("a plain sign-in gave a position that administers, or not customer")
	}
	store.tuples[authz.Tuple{User: userOf(t, "t-3"), Relation: "holder", Object: authz.Position("team", "sales")}] = true
	if err := a.PersonEntered(ctx, "shop", "u-3", "tenant-team", "t-3"); err != nil {
		t.Fatal(err)
	}
	if !holds("u-3", "editor") || holds("u-3", "owner") {
		t.Error("a sign-in by what is held at home gave a position that administers, or not editor")
	}
	// u-4 holds owner, given by an administrator, and nothing at home: the
	// arrival takes editor and leaves owner.
	for _, p := range []string{"owner", "editor"} {
		store.tuples[authz.Tuple{User: userOf(t, "u-4"), Relation: "holder", Object: authz.Position("shop", p)}] = true
	}
	if err := a.PersonEntered(ctx, "shop", "u-4", "tenant-team", "t-4"); err != nil {
		t.Fatal(err)
	}
	if holds("u-4", "editor") || !holds("u-4", "owner") {
		t.Error("an arrival took a position that administers, or left editor")
	}
}

// A cluster administrator who comes in through the kernel's provider is given
// Tenant administrator where the tenant lets the cluster's administrators in
// (#1808), and nothing where it does not. It is the one arrival that is given
// a position that administers.
func TestAClusterAdministratorWhoEntersIsGivenTenantAdministrator(t *testing.T) {
	ctx := context.Background()
	open := &gentianov1alpha1.Tenant{}
	open.Name = "user"
	open.Spec.PlatformAccess = &gentianov1alpha1.TenantPlatformAccess{AdminsEnter: true}
	shut := &gentianov1alpha1.Tenant{}
	shut.Name = "shop"
	store := newFakeRights(append(declaredPositions("user", authz.PositionTenantAdministrator),
		declaredPositions("shop", authz.PositionTenantAdministrator)...)...)
	a := arrivalsFor(t, store, open, shut)
	holds := func(tenant, sub string) bool {
		return store.has(userOf(t, sub), "holder", authz.Position(tenant, authz.PositionTenantAdministrator))
	}

	if err := a.PersonEntered(ctx, "user", "k-1", kernelProvider, ""); err != nil {
		t.Fatal(err)
	}
	if !holds("user", "k-1") {
		t.Error("a cluster administrator who entered a tenant that lets them in is not its administrator")
	}
	if err := a.PersonEntered(ctx, "shop", "k-2", kernelProvider, ""); err != nil {
		t.Fatal(err)
	}
	if holds("shop", "k-2") {
		t.Error("a tenant that does not let the cluster's administrators in gave one Tenant administrator")
	}
	if err := a.PersonEntered(ctx, "user", "p-3", "tenant-partners", "x-3"); err != nil {
		t.Fatal(err)
	}
	if holds("user", "p-3") {
		t.Error("an arrival through another provider was given Tenant administrator")
	}
}
