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
	"fmt"
	"sort"

	"github.com/gentian-org/gentian-os/internal/buildversion"
	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
	"github.com/gentian-org/gentian-os/internal/platformversion"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
)

// Upgrade steps (spec.upgrade.from).
//
// Some apps upgrade their data one step at a time: Nextcloud refuses to
// start on data more than one major release behind its own. A build of such
// an app states the oldest version of its profile an install must have run
// before it may run, and its catalog keeps serving the builds an install
// has to pass through (catalogue.IndexEntry.Steps). An install behind that
// version is moved to the newest build that upgrades from the one it runs,
// and on from there by the next move: each step an ordinary move, with its
// export first, under the same mode and canary rule as any other.

// nextBuild is the build an install pinned to a build of entry's profile
// moves to next: entry's current build when it upgrades from the pinned one,
// otherwise the newest step that does and that this platform admits. step
// says why the install has to pass through that build first; it is "" when
// the move goes to the current build. noPath is why there is no build to
// move to, and "" when there is one.
func (s *Server) nextBuild(ctx context.Context, entry catalogue.IndexEntry, pinned string) (next catalogue.IndexEntry, step, noPath string) {
	builds := entry.Builds()
	latest := builds[0]
	from, err := buildversion.ParseFrom(latest.UpgradeFrom)
	if err != nil {
		return catalogue.IndexEntry{}, "", fmt.Sprintf("its newest build, %s, states an upgrade.from this platform cannot read: %v", latest.Version, err)
	}
	if !from.Stated || latest.Digest == pinned {
		return latest, "", ""
	}
	running, known := s.pinnedVersion(ctx, entry.Name, pinned, builds)
	if !known {
		return catalogue.IndexEntry{}, "", fmt.Sprintf(
			"its newest build, %s, upgrades only from %s, and the version of the build it is pinned to, %s, could not be read",
			latest.Version, from.Min, profilebundle.Short(pinned))
	}
	if from.Admits(running) {
		return latest, "", ""
	}
	// The steps, newest first: the furthest an install gets in one move.
	type candidate struct {
		build   catalogue.IndexEntry
		version buildversion.Version
	}
	var candidates []candidate
	for _, b := range builds[1:] {
		v, err := buildversion.Parse(b.Version)
		if err != nil || v.Compare(running) <= 0 {
			continue
		}
		candidates = append(candidates, candidate{b, v})
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].version.Compare(candidates[j].version) > 0 })
	for _, c := range candidates {
		cFrom, err := buildversion.ParseFrom(c.build.UpgradeFrom)
		if err != nil || !cFrom.Admits(running) || platformversion.Unmet(c.build.Platform) != "" {
			continue
		}
		return c.build, fmt.Sprintf("%s upgrades only from %s; this install is on %s, so it moves to %s first",
			latest.Version, from.Min, running, c.build.Version), ""
	}
	return catalogue.IndexEntry{}, "", fmt.Sprintf(
		"its newest build, %s, upgrades only from %s; this install is on %s, and its catalog serves no build between them that upgrades from it",
		latest.Version, from.Min, running)
}

// pinnedVersion is the version of the build an install is pinned to: as the
// index lists it, or read from the build the cluster keeps for it.
func (s *Server) pinnedVersion(ctx context.Context, name, digest string, builds []catalogue.IndexEntry) (buildversion.Version, bool) {
	for _, b := range builds {
		if b.Digest == digest {
			if v, err := buildversion.Parse(b.Version); err == nil {
				return v, true
			}
		}
	}
	stored, found, err := s.cfg.Repo.BuildOnCluster(ctx, name, digest)
	if err != nil || !found {
		return buildversion.Version{}, false
	}
	profile, err := profilebundle.ReadProfile(stored.Body)
	if err != nil {
		return buildversion.Version{}, false
	}
	v, err := buildversion.Parse(profile.Spec.Version)
	return v, err == nil
}

// stepFields fills what an entry of the report says of the build its app
// moves to next, from the catalog's entry for it.
func (s *Server) stepFields(ctx context.Context, e *updateEntry, src visibleSource, entry catalogue.IndexEntry) {
	e.Catalogue = src.Name
	next, step, noPath := s.nextBuild(ctx, entry, e.Pinned)
	if noPath != "" {
		e.Unmet = noPath
		return
	}
	e.Newest, e.NewestVersion = next.Digest, next.Version
	e.upgradeFrom = next.UpgradeFrom
	if step != "" {
		e.Latest, e.LatestVersion, e.Step = entry.Digest, entry.Version, step
	}
	e.Unmet = platformversion.Unmet(next.Platform)
	e.Outdated = next.Digest != "" && next.Digest != e.Pinned && e.Unmet == ""
}

// stepsBeforeWake moves the apps of a tenant that is about to be woken that
// have to pass through a step: those in latest mode whose build the newest
// one does not upgrade from. Only the steps; every other move waits for the
// cluster's window as before. A step whose build another tenant's move to
// failed is left, as the mover leaves it. The operator holds each moved app
// at the edge from the wake until its move has ended, so it is not served
// on the build that cannot be skipped (internal/controller/restore_hold.go).
func (s *Server) stepsBeforeWake(ctx context.Context, c call, tenant string) []map[string]string {
	moved := []map[string]string{}
	if s.cfg.Catalogue == nil {
		return moved
	}
	log := s.cfg.Log.With("tenant", tenant)
	report, err := s.updateReport(ctx, "")
	if err != nil {
		log.WarnContext(ctx, "the update report could not be made; the tenant is woken on the builds it has", "error", err.Error())
		return moved
	}
	failed := map[string]bool{}
	for _, e := range report.Entries {
		if e.Rollout != nil && (e.Rollout.Phase == "RolledBack" || e.Rollout.Phase == "Failed") {
			failed[e.Profile+"@"+e.Rollout.Target] = true
		}
	}
	for _, e := range report.Entries {
		if e.Tenant != tenant || e.Step == "" || !e.Outdated || e.Mode != string(gitops.UpdateLatest) || !onlyAsleep(e.Held) {
			continue
		}
		outcome := map[string]string{"profile": e.Profile, "to": e.Newest, "toVersion": e.NewestVersion, "why": e.Step}
		if e.AddonOf != "" {
			outcome["addonOf"] = e.AddonOf
		}
		if failed[e.Profile+"@"+e.Newest] {
			outcome["status"] = "held"
			outcome["detail"] = "a move to this build was rolled back or failed: a person decides"
			moved = append(moved, outcome)
			continue
		}
		res, detail, err := s.moveEntry(ctx, c, e)
		if err != nil {
			log.WarnContext(ctx, "a step before the wake could not be made", "app", e.Profile, "to", e.Newest, "detail", detail)
			outcome["status"], outcome["detail"] = "refused", detail
			moved = append(moved, outcome)
			continue
		}
		outcome["status"], outcome["commit"] = res.Status, res.Commit
		moved = append(moved, outcome)
	}
	return moved
}

// onlyAsleep is whether nothing but its tenant's sleep holds an entry.
func onlyAsleep(held []string) bool {
	for _, h := range held {
		if h != heldAsleep {
			return false
		}
	}
	return true
}
