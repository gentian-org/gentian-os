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
	"slices"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// What a component needs to be worth keeping, and the pass that uninstalls
// it once that is gone (#1754). One rule for every component, whatever
// installed or uninstalled what it needs (an install of its own, a store, the
// admin console, the command line):
//
//   - a bridge needs the app it connects (spec.bridge.app.profile);
//   - a component needs, for each of its spec.needs, another installed
//     component of the tenant that lists the contract under spec.provides.
//
// The pass repeats until nothing more goes, so a chain unwinds: an app goes,
// what came with it goes with it, and what needed a contract only that
// companion provided goes next. Data stays, as after any uninstall.
//
// Nothing goes on a guess. A component placed by the platform, or one that
// came with another app, is left to whoever put it there. A component whose
// profile cannot be read is kept, and while any installed component's profile
// cannot be read nothing goes for a missing contract: that component might
// provide it.

// needsPrincipal is who the pass's commits name.
const needsPrincipal = "platform:needs"

// unneeded names the apps of a tenant whose needs are gone, in the order
// they went: the bridges whose app is not installed, and the components no
// other installed component provides a needed contract for, until none is
// left. definitions holds each installed app's profile, nil where it cannot
// be read.
func unneeded(apps []gitops.App, definitions map[string]*gentianov1alpha1.ComponentProfile) []string {
	kept := map[string]bool{}
	for _, a := range apps {
		kept[a.Profile] = true
	}
	var gone []string
	for {
		// providers[contract] are the kept apps that provide it; unknown is
		// a kept app whose profile cannot be read, which might provide any.
		providers := map[string][]string{}
		unknown := false
		for _, a := range apps {
			if !kept[a.Profile] {
				continue
			}
			definition := definitions[a.Profile]
			if definition == nil {
				unknown = true
				continue
			}
			for _, contract := range definition.Spec.Provides {
				providers[contract.Name] = append(providers[contract.Name], a.Profile)
			}
		}
		var now []string
		for _, a := range apps {
			definition := definitions[a.Profile]
			if !kept[a.Profile] || a.Placed || a.CameWith != "" || definition == nil {
				continue
			}
			if needsGone(a.Profile, definition, kept, providers, unknown) {
				now = append(now, a.Profile)
			}
		}
		if len(now) == 0 {
			return gone
		}
		for _, name := range now {
			kept[name] = false
		}
		gone = append(gone, now...)
	}
}

// needsGone says whether what one kept component needs is gone: the app it
// bridges is not kept, or a contract it needs has no kept provider besides
// itself. A missing contract counts only where every kept profile is known.
func needsGone(
	profile string, definition *gentianov1alpha1.ComponentProfile,
	kept map[string]bool, providers map[string][]string, unknown bool,
) bool {
	if bridge := definition.Spec.Bridge; bridge != nil && bridge.App != nil && bridge.App.Profile != "" && !kept[bridge.App.Profile] {
		return true
	}
	if unknown {
		return false
	}
	for _, need := range definition.Spec.Needs {
		if !slices.ContainsFunc(providers[need.Contract], func(p string) bool { return p != profile }) {
			return true
		}
	}
	return false
}

// dropUnneeded uninstalls, in one tenant, the components whose needs are
// gone, each by the path an uninstall takes: what came with it goes with it.
func (s *Server) dropUnneeded(ctx context.Context, tenant string) (removed int) {
	log := s.cfg.Log.With("worker", "needs", "tenant", tenant)
	apps, err := s.cfg.Repo.Apps(ctx, tenant)
	if err != nil {
		return 0
	}
	definitions := map[string]*gentianov1alpha1.ComponentProfile{}
	for _, a := range apps {
		definitions[a.Profile] = s.definitionAt(ctx, a)
	}
	c := call{meta: gitops.Meta{Principal: needsPrincipal, Decision: "what it needs is no longer installed"}}
	for _, name := range unneeded(apps, definitions) {
		heirs, err := s.heirsOf(ctx, tenant, name)
		if err != nil {
			log.WarnContext(ctx, "a component whose needs are gone could not be uninstalled", "app", name, "error", err.Error())
			continue
		}
		res, went, err := s.cfg.Repo.UninstallWith(ctx, tenant, name, heirs, c.meta)
		if err != nil {
			log.WarnContext(ctx, "a component whose needs are gone could not be uninstalled", "app", name, "error", err.Error())
			continue
		}
		if res.Changed {
			removed += 1 + len(went)
			log.InfoContext(ctx, "uninstalled a component whose needs are gone", "app", name, "with", went, "commit", res.Commit)
		}
	}
	return removed
}
