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

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

func declaredSignUp(t *testing.T, h *harness, tenant string) *gentianov1alpha1.TenantSignUp {
	t.Helper()
	var tn gentianov1alpha1.Tenant
	if err := yaml.Unmarshal([]byte(dt.RemoteFile(t, h.remote, dt.TenantPath(tenant))), &tn); err != nil {
		t.Fatal(err)
	}
	return tn.Spec.SignUp
}

func declaredCommissioners(t *testing.T, h *harness, tenant string) []gentianov1alpha1.TenantComponentRef {
	t.Helper()
	var tn gentianov1alpha1.Tenant
	if err := yaml.Unmarshal([]byte(dt.RemoteFile(t, h.remote, dt.TenantPath(tenant))), &tn); err != nil {
		t.Fatal(err)
	}
	return tn.Spec.AccountCommissioners
}

// The cluster's administrator opens sign-up and names what it gives; the
// tenant's administrator sets how the tenant receives the people who sign
// up. Each is one commit of its own half of spec.signUp, which keeps the
// other half, reads back whole to both, and saving it again is no commit.
func TestASignUpTenantsOptionsAreWrittenByTheirTwoAdministrators(t *testing.T) {
	h := start(t)
	alice := h.token(t, "gentian", "alice")  // the cluster's administrator
	tom := h.token(t, "tenant-demo", "tom") // administers demo
	cluster := "/v1/clusters/" + dt.Cluster + "/tenants/demo/sign-up"
	own := "/v1/tenants/demo/sign-up"

	code, out := h.do(t, "GET", own, tom, "")
	if code != http.StatusOK || out["enabled"] != false || out["admission"] != "open" || out["tenant"] != "demo" {
		t.Fatalf("before: %d %v", code, out)
	}

	grants := `{"enabled": true, "positions": ["all-apps", " all-apps "], "notify": {"component": "leads"},
		"nightlyRemoval": true, "accountCommissioners": [{"tenant": "team", "profile": "commerce"}]}`
	if code, out := h.do(t, "PUT", cluster, alice, grants); code != http.StatusAccepted || out["commit"] == nil {
		t.Fatalf("grants: %d %v", code, out)
	}
	if log := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%B", "main"); !strings.Contains(log, "Open sign-up of tenant demo, giving all-apps, telling leads, removing its visitors every night") {
		t.Fatalf("the commit says:\n%s", log)
	}

	options := `{"admission": "capped", "seats": 50, "approval": {"notify": ["ops@example.com"]},
		"texts": {"queued": {"en": "You are number {position}.", "de": "Sie sind Nummer {position}.", "fr": "  "},
		          "seatReady": {"subject": {"en": "Your seat"}, "body": {"en": "Come in: {link}"}}},
		"consents": [{"id": "terms", "version": "2026-12", "text": {"en": "I agree to the terms."}}],
		"expiry": {"at": "04:30"}, "passwordByLink": true, "home": "https://shop.example.com/account"}`
	before := h.tip(t)
	if code, out := h.do(t, "PUT", own, tom, options); code != http.StatusAccepted {
		t.Fatalf("options: %d %v", code, out)
	}
	if n := len(strings.Fields(dt.Git(t, "", "--git-dir", h.remote, "rev-list", before+"..main"))); n != 1 {
		t.Fatalf("%d commits, want one", n)
	}
	s := declaredSignUp(t, h, "demo")
	if s == nil || !s.Enabled || len(s.Positions) != 1 || s.Notify == nil || s.Notify.Component != "leads" {
		t.Fatalf("the tenant's options took the cluster's half: %+v", s)
	}
	if c := declaredCommissioners(t, h, "demo"); len(c) != 1 || c[0].Tenant != "team" || c[0].Profile != "commerce" {
		t.Fatalf("account commissioners in git: %+v", c)
	}
	// Switching the nightly removal is the cluster's administrators': a
	// tenant's options document that would switch it off is refused.
	off := strings.Replace(options, `"expiry": {"at": "04:30"}, `, "", 1)
	if code, _ := h.do(t, "PUT", own, tom, off); code != http.StatusUnprocessableEntity {
		t.Fatalf("a tenant administrator switched the nightly removal off: %d", code)
	}
	if s.Admission != "capped" || s.Seats != 50 || s.Expiry == nil || s.Expiry.At != "04:30" || !s.PasswordByLink ||
		s.Home != "https://shop.example.com/account" || len(s.Consents) != 1 || s.Texts == nil ||
		s.Texts.Queued["de"] == "" || s.Texts.Queued["fr"] != "" || s.Texts.SeatReady == nil {
		t.Fatalf("in git: %+v", s)
	}

	if code, out := h.do(t, "PUT", own, tom, options); code != http.StatusOK || out["status"] != "unchanged" {
		t.Fatalf("the same options again: %d %v", code, out)
	}
	code, out = h.do(t, "GET", cluster, alice, "")
	if code != http.StatusOK || out["enabled"] != true || out["seats"] != float64(50) {
		t.Fatalf("read back by the cluster's administrator: %d %v", code, out)
	}

	// Closing sign-up keeps the tenant's options.
	if code, out := h.do(t, "PUT", cluster, alice, `{"enabled": false}`); code != http.StatusAccepted {
		t.Fatalf("close: %d %v", code, out)
	}
	if s := declaredSignUp(t, h, "demo"); s == nil || s.Enabled || s.Seats != 50 || s.Notify != nil {
		t.Fatalf("after closing: %+v", s)
	}
	// Emptied by both, the block is gone.
	if code, out := h.do(t, "PUT", own, tom, `{}`); code != http.StatusAccepted {
		t.Fatalf("empty options: %d %v", code, out)
	}
	if s := declaredSignUp(t, h, "demo"); s != nil {
		t.Fatalf("an empty sign-up stays in git: %+v", s)
	}
}

// What either half refuses, and who may not write which: nothing of it is
// committed.
func TestASignUpTenantsOptionsAreRefusedWhereTheClusterWouldRefuseThem(t *testing.T) {
	h := start(t)
	alice := h.token(t, "gentian", "alice")
	tom := h.token(t, "tenant-demo", "tom")
	cluster := "/v1/clusters/" + dt.Cluster + "/tenants/"
	if code, out := h.do(t, "PUT", "/v1/tenants/demo/positions/deputy", tom, `{"roles":[{"role":"admin"}]}`); code != http.StatusAccepted {
		t.Fatalf("an administering position: %d %v", code, out)
	}
	if code, out := h.do(t, "PUT", "/v1/tenants/demo/positions/helper", tom, `{"includes":["deputy"]}`); code != http.StatusAccepted {
		t.Fatalf("a position that includes it: %d %v", code, out)
	}

	before := h.tip(t)
	for name, c := range map[string]struct {
		token, path, body string
		want              int
	}{
		"the tenant's administrators' position": {alice, cluster + "demo/sign-up", `{"enabled": true, "positions": ["tenant-administrator"]}`, http.StatusUnprocessableEntity},
		"the apps' administrators' position":    {alice, cluster + "demo/sign-up", `{"enabled": true, "positions": ["app-administrator"]}`, http.StatusUnprocessableEntity},
		"a position that administers":           {alice, cluster + "demo/sign-up", `{"enabled": true, "positions": ["deputy"]}`, http.StatusUnprocessableEntity},
		"one that includes one":                 {alice, cluster + "demo/sign-up", `{"enabled": true, "positions": ["helper"]}`, http.StatusUnprocessableEntity},
		"a position the tenant has not":         {alice, cluster + "demo/sign-up", `{"enabled": true, "positions": ["ghost"]}`, http.StatusUnprocessableEntity},
		"a component that is no name":           {alice, cluster + "demo/sign-up", `{"enabled": true, "notify": {"component": "Leads!"}}`, http.StatusUnprocessableEntity},
		"the platform tenant":                   {alice, cluster + "platform/sign-up", `{"enabled": true}`, http.StatusUnprocessableEntity},
		"the tenant's administrator opening it": {tom, cluster + "demo/sign-up", `{"enabled": true}`, http.StatusForbidden},
		"the tenant's half giving positions":    {tom, "/v1/tenants/demo/sign-up", `{"positions": ["user"]}`, http.StatusBadRequest},
		"the tenant's half opening it":          {tom, "/v1/tenants/demo/sign-up", `{"enabled": true}`, http.StatusBadRequest},
		"another tenant's administrator":        {h.token(t, "tenant-solo", "tina"), "/v1/tenants/demo/sign-up", `{}`, http.StatusForbidden},
		"capped without seats":                  {tom, "/v1/tenants/demo/sign-up", `{"admission": "capped"}`, http.StatusUnprocessableEntity},
		"an admission that is none":             {tom, "/v1/tenants/demo/sign-up", `{"admission": "lottery"}`, http.StatusUnprocessableEntity},
		"too many seats":                        {tom, "/v1/tenants/demo/sign-up", `{"admission": "capped", "seats": 100001}`, http.StatusUnprocessableEntity},
		"an approver that is no address":        {tom, "/v1/tenants/demo/sign-up", `{"approval": {"notify": ["ops"]}}`, http.StatusUnprocessableEntity},
		"a time that is none":                   {tom, "/v1/tenants/demo/sign-up", `{"expiry": {"at": "25:00"}}`, http.StatusUnprocessableEntity},
		"a home that is not https":              {tom, "/v1/tenants/demo/sign-up", `{"home": "http://shop.example.com"}`, http.StatusUnprocessableEntity},
		"a consent named twice":                 {tom, "/v1/tenants/demo/sign-up", `{"consents": [{"id": "a", "version": "1", "text": {"en": "x"}}, {"id": "a", "version": "2", "text": {"en": "y"}}]}`, http.StatusUnprocessableEntity},
		"a consent without wording":             {tom, "/v1/tenants/demo/sign-up", `{"consents": [{"id": "a", "version": "1", "text": {"en": " "}}]}`, http.StatusUnprocessableEntity},
		"a text in no language":                 {tom, "/v1/tenants/demo/sign-up", `{"texts": {"queued": {"English": "x"}}}`, http.StatusUnprocessableEntity},
	} {
		if code, out := h.do(t, "PUT", c.path, c.token, c.body); code != c.want {
			t.Errorf("%s: %d %v, want %d", name, code, out, c.want)
		}
	}
	if h.tip(t) != before {
		t.Fatal("a refused request committed")
	}
}
