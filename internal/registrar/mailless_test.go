/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar_test

import (
	"net/http"
	"testing"
)

// A realm that cannot mail still invites people completely: the invitation is
// a link shown to whoever invited them, and what they hold is given as usual.
func TestAnInvitationThatCannotBeMailedIsShownAsALink(t *testing.T) {
	f := newFakeIdentity("demo")
	f.mailFails = true
	h := startWithIdentity(t, f)
	tok := h.token(t, "tenant-demo", "tom")

	status, body := h.do(t, http.MethodPost, "/v1/tenants/demo/actions/invite-person", tok,
		`{"email":"eve@example.com","requireTotp":true}`)
	if status != http.StatusAccepted {
		t.Fatalf("invite: %d %v", status, body)
	}
	if mailed, _ := body["mailed"].(bool); mailed {
		t.Errorf("reported as mailed: %v", body)
	}
	if link, _ := body["link"].(string); link != "https://id.example/link?key=new" {
		t.Errorf("link = %q, want the shown invitation link", link)
	}
	if exp, _ := body["expiresAt"].(float64); exp != 7 {
		t.Errorf("expiresAt = %v, want the link's expiry", body["expiresAt"])
	}
	if positions, _ := body["positions"].([]any); len(positions) == 0 {
		t.Errorf("the person was given nothing although the invitation went on: %v", body)
	}
	if _, ok := body["warning"].(string); !ok {
		t.Errorf("no word on why the mail did not go: %v", body)
	}
}

// A mailed invitation carries no link: nobody but the person sees it.
func TestAMailedInvitationShowsNoLink(t *testing.T) {
	f := newFakeIdentity("demo")
	h := startWithIdentity(t, f)
	status, body := h.do(t, http.MethodPost, "/v1/tenants/demo/actions/invite-person",
		h.token(t, "tenant-demo", "tom"), `{"email":"eve@example.com"}`)
	if status != http.StatusAccepted {
		t.Fatalf("invite: %d %v", status, body)
	}
	if _, ok := body["link"]; ok {
		t.Errorf("a mailed invitation showed its link: %v", body)
	}
}

// A fresh link is shown for somebody who has not set a password, and refused
// for somebody who has: that would let an administrator choose the password
// of an account in use.
func TestAFreshInvitationLinkOnlyBeforeAPasswordIsSet(t *testing.T) {
	f := newFakeIdentity("demo")
	h := startWithIdentity(t, f)
	tok := h.token(t, "tenant-demo", "tom")

	status, body := h.do(t, http.MethodPost, "/v1/tenants/demo/actions/show-invitation-link", tok, `{"person":"u1"}`)
	if status != http.StatusOK {
		t.Fatalf("pending person: %d %v", status, body)
	}
	if link, _ := body["link"].(string); link == "" {
		t.Errorf("no link: %v", body)
	}

	f.withPassword = map[string]bool{"u1": true}
	status, body = h.do(t, http.MethodPost, "/v1/tenants/demo/actions/show-invitation-link", tok, `{"person":"u1"}`)
	if status != http.StatusConflict {
		t.Errorf("person with a password: %d %v, want 409", status, body)
	}
	if _, ok := body["link"]; ok {
		t.Errorf("a link was shown for an account in use: %v", body)
	}

	status, body = h.do(t, http.MethodPost, "/v1/tenants/demo/actions/show-invitation-link", tok, `{"person":"nobody"}`)
	if status != http.StatusNotFound {
		t.Errorf("unknown person: %d %v, want 404", status, body)
	}
}
