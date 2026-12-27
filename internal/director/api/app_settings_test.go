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

// notesWithSettings is an app that declares one setting of each type that
// reaches its chart.
func notesWithSettings() string {
	return dt.ProfileYAML("notes") +
		"  launch: none\n" +
		"  package:\n    chart: {repository: \"oci://charts.example\", name: notes, version: \"1.0.0\"}\n" +
		"  settings:\n" +
		"  - {name: sharing, displayName: Sharing by link, description: Lets people share a note with anyone who has its link., type: boolean, default: \"false\", valuePath: features.sharing}\n" +
		"  - name: size\n    displayName: Cache size\n    description: How much memory the cache takes.\n    type: choice\n    default: small\n    valuePath: cache.size\n" +
		"    options:\n    - {value: small, displayName: Small}\n    - {value: large, displayName: Large, description: Takes four times the memory.}\n" +
		"  - {name: days, displayName: Days kept, description: How long a deleted note stays in the trash., type: integer, default: \"30\", minimum: 1, maximum: 365, valuePath: retention.days}\n"
}

func settingsPath(tenant, app string) string {
	return "/v1/tenants/" + tenant + "/apps/" + app + "/settings"
}

func settingOf(t *testing.T, body map[string]any, name string) map[string]any {
	t.Helper()
	list, _ := body["settings"].([]any)
	for _, s := range list {
		if m, _ := s.(map[string]any); m["name"] == name {
			return m
		}
	}
	t.Fatalf("no setting %s in %v", name, body)
	return nil
}

func tenantFileOf(t *testing.T, h *harness, tenant string) *gentianov1alpha1.Tenant {
	t.Helper()
	out := &gentianov1alpha1.Tenant{}
	if err := yaml.UnmarshalStrict([]byte(dt.RemoteFile(t, h.remote, dt.TenantPath(tenant))), out); err != nil {
		t.Fatalf("the manifest is no Tenant: %v", err)
	}
	return out
}

// An installed app's settings are listed as its profile declares them, with
// what the administrator set and what applies; a value is held to the
// declaration, a request is applied whole or not at all, and what is written
// is the Tenant's entry.
func TestAnAdministratorSetsAnInstalledAppsSettings(t *testing.T) {
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.CataloguePath("notes.yaml"): notesWithSettings(),
			dt.TenantPath("demo"):          dt.TenantYAML("demo") + "  - profile: notes\n",
		})
	})
	tom := h.token(t, "tenant-demo", "tom") // administers demo
	mia := h.token(t, "tenant-demo", "mia") // a member

	// Declared and unset: every default.
	code, body := h.do(t, "GET", settingsPath("demo", "notes"), tom, "")
	if list, _ := body["settings"].([]any); code != http.StatusOK || len(list) != 3 {
		t.Fatalf("GET = %d %v", code, body)
	}
	sharing := settingOf(t, body, "sharing")
	if sharing["displayName"] != "Sharing by link" || sharing["type"] != "boolean" || sharing["default"] != "false" ||
		sharing["effective"] != "false" || !strings.Contains(sharing["description"].(string), "anyone who has its link") {
		t.Fatalf("sharing = %v", sharing)
	}
	for _, absent := range []string{"value", "options", "minimum", "maximum", "way", "approved"} {
		if _, has := sharing[absent]; has {
			t.Errorf("sharing carries %s: %v", absent, sharing)
		}
	}
	size := settingOf(t, body, "size")
	options, _ := size["options"].([]any)
	if len(options) != 2 || options[1].(map[string]any)["value"] != "large" || options[1].(map[string]any)["displayName"] != "Large" ||
		options[1].(map[string]any)["description"] != "Takes four times the memory." || size["effective"] != "small" {
		t.Fatalf("size = %v", size)
	}
	if days := settingOf(t, body, "days"); days["minimum"] != float64(1) || days["maximum"] != float64(365) || days["effective"] != "30" {
		t.Fatalf("days = %v", days)
	}

	// A member reads them and does not set them.
	if code, _ := h.do(t, "GET", settingsPath("demo", "notes"), mia, ""); code != http.StatusOK {
		t.Fatalf("a member's GET = %d", code)
	}
	if code, _ := h.do(t, "PUT", settingsPath("demo", "notes"), mia, `{"values":{"sharing":"true"}}`); code != http.StatusForbidden {
		t.Fatalf("a member's PUT = %d", code)
	}

	// What is refused, whole: nothing of a request with one bad value is
	// written.
	tip := dt.Git(t, "", "--git-dir", h.remote, "rev-parse", "main")
	for _, c := range []struct{ body, says string }{
		{``, "body must be"},
		{`{}`, "body must be"},
		{`{"values":{}}`, "body must be"},
		{`{"values":{"sharing":true}}`, "body must be"},
		{`{"settings":{"sharing":"true"}}`, "body must be"},
		{`{"values":{"colour":"red"}}`, "notes has no setting colour"},
		{`{"values":{"colour":null}}`, "notes has no setting colour"},
		{`{"values":{"sharing":"yes"}}`, "it takes true or false"},
		{`{"values":{"size":"huge"}}`, "it takes one of small, large"},
		{`{"values":{"days":"900"}}`, "it takes a whole number from 1 to 365"},
		{`{"values":{"days":"seven"}}`, "it takes a whole number from 1 to 365"},
		{`{"values":{"sharing":"true","days":"90","size":"huge"}}`, "is no value of setting size"},
	} {
		code, body := h.do(t, "PUT", settingsPath("demo", "notes"), tom, c.body)
		if msg, _ := body["error"].(string); code != http.StatusBadRequest || !strings.Contains(msg, c.says) {
			t.Errorf("%s: %d %v", c.body, code, body)
		}
	}
	if dt.Git(t, "", "--git-dir", h.remote, "rev-parse", "main") != tip {
		t.Fatal("a refused request was written")
	}
	if code, body := h.do(t, "PUT", settingsPath("demo", "wiki"), tom, `{"values":{"sharing":"true"}}`); code != http.StatusNotFound {
		t.Fatalf("an app that is not installed: %d %v", code, body)
	}
	if code, body := h.do(t, "GET", settingsPath("demo", "wiki"), tom, ""); code != http.StatusNotFound {
		t.Fatalf("an app that is not installed: %d %v", code, body)
	}

	// Set: one commit, named for what it sets, and the Tenant's entry.
	code, body = h.do(t, "PUT", settingsPath("demo", "notes"), tom, `{"values":{"sharing":"true","days":"90"}}`)
	if code != http.StatusAccepted || body["status"] != "updated" || body["commit"] == nil {
		t.Fatalf("PUT = %d %v", code, body)
	}
	if message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main"); !strings.Contains(message, "feat(demo): set days=90, sharing=true of notes (via ") {
		t.Errorf("the commit = %q", message)
	}
	tenant := tenantFileOf(t, h, "demo")
	if len(tenant.Spec.Apps) != 2 || tenant.Spec.Apps[0].Config != nil || tenant.Spec.Apps[1].Profile != "notes" {
		t.Fatalf("the manifest's apps = %+v", tenant.Spec.Apps)
	}
	if v, ok := tenant.Spec.Apps[1].Config.SettingValue("sharing"); !ok || v != "true" {
		t.Fatalf("the entry = %+v", tenant.Spec.Apps[1].Config)
	}
	if v, ok := tenant.Spec.Apps[1].Config.SettingValue("days"); !ok || v != "90" || len(tenant.Spec.Apps[1].Config.Settings) != 2 {
		t.Fatalf("the entry = %+v", tenant.Spec.Apps[1].Config)
	}
	_, body = h.do(t, "GET", settingsPath("demo", "notes"), tom, "")
	if s := settingOf(t, body, "sharing"); s["value"] != "true" || s["effective"] != "true" || s["default"] != "false" {
		t.Fatalf("sharing = %v", s)
	}
	if s := settingOf(t, body, "days"); s["value"] != "90" || s["effective"] != "90" {
		t.Fatalf("days = %v", s)
	}
	if s := settingOf(t, body, "size"); s["value"] != nil || s["effective"] != "small" {
		t.Fatalf("size = %v", s)
	}

	// The same again changes nothing; null puts a setting back to its
	// default and leaves the others.
	if code, body := h.do(t, "PUT", settingsPath("demo", "notes"), tom, `{"values":{"sharing":"true"}}`); code != http.StatusOK || body["status"] != "no_change" {
		t.Fatalf("the same again = %d %v", code, body)
	}
	if code, body := h.do(t, "PUT", settingsPath("demo", "notes"), tom, `{"values":{"sharing":null,"size":"large"}}`); code != http.StatusAccepted {
		t.Fatalf("PUT = %d %v", code, body)
	}
	_, body = h.do(t, "GET", settingsPath("demo", "notes"), tom, "")
	if s := settingOf(t, body, "sharing"); s["value"] != nil || s["effective"] != "false" {
		t.Fatalf("sharing = %v", s)
	}
	if settingOf(t, body, "size")["value"] != "large" || settingOf(t, body, "days")["value"] != "90" {
		t.Fatalf("the others = %v", body)
	}

	// A value the installed build no longer admits is shown as set, with
	// the default as what applies, and may be removed although the build
	// declares no such setting.
	dt.Commit(t, h.remote, map[string]string{
		dt.CataloguePath("notes.yaml"): strings.Replace(strings.Replace(notesWithSettings(), "maximum: 365", "maximum: 60", 1),
			"    - {value: large, displayName: Large, description: Takes four times the memory.}\n", "    - {value: medium, displayName: Medium}\n", 1),
		dt.TenantPath("demo"): strings.TrimRight(dt.RemoteFile(t, h.remote, dt.TenantPath("demo")), "\n") + "\n      - name: gone\n        value: \"x\"\n",
	})
	_, body = h.do(t, "GET", settingsPath("demo", "notes"), tom, "")
	if s := settingOf(t, body, "days"); s["value"] != "90" || s["effective"] != "30" {
		t.Fatalf("days = %v", s)
	}
	if s := settingOf(t, body, "size"); s["value"] != "large" || s["effective"] != "small" {
		t.Fatalf("size = %v", s)
	}
	if code, body := h.do(t, "PUT", settingsPath("demo", "notes"), tom, `{"values":{"gone":null,"days":null,"size":null}}`); code != http.StatusAccepted {
		t.Fatalf("PUT = %d %v", code, body)
	}
	if file := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")); strings.Contains(file, "config") || strings.Contains(file, "settings") {
		t.Fatalf("the manifest keeps a leftover:\n%s", file)
	}

	// An app whose profile declares none has none, and takes none.
	code, body = h.do(t, "GET", settingsPath("demo", "nextcloud"), tom, "")
	if list, ok := body["settings"].([]any); code != http.StatusOK || !ok || len(list) != 0 {
		t.Fatalf("GET = %d %v", code, body)
	}
	if code, body := h.do(t, "PUT", settingsPath("demo", "nextcloud"), tom, `{"values":{"sharing":"true"}}`); code != http.StatusBadRequest {
		t.Fatalf("PUT = %d %v", code, body)
	}
}

// The direction of a way to the home is a setting of the bridge's install:
// its administrator holds a way approved both ways to one way, and cannot
// have a way approved one way go both. The approver's list says which.
func TestAnAdministratorHoldsAWayToOneWay(t *testing.T) {
	profile := homeBridgeProfile() +
		"  settings:\n" +
		"  - {name: files-direction, displayName: Files, description: Whether changes made in the home are written back., type: wayDirection, way: files}\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.CataloguePath("sync.yaml"): profile, dt.TenantPath("demo"): dt.TenantYAML("demo") + "  - profile: sync\n",
		})
	})
	tom := h.token(t, "tenant-demo", "tom")
	direction := func() map[string]any {
		t.Helper()
		code, body := h.do(t, "GET", settingsPath("demo", "sync"), tom, "")
		if code != http.StatusOK {
			t.Fatalf("GET = %d %v", code, body)
		}
		return settingOf(t, body, "files-direction")
	}
	set := func(value string) {
		t.Helper()
		if code, body := h.do(t, "PUT", settingsPath("demo", "sync"), tom, `{"values":{"files-direction":`+value+`}}`); code != http.StatusAccepted {
			t.Fatalf("PUT %s = %d %v", value, code, body)
		}
	}
	approve := func(direction string) {
		t.Helper()
		if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/sync/files", tom, `{"kind":"bridgeWay","direction":"`+direction+`"}`); code != http.StatusAccepted {
			t.Fatalf("approve %s = %d %v", direction, code, body)
		}
	}
	listed := func() map[string]any {
		t.Helper()
		_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
		return entryOf(t, body, "sync", "files")
	}

	// Not approved: nothing goes, whatever is set.
	if s := direction(); s["type"] != "wayDirection" || s["way"] != "files" || s["approved"] != "" || s["effective"] != "" || s["value"] != nil || s["default"] != nil {
		t.Fatalf("not approved = %v", s)
	}
	if code, body := h.do(t, "PUT", settingsPath("demo", "sync"), tom, `{"values":{"files-direction":"sideways"}}`); code != http.StatusBadRequest ||
		!strings.Contains(body["error"].(string), "it takes oneWay or twoWay") {
		t.Fatalf("PUT = %d %v", code, body)
	}

	// Approved one way: the setting cannot widen it.
	approve("oneWay")
	set(`"twoWay"`)
	if s := direction(); s["approved"] != "oneWay" || s["value"] != "twoWay" || s["effective"] != "oneWay" {
		t.Fatalf("approved one way, set both = %v", s)
	}
	if e := listed(); e["direction"] != "oneWay" {
		t.Fatalf("the entry = %v", e)
	}

	// Approved both ways: as approved while unset or set to twoWay, one
	// way while held, and the approver's list says why.
	approve("twoWay")
	if s := direction(); s["approved"] != "twoWay" || s["effective"] != "twoWay" {
		t.Fatalf("approved both, set both = %v", s)
	}
	set(`null`)
	if s := direction(); s["approved"] != "twoWay" || s["value"] != nil || s["effective"] != "twoWay" {
		t.Fatalf("approved both, unset = %v", s)
	}
	if e := listed(); e["direction"] != "twoWay" {
		t.Fatalf("the entry = %v", e)
	}
	set(`"oneWay"`)
	if s := direction(); s["approved"] != "twoWay" || s["value"] != "oneWay" || s["effective"] != "oneWay" {
		t.Fatalf("approved both, held = %v", s)
	}
	e := listed()
	note, _ := e["note"].(string)
	approval, _ := e["approval"].(map[string]any)
	access, _ := e["access"].(string)
	if e["direction"] != "oneWay" || approval["direction"] != "twoWay" || !strings.Contains(note, "a setting of the app") ||
		!strings.Contains(note, "it goes one way") || !strings.Contains(access, "writes nothing back") {
		t.Fatalf("the entry = %v", e)
	}
}
