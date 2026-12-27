/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A profile declares the choices a tenant's administrator makes for an
// install of it (api/v1alpha1, ProfileSetting), and the install carries what
// the administrator chose (spec.config.settings). The operator reads the
// install's values against the declaration of the build it runs:
//
//   - a boolean, a choice and an integer are laid into the chart's values at
//     the setting's valuePath, typed, and a setting nobody set has its
//     default there: over the profile's extraValues and sizes and over the
//     install's own extraValues, under what the operator tells the chart
//     itself, which a setting cannot override;
//   - a wayDirection reaches no chart: it holds a way to the home to one way
//     where the liaison is told the bridge's ways (liaison_consumers.go);
//   - a value the declaration does not admit, and a value of a setting the
//     build does not declare, is ignored and the default applies. It is
//     reported, not refused: the component runs.

// ConditionSettingsApplied is whether every value the install carries for a
// setting is one the installed build admits. Absent for a component whose
// profile declares no setting and whose install carries no value.
const ConditionSettingsApplied = "SettingsApplied"

// reasonSettingIgnored is the reason of the condition, and of the event,
// while a carried value is ignored.
const reasonSettingIgnored = "ValueIgnored"

// settingValues are the chart values of a profile's settings for an install:
// each boolean, choice and integer at its valuePath, at the install's value
// where the setting admits it and at the default otherwise. ignored names
// what the install carries and the profile does not admit, sorted.
func settingValues(profile *gentianov1alpha1.ComponentProfile, config *gentianov1alpha1.TenantAppConfig) (values map[string]interface{}, ignored []string) {
	values = map[string]interface{}{}
	for i := range profile.Spec.Settings {
		s := &profile.Spec.Settings[i]
		value, refused := s.EffectiveSetting(config)
		if refused {
			set, _ := config.SettingValue(s.Name)
			ignored = append(ignored, fmt.Sprintf("%s=%s (not a value the setting takes)", s.Name, set))
		}
		// A default the declaration itself does not admit is laid nowhere:
		// the schema refuses one, and a chart is not told what its profile
		// rules out.
		if s.ValuePath == "" || !s.Admits(value) {
			continue
		}
		setPath(values, s.ValuePath, s.Typed(value))
	}
	if config != nil {
		for _, set := range config.Settings {
			if profile.Setting(set.Name) == nil {
				ignored = append(ignored, fmt.Sprintf("%s (not a setting of this build)", set.Name))
			}
		}
	}
	sort.Strings(ignored)
	return values, ignored
}

// applySettings answers the chart values of the component's settings and
// records, as a condition, whether a carried value was ignored. A placed
// component's configuration is the platform's: its settings have their
// defaults.
func (r *ComponentReconciler) applySettings(comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile) map[string]interface{} {
	config := comp.Spec.Config
	if operatorPlaced(profile) {
		config = nil
	}
	values, ignored := settingValues(profile, config)
	if len(profile.Spec.Settings) == 0 && len(ignored) == 0 {
		apimeta.RemoveStatusCondition(&comp.Status.Conditions, ConditionSettingsApplied)
		return values
	}
	cond := metav1.Condition{
		Type: ConditionSettingsApplied, Status: metav1.ConditionTrue, Reason: "Applied",
		Message: "every setting has the value the install carries, or its default", ObservedGeneration: comp.Generation,
	}
	if len(ignored) > 0 {
		cond.Status, cond.Reason = metav1.ConditionFalse, reasonSettingIgnored
		cond.Message = "ignored: " + strings.Join(ignored, ", ") + ". The default applies. Reported, not refused: the component runs"
	}
	before := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionSettingsApplied)
	changed := before == nil || before.Status != cond.Status || before.Message != cond.Message
	apimeta.SetStatusCondition(&comp.Status.Conditions, cond)
	if changed && cond.Status == metav1.ConditionFalse && r.Recorder != nil {
		r.Recorder.Event(comp, corev1.EventTypeWarning, reasonSettingIgnored, cond.Message)
	}
	return values
}

// installConfig is the configuration of a tenant's install as the Tenant
// states it, which is where an administrator's change lands first, and as
// the Component carries it for an install the Tenant names another way.
func installConfig(tenant *gentianov1alpha1.Tenant, comp *gentianov1alpha1.Component) *gentianov1alpha1.TenantAppConfig {
	if tenant != nil {
		for i := range tenant.Spec.Apps {
			if tenant.Spec.Apps[i].Profile == comp.Name {
				return tenant.Spec.Apps[i].Config
			}
		}
	}
	return comp.Spec.Config
}

// installSettings are the values a tenant's installs carry for their
// settings, as far as what the liaison is told turns on them: which setting
// of which install, at which value.
func installSettings(tenant *gentianov1alpha1.Tenant) []string {
	var out []string
	for i := range tenant.Spec.Apps {
		app := &tenant.Spec.Apps[i]
		if app.Config == nil {
			continue
		}
		for _, s := range app.Config.Settings {
			out = append(out, app.Profile+"/"+s.Name+"="+s.Value)
		}
	}
	sort.Strings(out)
	return out
}
