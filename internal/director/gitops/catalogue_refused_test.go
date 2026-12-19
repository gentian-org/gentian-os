/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops_test

import (
	"context"
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
	"github.com/gentian-org/gentian-os/internal/schemacheck"
)

// A profile the schema refuses is taken out of the catalog directory with its
// carrier and its entries, as one commit by the platform; what the schema
// takes stays; a second pass finds nothing and commits nothing.
func TestWhatTheSchemaRefusesIsTakenOut(t *testing.T) {
	remote := dt.Remote(t, "demo")
	dt.Commit(t, remote, map[string]string{dt.CataloguePath("kustomization.yaml"): emptyKustomization})
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	for _, name := range []string{"old-adapter", "notes"} {
		body := []byte(dt.ProfileYAML(name))
		if _, err := g.MaterialiseProfile(ctx, name, profilebundle.Digest(body), body, profilebundle.ClusterOrigin("main"), meta("u-ada")); err != nil {
			t.Fatal(err)
		}
	}
	refuser := func(obj map[string]any) ([]string, error) {
		md, _ := obj["metadata"].(map[string]any)
		if name, _ := md["name"].(string); strings.HasPrefix(name, "old-adapter") {
			return []string{"spec.adapter: field not declared in schema"}, nil
		}
		return nil, nil
	}
	platform := gitops.Meta{Principal: "platform:catalogue", Decision: "this release's schema refuses them"}

	res, why, err := g.TakeOutRefused(ctx, refuser, platform)
	if err != nil || !res.Changed || len(why) != 2 || why["old-adapter.yaml"][0] != "spec.adapter: field not declared in schema" {
		t.Fatalf("take out = %+v %v, %v", res, why, err)
	}
	for _, file := range []string{"old-adapter.yaml", gitops.BundleFile("old-adapter")} {
		if inRemote(remote, dt.CataloguePath(file)) {
			t.Errorf("%s is still there", file)
		}
	}
	k := dt.RemoteFile(t, remote, dt.CataloguePath("kustomization.yaml"))
	if strings.Contains(k, "old-adapter") || !strings.Contains(k, "- notes.yaml") || !strings.Contains(k, "notes.bundle.yaml") {
		t.Fatalf("kustomization:\n%s", k)
	}
	subject := dt.Git(t, "", "--git-dir", remote, "log", "-1", "--format=%s", "main")
	if subject != "fix(catalog): take out what this platform's schema refuses" {
		t.Fatalf("commit = %q", subject)
	}

	tip := dt.Git(t, "", "--git-dir", remote, "rev-parse", "main")
	if res, why, err := g.TakeOutRefused(ctx, refuser, platform); err != nil || res.Changed || len(why) != 0 {
		t.Fatalf("again = %+v %v, %v", res, why, err)
	}
	if dt.Git(t, "", "--git-dir", remote, "rev-parse", "main") != tip {
		t.Fatal("a pass that found nothing committed something")
	}
}

// A field the platform's schema does not declare is taken out of a tenant's
// file, as one commit by the platform, and the rest of the file stays as it
// was written; a tenant whose file names none is not touched; a second pass
// finds nothing and commits nothing.
func TestAFieldTheSchemaDoesNotDeclareIsTakenOutOfATenantsFile(t *testing.T) {
	remote := dt.Remote(t, "demo", "other")
	before := dt.RemoteFile(t, remote, dt.TenantPath("demo"))
	with := strings.Replace(before, "spec:\n", "spec:\n  # An earlier release's.\n  gone:\n    since: long\n", 1)
	if with == before {
		t.Fatalf("the tenant's file has no spec to add to:\n%s", before)
	}
	dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): with})
	other := dt.RemoteFile(t, remote, dt.TenantPath("other"))
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	platform := gitops.Meta{Principal: "platform:tenants", Decision: "this release's schema does not declare them"}

	res, taken, left, err := g.TakeOutUndeclared(ctx, schemacheck.Embedded().Undeclared, platform)
	if err != nil || !res.Changed || len(left) != 0 || len(taken) != 1 || taken[dt.TenantPath("demo")][0] != "spec.gone" {
		t.Fatalf("take out = %+v %v %v, %v", res, taken, left, err)
	}
	if got := dt.RemoteFile(t, remote, dt.TenantPath("demo")); got != before {
		t.Errorf("the tenant's file:\n%s\nwant:\n%s", got, before)
	}
	if got := dt.RemoteFile(t, remote, dt.TenantPath("other")); got != other {
		t.Errorf("a tenant whose file names nothing undeclared was changed:\n%s", got)
	}
	subject := dt.Git(t, "", "--git-dir", remote, "log", "-1", "--format=%s", "main")
	if subject != "fix(tenants): take out the fields this platform's schema does not declare" {
		t.Fatalf("commit = %q", subject)
	}

	tip := dt.Git(t, "", "--git-dir", remote, "rev-parse", "main")
	if res, taken, _, err := g.TakeOutUndeclared(ctx, schemacheck.Embedded().Undeclared, platform); err != nil || res.Changed || len(taken) != 0 {
		t.Fatalf("again = %+v %v, %v", res, taken, err)
	}
	if dt.Git(t, "", "--git-dir", remote, "rev-parse", "main") != tip {
		t.Fatal("a pass that found nothing committed something")
	}
}

// The builds tenants pin of a profile the catalog directory no longer lists
// are read back from builds/, the one written last first; a build nobody
// pins, and the builds of a profile that is still listed, are not.
func TestPinnedBuildsOfAProfileTakenOutAreListed(t *testing.T) {
	remote := dt.Remote(t, "demo", "other")
	dt.Commit(t, remote, map[string]string{dt.CataloguePath("kustomization.yaml"): emptyKustomization})
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	materialise := func(name, version string) ([]byte, string) {
		t.Helper()
		body, digest := buildOf(name, version)
		if _, err := g.MaterialiseProfile(ctx, name, digest, body, profilebundle.ClusterOrigin("main"), meta("u-ada")); err != nil {
			t.Fatal(err)
		}
		return body, digest
	}
	_, first := materialise("shop", "1.0.0")
	dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): pinnedTenant("demo", "shop", first)})
	_, unpinned := materialise("shop", "1.0.1")
	dt.Commit(t, remote, map[string]string{dt.TenantPath("other"): pinnedTenant("other", "shop", unpinned)})
	body, last := materialise("shop", "1.0.2")
	dt.Commit(t, remote, map[string]string{dt.TenantPath("other"): pinnedTenant("other", "shop", last)})
	_, notes := materialise("notes", "1.0.0")
	dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): pinnedTenant("demo", "shop", first) + "  - profile: notes\n    digest: " + notes + "\n"})

	if got, err := g.PinnedWithoutProfile(ctx); err != nil || len(got) != 0 {
		t.Fatalf("with every profile listed = %v, %v", got, err)
	}
	refuser := func(obj map[string]any) ([]string, error) {
		md, _ := obj["metadata"].(map[string]any)
		if name, _ := md["name"].(string); obj["kind"] == "ComponentProfile" && name == "shop" {
			return []string{"spec.next: field not declared in schema"}, nil
		}
		return nil, nil
	}
	if _, _, err := g.TakeOutRefused(ctx, refuser, meta("platform:catalogue")); err != nil {
		t.Fatal(err)
	}

	got, err := g.PinnedWithoutProfile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "shop" || got[0].Digest != last || got[1].Digest != first {
		t.Fatalf("listed = %+v, want shop at %s then %s", got, last, first)
	}
	if string(got[0].Body) != string(body) || got[0].Origin != profilebundle.ClusterOrigin("main") {
		t.Fatalf("the build read back is not the one written: %q from %q", got[0].Body, got[0].Origin)
	}
}
