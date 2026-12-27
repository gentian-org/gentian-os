/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// An installed app's settings are the choices its profile declares for a
// tenant's administrator (ComponentProfile.spec.settings): the one part of
// what a component runs with that an administrator sets without a commit of
// their own. The profile says what may be chosen and what each choice
// implies; the director holds a value to that declaration and writes it to
// the app's entry of the tenant's manifest (gitops, app_settings.go), from
// where the operator lays it into the chart's values.
//
// A setting of type wayDirection is not a chart value: it holds a way to
// the home the perimeter approver has go both ways to one way. It never
// widens an approval, which is why it is the administrator's to set and not
// the approver's.

// appSetting is one setting of an installed app: what the profile declares,
// what the administrator set, and what applies.
type appSetting struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	// Description says what the choice implies.
	Description string `json:"description"`
	// Type is boolean, choice, integer or wayDirection.
	Type string `json:"type"`
	// Default is what applies while nobody set a value. A wayDirection has
	// none: unset, the way goes as approved.
	Default string             `json:"default,omitempty"`
	Options []appSettingOption `json:"options,omitempty"`
	Minimum *int32             `json:"minimum,omitempty"`
	Maximum *int32             `json:"maximum,omitempty"`
	// Way is the way to the home a wayDirection holds.
	Way string `json:"way,omitempty"`
	// Value is what the administrator set, absent while nobody did. It is
	// given as set, also where the installed build does not admit it.
	Value *string `json:"value,omitempty"`
	// Effective is what applies: the value where the setting admits it,
	// the default otherwise. For a wayDirection it is the direction the
	// way goes -- twoWay only while the approval says so and the setting
	// does not hold it to oneWay -- and "" while the way is not approved.
	Effective string `json:"effective"`
	// Approved is, for a wayDirection alone, the direction the way's
	// approval gives it: oneWay, twoWay, or "" while the way is not
	// approved. A way approved oneWay goes one way whatever is set here.
	Approved *string `json:"approved,omitempty"`
}

// appSettingOption is one value of a choice.
type appSettingOption struct {
	Value       string `json:"value"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
}

// settingsConfig is a manifest entry's settings as the install's config.
func settingsConfig(values map[string]string) *gentianov1alpha1.TenantAppConfig {
	if len(values) == 0 {
		return nil
	}
	config := &gentianov1alpha1.TenantAppConfig{}
	for name, value := range values {
		config.Settings = append(config.Settings, gentianov1alpha1.TenantAppSetting{Name: name, Value: value})
	}
	sort.Slice(config.Settings, func(i, j int) bool { return config.Settings[i].Name < config.Settings[j].Name })
	return config
}

// settingsProfile reads what an installed app's entry carries and what its
// profile declares. It writes the refusal and answers false for an app the
// tenant does not have; the profile is nil where the repository holds none
// that reads.
func (s *Server) settingsProfile(w http.ResponseWriter, r *http.Request, tenant, profile string) (map[string]string, *gentianov1alpha1.ComponentProfile, bool) {
	all, err := s.cfg.Repo.AppSettings(r.Context(), tenant)
	if err != nil {
		s.repoError(w, r, err)
		return nil, nil, false
	}
	set, installed := all[profile]
	if !installed {
		s.fail(w, r, http.StatusNotFound, "app not installed")
		return nil, nil, false
	}
	definition, err := s.cfg.Repo.ProfileDefinition(r.Context(), profile)
	if err != nil && !errors.Is(err, gitops.ErrProfileUnreadable) {
		s.repoError(w, r, err)
		return nil, nil, false
	}
	return set, definition, true
}

// approvedDirection is the direction the tenant's approval gives a way of
// an install now, held to what the profile declares: oneWay, twoWay, or ""
// for a way that is not approved.
func (s *Server) approvedDirection(ctx context.Context, tenant, install string, profile *gentianov1alpha1.ComponentProfile, way string) (string, error) {
	published, err := s.cfg.Repo.TenantExposures(ctx, tenant)
	if err != nil {
		return "", err
	}
	approvals := make([]gentianov1alpha1.TenantExposure, 0, len(published))
	for _, e := range published {
		approvals = append(approvals, registryEntry(e))
	}
	now := time.Now()
	w := profile.BridgeWay(way)
	switch {
	case w == nil || !w.HomeWay() || !profile.BridgeWayApproved(install, way, approvals, now):
		return "", nil
	case profile.BridgeWayBothWays(install, way, approvals, now):
		return gitops.DirectionTwoWay, nil
	}
	return gitops.DirectionOneWay, nil
}

// appSettings answers the settings of an installed app.
func (s *Server) appSettings(w http.ResponseWriter, r *http.Request, _ call) {
	tenant, install := r.PathValue("t"), r.PathValue("p")
	set, profile, ok := s.settingsProfile(w, r, tenant, install)
	if !ok {
		return
	}
	out := []appSetting{}
	if profile == nil {
		s.json(w, http.StatusOK, map[string]any{"settings": out})
		return
	}
	config := settingsConfig(set)
	for i := range profile.Spec.Settings {
		d := &profile.Spec.Settings[i]
		entry := appSetting{
			Name: d.Name, DisplayName: d.DisplayName, Description: d.Description, Type: string(d.Type),
			Default: d.Default, Minimum: d.Minimum, Maximum: d.Maximum, Way: d.Way,
		}
		for _, o := range d.Options {
			entry.Options = append(entry.Options, appSettingOption{Value: o.Value, DisplayName: o.DisplayName, Description: o.Description})
		}
		if value, carried := set[d.Name]; carried {
			entry.Value = &value
		}
		entry.Effective, _ = d.EffectiveSetting(config)
		if d.Type == gentianov1alpha1.ProfileSettingWayDirection {
			approved, err := s.approvedDirection(r.Context(), tenant, install, profile, d.Way)
			if err != nil {
				s.repoError(w, r, err)
				return
			}
			entry.Approved = &approved
			entry.Effective = approved
			if approved == gitops.DirectionTwoWay && profile.WayHeldOneWay(d.Way, config) {
				entry.Effective = gitops.DirectionOneWay
			}
		}
		out = append(out, entry)
	}
	s.json(w, http.StatusOK, map[string]any{"settings": out})
}

// setAppSettings sets and removes values of an installed app's settings:
// all of the request or none of it.
func (s *Server) setAppSettings(w http.ResponseWriter, r *http.Request, c call) {
	tenant, install := r.PathValue("t"), r.PathValue("p")
	var body struct {
		Values map[string]*string `json:"values"`
	}
	if err := decode(r, &body); err != nil || len(body.Values) == 0 {
		s.fail(w, r, http.StatusBadRequest,
			`body must be {"values": {"<setting>": "<value>"}}, with null in place of a value to put a setting back to its default`)
		return
	}
	carried, profile, ok := s.settingsProfile(w, r, tenant, install)
	if !ok {
		return
	}
	names := make([]string, 0, len(body.Values))
	for name := range body.Values {
		names = append(names, name)
	}
	sort.Strings(names)
	set, unset := map[string]string{}, []string{}
	for _, name := range names {
		value := body.Values[name]
		declared := profile.Setting(name)
		if value == nil {
			// A value the entry still carries for a setting the build no
			// longer declares may be removed.
			if _, has := carried[name]; declared == nil && !has {
				s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
					"%s has no setting %s. Nothing was changed", install, name))
				return
			}
			unset = append(unset, name)
			continue
		}
		if declared == nil {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"%s has no setting %s. Nothing was changed", install, name))
			return
		}
		if !declared.Admits(*value) {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"%q is no value of setting %s of %s: it takes %s. Nothing was changed", *value, name, install, settingTakes(declared)))
			return
		}
		set[name] = *value
	}
	res, err := s.cfg.Repo.SetAppSettings(r.Context(), tenant, install, set, unset, c.meta)
	if errors.Is(err, gitops.ErrConfigForm) {
		s.fail(w, r, http.StatusConflict, err.Error())
		return
	}
	if res.Status == "not_installed" && err == nil {
		s.fail(w, r, http.StatusNotFound, "app not installed")
		return
	}
	s.written(w, r, res, err)
}

// settingTakes says which values a setting takes, for a refusal.
func settingTakes(d *gentianov1alpha1.ProfileSetting) string {
	switch d.Type {
	case gentianov1alpha1.ProfileSettingBoolean:
		return "true or false"
	case gentianov1alpha1.ProfileSettingChoice:
		values := make([]string, 0, len(d.Options))
		for _, o := range d.Options {
			values = append(values, o.Value)
		}
		return "one of " + strings.Join(values, ", ")
	case gentianov1alpha1.ProfileSettingInteger:
		if d.Minimum != nil && d.Maximum != nil {
			return fmt.Sprintf("a whole number from %d to %d", *d.Minimum, *d.Maximum)
		}
		return "a whole number"
	case gentianov1alpha1.ProfileSettingWayDirection:
		return gitops.DirectionOneWay + " or " + gitops.DirectionTwoWay
	}
	return "no value"
}
