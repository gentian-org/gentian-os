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
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

func sizeRoute(tenant string) string {
	return "/v1/clusters/" + dt.Cluster + "/tenants/" + tenant + "/size"
}

// listedSize is the size the tenant listing states for a tenant.
func listedSize(t *testing.T, h *harness, token, tenant string) string {
	t.Helper()
	_, body := h.do(t, "GET", "/v1/clusters/"+dt.Cluster+"/tenants", token, "")
	for _, item := range body["tenants"].([]any) {
		if m := item.(map[string]any); m["name"] == tenant {
			size, _ := m["size"].(string)
			return size
		}
	}
	t.Fatalf("no tenant %s on the listing", tenant)
	return ""
}

// A tenant's size is the cluster administrator's to set: one commit of the
// manifest, read back on the listing, and taken out again with DELETE. A word
// the Tenant kind does not know is refused, and a tenant's own administrator
// holds nothing over it.
func TestATenantsSizeIsSetByTheClusterAdministrator(t *testing.T) {
	h := start(t)
	alice := h.token(t, "gentian", "alice") // platform administrator

	if code, out := h.do(t, "PUT", sizeRoute("demo"), alice, `{"size":"medium"}`); code != http.StatusAccepted {
		t.Fatalf("set: %d %v", code, out)
	}
	if doc := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")); !strings.Contains(doc+"\n", "\n  size: medium\n") {
		t.Fatalf("the size is not in git:\n%s", doc)
	}
	if got := listedSize(t, h, alice, "demo"); got != "medium" {
		t.Fatalf("the listing says size=%q", got)
	}
	if code, out := h.do(t, "PUT", sizeRoute("demo"), alice, `{"size":"medium"}`); code != http.StatusOK || out["status"] != "unchanged" {
		t.Fatalf("the same size again: %d %v", code, out)
	}
	if code, _ := h.do(t, "PUT", sizeRoute("demo"), alice, `{"size":"huge"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("an unknown size was accepted: %d", code)
	}
	if code, _ := h.do(t, "PUT", sizeRoute("demo"), alice, `{}`); code != http.StatusBadRequest {
		t.Fatalf("an empty body was accepted: %d", code)
	}
	tina := h.token(t, "tenant-solo", "tina")
	if code, _ := h.do(t, "PUT", sizeRoute("demo"), tina, `{"size":"large"}`); code != http.StatusForbidden {
		t.Fatalf("a tenant admin set a tenant's size: %d", code)
	}
	if code, _ := h.do(t, "DELETE", sizeRoute("demo"), tina, ""); code != http.StatusForbidden {
		t.Fatalf("a tenant admin cleared a tenant's size: %d", code)
	}
	if code, out := h.do(t, "DELETE", sizeRoute("demo"), alice, ""); code != http.StatusAccepted {
		t.Fatalf("clear: %d %v", code, out)
	}
	if doc := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")); strings.Contains(doc, "size:") {
		t.Fatalf("the size is still in git:\n%s", doc)
	}
	if got := listedSize(t, h, alice, "demo"); got != "" {
		t.Fatalf("the listing still says size=%q", got)
	}
}
