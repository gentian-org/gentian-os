/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
)

// forANewerPlatform is a bundle with a field this release's schema does not
// declare: what a profile written for the next release looks like here.
func forANewerPlatform(bundle string) string {
	return strings.Replace(bundle, "\nspec:\n", "\nspec:\n  comesWithTheNextRelease: true\n", 1)
}

// A build whose profile this platform's schema refuses is not written to the
// catalog directory, by an install or by the platform's mover: Argo CD could
// not apply it, and the pass that takes out what the schema refuses would
// take it out again. The app stays at the build it runs.
func TestABuildForANewerPlatformIsNotInstalledOrMovedTo(t *testing.T) {
	one := profileNamed("notes", "one")
	two := forANewerPlatform(strings.ReplaceAll(one, `version: "1.0.0"`, `version: "2.0.0"`))
	content := served{"gentian": {"notes": two, "later": forANewerPlatform(profileNamed("later", "later"))}}
	src := catalogues(t, content)
	op := &rolloutsOperator{}
	h := startCatalogues(t, src, withOperator(op))
	tom := h.token(t, "tenant-demo", "tom")
	install := func(name, bundle string) (int, map[string]any) {
		return h.do(t, "POST", "/v1/tenants/demo/apps/"+name, tom,
			fmt.Sprintf(`{"coordinate":"gentian/%s","digest":%q}`, name, sha(bundle)))
	}

	code, out := install("later", content["gentian"]["later"])
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "written for a newer platform") ||
		!strings.Contains(fmt.Sprint(out["error"]), "spec.comesWithTheNextRelease") {
		t.Fatalf("install of a build for a newer platform = %d %v", code, out)
	}
	if inCatalogue(h, "later.yaml") {
		t.Fatal("a profile this platform's schema refuses was written to the catalog directory")
	}

	// The mover: the app runs build one, and the catalog's newest is for a
	// newer platform.
	content["gentian"]["notes"] = one
	if code, out := install("notes", one); code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	op.set([]map[string]any{{"tenant": "demo", "profile": "notes", "pinned": sha(one), "running": sha(one), "phase": "Done", "ready": true}})
	content["gentian"]["notes"] = two
	if moved := h.server().RunLatestMoves(context.Background()); moved != 0 {
		t.Fatalf("the platform moved %d app(s) to a build for a newer platform", moved)
	}
	g := gitops.NewGitOps(dt.Clone(t, h.remote), h.remote, dt.Cluster, gitops.Person{})
	if pinned := appNamed(t, g, "demo", "notes").Digest; pinned != sha(one) {
		t.Fatalf("pinned at %s, want %s", pinned, sha(one))
	}
	if got := dt.RemoteFile(t, h.remote, dt.CataloguePath("notes.yaml")); strings.Contains(got, "comesWithTheNextRelease") {
		t.Fatal("the build for a newer platform was written to the catalog directory")
	}
}

// A profile a tenant runs that an earlier pass took out of the catalog
// directory -- the platform running then did not know it yet -- is written
// back from the build the tenant pins once this release's schema takes it,
// byte for byte; one the schema still refuses stays out; a second pass
// writes nothing.
func TestAProfileTakenOutComesBackOnceTheSchemaTakesIt(t *testing.T) {
	notes := profileNamed("notes", "one")
	src := catalogues(t, served{"gentian": {"notes": notes}})
	h := startCatalogues(t, src)
	tom := h.token(t, "tenant-demo", "tom")
	if code, out := h.do(t, "POST", "/v1/tenants/demo/apps/notes", tom,
		fmt.Sprintf(`{"coordinate":"gentian/notes","digest":%q}`, sha(notes))); code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	before := dt.RemoteFile(t, h.remote, dt.CataloguePath("notes.yaml"))
	ctx := context.Background()

	// A second profile a tenant runs, written for a release after this one.
	// Only the repository's own writer can put it there now.
	g := gitops.NewGitOps(dt.Clone(t, h.remote), h.remote, dt.Cluster, gitops.Person{Name: "seed", Email: "seed@example.com"})
	later := []byte(forANewerPlatform(profileNamed("later", "later")))
	seed := gitops.Meta{Principal: "u-seed", Decision: "seed"}
	if _, err := g.MaterialiseProfile(ctx, "later", profilebundle.Digest(later), later, profilebundle.ClusterOrigin("gentian"), seed); err != nil {
		t.Fatal(err)
	}
	dt.Commit(t, h.remote, map[string]string{dt.TenantPath("solo"): "apiVersion: gentianos.io/v1alpha1\nkind: Tenant\nmetadata:\n  name: solo\n" +
		"spec:\n  displayName: solo\n  apps:\n  - profile: later\n    digest: " + profilebundle.Digest(later) + "\n"})

	// What the pass of the release before did to both.
	takenOut := func(obj map[string]any) ([]string, error) {
		md, _ := obj["metadata"].(map[string]any)
		if name, _ := md["name"].(string); obj["kind"] == "ComponentProfile" && (name == "notes" || name == "later") {
			return []string{"spec.something: field not declared in schema"}, nil
		}
		return nil, nil
	}
	if _, why, err := g.TakeOutRefused(ctx, takenOut, gitops.Meta{Principal: "platform:catalogue", Decision: "seed"}); err != nil || len(why) != 2 {
		t.Fatalf("take out = %v, %v", why, err)
	}
	if inCatalogue(h, "notes.yaml") || inCatalogue(h, "later.yaml") {
		t.Fatal("the take-out left a profile in place")
	}

	srv := h.server()
	if put := srv.PutBackPinned(ctx); put != 1 {
		t.Fatalf("wrote back %d profile(s), want notes alone", put)
	}
	if got := dt.RemoteFile(t, h.remote, dt.CataloguePath("notes.yaml")); got != before {
		t.Fatalf("notes.yaml written back:\n%s\nwant:\n%s", got, before)
	}
	k := dt.RemoteFile(t, h.remote, dt.CataloguePath("kustomization.yaml"))
	if !strings.Contains(k, "- notes.yaml") || !strings.Contains(k, gitops.BundleFile("notes")) || strings.Contains(k, "- later.yaml") {
		t.Fatalf("kustomization:\n%s", k)
	}
	if inCatalogue(h, "later.yaml") {
		t.Fatal("a profile this platform's schema refuses was written back")
	}
	if !inCatalogue(h, gitops.BuildsDir+"/"+gitops.BuildFile("later", profilebundle.Digest(later))) {
		t.Fatal("the build a tenant runs was removed")
	}

	tip := dt.Git(t, "", "--git-dir", h.remote, "rev-parse", "main")
	if put := srv.PutBackPinned(ctx); put != 0 {
		t.Fatalf("a second pass wrote back %d", put)
	}
	if dt.Git(t, "", "--git-dir", h.remote, "rev-parse", "main") != tip {
		t.Fatal("a pass that found nothing to write back committed something")
	}
}
