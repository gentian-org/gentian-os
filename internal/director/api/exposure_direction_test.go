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

// homeBridgeProfile is a bridge to the home with a way that can go both ways
// (files) and one that cannot (calendars).
func homeBridgeProfile() string {
	return "apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: sync\n" +
		"  labels:\n    gentianos.io/profile-name: sync\nspec:\n  classes: [bridge]\n  launch: none\n" +
		"  trustTier: certified\n  version: \"1.0.0\"\n" +
		"  bridge:\n    ways:\n" +
		"    - {name: files, caller: outside, callee: home, protocol: webdav, speaksAs: person, " +
		"signIn: {oauth: {issuer: \"https://sign-in.example\", scopes: [files.read], scopesBothWays: [files.write]}}}\n" +
		"    - {name: calendars, caller: outside, callee: home, protocol: caldav, speaksAs: person, " +
		"signIn: {oauth: {issuer: \"https://sign-in.example\", scopes: [calendars.read]}}}\n" +
		"    homes:\n" +
		"    - {contract: file-store, endpointKey: homes.files.url, scopeKey: homes.files.scope}\n" +
		"    - {contract: calendar-store, endpointKey: homes.calendars.url, scopeKey: homes.calendars.scope}\n" +
		"  requires:\n    services:\n      vouching: {keys: {}, consent: liaison}\n" +
		"  package:\n    chart: {repository: \"oci://charts.example\", name: sync, version: \"1.0.0\"}\n"
}

// A way of a bridge to the home is listed with the directions it can be
// approved to go, each with the rights a person is asked for and what
// approving it allows. The approver chooses one with the approval: one way
// unless they say otherwise, both ways only where the profile's way names
// the rights to write with. The choice is recorded, named in the commit and
// read back, and an approval sent without it goes one way again.
func TestAWayToTheHomeIsApprovedOneWayOrBothWays(t *testing.T) {
	tenant := dt.TenantYAML("demo") + "  - profile: sync\n  - profile: search\n"
	search := "apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: search\n" +
		"  labels:\n    gentianos.io/profile-name: search\nspec:\n  classes: [bridge]\n  launch: none\n" +
		"  trustTier: certified\n  version: \"1.0.0\"\n" +
		"  bridge:\n    ways:\n" +
		"    - {name: agents, caller: agents, callee: outside, protocol: mcp, speaksAs: tenant, endpoint: {service: search, port: 8765, path: /mcp}}\n" +
		"  package:\n    chart: {repository: \"oci://charts.example\", name: search, version: \"1.0.0\"}\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.CataloguePath("sync.yaml"): homeBridgeProfile(), dt.CataloguePath("search.yaml"): search, dt.TenantPath("demo"): tenant,
		})
	})
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}

	// What each way offers.
	files := entryOf(t, body, "sync", "files")
	if files["kind"] != "bridgeWay" || files["state"] != "requested" || files["direction"] != nil {
		t.Fatalf("files = %v", files)
	}
	offered, _ := files["directions"].([]any)
	if len(offered) != 2 {
		t.Fatalf("files offers %v", files["directions"])
	}
	one, _ := offered[0].(map[string]any)
	two, _ := offered[1].(map[string]any)
	if scopes, _ := one["scopes"].([]any); one["name"] != "oneWay" || len(scopes) != 1 || scopes[0] != "files.read" {
		t.Fatalf("one way = %v", one)
	}
	if scopes, _ := two["scopes"].([]any); two["name"] != "twoWay" || len(scopes) != 1 || scopes[0] != "files.write" {
		t.Fatalf("both ways = %v", two)
	}
	access, _ := one["access"].(string)
	for _, says := range []string{"copies that person's files from there into the tenant's home", "writes nothing back", "files.read"} {
		if !strings.Contains(access, says) {
			t.Errorf("one way: the approver is not told %q: %v", says, access)
		}
	}
	if strings.Contains(access, "files.write") || access != files["access"] {
		t.Errorf("one way: %v; the entry: %v", access, files["access"])
	}
	access, _ = two["access"].(string)
	for _, says := range []string{
		"copies that person's files from there into the tenant's home",
		"also writes back to the person's account at https://sign-in.example what the person creates, changes or deletes in the home",
		"moved to the trash there and is not deleted for good",
		"Events that have attendees, and documents the service converts on the way, are not written back",
		"The rights it asks of each person at the service are: files.write.",
		"Every person who has connected must connect again before anything is written back",
	} {
		if !strings.Contains(access, says) {
			t.Errorf("both ways: the approver is not told %q: %v", says, access)
		}
	}
	if strings.Contains(access, "files.read") || strings.Contains(access, "writes nothing back") {
		t.Errorf("both ways: %v", access)
	}
	calendars := entryOf(t, body, "sync", "calendars")
	if offered, _ := calendars["directions"].([]any); len(offered) != 1 || offered[0].(map[string]any)["name"] != "oneWay" {
		t.Fatalf("calendars offers %v", calendars["directions"])
	}
	if agents := entryOf(t, body, "search", "agents"); agents["directions"] != nil || agents["direction"] != nil {
		t.Fatalf("a way that is none to the home has a direction: %v", agents)
	}

	// What is refused, and that nothing was recorded for it.
	for _, c := range []struct{ path, body, says string }{
		{"sync/files", `{"kind":"bridgeWay","direction":"sideways"}`, "is no direction"},
		{"sync/calendars", `{"kind":"bridgeWay","direction":"twoWay"}`, "can only go one way"},
		{"search/agents", `{"kind":"bridgeWay","direction":"twoWay"}`, "is no way to the home"},
	} {
		code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/"+c.path, tom, c.body)
		if msg, _ := body["error"].(string); code != http.StatusBadRequest || !strings.Contains(msg, c.says) {
			t.Errorf("%s %s: %d %v", c.path, c.body, code, body)
		}
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	for _, e := range [][2]string{{"sync", "files"}, {"sync", "calendars"}, {"search", "agents"}} {
		if got := entryOf(t, body, e[0], e[1]); got["state"] != "requested" {
			t.Fatalf("a refused approval was recorded: %v", got)
		}
	}

	// Approved with no direction named: one way.
	const put = "/v1/tenants/demo/exposures/sync/files"
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"bridgeWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); strings.Contains(file, "direction:") {
		t.Errorf("an approval that names no direction records one:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "sync", "files"); got["state"] != "approved" || got["direction"] != "oneWay" {
		t.Fatalf("after the approval = %v", got)
	}

	// Both ways: recorded, named in the commit, read back.
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"bridgeWay","direction":"twoWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve both ways = %d %v", code, body)
	}
	if message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main"); !strings.Contains(message, "going both ways") {
		t.Errorf("the commit does not name the direction: %q", message)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "exposureName: files\n      kind: bridgeWay\n") ||
		!strings.Contains(file, "      direction: twoWay\n      owner: tom") {
		t.Errorf("the registry lacks the direction:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	got := entryOf(t, body, "sync", "files")
	approval, _ := got["approval"].(map[string]any)
	if got["state"] != "approved" || got["direction"] != "twoWay" || approval["direction"] != "twoWay" || got["access"] != two["access"] {
		t.Fatalf("the approval is read back without its direction: %v", got)
	}
	if other := entryOf(t, body, "sync", "calendars"); other["state"] != "requested" || other["direction"] != nil {
		t.Fatalf("the other way was approved with it: %v", other)
	}

	// Another approval of another entry keeps it: the registry is written
	// whole each time.
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/sync/calendars", tom, `{"kind":"bridgeWay","direction":"oneWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve calendars = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "      direction: twoWay\n      owner: tom") ||
		!strings.Contains(file, "      direction: oneWay\n      owner: tom") {
		t.Errorf("the registry lost a direction:\n%s", file)
	}

	// New terms replace the old: an approval without a direction goes one
	// way.
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"bridgeWay"}`); code != http.StatusAccepted {
		t.Fatalf("review = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); strings.Contains(file, "direction: twoWay") {
		t.Errorf("the direction outlived the approval that dropped it:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "sync", "files"); got["direction"] != "oneWay" || got["access"] != one["access"] {
		t.Fatalf("after the review = %v", got)
	}

	// One way named on a way that is none to the home: nothing to record.
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/search/agents", tom, `{"kind":"bridgeWay","direction":"oneWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve agents = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); strings.Contains(file, "exposureName: agents\n      kind: bridgeWay\n      # Which way") {
		t.Errorf("a direction was recorded for a way that has none:\n%s", file)
	}
}

// A direction is a term of a way to the home alone: on any other kind of
// entry it is refused.
func TestADirectionOnAnotherKindOfEntryIsRefused(t *testing.T) {
	h := startKinds(t, "app", "", nil)
	tom := h.token(t, "tenant-demo", "tom")
	for _, direction := range []string{"oneWay", "twoWay"} {
		code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/shares", tom, `{"direction":"`+direction+`"}`)
		if msg, _ := body["error"].(string); code != http.StatusBadRequest || !strings.Contains(msg, "is no way of a bridge") {
			t.Errorf("%s: %d %v", direction, code, body)
		}
	}
}

// An approval to go both ways holds only while the profile's way names the
// rights to write with: once it does not, the entry reads as going one way,
// and says so.
func TestAnApprovalBothWaysIsHeldToWhatTheProfileDeclares(t *testing.T) {
	tenant := dt.TenantYAML("demo") + "  - profile: sync\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{dt.CataloguePath("sync.yaml"): homeBridgeProfile(), dt.TenantPath("demo"): tenant})
	})
	tom := h.token(t, "tenant-demo", "tom")
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/sync/files", tom, `{"kind":"bridgeWay","direction":"twoWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	dt.Commit(t, h.remote, map[string]string{
		dt.CataloguePath("sync.yaml"): strings.Replace(homeBridgeProfile(), ", scopesBothWays: [files.write]", "", 1),
	})
	_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	got := entryOf(t, body, "sync", "files")
	note, _ := got["note"].(string)
	if offered, _ := got["directions"].([]any); got["state"] != "approved" || got["direction"] != "oneWay" || len(offered) != 1 ||
		!strings.Contains(note, "it goes one way") {
		t.Fatalf("the entry = %v", got)
	}
}
