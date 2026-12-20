/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/applifecycle"
)

// mailboxOperator answers whether a tenant has token mailboxes; nil answers
// unavailable, as an operator that does not reconcile tenants does.
type mailboxOperator struct {
	importingOperator
	has *bool
}

func (o *mailboxOperator) Get(ctx context.Context, path string, q url.Values) (int, []byte, error) {
	if strings.HasPrefix(path, "/v1/tenants/") && strings.HasSuffix(path, "/mailboxes") {
		if o.has == nil {
			return http.StatusServiceUnavailable, []byte(`{"error":"this operator does not reconcile tenants"}`), nil
		}
		raw, _ := json.Marshal(applifecycle.MailboxesAnswer{TokenMailboxes: *o.has})
		return http.StatusOK, raw, nil
	}
	return o.importingOperator.Get(ctx, path, q)
}

// mailBridge is an agent bridge that opens the person's mailbox.
func mailBridge(name string) string {
	return profileNamed(name, name) +
		"  bridge: {}\n  requires:\n    services:\n      mail:\n        imap:\n          tokenSignIn: true\n"
}

// In a tenant without mailboxes a token opens, an agent bridge that opens
// mailboxes is said to have nothing to work with, and refused; an app is
// not held to it. With mailboxes, or an operator that cannot say, it installs.
func TestAnAgentBridgeThatOpensMailboxesIsRefusedWhereThereAreNone(t *testing.T) {
	bridge := mailBridge("mailbridge")
	app := profileNamed("plain", "plain")
	src := catalogues(t, served{"gentian": {"mailbridge": bridge, "plain": app}})
	none, some := false, true

	h := startCatalogues(t, src, withOperator(&mailboxOperator{has: &none}))
	tom := h.token(t, "tenant-demo", "tom")
	code, out := h.do(t, "GET", fmt.Sprintf("/v1/tenants/demo/catalogues/gentian/entries/mailbridge/asks?digest=%s", sha(bridge)), tom, "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out["unserved"]), "keeps no mailboxes") {
		t.Fatalf("asks for the bridge = %d %v", code, out)
	}
	code, out = h.do(t, "POST", "/v1/tenants/demo/apps/mailbridge", tom,
		fmt.Sprintf(`{"coordinate":"gentian/mailbridge","digest":%q}`, sha(bridge)))
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "opens the person's mailbox") {
		t.Fatalf("install of the bridge without mailboxes = %d %v", code, out)
	}
	if catalogueHas(t, h, "mailbridge.yaml") {
		t.Fatal("a refused build was materialized")
	}
	code, out = h.do(t, "GET", fmt.Sprintf("/v1/tenants/demo/catalogues/gentian/entries/plain/asks?digest=%s", sha(app)), tom, "")
	if code != http.StatusOK || out["unserved"] != "" {
		t.Fatalf("asks for an app = %d %v", code, out)
	}

	for _, operator := range []*mailboxOperator{{has: &some}, {}} {
		h = startCatalogues(t, src, withOperator(operator))
		code, out = h.do(t, "POST", "/v1/tenants/demo/apps/mailbridge", h.token(t, "tenant-demo", "tom"),
			fmt.Sprintf(`{"coordinate":"gentian/mailbridge","digest":%q}`, sha(bridge)))
		if code != http.StatusAccepted {
			t.Fatalf("install with mailboxes %v = %d %v", operator.has, code, out)
		}
	}
}
