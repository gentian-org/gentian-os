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
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/registrar"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// The fake's service identities: made with an id of their name, listed per
// realm.
func (f *fakeIdentity) CreateServiceIdentity(ctx context.Context, r identity.Realm, name, displayName string) (identity.ServiceIdentity, error) {
	f.note(ctx, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == "" || strings.ContainsAny(name, " /") {
		return identity.ServiceIdentity{}, fmt.Errorf("a service identity's name is lower-case letters, digits and dashes: %q", name)
	}
	if f.services == nil {
		f.services = map[string][]identity.ServiceIdentity{}
	}
	for _, s := range f.services[r.Name()] {
		if s.Name == name {
			return identity.ServiceIdentity{}, identity.ErrConflict
		}
	}
	made := identity.ServiceIdentity{ID: "svc-" + name, Name: name, Username: identity.ServiceLogin(name), DisplayName: displayName, Enabled: true}
	f.services[r.Name()] = append(f.services[r.Name()], made)
	return made, nil
}

func (f *fakeIdentity) ServiceIdentities(ctx context.Context, r identity.Realm) ([]identity.ServiceIdentity, error) {
	f.note(ctx, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]identity.ServiceIdentity{}, f.services[r.Name()]...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// startServices is startVouching with the rights a service identity is
// given its positions in.
func startServices(t *testing.T, f *fakeIdentity, keys []registrar.VouchingKey, rights *fakeRights) *harness {
	t.Helper()
	is := dt.NewIssuer(t, "gentian", "demo", "solo")
	v, err := authn.NewVerifier(authn.Config{IssuerBase: is.URL, Audience: audience})
	if err != nil {
		t.Fatal(err)
	}
	held := &registrar.VouchingKeys{}
	held.Set(keys)
	decisions := &asked{Checker: dt.Checker(t, vouchingFacts)}
	srv, err := registrar.New(registrar.Config{
		Authn: v, Consent: v, Authz: decisions, Cluster: dt.Cluster,
		Tenants:      fakeTenants{"demo": ownRealm("demo"), "solo": ownRealm("solo")},
		Identity:     f,
		Rights:       rights,
		Log:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		VouchingKeys: held,
	})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{Server: httptest.NewServer(srv), issuer: is, asked: decisions}
	t.Cleanup(h.Close)
	return h
}

const (
	judgeAtNotary = "/v1/tenants/demo/vouching/notary/service-identities"
	judgeAtScribe = "/v1/tenants/demo/vouching/scribe/service-identities"
	serviceList   = "/v1/tenants/demo/service-identities"
	judgeBody     = `{"name":"judge","displayName":"Feedback judge","positions":["sales-manager"]}`
)

// Whoever manages the tenant's people makes a service identity, gives it its
// positions and links it to the component, in one call; it is listed for
// them.
func TestAnAdministratorMakesALinkedServiceIdentity(t *testing.T) {
	f, rights := vouchingFake(), newFakeRights()
	h := startServices(t, f, operatorsList(), rights)
	tom := h.token(t, "demo", "tom")
	status, body := h.do(t, http.MethodPost, judgeAtNotary, tom, judgeBody)
	if status != http.StatusCreated || body["linked"] != "notary" {
		t.Fatalf("made: %d %v", status, body)
	}
	if got := strings.Join(f.linkedPeople(), ","); got != "demo/notary/svc-judge" {
		t.Fatalf("linked = %s", got)
	}
	if got := strings.Join(rights.positionsOf("demo", "svc-judge"), ","); got != "user,sales-manager" {
		t.Fatalf("positions = %s", got)
	}
	status, body = h.do(t, http.MethodGet, serviceList, tom, "")
	if status != http.StatusOK || !strings.Contains(fmt.Sprint(body["serviceIdentities"]), "service-judge") {
		t.Fatalf("listed: %d %v", status, body)
	}
	if status, _ := h.do(t, http.MethodPost, judgeAtNotary, tom, judgeBody); status != http.StatusConflict {
		t.Fatalf("the same name again: %d, want 409", status)
	}
}

// A member who does not manage the tenant's people makes none and lists
// none; a component's key makes none.
func TestOnlyWhoManagesPeopleMakesOne(t *testing.T) {
	f, rights := vouchingFake(), newFakeRights()
	h := startServices(t, f, operatorsList(), rights)
	mia := h.token(t, "demo", "mia")
	if status, _ := h.do(t, http.MethodPost, judgeAtNotary, mia, judgeBody); status != http.StatusForbidden {
		t.Errorf("a member: %d, want 403", status)
	}
	if status, _ := h.do(t, http.MethodGet, serviceList, mia, ""); status != http.StatusForbidden {
		t.Errorf("a member listing: %d, want 403", status)
	}
	if status, _ := h.do(t, http.MethodPost, judgeAtNotary, notaryOfDemo, judgeBody); status != http.StatusUnauthorized {
		t.Errorf("a component's key: %d, want 401", status)
	}
	if got := f.linkedPeople(); len(got) != 0 {
		t.Fatalf("linked = %v", got)
	}
}

// The consent page the component names makes one with the front door's
// token of an administrator, and of nobody else.
func TestTheConsentPageMakesOneForAnAdministrator(t *testing.T) {
	f, rights := vouchingFake(), newFakeRights()
	h := startServices(t, f, listWithAPage(), rights)
	for name, tc := range map[string]struct {
		token, path string
		want        int
	}{
		"a member's":                {h.pageToken(t, "demo", "mia", "page", "gentian-edge-exchange"), judgeAtScribe, http.StatusForbidden},
		"not the front door's":      {h.pageToken(t, "demo", "tom", "page", "gentian-console"), judgeAtScribe, http.StatusForbidden},
		"for a component it is not": {h.pageToken(t, "demo", "tom", "page", "gentian-edge-exchange"), judgeAtNotary, http.StatusUnauthorized},
	} {
		if status, _ := h.do(t, http.MethodPost, tc.path, tc.token, judgeBody); status != tc.want {
			t.Errorf("a page token %s: %d, want %d", name, status, tc.want)
		}
	}
	tom := h.pageToken(t, "demo", "tom", "page", "gentian-edge-exchange")
	if status, body := h.do(t, http.MethodPost, judgeAtScribe, tom, judgeBody); status != http.StatusCreated {
		t.Fatalf("an administrator from the page: %d %v", status, body)
	}
	if got := strings.Join(f.linkedPeople(), ","); got != "demo/scribe/svc-judge" {
		t.Fatalf("linked = %s", got)
	}
}

// A component that vouches for nobody here links nothing: the account and
// its positions are taken away again.
func TestALinkToNothingLeavesNothingBehind(t *testing.T) {
	f, rights := vouchingFake(), newFakeRights()
	h := startServices(t, f, operatorsList(), rights)
	tom := h.token(t, "demo", "tom")
	const ghost = "/v1/tenants/demo/vouching/ghost/service-identities"
	if status, _ := h.do(t, http.MethodPost, ghost, tom, judgeBody); status != http.StatusNotFound {
		t.Fatalf("a component nobody declared: %d, want 404", status)
	}
	if got := rights.positionsOf("demo", "svc-judge"); len(got) != 0 {
		t.Fatalf("positions left: %v", got)
	}
	if strings.Join(f.removed, ",") != "svc-judge" {
		t.Fatalf("removed = %v", f.removed)
	}
	if status, _ := h.do(t, http.MethodPost, judgeAtNotary, tom, `{"name":"with space"}`); status != http.StatusBadRequest {
		t.Fatalf("a name that is none: %d, want 400", status)
	}
}

// The consent page asks, with the administrator's own token, whether an id
// is a service identity linked to its component: a person's id is not
// found, and a member is told nothing.
func TestTheConsentPageAsksWhetherAnIDIsAServiceIdentity(t *testing.T) {
	f, rights := vouchingFake(), newFakeRights()
	h := startServices(t, f, listWithAPage(), rights)
	tom := h.pageToken(t, "demo", "tom", "page", "gentian-edge-exchange")
	if status, body := h.do(t, http.MethodPost, judgeAtScribe, tom, judgeBody); status != http.StatusCreated {
		t.Fatalf("made: %d %v", status, body)
	}
	status, body := h.do(t, http.MethodGet, judgeAtScribe+"/svc-judge", tom, "")
	if status != http.StatusOK || body["linked"] != true {
		t.Fatalf("the identity: %d %v", status, body)
	}
	if status, _ := h.do(t, http.MethodGet, judgeAtScribe+"/u-mia", tom, ""); status != http.StatusNotFound {
		t.Errorf("a person's id: %d, want 404", status)
	}
	status, body = h.do(t, http.MethodGet, judgeAtScribe, tom, "")
	if status != http.StatusOK || !strings.Contains(fmt.Sprint(body["serviceIdentities"]), "linked:true") {
		t.Fatalf("the list: %d %v", status, body)
	}
	mia := h.pageToken(t, "demo", "mia", "page", "gentian-edge-exchange")
	if status, _ := h.do(t, http.MethodGet, judgeAtScribe+"/svc-judge", mia, ""); status != http.StatusForbidden {
		t.Errorf("a member: %d, want 403", status)
	}
}
