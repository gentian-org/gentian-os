/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"slices"
	"sort"
	"strings"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// An agent bridge to a home (the provider of file-store, calendar-store or
// contacts-store) hands the home the token of the call it serves, and a home
// verifies a token as its own sign-in made it: its sign-in client as the
// audience, and the claims it finds a person by. The token a caller obtains
// by the app's scope (app-<app>) has neither, so the home refuses it.
//
// The home's own scope (HomeTokenScope) carries both, as it does for the
// home sync and for a component that calls a home as the person. So, as for
// "mailbox":
//
//   - the bridge's entry on its callers' list names that scope
//     (agentBridgeListEntry.Scopes), and a caller asks for it beside the
//     app's when it obtains the person's token for a call to the bridge;
//   - while the tenant has such a bridge, the clients of the components that
//     vouch for people with the platform's trust (trustedVouchers) are given
//     the scope (a "home=" word in their vouching line), and the realm holds
//     it (homeScopes).
//
// A component that vouches narrowly is given no more than the homes granted
// to it. No other app's token changes.

// agentBridgeHomes are, among the profiles of one tenant's components, the
// homes an agent bridge of the tenant connects: the apps of its agent
// bridges that provide a home's contract (providers, by contract, as the
// projection collects them). Sorted.
func agentBridgeHomes(profiles []*gentianov1alpha1.ComponentProfile, providers map[string][]string) []string {
	homes := map[string]bool{}
	for _, names := range providers {
		for _, name := range names {
			homes[name] = true
		}
	}
	var out []string
	for _, p := range profiles {
		if p == nil {
			continue
		}
		if app := agentBridgeApp(p.Name, p); app != "" && app != p.Name && homes[app] {
			out = append(out, app)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// providesHome reports whether a profile provides a home's contract.
func providesHome(profile *gentianov1alpha1.ComponentProfile) bool {
	if profile == nil {
		return false
	}
	for _, c := range profile.Spec.Provides {
		if isHomeContract(c.Name) {
			return true
		}
	}
	return false
}

// trustedVouchers are, among the profiles of one tenant's components, the
// ones that vouch for people with the platform's trust: vouchesNarrowly says
// which do not. Sorted.
func trustedVouchers(profiles []*gentianov1alpha1.ComponentProfile) []string {
	var out []string
	for _, p := range profiles {
		if p != nil && wantsVouching(p) && !vouchesNarrowly(p) {
			out = append(out, p.Name)
		}
	}
	sort.Strings(out)
	return slices.Compact(out)
}

// withVouchingHome is a vouching line whose client is also given the scope
// of a home, unless it already is.
func withVouchingHome(line, home string) string {
	word := vouchingHomePrefix + home
	fields := strings.Split(line, " ")
	if len(fields) > 4 && slices.Contains(strings.Split(fields[4], ","), word) {
		return line
	}
	return withVouchingWord(line, word)
}
