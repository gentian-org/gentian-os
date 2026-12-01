/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeSignUps struct{ decided []string }

func (f *fakeSignUps) List(context.Context, string) ([]WaitingSignUp, error) {
	return []WaitingSignUp{{Address: "a@example.test", State: "pending"}}, nil
}

func (f *fakeSignUps) Decide(_ context.Context, tenant, address string, approve bool) error {
	if address == "nobody@example.test" {
		return fmt.Errorf("%w: %s", ErrSignUpNotWaiting, address)
	}
	f.decided = append(f.decided, fmt.Sprintf("%s %s %v", tenant, address, approve))
	return nil
}

// The director lists a tenant's waiting accounts and relays decisions; an
// address that does not wait is 404, a body without an address 400, and an
// operator that admits no sign-ups says so.
func TestTheDirectorListsAndDecidesWaitingSignUps(t *testing.T) {
	_, auth := cluster()
	f := &fakeSignUps{}
	mux := (&HTTPServer{Auth: auth, SignUps: f}).routes()
	call := func(method, path, body string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer director")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := call("GET", "/v1/tenants/demo/sign-ups", ""); code != http.StatusOK || !strings.Contains(body, "a@example.test") {
		t.Fatalf("list: %d %s", code, body)
	}
	if code, _ := call("POST", "/v1/tenants/demo/sign-ups/actions/approve", `{"address":"a@example.test"}`); code != http.StatusOK {
		t.Fatalf("approve: %d", code)
	}
	if code, _ := call("POST", "/v1/tenants/demo/sign-ups/actions/refuse", `{"address":"b@example.test"}`); code != http.StatusOK {
		t.Fatalf("refuse: %d", code)
	}
	if len(f.decided) != 2 || f.decided[0] != "demo a@example.test true" || f.decided[1] != "demo b@example.test false" {
		t.Fatalf("decided = %v", f.decided)
	}
	if code, _ := call("POST", "/v1/tenants/demo/sign-ups/actions/approve", `{"address":"nobody@example.test"}`); code != http.StatusNotFound {
		t.Errorf("an address that does not wait: %d", code)
	}
	if code, _ := call("POST", "/v1/tenants/demo/sign-ups/actions/approve", `{}`); code != http.StatusBadRequest {
		t.Errorf("no address: %d", code)
	}
	none := (&HTTPServer{Auth: auth}).routes()
	r := httptest.NewRequest("GET", "/v1/tenants/demo/sign-ups", nil)
	r.Header.Set("Authorization", "Bearer director")
	w := httptest.NewRecorder()
	none.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("an operator without admission answered %d", w.Code)
	}
}
