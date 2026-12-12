/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package authz

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

// A team holds roles on apps, never admin and nothing on the tenant itself:
// its lead adds members, and that must not make an administrator.
func TestATeamIsDeclaredWithRolesOnAppsAndNeverAdmin(t *testing.T) {
	for name, teams := range map[string][]TeamSpec{
		"admin on an app":        {{Name: "crm", Roles: []RoleGrant{{App: "shop", Role: RoleAdmin}}}},
		"a role on the tenant":   {{Name: "crm", Roles: []RoleGrant{{Role: RoleUser}}}},
		"admin on the tenant":    {{Name: "crm", Roles: []RoleGrant{{Role: RoleAdmin}}}},
		"a name that is none":    {{Name: "CRM team"}},
		"a team declared twice":  {{Name: "crm"}, {Name: "crm"}},
		"an app that is no name": {{Name: "crm", Roles: []RoleGrant{{App: "shop/one", Role: RoleUser}}}},
		"a role that is no name": {{Name: "crm", Roles: []RoleGrant{{App: "shop", Role: "Sales Manager"}}}},
	} {
		if err := ValidateTeams("acme", teams); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	want, err := teamTuples("acme", []TeamSpec{{Name: "crm", Roles: []RoleGrant{{App: "shop", Role: RoleUser}, {App: "shop-sales", Role: "manager"}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tuple := range []Tuple{
		{User: "tenant:acme", Relation: "tenant", Object: "team:acme/crm"},
		{User: "team:acme/crm#member", Relation: "user", Object: "app:acme/shop"},
		{User: "team:acme/crm#member", Relation: "holder", Object: "role:acme/shop-sales/manager"},
	} {
		if _, ok := want[key(tuple)]; !ok {
			t.Errorf("not written: %s", key(tuple))
		}
	}
	if len(want) != 3 {
		t.Errorf("%d entries, want 3", len(want))
	}
}

// teamStore is tenantStore with a team CRM, whose members use the wiki and
// hold the sales add-on's role.
func teamStore(t *testing.T, tenant string) (*writable, map[string][]TeamSpec) {
	t.Helper()
	s := tenantStore(t, tenant)
	declared := map[string][]TeamSpec{tenant: {{Name: "crm", Roles: []RoleGrant{
		{App: "wiki", Role: RoleUser}, {App: "shop-sales", Role: "manager"},
	}}}}
	if _, _, _, err := reconcileTeams(context.Background(), s, declared, nil); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileDerived(context.Background(), s, []string{tenant}); err != nil {
		t.Fatal(err)
	}
	return s, declared
}

// Two people with one position differ by their team: the member holds what
// the team holds, the other does not, and the lead holds none of it.
func TestAMemberHoldsWhatTheTeamHoldsBesideTheirPosition(t *testing.T) {
	ctx := context.Background()
	s, _ := teamStore(t, "demo")
	for _, sub := range []string{"erin", "ezra", "lars"} {
		if _, err := Give(ctx, s, "demo", sub, Assignment{Position: PositionUser}); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := Give(ctx, s, "demo", "erin", Assignment{Team: "crm"}); err != nil || !changed {
		t.Fatalf("a member given: %v %v", changed, err)
	}
	if changed, err := Give(ctx, s, "demo", "erin", Assignment{Team: "crm"}); err != nil || changed {
		t.Errorf("given again: %v %v", changed, err)
	}
	if changed, err := Give(ctx, s, "demo", "lars", Assignment{Team: "crm", Lead: true}); err != nil || !changed {
		t.Fatalf("a lead given: %v %v", changed, err)
	}

	// What follows for the team is derived for its members as a set: the
	// add-on's role is a role on the add-on, used inside its base.
	for _, tuple := range []Tuple{
		{User: "team:demo/crm#member", Relation: "derived_user", Object: "app:demo/shop-sales"},
		{User: "team:demo/crm#member", Relation: "derived_user", Object: "app:demo/shop"},
	} {
		if !s.memoryStore[tuple] {
			t.Errorf("not derived: %s", key(tuple))
		}
	}

	_, users, err := AppHolders(ctx, s, "demo", "wiki")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(users, []string{"erin"}) {
		t.Errorf("who uses the wiki = %v, want the team's member alone", users)
	}
	holdings, err := AppRoleHoldings(ctx, s, "demo", []string{"wiki", "shop-sales", "shop"})
	if err != nil {
		t.Fatal(err)
	}
	for profile, want := range map[string]string{"wiki": "user", "shop-sales": "manager,user", "shop": "user"} {
		got := holdings[profile]
		if len(got) != 1 || got[0].Subject != "erin" || strings.Join(got[0].Roles, ",") != want {
			t.Errorf("roles on %s = %+v, want erin with %s", profile, got, want)
		}
	}

	people, err := TeamPeopleOf(ctx, s, "demo", "crm")
	if err != nil || !slices.Equal(people.Members, []string{"erin"}) || !slices.Equal(people.Leads, []string{"lars"}) {
		t.Errorf("the team's people = %+v, %v", people, err)
	}
	if _, err := TeamPeopleOf(ctx, s, "demo", "ghost"); !errors.Is(err, ErrNoSuchThing) {
		t.Errorf("a team the tenant has not: %v", err)
	}

	// Positions first, then teams, a place in one before its lead.
	if _, err := Give(ctx, s, "demo", "erin", Assignment{Team: "crm", Lead: true}); err != nil {
		t.Fatal(err)
	}
	held, err := Assignments(ctx, s, "demo", "erin")
	if err != nil {
		t.Fatal(err)
	}
	want := []Assignment{{Position: PositionUser}, {Team: "crm"}, {Team: "crm", Lead: true}}
	if !slices.Equal(held, want) {
		t.Errorf("assignments = %+v, want %+v", held, want)
	}

	// Taken, and everything of a person who leaves.
	if changed, err := Take(ctx, s, "demo", "erin", Assignment{Team: "crm", Lead: true}); err != nil || !changed {
		t.Errorf("a lead taken: %v %v", changed, err)
	}
	if n, err := RemovePerson(ctx, s, "demo", "erin"); err != nil || n != 2 {
		t.Errorf("a person removed: %d entries, %v; want the position and the team", n, err)
	}
	if _, users, _ := AppHolders(ctx, s, "demo", "wiki"); len(users) != 0 {
		t.Errorf("who uses the wiki once the member left = %v", users)
	}
}

func TestATeamAssignmentIsRefusedForWhatItIsNot(t *testing.T) {
	ctx := context.Background()
	s, _ := teamStore(t, "demo")
	for name, c := range map[string]struct {
		a    Assignment
		want error
	}{
		"a team the tenant has not":    {Assignment{Team: "ghost"}, ErrNoSuchThing},
		"a team and a position":        {Assignment{Team: "crm", Position: PositionUser}, ErrInvalidID},
		"a team and a role":            {Assignment{Team: "crm", App: "wiki", Role: RoleUser}, ErrInvalidID},
		"a lead of no team":            {Assignment{Lead: true, Position: PositionUser}, ErrInvalidID},
		"a team whose name is no name": {Assignment{Team: "CRM team"}, ErrInvalidID},
	} {
		if _, err := Give(ctx, s, "demo", "erin", c.a); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// A change of what a team holds says from whom it took: the members of a
// team that lost a role on something still there, or is no longer declared.
// Its leads hold nothing of the team's and lose nothing.
func TestAChangeOfTeamsSaysFromWhomItTook(t *testing.T) {
	ctx := context.Background()
	s, declared := teamStore(t, "demo")
	for sub, a := range map[string]Assignment{"erin": {Team: "crm"}, "lars": {Team: "crm", Lead: true}} {
		if _, err := Give(ctx, s, "demo", sub, a); err != nil {
			t.Fatal(err)
		}
	}
	reconcile := func(teams []TeamSpec, present func(string) bool) []string {
		t.Helper()
		taken, _, _, err := reconcileTeams(ctx, s, map[string][]TeamSpec{"demo": teams}, present)
		if err != nil {
			t.Fatal(err)
		}
		return taken["demo"]
	}
	if got := reconcile(declared["demo"], nil); len(got) != 0 {
		t.Errorf("nothing changed, taken from %v", got)
	}
	// A role added takes nothing.
	more := []TeamSpec{{Name: "crm", Roles: append([]RoleGrant{{App: "shop", Role: RoleUser}}, declared["demo"][0].Roles...)}}
	if got := reconcile(more, nil); len(got) != 0 {
		t.Errorf("a role added, taken from %v", got)
	}
	// A role on an app that is no longer installed takes nothing; one on an
	// app that is, does.
	gone := func(object string) bool { return object != App("demo", "shop") }
	if got := reconcile(declared["demo"], gone); len(got) != 0 {
		t.Errorf("a role on an app that is gone, taken from %v", got)
	}
	fewer := []TeamSpec{{Name: "crm", Roles: []RoleGrant{{App: "wiki", Role: RoleUser}}}}
	if got := reconcile(fewer, nil); !slices.Equal(got, []string{"erin"}) {
		t.Errorf("a role taken from the team, taken from %v, want the member", got)
	}
	// No longer declared: its members and leads go with it, and what it
	// held.
	if got := reconcile(nil, nil); !slices.Equal(got, []string{"erin"}) {
		t.Errorf("a team no longer declared, taken from %v, want the member", got)
	}
	for tuple := range s.memoryStore {
		if strings.Contains(key(tuple), "team:demo/crm") && !IsDerived(tuple.Relation) {
			t.Errorf("left of a team that is gone: %s", key(tuple))
		}
	}
	if err := ReconcileDerived(ctx, s, []string{"demo"}); err != nil {
		t.Fatal(err)
	}
	for tuple := range s.memoryStore {
		if strings.Contains(key(tuple), "team:demo/crm") {
			t.Errorf("left of a team that is gone, after deriving: %s", key(tuple))
		}
	}
	// A declaration the store cannot hold changes nothing and is said.
	if _, _, _, err := reconcileTeams(ctx, s, map[string][]TeamSpec{"demo": {{Name: "crm", Roles: []RoleGrant{{App: "wiki", Role: RoleAdmin}}}}}, nil); err == nil {
		t.Error("a team that administers was taken")
	}
}

// A backup carries who is in a team and who leads it, and nothing of what
// the team is: that is declared, and projected again.
func TestWhoIsInATeamIsStoreOnly(t *testing.T) {
	ctx := context.Background()
	apps := []InstalledApp{{Profile: "wiki"}, {Profile: "shop", Addons: []InstalledApp{
		{Profile: "shop-sales", Roles: []DeclaredRole{{Name: "manager"}}},
	}}}
	store := projection(t, "c1", "demo", apps)
	positions := ShippedPositions(apps)
	s := &writable{memoryStore: store}
	teams := []TeamSpec{{Name: "crm", Roles: []RoleGrant{{App: "wiki", Role: RoleUser}, {App: "shop-sales", Role: "manager"}}}}
	if _, _, _, err := reconcileTeams(ctx, s, map[string][]TeamSpec{"demo": teams}, nil); err != nil {
		t.Fatal(err)
	}
	if err := ReconcileDerived(ctx, s, []string{"demo"}); err != nil {
		t.Fatal(err)
	}
	got, err := StoreOnlyOf(ctx, store, "c1", "demo", apps, positions, teams, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Granted) != 0 {
		t.Fatalf("a team nobody is in: %+v", got.Granted)
	}
	member := Tuple{User: "user:erin", Relation: TeamMember, Object: "team:demo/crm"}
	lead := Tuple{User: "user:lars", Relation: TeamLead, Object: "team:demo/crm"}
	store[member], store[lead] = true, true
	// A team that is no longer declared is about to go, with its people.
	store[Tuple{User: "user:old", Relation: TeamMember, Object: "team:demo/old"}] = true
	got, err = StoreOnlyOf(ctx, store, "c1", "demo", apps, positions, teams, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Granted, []Tuple{member, lead}) {
		t.Errorf("store-only = %+v, want the member and the lead", got.Granted)
	}
	for _, tuple := range got.Granted {
		if !OnTenant(tuple, "demo") {
			t.Errorf("%s is not written back by a restore", key(tuple))
		}
	}
}

// A person's access names the team a role is held through.
func TestAPersonsAccessNamesTheTeamARoleIsHeldThrough(t *testing.T) {
	tuples := append(append([]Tuple{}, demo...),
		Tuple{User: "tenant:demo", Relation: "tenant", Object: "team:demo/crm"},
		Tuple{User: "team:demo/crm#member", Relation: "user", Object: "app:demo/shop"},
		Tuple{User: "user:anna", Relation: TeamMember, Object: "team:demo/crm"},
		Tuple{User: "user:anna", Relation: TeamLead, Object: "team:demo/crm"},
		Tuple{User: "tenant:demo", Relation: "tenant", Object: "team:demo/ops"},
		Tuple{User: "team:demo/ops#member", Relation: "user", Object: "app:demo/wiki"},
		Tuple{User: "user:anna", Relation: TeamLead, Object: "team:demo/ops"},
	)
	var asked []Question
	got, err := personAccess(context.Background(), store(tuples...), answering(&asked,
		"user:anna user app:demo/shop", "user:anna can_use app:demo/shop",
	), "c1", "demo", "anna")
	if err != nil {
		t.Fatal(err)
	}
	want := []TeamHeld{{Name: "crm", Member: true, Lead: true}, {Name: "ops", Lead: true}}
	if !slices.Equal(got.Teams, want) {
		t.Fatalf("teams = %+v, want %+v", got.Teams, want)
	}
	shop := appOf(t, got, "shop")
	if len(shop.Held) != 1 || shop.Held[0].Role != "user" || shop.Held[0].Team != "crm" || shop.Held[0].Direct || shop.Held[0].Position != "" {
		t.Errorf("held on shop = %+v, want user through the team crm", shop.Held)
	}
	// Leading a team is holding nothing it holds.
	for _, app := range got.Apps {
		for _, h := range app.Held {
			if h.Team == "ops" {
				t.Errorf("held through a team the person only leads: %+v on %s", h, app.Object)
			}
		}
	}
	if holder := holderOf("team:demo/crm#member"); holder != (Holder{Kind: HolderTeam, Name: "crm"}) {
		t.Errorf("holderOf = %+v", holder)
	}
}
