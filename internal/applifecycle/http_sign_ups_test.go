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

func (f *fakeSignUps) List(context.Context, string) (SignUpList, error) {
	return SignUpList{Admission: "approval", SignUps: []WaitingSignUp{{Address: "a@example.test", State: "pending"}},
		Approved: []ApprovedSignUp{{Address: "c@example.test", By: "boss"}}}, nil
}

func (f *fakeSignUps) Approve(_ context.Context, tenant, address, by string) (bool, error) {
	if address == "full@example.test" {
		return false, ErrApprovedSignUpsFull
	}
	f.decided = append(f.decided, fmt.Sprintf("approve %s %s %s", tenant, address, by))
	return address == "a@example.test", nil
}

func (f *fakeSignUps) Refuse(_ context.Context, tenant, address string) error {
	if address == "nobody@example.test" {
		return fmt.Errorf("%w: %s", ErrSignUpNotWaiting, address)
	}
	f.decided = append(f.decided, fmt.Sprintf("refuse %s %s", tenant, address))
	return nil
}

func (f *fakeSignUps) Withdraw(_ context.Context, tenant, address string) error {
	if address == "nobody@example.test" {
		return ErrSignUpNotApproved
	}
	f.decided = append(f.decided, fmt.Sprintf("withdraw %s %s", tenant, address))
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
	if code, body := call("GET", "/v1/tenants/demo/sign-ups", ""); code != http.StatusOK ||
		!strings.Contains(body, "a@example.test") || !strings.Contains(body, "c@example.test") || !strings.Contains(body, `"admission":"approval"`) {
		t.Fatalf("list: %d %s", code, body)
	}
	const actions = "/v1/tenants/demo/sign-ups/actions/"
	for _, c := range []struct {
		verb, body string
		code       int
		says       string
	}{
		{"approve", `{"address":"a@example.test"}`, http.StatusOK, `"waited":true`},
		{"approve", `{"address":" b@example.test "}`, http.StatusOK, `"waited":false`},
		{"refuse", `{"address":"b@example.test"}`, http.StatusOK, `"approved":false`},
		{"withdraw", `{"address":"c@example.test"}`, http.StatusOK, `"approved":false`},
		{"approve", `{"address":"full@example.test"}`, http.StatusConflict, "full"},
		{"refuse", `{"address":"nobody@example.test"}`, http.StatusNotFound, ""},
		{"withdraw", `{"address":"nobody@example.test"}`, http.StatusNotFound, ""},
		{"approve", `{}`, http.StatusBadRequest, ""},
		{"approve", `{"address":"two@example.test, more@example.test"}`, http.StatusBadRequest, ""},
	} {
		if code, body := call("POST", actions+c.verb, c.body); code != c.code || !strings.Contains(body, c.says) {
			t.Errorf("%s %s: %d %s", c.verb, c.body, code, body)
		}
	}
	want := "approve demo a@example.test app-lifecycle-api|approve demo b@example.test app-lifecycle-api|refuse demo b@example.test|withdraw demo c@example.test"
	if got := strings.Join(f.decided, "|"); got != want {
		t.Fatalf("decided = %v", got)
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
