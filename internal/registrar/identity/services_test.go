/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package identity

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func serviceRealm(t *testing.T) (*fakeKeycloak, *Client, Realm) {
	t.Helper()
	f, srv := newFake(t)
	c := clientFor(t, srv, StaticSource{"demo": {Realm: "demo", ClientID: "d", ClientSecret: "s"}})
	r, err := c.Realm("demo")
	if err != nil {
		t.Fatal(err)
	}
	f.users["demo"] = []userRep{
		{ID: "svc1", Username: "service-judge", FirstName: "Judge", Enabled: true,
			Attributes: map[string][]string{AccountKindAttribute: {ServiceKind}}},
		{ID: "ada", Username: "ada@example.com", Email: "ada@example.com", Enabled: true, EmailVerified: true},
	}
	return f, c, r
}

func TestAServiceIdentityIsMadeMarkedWithNothingToSignInWith(t *testing.T) {
	f, c, r := serviceRealm(t)
	made, err := c.CreateServiceIdentity(context.Background(), r, "Feedback-Judge", "Feedback judge")
	if err != nil {
		t.Fatal(err)
	}
	if made.ID != "abc123" || made.Username != "service-feedback-judge" || made.Name != "feedback-judge" {
		t.Fatalf("made %+v", made)
	}
	posts := f.callsTo(http.MethodPost, "/users")
	if len(posts) != 1 {
		t.Fatalf("posted %v", posts)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte(posts[0].body), &body)
	if body["email"] != nil || body["credentials"] != nil || body["requiredActions"] != nil {
		t.Fatalf("a way to sign in was sent: %s", posts[0].body)
	}
	if !strings.Contains(posts[0].body, `"gentianAccount":["service"]`) {
		t.Fatalf("not marked: %s", posts[0].body)
	}
	for _, bad := range []string{"", "-x", "with space", "UPPER/slash", strings.Repeat("a", 50)} {
		if _, err := c.CreateServiceIdentity(context.Background(), r, bad, ""); err == nil {
			t.Errorf("%q was taken as a name", bad)
		}
	}
}

func TestServiceIdentitiesAreListedAndToldApart(t *testing.T) {
	_, c, r := serviceRealm(t)
	list, err := c.ServiceIdentities(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != "svc1" || list[0].Name != "judge" || list[0].DisplayName != "Judge" {
		t.Fatalf("listed %+v", list)
	}
	for id, want := range map[string]bool{"svc1": true, "ada": false} {
		if got, err := c.IsServiceIdentity(context.Background(), r, id); err != nil || got != want {
			t.Errorf("%s: %v %v", id, got, err)
		}
	}
	p, err := c.Person(context.Background(), r, "svc1")
	if err != nil || !p.Service {
		t.Fatalf("person %+v %v", p, err)
	}
}

func TestAServiceIdentityIsGivenNoWayToSignIn(t *testing.T) {
	f, c, r := serviceRealm(t)
	ctx := context.Background()
	for name, write := range map[string]func() error{
		"activation link": func() error { _, _, err := c.activationLink(ctx, r, "svc1", map[string]any{}); return err },
		"mailed actions": func() error {
			return c.call(ctx, r, http.MethodPut, "/users/svc1/execute-actions-email", nil, []string{"UPDATE_PASSWORD"}, nil)
		},
		"a password": func() error {
			return c.call(ctx, r, http.MethodPut, "/users/svc1/reset-password", nil, map[string]any{"value": "x"}, nil)
		},
		"an address": func() error {
			return c.call(ctx, r, http.MethodPut, "/users/svc1", nil, map[string]any{"email": "x@example.com"}, nil)
		},
		"its mark taken off": func() error {
			return c.call(ctx, r, http.MethodPut, "/users/svc1", nil, map[string]any{"attributes": map[string][]string{}}, nil)
		},
		"a sign-in provider": func() error {
			return c.call(ctx, r, http.MethodPost, "/users/svc1/federated-identity/google", nil, map[string]any{}, nil)
		},
		"a person marked": func() error {
			return c.call(ctx, r, http.MethodPut, "/users/ada", nil,
				map[string]any{"attributes": map[string][]string{AccountKindAttribute: {ServiceKind}}}, nil)
		},
		"made marked with an address": func() error {
			return c.call(ctx, r, http.MethodPost, "/users", nil, map[string]any{"username": "service-x", "email": "x@example.com",
				"attributes": map[string][]string{AccountKindAttribute: {ServiceKind}}}, nil)
		},
	} {
		if err := write(); !errors.Is(err, ErrServiceSignIn) {
			t.Errorf("%s: got %v, want ErrServiceSignIn", name, err)
		}
	}
	for _, rec := range f.recorded() {
		if rec.method != http.MethodGet {
			t.Errorf("wrote %s %s", rec.method, rec.path)
		}
	}
	// What it may be given: a name, a link to a vouching component, and
	// taking things away.
	if err := c.call(ctx, r, http.MethodPut, "/users/svc1", nil,
		map[string]any{"firstName": "Judge", "attributes": map[string][]string{AccountKindAttribute: {ServiceKind}}}, nil); err != nil {
		t.Errorf("renamed: %v", err)
	}
	if err := c.call(ctx, r, http.MethodPost, linkPath("svc1", VouchingAlias("chaperone")), nil, map[string]any{}, nil); err != nil {
		t.Errorf("linked: %v", err)
	}
	if err := c.call(ctx, r, http.MethodDelete, "/users/svc1", nil, nil, nil); err != nil {
		t.Errorf("removed: %v", err)
	}
	// And a person keeps everything a person is given.
	if err := c.call(ctx, r, http.MethodPut, "/users/ada/execute-actions-email", nil, []string{"UPDATE_PASSWORD"}, nil); err != nil {
		t.Errorf("a person's mail: %v", err)
	}
}
