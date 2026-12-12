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
)

// A tenant's team is declared by whoever manages its people, as a commit of
// one patch beside the tenant; read back, changed and removed. It holds
// roles on apps, and never admin.
func TestATenantsTeamIsDeclaredAsACommit(t *testing.T) {
	h := startWith(t, nil)
	tom := h.token(t, "tenant-demo", "tom") // administers demo
	base := "/v1/tenants/demo/teams"

	code, body := h.do(t, "GET", base, tom, "")
	if list, _ := body["teams"].([]any); code != http.StatusOK || len(list) != 0 {
		t.Fatalf("before: %d %v", code, body)
	}

	crm := `{"title":"CRM","description":"Looks after the customers.",
		"roles":[{"app":"odoo-sales-ce","role":"salesman"},{"app":"nextcloud","role":"user"},{"app":"nextcloud","role":"user"}]}`
	if code, body := h.do(t, "PUT", base+"/crm", tom, crm); code != http.StatusAccepted {
		t.Fatalf("declared: %d %v", code, body)
	}
	file := h.remoteFile(t, "demo", "teams.yaml")
	for _, want := range []string{"kind: Tenant", "name: demo", "teams:", "- description: Looks after the customers.", "name: crm",
		"title: CRM", "role: salesman", "app: odoo-sales-ce"} {
		if !strings.Contains(file, want) {
			t.Fatalf("teams.yaml lacks %q:\n%s", want, file)
		}
	}
	if strings.Count(file, "app: nextcloud") != 1 {
		t.Errorf("a role named twice is written twice:\n%s", file)
	}
	// Declared again as it is, nothing is committed.
	before := h.tip(t)
	if code, body := h.do(t, "PUT", base+"/crm", tom, crm); code != http.StatusOK || body["status"] != "unchanged" || h.tip(t) != before {
		t.Errorf("declared again: %d %v", code, body)
	}
	if code, body := h.do(t, "PUT", base+"/project-alpine", tom, `{}`); code != http.StatusAccepted {
		t.Fatalf("a second team: %d %v", code, body)
	}
	code, body = h.do(t, "GET", base, tom, "")
	if list, _ := body["teams"].([]any); code != http.StatusOK || len(list) != 2 {
		t.Fatalf("read back: %d %v", code, body)
	}

	// Refused, each for what it is, and nothing committed.
	before = h.tip(t)
	for name, c := range map[string]struct {
		method, path, body string
		want               int
	}{
		"a team that administers an app":  {"PUT", base + "/crm", `{"roles":[{"app":"nextcloud","role":"admin"}]}`, http.StatusUnprocessableEntity},
		"a role on the tenant itself":     {"PUT", base + "/crm", `{"roles":[{"role":"user"}]}`, http.StatusUnprocessableEntity},
		"a name that is none":             {"PUT", base + "/CRM_Team", `{}`, http.StatusUnprocessableEntity},
		"an app that reaches elsewhere":   {"PUT", base + "/ops", `{"roles":[{"app":"../other","role":"user"}]}`, http.StatusUnprocessableEntity},
		"a body that is none":             {"PUT", base + "/ops", `not json`, http.StatusBadRequest},
		"removing one the tenant has not": {"DELETE", base + "/ghost", ``, http.StatusNotFound},
	} {
		if code, body := h.do(t, c.method, c.path, tom, c.body); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, body, c.want)
		}
	}
	if h.tip(t) != before {
		t.Error("a refused declaration was committed")
	}

	// Only whoever manages the tenant's people: not a user of it, not
	// another tenant's administrator.
	for who, token := range map[string]string{"a user": h.token(t, "tenant-demo", "mia"), "another tenant's administrator": h.token(t, "tenant-solo", "tina")} {
		if code, _ := h.do(t, "PUT", base+"/ops", token, `{}`); code != http.StatusForbidden {
			t.Errorf("%s declaring a team: %d, want 403", who, code)
		}
		if code, _ := h.do(t, "GET", base, token, ""); code != http.StatusForbidden {
			t.Errorf("%s reading teams: %d, want 403", who, code)
		}
	}
	if h.tip(t) != before {
		t.Error("a refused caller committed")
	}

	// Removed; the last one takes the patch with it.
	for _, name := range []string{"project-alpine", "crm"} {
		if code, body := h.do(t, "DELETE", base+"/"+name, tom, ""); code != http.StatusAccepted {
			t.Fatalf("remove %s: %d %v", name, code, body)
		}
	}
	if left := h.remoteFile(t, "demo", "teams.yaml"); left != "" {
		t.Errorf("the patch is left with nothing to declare:\n%s", left)
	}
}
