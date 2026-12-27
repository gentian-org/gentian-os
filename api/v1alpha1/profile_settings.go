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

package v1alpha1

import (
	"strconv"
)

// MaxProfileSettings is how many settings a profile declares, and how many
// values an install carries, at most.
const MaxProfileSettings = 16

// ProfileSettingType is the kind of choice a setting is.
// +kubebuilder:validation:Enum=boolean;choice;integer;wayDirection
type ProfileSettingType string

const (
	// ProfileSettingBoolean is on or off: the chart is told true or false.
	ProfileSettingBoolean ProfileSettingType = "boolean"
	// ProfileSettingChoice is one of the options the setting names: the
	// chart is told the option's value, as a string.
	ProfileSettingChoice ProfileSettingType = "choice"
	// ProfileSettingInteger is a whole number between minimum and maximum:
	// the chart is told the number.
	ProfileSettingInteger ProfileSettingType = "integer"
	// ProfileSettingWayDirection is the direction of a way to the home that
	// can go both ways: oneWay or twoWay. The chart is told nothing; the
	// platform holds the way to it.
	ProfileSettingWayDirection ProfileSettingType = "wayDirection"
)

// ProfileSetting is one choice a tenant's administrator makes for an install
// of the profile, in the tenant's Admin Console and without a commit of
// their own. The profile declares what may be chosen and what each choice
// implies; the install carries the value (Tenant.spec.apps[].config.settings).
//
// A boolean, a choice and an integer are laid into the chart's values at
// valuePath, typed: over the profile's extraValues and sizes and over the
// install's own extraValues, under what the platform sets itself. A setting
// nobody set has its default there. A wayDirection reaches no chart: it
// holds a way to the home the approver has go both ways to one way, and
// never widens an approval of the way one way.
//
// A value the declaration does not admit -- of a setting the build no longer
// declares, or outside its options or range -- is ignored, and the default
// applies.
// +kubebuilder:validation:XValidation:rule="(self.type == 'choice') == has(self.options)",message="options are the choices of a setting of type choice: present exactly for that type"
// +kubebuilder:validation:XValidation:rule="self.type == 'integer' ? (has(self.minimum) && has(self.maximum) && self.minimum <= self.maximum) : (!has(self.minimum) && !has(self.maximum))",message="minimum and maximum bound a setting of type integer: both present exactly for that type, minimum not above maximum"
// +kubebuilder:validation:XValidation:rule="(self.type == 'wayDirection') == has(self.way)",message="way names the way a setting of type wayDirection holds: present exactly for that type"
// +kubebuilder:validation:XValidation:rule="(self.type == 'wayDirection') != has(self.valuePath)",message="valuePath is where the chart is told a boolean, a choice or an integer: required for those, and absent for a wayDirection, which reaches no chart"
// +kubebuilder:validation:XValidation:rule="(self.type == 'wayDirection') != has(self.default)",message="default is what applies while nobody set a boolean, a choice or an integer: required for those, and absent for a wayDirection, which is as approved until set"
// +kubebuilder:validation:XValidation:rule="self.type != 'boolean' || !has(self.default) || self.default in ['true', 'false']",message="the default of a boolean is true or false"
// +kubebuilder:validation:XValidation:rule="self.type != 'choice' || !has(self.default) || !has(self.options) || self.options.exists(o, o.value == self.default)",message="the default of a choice is the value of one of its options"
// +kubebuilder:validation:XValidation:rule="self.type != 'integer' || !has(self.default) || !has(self.minimum) || !has(self.maximum) || (self.default.matches('^(0|-?[1-9][0-9]{0,8})$') && int(self.default) >= self.minimum && int(self.default) <= self.maximum)",message="the default of an integer is a whole number between minimum and maximum"
type ProfileSetting struct {
	// Name names the setting within the profile, and in the install's
	// values.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// DisplayName is the label the Admin Console shows.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	DisplayName string `json:"displayName"`

	// Description says what the choice implies, for a tenant administrator
	// who did not write the profile: what each value switches on, and what
	// it costs or risks.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description"`

	// Type is the kind of choice.
	Type ProfileSettingType `json:"type"`

	// Default is the value that applies while nobody set one, in the form a
	// value is set in: true or false, an option's value, a whole number.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Default string `json:"default,omitempty"`

	// Options are the values of a choice.
	// +optional
	// +listType=map
	// +listMapKey=value
	// +kubebuilder:validation:MinItems=2
	// +kubebuilder:validation:MaxItems=16
	Options []ProfileSettingOption `json:"options,omitempty"`

	// Minimum is the least an integer may be.
	// +optional
	Minimum *int32 `json:"minimum,omitempty"`

	// Maximum is the most an integer may be.
	// +optional
	Maximum *int32 `json:"maximum,omitempty"`

	// ValuePath is the dot-separated Helm values path at which the chart is
	// told the value: a boolean as true or false, an integer as a number, a
	// choice as a string. A path the platform sets itself keeps the
	// platform's value.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9][a-zA-Z0-9_-]*(\.[a-zA-Z0-9][a-zA-Z0-9_-]*)*$`
	ValuePath string `json:"valuePath,omitempty"`

	// Way names the way to the home a wayDirection holds: one of the
	// bridge's ways that can go both ways (signIn.oauth.scopesBothWays).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=30
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Way string `json:"way,omitempty"`
}

// ProfileSettingOption is one value of a choice.
type ProfileSettingOption struct {
	// Value is what the install carries and the chart is told.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9]([a-zA-Z0-9._-]*[a-zA-Z0-9])?$`
	Value string `json:"value"`

	// DisplayName is the label the Admin Console shows.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=80
	DisplayName string `json:"displayName"`

	// Description says what choosing the option implies.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Description string `json:"description,omitempty"`
}

// TenantAppSetting is the value a tenant's administrator set for one setting
// the installed profile declares.
type TenantAppSetting struct {
	// Name is the setting's name, as the profile declares it
	// (ComponentProfile.spec.settings[].name).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Value is the value, in the form the setting's type takes: true or
	// false, an option's value, a whole number, oneWay or twoWay.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Value string `json:"value"`
}

// Admits reports whether value is one the setting takes.
func (s *ProfileSetting) Admits(value string) bool {
	switch s.Type {
	case ProfileSettingBoolean:
		return value == "true" || value == "false"
	case ProfileSettingChoice:
		for _, o := range s.Options {
			if o.Value == value {
				return true
			}
		}
	case ProfileSettingInteger:
		n, err := strconv.ParseInt(value, 10, 32)
		return err == nil && strconv.FormatInt(n, 10) == value &&
			s.Minimum != nil && s.Maximum != nil && n >= int64(*s.Minimum) && n <= int64(*s.Maximum)
	case ProfileSettingWayDirection:
		return value == string(ExposureDirectionOneWay) || value == string(ExposureDirectionTwoWay)
	}
	return false
}

// Typed is an admitted value as the chart is told it: a bool, a whole
// number, or the string itself.
func (s *ProfileSetting) Typed(value string) interface{} {
	switch s.Type {
	case ProfileSettingBoolean:
		return value == "true"
	case ProfileSettingInteger:
		n, _ := strconv.ParseInt(value, 10, 32)
		return n
	}
	return value
}

// Setting is the setting of that name the profile declares, or nil.
func (p *ComponentProfile) Setting(name string) *ProfileSetting {
	if p == nil {
		return nil
	}
	for i := range p.Spec.Settings {
		if p.Spec.Settings[i].Name == name {
			return &p.Spec.Settings[i]
		}
	}
	return nil
}

// SettingValue is the value an install carries for the named setting, and
// whether it carries one.
func (c *TenantAppConfig) SettingValue(name string) (string, bool) {
	if c == nil {
		return "", false
	}
	for _, s := range c.Settings {
		if s.Name == name {
			return s.Value, true
		}
	}
	return "", false
}

// EffectiveSetting is what applies for a setting the profile declares, given
// what the install carries: the install's value where the setting admits it,
// the default otherwise. ignored reports a carried value the setting does
// not admit. A wayDirection nobody set is "": the way goes as approved.
func (s *ProfileSetting) EffectiveSetting(config *TenantAppConfig) (value string, ignored bool) {
	set, carried := config.SettingValue(s.Name)
	if carried && s.Admits(set) {
		return set, false
	}
	return s.Default, carried
}

// WayHeldOneWay reports whether the install's administrator holds the named
// way to the home to one way: a wayDirection of the profile names the way
// and the install carries oneWay for it. It is the only thing such a setting
// does: twoWay, like no value, leaves the way as its approval has it.
func (p *ComponentProfile) WayHeldOneWay(way string, config *TenantAppConfig) bool {
	if p == nil {
		return false
	}
	for i := range p.Spec.Settings {
		s := &p.Spec.Settings[i]
		if s.Type != ProfileSettingWayDirection || s.Way != way {
			continue
		}
		if value, _ := s.EffectiveSetting(config); value == string(ExposureDirectionOneWay) {
			return true
		}
	}
	return false
}
