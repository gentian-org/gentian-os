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
)

func buildOf(name, version string) ([]byte, string) {
	body := []byte(strings.Replace(dt.ProfileYAML(name), `version: "1.0.0"`, `version: "`+version+`"`, 1))
	return body, profilebundle.Digest(body)
}

func pinnedTenant(name, profile, digest string) string {
	return "apiVersion: gentianos.io/v1alpha1\nkind: Tenant\nmetadata:\n  name: " + name +
		"\nspec:\n  displayName: " + name + "\n  apps:\n  - profile: " + profile + "\n    digest: " + digest + "\n"
}

// A new build takes the builds nothing runs out of the catalog directory,
// with their entries: the profile's current build and every build a tenant
// pins stay, and so does every build of another profile that is current or
// pinned. A build of a profile that is gone goes too.
func TestANewBuildRemovesTheBuildsNoTenantRuns(t *testing.T) {
	remote := dt.Remote(t, "demo")
	dt.Commit(t, remote, map[string]string{
		dt.CataloguePath("kustomization.yaml"):            emptyKustomization + "- builds/gone-aaaaaaaaaaaa.yaml\n",
		dt.CataloguePath("builds/gone-aaaaaaaaaaaa.yaml"): "kind: ProfileBuild\n",
	})
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	materialise := func(name, version string) string {
		t.Helper()
		body, digest := buildOf(name, version)
		if _, err := g.MaterialiseProfile(ctx, name, digest, body, profilebundle.ClusterOrigin("main"), meta("u-ada")); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	file := func(name, digest string) string {
		return dt.CataloguePath(gitops.BuildsDir + "/" + gitops.BuildFile(name, digest))
	}

	first := materialise("shop", "1.0.0")
	notes := materialise("notes", "1.0.0")
	dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): pinnedTenant("demo", "shop", first)})
	second := materialise("shop", "1.0.1")
	third := materialise("shop", "1.0.2")

	for _, f := range []string{file("shop", first), file("shop", third), file("notes", notes)} {
		if !inRemote(remote, f) {
			t.Errorf("%s was removed", f)
		}
	}
	for _, f := range []string{file("shop", second), dt.CataloguePath("builds/gone-aaaaaaaaaaaa.yaml")} {
		if inRemote(remote, f) {
			t.Errorf("%s is still there", f)
		}
	}
	k := dt.RemoteFile(t, remote, dt.CataloguePath("kustomization.yaml"))
	if strings.Contains(k, gitops.BuildFile("shop", second)) || strings.Contains(k, "gone-") ||
		!strings.Contains(k, gitops.BuildFile("shop", first)) || !strings.Contains(k, gitops.BuildFile("shop", third)) ||
		!strings.Contains(k, gitops.BuildFile("notes", notes)) {
		t.Fatalf("kustomization:\n%s", k)
	}
}

// When a tenant's manifest cannot be read, which builds it pins is not
// known, and no build is removed.
func TestNoBuildIsRemovedWhileAPinCannotBeRead(t *testing.T) {
	remote := dt.Remote(t, "demo")
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	body, first := buildOf("shop", "1.0.0")
	if _, err := g.MaterialiseProfile(ctx, "shop", first, body, profilebundle.ClusterOrigin("main"), meta("u-ada")); err != nil {
		t.Fatal(err)
	}
	dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): "spec: [not: a tenant\n"})
	body, second := buildOf("shop", "1.0.1")
	if _, err := g.MaterialiseProfile(ctx, "shop", second, body, profilebundle.ClusterOrigin("main"), meta("u-ada")); err != nil {
		t.Fatal(err)
	}
	if !inRemote(remote, dt.CataloguePath(gitops.BuildsDir+"/"+gitops.BuildFile("shop", first))) {
		t.Fatal("a build was removed although the pins could not be read")
	}
}
