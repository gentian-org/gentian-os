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
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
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
//   - while the tenant has such a bridge, the clients of the bridges' callers
//     (bridgeCallers) are given the scope (a "home=" word in their vouching
//     line), and the realm holds it (homeScopes).
//
// A component that vouches and calls no bridge is given no more than the
// homes granted to it. No other app's token changes.

// agentBridgeHomes are, among the profiles of one tenant's components, the
// homes a call to an agent bridge of the tenant needs a token for:
//
//   - the homes an agent bridge connects: the apps of its agent bridges that
//     provide a home's contract (providers, by contract, as the projection
//     collects them);
//   - the homes an agent bridge works in by the grant of the app it connects
//     (agent_bridge_app_homes.go): of those its profile names, the ones
//     granted to that app as the person (granted, by consumer and contract).
//
// Sorted.
func agentBridgeHomes(
	profiles []*gentianov1alpha1.ComponentProfile, providers map[string][]string, granted map[string]map[string]string,
) []string {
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
		app := agentBridgeApp(p.Name, p)
		if app == "" || app == p.Name {
			continue
		}
		if homes[app] {
			out = append(out, app)
		}
		for _, home := range p.Spec.Bridge.Homes {
			if provider := granted[app][home.Contract]; provider != "" {
				out = append(out, provider)
			}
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

// bridgeCallers are, among the profiles of one tenant's components, the
// callers of its agent bridges (netpolicy.CallsAgentBridges) that vouch for
// people with the platform's trust: vouchesNarrowly says which do not. They
// obtain the token a call to a bridge carries, so the scopes such a token
// needs are theirs and nobody else's: a component that vouches for another
// reason is given none of them. Sorted.
func bridgeCallers(profiles []*gentianov1alpha1.ComponentProfile) []string {
	var out []string
	for _, p := range profiles {
		if p != nil && netpolicy.CallsAgentBridges(p) && !vouchesNarrowly(p) {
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
