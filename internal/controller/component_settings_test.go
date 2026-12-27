/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// settingsProfile declares one setting of each type that reaches a chart.
func settingsProfile() *gentianov1alpha1.ComponentProfile {
	one, year := int32(1), int32(365)
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "notes"}}
	p.Spec.Settings = []gentianov1alpha1.ProfileSetting{
		{Name: "sharing", Type: gentianov1alpha1.ProfileSettingBoolean, Default: "false", ValuePath: "features.sharing"},
		{Name: "size", Type: gentianov1alpha1.ProfileSettingChoice, Default: "small", ValuePath: "cache.size",
			Options: []gentianov1alpha1.ProfileSettingOption{{Value: "small"}, {Value: "large"}}},
		{Name: "days", Type: gentianov1alpha1.ProfileSettingInteger, Default: "30", Minimum: &one, Maximum: &year, ValuePath: "retention.days"},
	}
	return p
}

func settingsOf(pairs ...string) *gentianov1alpha1.TenantAppConfig {
	c := &gentianov1alpha1.TenantAppConfig{}
	for i := 0; i+1 < len(pairs); i += 2 {
		c.Settings = append(c.Settings, gentianov1alpha1.TenantAppSetting{Name: pairs[i], Value: pairs[i+1]})
	}
	return c
}

// A setting reaches the chart at its path, typed, and a setting nobody set
// has its default there.
func TestSettingsAreLaidAtTheirPathsTyped(t *testing.T) {
	values, ignored := settingValues(settingsProfile(), settingsOf("sharing", "true", "days", "90"))
	want := map[string]interface{}{
		"features":  map[string]interface{}{"sharing": true},
		"cache":     map[string]interface{}{"size": "small"},
		"retention": map[string]interface{}{"days": int64(90)},
	}
	if !reflect.DeepEqual(values, want) || len(ignored) != 0 {
		t.Errorf("values = %#v, ignored = %v", values, ignored)
	}

	// Nothing set: every default, typed as a set value is.
	values, ignored = settingValues(settingsProfile(), nil)
	want = map[string]interface{}{
		"features":  map[string]interface{}{"sharing": false},
		"cache":     map[string]interface{}{"size": "small"},
		"retention": map[string]interface{}{"days": int64(30)},
	}
	if !reflect.DeepEqual(values, want) || len(ignored) != 0 {
		t.Errorf("defaults = %#v, ignored = %v", values, ignored)
	}

	// A profile that declares none lays nothing.
	if values, ignored := settingValues(&gentianov1alpha1.ComponentProfile{}, nil); len(values) != 0 || len(ignored) != 0 {
		t.Errorf("no settings: %v, %v", values, ignored)
	}
}

// A value the declaration does not admit is ignored and the default
// applies, and so is a value of a setting the build does not declare.
func TestAValueTheBuildDoesNotAdmitIsIgnored(t *testing.T) {
	values, ignored := settingValues(settingsProfile(), settingsOf("sharing", "yes", "size", "huge", "days", "900", "gone", "x"))
	want := map[string]interface{}{
		"features":  map[string]interface{}{"sharing": false},
		"cache":     map[string]interface{}{"size": "small"},
		"retention": map[string]interface{}{"days": int64(30)},
	}
	if !reflect.DeepEqual(values, want) {
		t.Errorf("values = %#v", values)
	}
	wantIgnored := []string{
		"days=900 (not a value the setting takes)", "gone (not a setting of this build)",
		"sharing=yes (not a value the setting takes)", "size=huge (not a value the setting takes)",
	}
	if !reflect.DeepEqual(ignored, wantIgnored) {
		t.Errorf("ignored = %v", ignored)
	}
}

// A setting lies over the install's own extraValues and under what the
// operator tells the chart itself.
func TestSettingsLieBetweenTheInstallsValuesAndTheOperators(t *testing.T) {
	config := settingsOf("size", "large")
	config.ExtraValues = &runtime.RawExtension{Raw: []byte(
		`{"cache":{"size":"tiny","ttl":60},"retention":{"days":7},"oidc":{"issuer":"https://elsewhere.example"},"own":"kept"}`)}
	r := &ComponentReconciler{}
	comp := &gentianov1alpha1.Component{}
	comp.Spec.Config = config
	profile := settingsProfile()
	profile.Spec.Settings = append(profile.Spec.Settings, gentianov1alpha1.ProfileSetting{
		Name: "issuer", Type: gentianov1alpha1.ProfileSettingChoice, Default: "a", ValuePath: "oidc.issuer",
		Options: []gentianov1alpha1.ProfileSettingOption{{Value: "a"}, {Value: "b"}},
	})

	operatorValues := r.applySettings(comp, profile)
	// A fact of the operator's at a path a setting names.
	mergeValues(operatorValues, map[string]interface{}{"oidc": map[string]interface{}{"issuer": "https://realm.example"}})
	_, values, err := componentValues(comp.Spec.Config, operatorValues)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{
		"cache":     map[string]interface{}{"size": "large", "ttl": int64(60)}, // the setting, over the install's value
		"retention": map[string]interface{}{"days": int64(30)},                 // the default, over the install's value
		"features":  map[string]interface{}{"sharing": false},
		"oidc":      map[string]interface{}{"issuer": "https://realm.example"}, // the operator's, over the setting
		"own":       "kept",
	}
	if !reflect.DeepEqual(values, want) {
		t.Errorf("values = %#v", values)
	}
}

// What was ignored is reported on the component, once, and not refused.
func TestAnIgnoredValueIsReportedOnce(t *testing.T) {
	events := record.NewFakeRecorder(4)
	r := &ComponentReconciler{Recorder: events}
	comp := &gentianov1alpha1.Component{}
	comp.Spec.Config = settingsOf("days", "900")

	r.applySettings(comp, settingsProfile())
	cond := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionSettingsApplied)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != reasonSettingIgnored ||
		!strings.Contains(cond.Message, "days=900") || !strings.Contains(cond.Message, "The default applies") {
		t.Fatalf("condition = %+v", cond)
	}
	r.applySettings(comp, settingsProfile())
	if len(events.Events) != 1 {
		t.Errorf("events = %d, want one", len(events.Events))
	}

	// Set right, the condition says so; with nothing declared and nothing
	// carried there is none.
	comp.Spec.Config = settingsOf("days", "90")
	r.applySettings(comp, settingsProfile())
	if cond := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionSettingsApplied); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("condition = %+v", cond)
	}
	comp.Spec.Config = nil
	r.applySettings(comp, &gentianov1alpha1.ComponentProfile{})
	if cond := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionSettingsApplied); cond != nil {
		t.Errorf("condition = %+v, want none", cond)
	}
	if len(events.Events) != 1 {
		t.Errorf("events = %d, want one", len(events.Events))
	}
}

// A way goes both ways only while its approval says so and the install's
// administrator does not hold it to one way. The setting never widens an
// approval of the way one way.
func TestAnAdministratorHoldsAnApprovedWayToOneWay(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ns := tenant.NamespaceName()
	liaison := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: liaisonProfile}}
	liaisonComp := installOf(ns, liaisonProfile, gentianov1alpha1.ComponentClassApp)
	bridge := driveBridge("drive")
	bridge.Spec.Bridge.Ways[0].SignIn.OAuth.ScopesBothWays = []string{"offline", "files.write"}
	bridge.Spec.Settings = []gentianov1alpha1.ProfileSetting{
		{Name: "files-direction", Type: gentianov1alpha1.ProfileSettingWayDirection, Way: "files"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		liaison, liaisonComp, bridge, installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: rightsCheckSecretName("drive"), Namespace: ns},
			Data:       map[string][]byte{rightsCheckKeyKey: []byte("the-bridge's-key")},
		},
	).Build()
	both := func(approved gentianov1alpha1.ExposureDirection, setting string) bool {
		t.Helper()
		on := wayApproval("drive", "files")
		on.Direction = approved
		tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{on}
		tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "drive"}}
		if setting != "" {
			tenant.Spec.Apps[0].Config = settingsOf("files-direction", setting)
		}
		out, err := liaisonConsumers(context.Background(), c, liaison, liaisonComp, tenant)
		if err != nil {
			t.Fatal(err)
		}
		drive, _ := out[liaisonConsumersKey].(map[string]interface{})["drive"].(map[string]interface{})
		if drive == nil {
			t.Fatalf("the liaison is not told the bridge: %v", out)
		}
		writes := false
		for _, s := range drive["scopes"].([]interface{}) {
			writes = writes || s == "files.write"
		}
		if goes := drive["both"] != nil; goes != writes {
			t.Fatalf("both = %v and scopes = %v disagree", drive["both"], drive["scopes"])
		}
		return writes
	}
	one, two := gentianov1alpha1.ExposureDirectionOneWay, gentianov1alpha1.ExposureDirectionTwoWay
	for _, tc := range []struct {
		approved gentianov1alpha1.ExposureDirection
		setting  string
		want     bool
	}{
		{two, "", true},         // unset: as approved
		{two, "twoWay", true},   // as approved
		{two, "oneWay", false},  // held to one way
		{two, "sideways", true}, // not a value the setting takes: ignored, as approved
		{one, "", false},
		{one, "oneWay", false},
		{one, "twoWay", false}, // never widens the approval
		{"", "twoWay", false},
	} {
		if got := both(tc.approved, tc.setting); got != tc.want {
			t.Errorf("approved %q, set %q: both ways = %v, want %v", tc.approved, tc.setting, got, tc.want)
		}
	}

	// The Tenant's entry is what counts, before the Component follows it;
	// an install the Tenant names another way is read from its Component.
	comp := installOf(ns, "drive", gentianov1alpha1.ComponentClassBridge)
	comp.Spec.Config = settingsOf("files-direction", "twoWay")
	tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "drive", Config: settingsOf("files-direction", "oneWay")}}
	if got := installConfig(tenant, comp); !bridge.WayHeldOneWay("files", got) {
		t.Errorf("the Tenant's entry is not what is read: %+v", got)
	}
	tenant.Spec.Apps = nil
	if got := installConfig(tenant, comp); got != comp.Spec.Config {
		t.Errorf("the Component's config is not the fallback: %+v", got)
	}
}

// A change of a setting alone is a change to what the liaison is told: it
// is rendered again for it.
func TestAChangeOfASettingRendersTheLiaisonAgain(t *testing.T) {
	with := func(value string) *gentianov1alpha1.Tenant {
		tenant := acmeTenantFixture()
		tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "drive"}}
		if value != "" {
			tenant.Spec.Apps[0].Config = settingsOf("files-direction", value)
		}
		return tenant
	}
	changed := func(before, after string) bool {
		return homeWaysChanged().Update(event.UpdateEvent{ObjectOld: with(before), ObjectNew: with(after)})
	}
	if !changed("", "oneWay") || !changed("oneWay", "twoWay") || !changed("oneWay", "") {
		t.Error("a change of a setting is not taken as a change")
	}
	if changed("oneWay", "oneWay") || changed("", "") {
		t.Error("the same setting is taken as a change")
	}
	if got := installSettings(with("oneWay")); !reflect.DeepEqual(got, []string{"drive/files-direction=oneWay"}) {
		t.Errorf("the settings = %v", got)
	}
}
