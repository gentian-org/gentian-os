/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// An installed app's settings are what its tenant's administrator chose
// among the choices the app's profile declares
// (ComponentProfile.spec.settings). They are kept on the app's entry of the
// tenant's manifest, under config.settings, by the setting's name, and this
// is how they are read and written.
//
// What a setting is, and which values it takes, is the profile's to say and
// the caller's to check: this file holds a name to a name's shape and a
// value to what a manifest line can carry, and nothing more.

// ErrConfigForm is an app entry whose config is written in braces: a line
// editor cannot add a setting to it.
var ErrConfigForm = errors.New("the app's config is written on one line in the tenant's manifest: write it as a block to set a setting")

// validSettingValue is what a setting's value may be, in any type: a
// boolean, a whole number, an option's value, a direction. Narrow enough to
// stand between double quotes on a manifest line as it is.
var validSettingValue = regexp.MustCompile(`^[A-Za-z0-9-]([A-Za-z0-9._-]{0,61}[A-Za-z0-9])?$`)

// allAppSettings reads the settings of every app entry of a tenant's
// manifest, by the app's profile and the setting's name. An app that carries
// none has an empty entry.
//
// Read with a YAML parser although the manifest is written by a line editor:
// reading reflows nothing, and the entry may be in any form a person wrote.
func allAppSettings(text string) (map[string]map[string]string, error) {
	var doc struct {
		Spec struct {
			Apps []struct {
				Profile string                            `json:"profile"`
				Config  *gentianov1alpha1.TenantAppConfig `json:"config"`
			} `json:"apps"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, fmt.Errorf("the tenant's manifest does not parse: %w", err)
	}
	out := map[string]map[string]string{}
	for _, app := range doc.Spec.Apps {
		if app.Profile == "" {
			continue
		}
		settings := map[string]string{}
		if app.Config != nil {
			for _, s := range app.Config.Settings {
				settings[s.Name] = s.Value
			}
		}
		out[app.Profile] = settings
	}
	return out, nil
}

// appSettingsOf reads the settings of one app's entry, by name, and whether
// the tenant has the app at all.
func appSettingsOf(text, profile string) (map[string]string, bool, error) {
	all, err := allAppSettings(text)
	if err != nil {
		return nil, false, err
	}
	settings, installed := all[profile]
	return settings, installed, nil
}

// AppSettings answers the values a tenant's administrator set for the
// settings of its installed apps, by the app's profile and the setting's
// name. An installed app that carries none has an empty entry.
func (g *GitOps) AppSettings(ctx context.Context, tenant string) (map[string]map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	file, err := g.tenantFile(ctx, tenant)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(file) //nolint:gosec // A tenant's file of the deployments repository.
	if err != nil {
		return nil, err
	}
	return allAppSettings(string(b))
}

// SetAppSettings sets and removes values of an installed app's settings in
// the tenant's manifest, as one commit: every name of set is given its
// value, every name of unset loses its own, and every other setting of the
// entry stays as it is. The caller vouches that the app's profile declares
// each name and admits each value.
//
// An app the platform placed is the platform's to configure, and is refused
// as every change to its entry is.
func (g *GitOps) SetAppSettings(ctx context.Context, tenant, profile string, set map[string]string, unset []string, meta Meta) (Result, error) {
	if !ValidName(profile) {
		return Result{}, fmt.Errorf("%w: profile %q", ErrInvalidName, profile)
	}
	var said []string
	for name, value := range set {
		if !ValidName(name) {
			return Result{}, fmt.Errorf("%w: setting %q", ErrInvalidName, name)
		}
		if !validSettingValue.MatchString(value) {
			return Result{}, fmt.Errorf("%w: value %q of setting %s", ErrInvalidName, value, name)
		}
		said = append(said, name+"="+value)
	}
	for _, name := range unset {
		if !ValidName(name) {
			return Result{}, fmt.Errorf("%w: setting %q", ErrInvalidName, name)
		}
		if _, both := set[name]; both {
			return Result{}, fmt.Errorf("%w: setting %q is set and removed at once", ErrInvalidName, name)
		}
		said = append(said, name+" to its default")
	}
	sort.Strings(said)
	msg := fmt.Sprintf("feat(%s): set %s of %s (via %s)", tenant, strings.Join(said, ", "), profile, meta.actor())
	return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
		lines := strings.Split(text, "\n")
		if err := refusePlaced(lines, profile); err != nil {
			return "", "", false, err
		}
		had, installed, err := appSettingsOf(text, profile)
		if err != nil {
			return "", "", false, err
		}
		if !installed {
			return text, "not_installed", false, nil
		}
		final := map[string]string{}
		for name, value := range had {
			final[name] = value
		}
		for name, value := range set {
			final[name] = value
		}
		for _, name := range unset {
			delete(final, name)
		}
		if len(final) > gentianov1alpha1.MaxProfileSettings {
			return "", "", false, fmt.Errorf("%w: an install carries at most %d settings", ErrInvalidName, gentianov1alpha1.MaxProfileSettings)
		}
		same := len(final) == len(had)
		for name, value := range final {
			if was, ok := had[name]; !ok || was != value {
				same = false
			}
		}
		if same {
			return text, "no_change", false, nil
		}
		updated, ok, err := rewriteAppSettings(lines, profile, final)
		if err != nil {
			return "", "", false, err
		}
		if !ok {
			return text, "not_installed", false, nil
		}
		// Read back and held to what was meant: the entry carries exactly
		// these settings. A manifest that reads back as anything else is
		// not written.
		if got, _, err := appSettingsOf(updated, profile); err != nil || !sameSettings(got, final) {
			return "", "", false, fmt.Errorf("the settings of %s did not read back as written", profile)
		}
		return updated, "updated", true, nil
	})
}

func sameSettings(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for name, value := range a {
		if other, ok := b[name]; !ok || other != value {
			return false
		}
	}
	return true
}

// rewriteAppSettings writes the settings of one app's entry, under its
// config, reporting false when the profile is not installed. It writes
// exactly the settings it is given, sorted by name: a settings block the
// config has, in whatever form, is removed, and the block written again at
// the end of the config. A config left with nothing is removed with it.
//
// A line editor rather than a YAML round-trip, for the reason rewriteAddons
// gives. It touches the lines of the entry's config.settings and no others:
// the config's extraValues and dropIns, which a person wrote, stay as
// written.
func rewriteAppSettings(lines []string, profile string, settings map[string]string) (string, bool, error) {
	start, end, keyIndent, ok := appEntryExtent(lines, profile)
	if !ok {
		return "", false, nil
	}
	// The entry without the blank lines that trail it: they separate it
	// from what follows, and what is added goes before them.
	for end > start+1 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	names := make([]string, 0, len(settings))
	for name := range settings {
		names = append(names, name)
	}
	sort.Strings(names)
	block := func(indent int) []string {
		if len(names) == 0 {
			return nil
		}
		pad := strings.Repeat(" ", indent)
		out := []string{pad + "settings:"}
		for _, name := range names {
			out = append(out, pad+"- name: "+name, pad+`  value: "`+settings[name]+`"`)
		}
		return out
	}

	configKey := regexp.MustCompile(`^ {` + fmt.Sprint(keyIndent) + `}config:\s*(\S.*)?$`)
	at := -1
	for i := start + 1; i < end; i++ {
		if m := configKey.FindStringSubmatch(lines[i]); m != nil {
			switch value := m[1]; {
			case value == "" || strings.HasPrefix(value, "#"):
			case value == "{}" || value == "null" || value == "~":
				// A config that says nothing, on its line: a block's head.
				lines = append([]string{}, lines...)
				lines[i] = strings.Repeat(" ", keyIndent) + "config:"
			default:
				return "", false, ErrConfigForm
			}
			at = i
			break
		}
	}
	if at < 0 {
		if len(names) == 0 {
			return strings.Join(lines, "\n"), true, nil
		}
		added := append([]string{strings.Repeat(" ", keyIndent) + "config:"}, block(keyIndent+2)...)
		return joinLines(lines[:end], added, lines[end:]), true, nil
	}

	// The config's own lines: everything after its head indented past the
	// entry's keys.
	configEnd := end
	for i := at + 1; i < end; i++ {
		if strings.TrimSpace(lines[i]) != "" && indentOf(lines[i]) <= keyIndent {
			configEnd = i
			break
		}
	}
	// Its keys sit where its first line that is no comment does.
	childIndent := keyIndent + 2
	for _, line := range lines[at+1 : configEnd] {
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			childIndent = indentOf(line)
			break
		}
	}
	settingsKey := regexp.MustCompile(`^ {` + fmt.Sprint(childIndent) + `}settings:\s*(\S.*)?$`)
	kept := make([]string, 0, configEnd-at)
	skipping, says := false, false
	for _, line := range lines[at+1 : configEnd] {
		if skipping {
			// The entries of the list are deeper, or a dash at the key's
			// own depth.
			if strings.TrimSpace(line) != "" && indentOf(line) <= childIndent &&
				!strings.HasPrefix(strings.TrimLeft(line, " "), "-") {
				skipping = false
			} else {
				continue
			}
		}
		if m := settingsKey.FindStringSubmatch(line); m != nil {
			// A value on the key's own line is the whole of it, unless it
			// is only a comment after a block's head.
			skipping = m[1] == "" || strings.HasPrefix(m[1], "#")
			continue
		}
		if t := strings.TrimSpace(line); t != "" && !strings.HasPrefix(t, "#") {
			says = true
		}
		kept = append(kept, line)
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	if !says && len(names) == 0 {
		// Nothing is left under the config: the head goes with it.
		return joinLines(lines[:at], nil, lines[configEnd:]), true, nil
	}
	body := append(append([]string{lines[at]}, kept...), block(childIndent)...)
	return joinLines(lines[:at], body, lines[configEnd:]), true, nil
}

func joinLines(parts ...[]string) string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return strings.Join(out, "\n")
}
