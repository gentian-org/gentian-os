/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"net/http"
	"testing"
)

// Approving an address, refusing an account and withdrawing an approval are
// the tenant's administrators': the operator is told who decided, and is
// asked nothing for a member or a body that names no address.
func TestATenantsAdministratorsDecideItsSignUps(t *testing.T) {
	op := &requestingOperator{}
	h := startWith(t, op)
	tom, mia := h.token(t, "tenant-demo", "tom"), h.token(t, "tenant-demo", "mia")
	const body = `{"address":"ann@example.org"}`
	for _, verb := range []string{"approve", "refuse", "withdraw"} {
		path := "/v1/tenants/demo/sign-ups/actions/" + verb
		op.asked = nil
		if code, out := h.do(t, "POST", path, mia, body); code != http.StatusForbidden {
			t.Errorf("a member may %s: %d %v", verb, code, out)
		}
		if code, out := h.do(t, "POST", path, tom, `{"address":"ann"}`); code != http.StatusBadRequest {
			t.Errorf("%s without an address: %d %v", verb, code, out)
		}
		if got := op.requests(); len(got) != 0 {
			t.Fatalf("a refused %s reached the operator: %v", verb, got)
		}
		h.do(t, "POST", path, tom, body)
		want := "tom@example.com " + path + " " + body
		if got := op.requests(); len(got) != 1 || got[0] != want {
			t.Errorf("the operator was told %v, want %s", got, want)
		}
	}
}
