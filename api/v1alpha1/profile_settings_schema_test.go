/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A profile declares the choices a tenant's administrator makes for an
// install of it. These are the rules a declaration carries at admission,
// per type.
func TestProfileSettingRules(t *testing.T) {
	v := loadCRD(t, "gentianos.io_componentprofiles.yaml")
	app := profileHead + "  classes: [app]\n  launch: none\n  trustTier: certified\n"
	setting := func(rest string) string {
		return "  settings:\n  - {name: s, displayName: A setting, description: Says what it implies., " + rest + "}\n"
	}
	options := "options: [{value: small, displayName: Small}, {value: large, displayName: Large, description: Uses more memory.}]"

	for _, c := range []struct{ name, spec, want string }{
		{"a boolean", setting("type: boolean, default: \"false\", valuePath: features.sharing"), ""},
		{"a choice", setting("type: choice, default: small, valuePath: cache.size, " + options), ""},
		{"an integer", setting("type: integer, default: \"30\", minimum: 1, maximum: 365, valuePath: retention.days"), ""},
		{"an integer below zero", setting("type: integer, default: \"-1\", minimum: -5, maximum: 0, valuePath: offset"), ""},

		{"a setting that says nothing of what it implies",
			"  settings:\n  - {name: s, displayName: A setting, type: boolean, default: \"true\", valuePath: a.b}\n", "description"},
		{"a name that is no label", "  settings:\n  - {name: Sharing_On, displayName: A, description: B., type: boolean, default: \"true\", valuePath: a.b}\n", "should match"},
		{"a type that is none", setting("type: text, default: x, valuePath: a.b"), "Unsupported value"},

		{"a boolean with no default", setting("type: boolean, valuePath: a.b"), "default is what applies while nobody set"},
		{"a boolean whose default is neither", setting("type: boolean, default: \"yes\", valuePath: a.b"), "the default of a boolean is true or false"},
		{"a boolean with no path", setting("type: boolean, default: \"true\""), "valuePath is where the chart is told"},
		{"a boolean with a path that is none", setting("type: boolean, default: \"true\", valuePath: \"a..b\""), "should match"},
		{"a boolean with options", setting("type: boolean, default: \"true\", valuePath: a.b, " + options), "present exactly for that type"},
		{"a boolean with bounds", setting("type: boolean, default: \"true\", valuePath: a.b, minimum: 0, maximum: 1"), "bound a setting of type integer"},

		{"a choice with no options", setting("type: choice, default: small, valuePath: a.b"), "options are the choices"},
		{"a choice of one", setting("type: choice, default: small, valuePath: a.b, options: [{value: small, displayName: Small}]"), "should have at least 2 items"},
		{"a choice whose default is no option", setting("type: choice, default: medium, valuePath: a.b, " + options), "the value of one of its options"},
		{"a choice with a value that needs quoting", setting("type: choice, default: small, valuePath: a.b, options: [{value: small, displayName: Small}, {value: \"a b\", displayName: Odd}]"), "should match"},

		{"an integer with no bounds", setting("type: integer, default: \"3\", valuePath: a.b"), "bound a setting of type integer"},
		{"an integer with one bound", setting("type: integer, default: \"3\", minimum: 1, valuePath: a.b"), "bound a setting of type integer"},
		{"an integer whose bounds cross", setting("type: integer, default: \"3\", minimum: 5, maximum: 1, valuePath: a.b"), "minimum not above maximum"},
		{"an integer whose default is out of range", setting("type: integer, default: \"400\", minimum: 1, maximum: 365, valuePath: a.b"), "a whole number between minimum and maximum"},
		{"an integer whose default is no number", setting("type: integer, default: many, minimum: 1, maximum: 365, valuePath: a.b"), "a whole number between minimum and maximum"},

		{"a direction on what is no bridge", setting("type: wayDirection, way: files"), "names a way to the home that can go both ways"},
	} {
		expect(t, c.name, v.check(t, app+c.spec, ""), c.want)
	}

	// The direction of a way is a setting of a bridge to the home.
	bridgeHead := `
apiVersion: gentianos.io/v1alpha1
kind: ComponentProfile
metadata: {name: x}
spec:
  version: "1.0.0"
  classes: [bridge]
  launch: none
  trustTier: certified
  package: {chart: {repository: "oci://charts.example", name: sync, version: "1.0.0"}}
  requires:
    services:
      vouching: {keys: {}, consent: liaison}
  bridge:
    homes:
    - {contract: file-store, endpointKey: homes.files.url, scopeKey: homes.files.scope}
    - {contract: calendar-store, endpointKey: homes.calendars.url, scopeKey: homes.calendars.scope}
    ways:
    - {name: files, caller: outside, callee: home, protocol: webdav, speaksAs: person, signIn: {oauth: {issuer: "https://sign-in.example", scopes: [files.read], scopesBothWays: [files.write]}}}
    - {name: calendars, caller: outside, callee: home, protocol: caldav, speaksAs: person, signIn: {oauth: {issuer: "https://sign-in.example", scopes: [calendars.read]}}}
`
	for _, c := range []struct{ name, spec, want string }{
		{"the direction of a way that can go both ways", setting("type: wayDirection, way: files"), ""},
		{"the direction of a way that goes one way only", setting("type: wayDirection, way: calendars"), "names a way to the home that can go both ways"},
		{"the direction of a way the bridge has not", setting("type: wayDirection, way: contacts"), "names a way to the home that can go both ways"},
		{"a direction with no way", setting("type: wayDirection"), "way names the way"},
		{"a direction with a default", setting("type: wayDirection, way: files, default: oneWay"), "absent for a wayDirection, which is as approved until set"},
		{"a direction with a path", setting("type: wayDirection, way: files, valuePath: sync.direction"), "absent for a wayDirection, which reaches no chart"},
		{"a boolean that names a way", setting("type: boolean, default: \"true\", valuePath: a.b, way: files"), "present exactly for that type"},
	} {
		expect(t, c.name, v.check(t, bridgeHead+c.spec, ""), c.want)
	}

	// Sixteen at most, and the rules stay within what a schema may spend.
	var many strings.Builder
	many.WriteString("  settings:\n")
	for i := 0; i < v1alpha1.MaxProfileSettings; i++ {
		fmt.Fprintf(&many, "  - {name: s%d, displayName: A, description: B., type: choice, default: small, valuePath: a.s%d, %s}\n", i, i, options)
	}
	expect(t, "sixteen settings", v.check(t, app+many.String(), ""), "")
	many.WriteString("  - {name: more, displayName: A, description: B., type: boolean, default: \"true\", valuePath: a.more}\n")
	expect(t, "seventeen settings", v.check(t, app+many.String(), ""), "must have at most 16 items")
}

// What an administrator set travels on the install: on the Tenant's entry
// and on the Component made from it.
func TestInstallSettingValueRules(t *testing.T) {
	tv := loadCRD(t, "gentianos.io_tenants.yaml")
	tenant := func(settings string) string {
		return "apiVersion: gentianos.io/v1alpha1\nkind: Tenant\nmetadata: {name: acme}\nspec:\n  displayName: Acme\n" +
			"  apps:\n  - profile: sync\n    config:\n      settings: " + settings + "\n"
	}
	for _, c := range []struct{ name, settings, want string }{
		{"values by name", "[{name: sharing, value: \"true\"}, {name: files-direction, value: oneWay}]", ""},
		{"a value that is empty", "[{name: sharing, value: \"\"}]", "value"},
		{"a name that is no label", "[{name: Sharing, value: \"true\"}]", "should match"},
	} {
		expect(t, c.name, tv.check(t, tenant(c.settings), ""), c.want)
	}
}

func TestProfileSettingValues(t *testing.T) {
	one, year := int32(1), int32(365)
	boolean := &v1alpha1.ProfileSetting{Name: "sharing", Type: v1alpha1.ProfileSettingBoolean, Default: "false", ValuePath: "a.b"}
	choice := &v1alpha1.ProfileSetting{Name: "size", Type: v1alpha1.ProfileSettingChoice, Default: "small", ValuePath: "a.c",
		Options: []v1alpha1.ProfileSettingOption{{Value: "small"}, {Value: "large"}}}
	integer := &v1alpha1.ProfileSetting{Name: "days", Type: v1alpha1.ProfileSettingInteger, Default: "30", Minimum: &one, Maximum: &year, ValuePath: "a.d"}
	direction := &v1alpha1.ProfileSetting{Name: "files-direction", Type: v1alpha1.ProfileSettingWayDirection, Way: "files"}

	for _, c := range []struct {
		setting *v1alpha1.ProfileSetting
		value   string
		admits  bool
		typed   interface{}
	}{
		{boolean, "true", true, true}, {boolean, "false", true, false}, {boolean, "yes", false, nil}, {boolean, "", false, nil},
		{choice, "large", true, "large"}, {choice, "medium", false, nil},
		{integer, "1", true, int64(1)}, {integer, "365", true, int64(365)}, {integer, "0", false, nil}, {integer, "366", false, nil},
		{integer, "07", false, nil}, {integer, "+7", false, nil}, {integer, "seven", false, nil}, {integer, "99999999999", false, nil},
		{direction, "oneWay", true, "oneWay"}, {direction, "twoWay", true, "twoWay"}, {direction, "bothWays", false, nil},
	} {
		if got := c.setting.Admits(c.value); got != c.admits {
			t.Errorf("%s admits %q: got %v, want %v", c.setting.Name, c.value, got, c.admits)
		}
		if c.admits {
			if got := c.setting.Typed(c.value); got != c.typed {
				t.Errorf("%s typed %q: got %#v, want %#v", c.setting.Name, c.value, got, c.typed)
			}
		}
	}

	config := &v1alpha1.TenantAppConfig{Settings: []v1alpha1.TenantAppSetting{
		{Name: "sharing", Value: "true"}, {Name: "days", Value: "900"},
	}}
	for _, c := range []struct {
		setting *v1alpha1.ProfileSetting
		want    string
		ignored bool
	}{
		{boolean, "true", false}, // set and admitted
		{integer, "30", true},    // set and not admitted: the default
		{choice, "small", false}, // not set: the default
		{direction, "", false},   // not set: as approved
	} {
		got, ignored := c.setting.EffectiveSetting(config)
		if got != c.want || ignored != c.ignored {
			t.Errorf("%s: got %q (ignored %v), want %q (ignored %v)", c.setting.Name, got, ignored, c.want, c.ignored)
		}
	}
	if got, ignored := boolean.EffectiveSetting(nil); got != "false" || ignored {
		t.Errorf("no config: got %q (ignored %v), want the default", got, ignored)
	}

	// Only oneWay, for the way the setting names, holds a way.
	profile := &v1alpha1.ComponentProfile{}
	profile.Spec.Settings = []v1alpha1.ProfileSetting{*boolean, *direction}
	held := func(way, value string) bool {
		var c *v1alpha1.TenantAppConfig
		if value != "" {
			c = &v1alpha1.TenantAppConfig{Settings: []v1alpha1.TenantAppSetting{{Name: "files-direction", Value: value}}}
		}
		return profile.WayHeldOneWay(way, c)
	}
	if !held("files", "oneWay") {
		t.Error("oneWay should hold the way the setting names")
	}
	if held("files", "twoWay") || held("files", "") || held("files", "sideways") || held("calendars", "oneWay") {
		t.Error("only oneWay, for the way the setting names, holds a way")
	}
	if profile.Setting("sharing") == nil || profile.Setting("none") != nil {
		t.Error("Setting finds a declared setting by name, and nothing else")
	}
}
