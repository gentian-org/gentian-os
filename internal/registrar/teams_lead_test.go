/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/registrar"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// leadFacts: lars leads team crm of demo, mia is a person of demo who leads
// nothing.
var leadFacts = dt.Table{
	"user:lars can_enter tenant:demo":            true,
	"user:mia can_enter tenant:demo":             true,
	"user:lars can_manage_members team:demo/crm": true,
	"user:lars can_view_members team:demo/crm":   true,
}

// startLeads is the registrar on a cluster whose tenant demo has a realm of
// its own name, so a token of that realm is a person's own there.
func startLeads(t *testing.T, f *fakeIdentity) (*harness, *fakeRights) {
	t.Helper()
	is := dt.NewIssuer(t, "demo", "solo")
	v, err := authn.NewVerifier(authn.Config{IssuerBase: is.URL, Audience: audience})
	if err != nil {
		t.Fatal(err)
	}
	demo := ownRealm("demo")
	demo.TeamTitles = map[string]string{"crm": "CRM"}
	rights := newFakeRights()
	rights.teams["ops"], rights.teams["sales"] = true, true
	decisions := &asked{Checker: dt.Checker(t, leadFacts)}
	srv, err := registrar.New(registrar.Config{
		Authn: v, Consent: v, Authz: decisions, Cluster: dt.Cluster, Rights: rights,
		Tenants:  fakeTenants{"demo": demo, "solo": ownRealm("solo")},
		Identity: f,
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{Server: httptest.NewServer(srv), issuer: is, asked: decisions, rights: rights}
	t.Cleanup(h.Close)
	return h, rights
}

// A person reads which teams they lead, and only their own: the route names
// nobody, the token's subject is the person.
func TestAPersonReadsTheTeamsTheyLead(t *testing.T) {
	h, rights := startLeads(t, newFakeIdentity("demo", "solo"))
	ctx := context.Background()
	for _, a := range []authz.Assignment{{Team: "crm", Lead: true}, {Team: "ops", Lead: true}, {Team: "sales"}} {
		if _, err := rights.Give(ctx, "test", "demo", "lars", a); err != nil {
			t.Fatal(err)
		}
	}
	status, body := h.do(t, http.MethodGet, "/v1/tenants/demo/account/teams", h.token(t, "demo", "lars"), "")
	leads, _ := body["leads"].([]any)
	if status != http.StatusOK || len(leads) != 2 {
		t.Fatalf("the teams lars leads: %d %v", status, body)
	}
	// By title, a team without one by its name; a team he is only in is not
	// among them.
	first, _ := leads[0].(map[string]any)
	second, _ := leads[1].(map[string]any)
	if first["name"] != "crm" || first["title"] != "CRM" || second["name"] != "ops" || second["title"] != nil {
		t.Errorf("the teams lars leads: %v", leads)
	}

	// Somebody who leads nothing is told so.
	status, body = h.do(t, http.MethodGet, "/v1/tenants/demo/account/teams", h.token(t, "demo", "mia"), "")
	if leads, _ := body["leads"].([]any); status != http.StatusOK || len(leads) != 0 {
		t.Errorf("mia, who leads nothing: %d %v", status, body)
	}
	// A token of another realm is not a person's own here.
	if status, _ := h.do(t, http.MethodGet, "/v1/tenants/demo/account/teams", h.token(t, "solo", "lars"), ""); status != http.StatusForbidden {
		t.Errorf("a token of another realm: %d, want 403", status)
	}
}

// A team's lead finds the tenant's people by name, at least two characters
// at a time, and reads of each their id, login and name only.
func TestATeamsLeadFindsPeopleByName(t *testing.T) {
	f := newFakeIdentity("demo", "solo")
	h, _ := startLeads(t, f)
	lars, mia := h.token(t, "demo", "lars"), h.token(t, "demo", "mia")
	candidates := "/v1/tenants/demo/teams/crm/candidates"

	status, body := h.do(t, http.MethodGet, candidates+"?search=ad", lars, "")
	people, _ := body["people"].([]any)
	if status != http.StatusOK || len(people) != 1 {
		t.Fatalf("the people lars finds: %d %v", status, body)
	}
	one, _ := people[0].(map[string]any)
	if one["id"] != "u1" || one["username"] != "ada@example.com" || one["email"] != nil || one["enabled"] != nil {
		t.Errorf("a candidate as a lead reads them: %v", one)
	}

	before := len(f.realmsSeen())
	for _, search := range []string{"", "a", "%20a%20"} {
		if status, _ := h.do(t, http.MethodGet, candidates+"?search="+search, lars, ""); status != http.StatusBadRequest {
			t.Errorf("a search of %q: %d, want 400", search, status)
		}
	}
	if len(f.realmsSeen()) != before {
		t.Error("a search too short reached the realm")
	}
	// Somebody who leads no team finds nobody, and a lead finds nobody
	// through a team they do not lead.
	if status, _ := h.do(t, http.MethodGet, candidates+"?search=ad", mia, ""); status != http.StatusForbidden {
		t.Errorf("mia searching: %d, want 403", status)
	}
	if status, _ := h.do(t, http.MethodGet, "/v1/tenants/demo/teams/ops/candidates?search=ad", lars, ""); status != http.StatusForbidden {
		t.Errorf("lars searching through a team he does not lead: %d, want 403", status)
	}
}

// An account that may not sign in is not offered.
func TestASwitchedOffAccountIsNoCandidate(t *testing.T) {
	f := newFakeIdentity("demo", "solo")
	f.search = []identity.Person{
		{ID: "u1", Username: "ada@example.com", Enabled: true},
		{ID: "u2", Username: "adam@example.com", Enabled: false},
	}
	h, _ := startLeads(t, f)
	_, body := h.do(t, http.MethodGet, "/v1/tenants/demo/teams/crm/candidates?search=ad", h.token(t, "demo", "lars"), "")
	if people, _ := body["people"].([]any); len(people) != 1 {
		t.Errorf("the people offered: %v", body)
	}
}
