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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The route answers what TokenMailboxes says, a tenant the cluster lacks as
// not found, a name that is no tenant's as a bad request, and an operator
// without the answer as unavailable.
func TestTheMailboxRouteAnswersPerTenant(t *testing.T) {
	h := &HTTPServer{TokenMailboxes: func(_ context.Context, tenant string) (bool, error) {
		switch tenant {
		case "acme":
			return true, nil
		case "gone":
			return false, ErrNoSuchTenant
		}
		return false, nil
	}}
	ask := func(h *HTTPServer, tenant string) (int, MailboxesAnswer) {
		req := httptest.NewRequest(http.MethodGet, "/v1/tenants/"+tenant+"/mailboxes", nil)
		req.SetPathValue("tenant", tenant)
		rec := httptest.NewRecorder()
		h.handleMailboxes(rec, req)
		var out MailboxesAnswer
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, out := ask(h, "acme"); code != http.StatusOK || !out.TokenMailboxes {
		t.Fatalf("acme: %d %v", code, out)
	}
	if code, out := ask(h, "demo"); code != http.StatusOK || out.TokenMailboxes {
		t.Fatalf("demo: %d %v", code, out)
	}
	if code, _ := ask(h, "gone"); code != http.StatusNotFound {
		t.Fatalf("gone: %d", code)
	}
	if code, _ := ask(h, "Not_A_Name"); code != http.StatusBadRequest {
		t.Fatalf("bad name: %d", code)
	}
	if code, _ := ask(&HTTPServer{}, "acme"); code != http.StatusServiceUnavailable {
		t.Fatalf("no answer: %d", code)
	}
}
