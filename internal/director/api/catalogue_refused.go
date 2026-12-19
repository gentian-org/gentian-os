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
	"time"

	"github.com/gentian-org/gentian-os/internal/director/gitops"
	"github.com/gentian-org/gentian-os/internal/schemacheck"
)

// What an earlier release wrote into the catalog directory in a shape this
// one no longer has (a removed class or field) is taken out of git, so that
// the directory applies again (gitops.TakeOutRefused); and a field this one
// no longer has is taken out of every tenant's file, so that the tenant
// applies again (gitops.TakeOutUndeclared). A profile a tenant still runs
// that the schema now takes is written back from its build (PutBackPinned):
// a profile written for a newer release than the one running when it was
// taken out. At start, after a release brought a new schema, and every so
// often after that.
const (
	refusedEvery        = 30 * time.Minute
	refusedPrincipal    = "platform:catalogue"
	undeclaredPrincipal = "platform:tenants"
)

// startTakeOutRefused runs the pass beside the requests.
func (s *Server) startTakeOutRefused() {
	if !s.cfg.TakeOutRefused {
		return
	}
	s.watch(func(ctx context.Context) {
		s.TakeOutRefused(ctx)
		s.PutBackPinned(ctx)
		s.TakeOutUndeclared(ctx)
		t := time.NewTicker(refusedEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.TakeOutRefused(ctx)
				s.PutBackPinned(ctx)
				s.TakeOutUndeclared(ctx)
			}
		}
	})
}

// TakeOutRefused is one pass: how many files it took out.
func (s *Server) TakeOutRefused(ctx context.Context) int {
	set := schemacheck.Embedded()
	meta := gitops.Meta{Principal: refusedPrincipal, Decision: "this release's schema refuses them"}
	res, why, err := s.cfg.Repo.TakeOutRefused(ctx, set.Removed, meta)
	if err != nil {
		s.cfg.Log.Warn("what the schema refuses could not be taken out of the catalog directory", "error", err.Error())
		return 0
	}
	for file, reasons := range why {
		s.cfg.Log.Info("taken out of the catalog directory: the schema refuses it", "file", file, "why", reasons, "commit", res.Commit)
	}
	return len(why)
}

// PutBackPinned is one pass that writes back the profiles a tenant still runs
// and the catalog directory no longer lists, from the build the tenant pins:
// what an earlier pass took out because the platform running then did not
// know it yet (a profile written for the release that came next). A profile
// this release's schema takes -- by the same measure as the pass that took it
// out, so neither undoes the other -- goes back at the build written last
// that it takes; one it still refuses stays out. How many it wrote back.
func (s *Server) PutBackPinned(ctx context.Context) int {
	builds, err := s.cfg.Repo.PinnedWithoutProfile(ctx)
	if err != nil {
		s.cfg.Log.Warn("the builds tenants run without a profile in the catalog directory could not be read", "error", err.Error())
		return 0
	}
	set := schemacheck.Embedded()
	meta := gitops.Meta{Principal: refusedPrincipal, Decision: "a tenant runs it and this release's schema takes it"}
	done := map[string]bool{}
	put := 0
	for _, b := range builds {
		if done[b.Name] {
			continue
		}
		why, err := gitops.RefusedBody(b.Body, set.Removed)
		if err != nil || len(why) > 0 {
			s.cfg.Log.Info("a build a tenant runs stays out of the catalog directory: the schema refuses it",
				"profile", b.Name, "digest", b.Digest, "why", why)
			continue
		}
		done[b.Name] = true
		res, err := s.cfg.Repo.MaterialiseProfile(ctx, b.Name, b.Digest, b.Body, b.Origin, meta)
		if err != nil {
			s.cfg.Log.Warn("a profile a tenant runs could not be written back to the catalog directory",
				"profile", b.Name, "digest", b.Digest, "error", err.Error())
			continue
		}
		if res.Changed {
			put++
			s.cfg.Log.Info("written back to the catalog directory: a tenant runs it and the schema takes it",
				"profile", b.Name, "digest", b.Digest, "commit", res.Commit)
		}
	}
	return put
}

// TakeOutUndeclared is one pass over the tenants' files: how many it changed.
func (s *Server) TakeOutUndeclared(ctx context.Context) int {
	meta := gitops.Meta{Principal: undeclaredPrincipal, Decision: "this release's schema does not declare them"}
	res, taken, left, err := s.cfg.Repo.TakeOutUndeclared(ctx, schemacheck.Embedded().Undeclared, meta)
	if err != nil {
		s.cfg.Log.Warn("what the schema does not declare could not be taken out of the tenants' files", "error", err.Error())
		return 0
	}
	for file, fields := range left {
		s.cfg.Log.Warn("a tenant's file names fields the schema does not declare, and they could not be taken out: the tenant is not applied until they are removed",
			"file", file, "fields", fields)
	}
	for file, fields := range taken {
		s.cfg.Log.Info("taken out of a tenant's file: the schema does not declare it", "file", file, "fields", fields, "commit", res.Commit)
	}
	return len(taken)
}
