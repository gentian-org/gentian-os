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
	"slices"
	"testing"
	"time"
)

// A commissioned account is made with the address as its login, confirmed,
// with no password and the step to set one; the link it is handed sets the
// password and ends signed in, lives as long as asked, and names the
// client and the landing.
func TestACommissionedAccountIsConfirmedAndHandedALink(t *testing.T) {
	f, srv := newFake(t)
	c := clientFor(t, srv, StaticSource{"customers": {Realm: "customers", ClientID: "a", ClientSecret: "s"}})
	r, _ := c.Realm("customers")

	made, err := c.CommissionAccount(context.Background(), r, Commission{
		Email: " Ada@Example.com ", ClientID: "gentian-edge-customers", RedirectURI: "https://customers.example/", Lifespan: 15 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if made.Person.ID != "abc123" || made.Person.Username != "ada@example.com" || made.Link == "" || made.ExpiresAt == 0 {
		t.Fatalf("made: %+v", made)
	}
	creates := f.callsTo(http.MethodPost, "/admin/realms/customers/users")
	if len(creates) != 1 {
		t.Fatalf("creates: %+v", creates)
	}
	var user map[string]any
	_ = json.Unmarshal([]byte(creates[0].body), &user)
	if user["username"] != "ada@example.com" || user["email"] != "ada@example.com" || user["emailVerified"] != true ||
		user["enabled"] != true || user["credentials"] != nil {
		t.Fatalf("the account: %v", user)
	}
	links := f.callsTo(http.MethodPost, "/gentian-activation/users/abc123/link")
	if len(links) != 1 {
		t.Fatalf("links: %+v", links)
	}
	var link struct {
		Actions     []string `json:"actions"`
		Lifespan    int      `json:"lifespan"`
		ClientID    string   `json:"clientId"`
		RedirectURI string   `json:"redirectUri"`
	}
	_ = json.Unmarshal([]byte(links[0].body), &link)
	if !slices.Equal(link.Actions, []string{"UPDATE_PASSWORD", SignInAfterLink}) || link.Lifespan != 900 ||
		link.ClientID != "gentian-edge-customers" || link.RedirectURI != "https://customers.example/" {
		t.Fatalf("the link was asked for with %+v", link)
	}
	if len(f.callsTo(http.MethodPut, "/execute-actions-email")) != 0 {
		t.Fatal("a commissioned account is mailed nothing")
	}
}

// An address an account has, as its address or as its login, is not taken
// over: nothing is made and no link is asked for.
func TestACommissionedAccountTakesNoAddressOver(t *testing.T) {
	for name, existing := range map[string]userRep{
		"as its address": {ID: "u1", Username: "ada@customers.example", Email: "ada@example.com", Enabled: true},
		"as its login":   {ID: "u2", Username: "ada@example.com", Enabled: true},
	} {
		f, srv := newFake(t)
		f.users["customers"] = []userRep{existing}
		c := clientFor(t, srv, StaticSource{"customers": {Realm: "customers", ClientID: "a", ClientSecret: "s"}})
		r, _ := c.Realm("customers")
		_, err := c.CommissionAccount(context.Background(), r, Commission{Email: "ADA@example.com"})
		if !errors.Is(err, ErrConflict) {
			t.Errorf("%s: %v, want ErrConflict", name, err)
		}
		if n := len(f.callsTo(http.MethodPost, "/users")) + len(f.callsTo(http.MethodPost, "/link")); n != 0 {
			t.Errorf("%s: %d writes", name, n)
		}
	}
}
