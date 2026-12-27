/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// The settings are written by a line editor into a file Argo CD applies, so
// every case reads the whole document back as the Tenant it is.

func tenantOf(t *testing.T, text string) *gentianov1alpha1.Tenant {
	t.Helper()
	tenant := &gentianov1alpha1.Tenant{}
	if err := yaml.UnmarshalStrict([]byte(text), tenant); err != nil {
		t.Fatalf("result is not a Tenant: %v\n---\n%s", err, text)
	}
	return tenant
}

func rewritten(t *testing.T, text, profile string, settings map[string]string) string {
	t.Helper()
	out, ok, err := rewriteAppSettings(strings.Split(text, "\n"), profile, settings)
	if err != nil || !ok {
		t.Fatalf("rewrite: ok=%v err=%v", ok, err)
	}
	return out
}

func settingsIn(tenant *gentianov1alpha1.Tenant, profile string) map[string]string {
	out := map[string]string{}
	for _, app := range tenant.Spec.Apps {
		if app.Profile == profile && app.Config != nil {
			for _, s := range app.Config.Settings {
				out[s.Name] = s.Value
			}
		}
	}
	return out
}

func TestSettingsAreWrittenToABareEntryAndReadBack(t *testing.T) {
	want := map[string]string{"sharing": "true", "days": "90", "size": "large", "offset": "-1", "files-direction": "oneWay"}
	out := rewritten(t, baseTenant, "nextcloud-base-ce", want)
	tenant := tenantOf(t, out)
	if got := settingsIn(tenant, "nextcloud-base-ce"); !reflect.DeepEqual(got, want) {
		t.Fatalf("settings = %v\n%s", got, out)
	}
	if len(tenant.Spec.Apps) != 2 || tenant.Spec.Apps[1].Profile != "xwiki-ce" || tenant.Spec.Apps[1].Config != nil {
		t.Fatalf("sibling entry was modified:\n%s", out)
	}
	// Every value is a string on the line, whatever it looks like.
	if !strings.Contains(out, `value: "true"`) || !strings.Contains(out, `value: "90"`) {
		t.Fatalf("values are not quoted:\n%s", out)
	}
	if got, installed, err := appSettingsOf(out, "nextcloud-base-ce"); err != nil || !installed || !reflect.DeepEqual(got, want) {
		t.Fatalf("read back = %v, %v, %v", got, installed, err)
	}
	// The last entry of the file, too, and the file still ends in one newline.
	out = rewritten(t, baseTenant, "xwiki-ce", map[string]string{"sharing": "false"})
	if got := settingsIn(tenantOf(t, out), "xwiki-ce"); !reflect.DeepEqual(got, map[string]string{"sharing": "false"}) {
		t.Fatalf("settings = %v\n%s", got, out)
	}
	if !strings.HasSuffix(out, "\"\n") || strings.Contains(out, "\n\n") {
		t.Fatalf("the file's end changed shape:\n%q", out)
	}
}

func TestSettingsReplaceRatherThanAccumulateAndClearWithTheirConfig(t *testing.T) {
	once := rewritten(t, baseTenant, "nextcloud-base-ce", map[string]string{"sharing": "true", "days": "90"})
	twice := rewritten(t, once, "nextcloud-base-ce", map[string]string{"days": "30"})
	if got := settingsIn(tenantOf(t, twice), "nextcloud-base-ce"); !reflect.DeepEqual(got, map[string]string{"days": "30"}) {
		t.Fatalf("settings = %v\n%s", got, twice)
	}
	if strings.Count(twice, "settings:") != 1 || strings.Count(twice, "config:") != 1 {
		t.Fatalf("a block was left behind:\n%s", twice)
	}
	// None left: the config the settings were alone in goes with them, and
	// the file is as it was.
	if cleared := rewritten(t, twice, "nextcloud-base-ce", nil); cleared != baseTenant {
		t.Fatalf("clearing left:\n%s", cleared)
	}
}

// What a person wrote under the entry's config stays as written, comments
// and all: only the settings are the editor's.
func TestSettingsLeaveTheRestOfAHandWrittenConfig(t *testing.T) {
	const hand = `apiVersion: gentianos.io/v1alpha1
kind: Tenant
metadata:
  name: demo
spec:
  displayName: Demo
  apps:
  - profile: nextcloud-base-ce
    # Sized for the autumn intake.
    config:
      replicas: 2
      settings:
      - name: sharing
        value: "false"
      - name: days
        value: "7"
      extraValues:
        # The upload limit, agreed with the school.
        php:
          uploadLimit: 2G
    addons:
    - nextcloud-mail-ce

  - profile: xwiki-ce
    config:
        settings: [{name: size, value: small}]
  quotas:
    cpu: "4"
`
	out := rewritten(t, hand, "nextcloud-base-ce", map[string]string{"sharing": "true"})
	tenant := tenantOf(t, out)
	app := tenant.Spec.Apps[0]
	if got := settingsIn(tenant, "nextcloud-base-ce"); !reflect.DeepEqual(got, map[string]string{"sharing": "true"}) {
		t.Fatalf("settings = %v\n%s", got, out)
	}
	if app.Config.Replicas == nil || *app.Config.Replicas != 2 || !strings.Contains(string(app.Config.ExtraValues.Raw), `"uploadLimit":"2G"`) ||
		len(app.Addons) != 1 {
		t.Fatalf("the rest of the entry changed: %+v\n%s", app, out)
	}
	for _, kept := range []string{"# Sized for the autumn intake.", "# The upload limit, agreed with the school.", "    addons:\n    - nextcloud-mail-ce\n\n  - profile: xwiki-ce"} {
		if !strings.Contains(out, kept) {
			t.Fatalf("%q was lost:\n%s", kept, out)
		}
	}
	if got := settingsIn(tenant, "xwiki-ce"); !reflect.DeepEqual(got, map[string]string{"size": "small"}) {
		t.Fatalf("sibling settings = %v", got)
	}

	// Cleared: the config keeps what a person wrote in it.
	out = rewritten(t, hand, "nextcloud-base-ce", nil)
	tenant = tenantOf(t, out)
	if len(settingsIn(tenant, "nextcloud-base-ce")) != 0 || tenant.Spec.Apps[0].Config == nil || *tenant.Spec.Apps[0].Config.Replicas != 2 {
		t.Fatalf("clearing took more than the settings:\n%s", out)
	}

	// A list on the key's own line, at another indent, is replaced whole;
	// what follows the app list is untouched.
	out = rewritten(t, hand, "xwiki-ce", map[string]string{"size": "large", "sharing": "true"})
	tenant = tenantOf(t, out)
	if got := settingsIn(tenant, "xwiki-ce"); !reflect.DeepEqual(got, map[string]string{"size": "large", "sharing": "true"}) {
		t.Fatalf("settings = %v\n%s", got, out)
	}
	if strings.Count(out, "settings:") != 2 || !strings.Contains(out, "  quotas:\n    cpu: \"4\"\n") {
		t.Fatalf("the file changed shape:\n%s", out)
	}
	if got := settingsIn(tenant, "nextcloud-base-ce"); len(got) != 2 {
		t.Fatalf("sibling settings = %v", got)
	}
}

func TestAConfigOnOneLineIsNotEdited(t *testing.T) {
	braces := strings.Replace(baseTenant, "  - profile: xwiki-ce\n", "  - profile: xwiki-ce\n    config: {replicas: 2}\n", 1)
	if _, _, err := rewriteAppSettings(strings.Split(braces, "\n"), "xwiki-ce", map[string]string{"sharing": "true"}); !errors.Is(err, ErrConfigForm) {
		t.Fatalf("err = %v", err)
	}
	// One that says nothing is a block's head.
	empty := strings.Replace(baseTenant, "  - profile: xwiki-ce\n", "  - profile: xwiki-ce\n    config: {}\n", 1)
	out := rewritten(t, empty, "xwiki-ce", map[string]string{"sharing": "true"})
	if got := settingsIn(tenantOf(t, out), "xwiki-ce"); !reflect.DeepEqual(got, map[string]string{"sharing": "true"}) {
		t.Fatalf("settings = %v\n%s", got, out)
	}
	if _, ok, err := rewriteAppSettings(strings.Split(baseTenant, "\n"), "absent", map[string]string{"a": "b"}); ok || err != nil {
		t.Fatalf("an app that is not installed: ok=%v err=%v", ok, err)
	}
}
