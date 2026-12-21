/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package catalogue_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
)

// stepSource serves a catalog whose current build of nextcloud-base-ce is
// one profile and keeps an earlier one as a step.
func stepSource(t *testing.T, current, step string) (*catalogue.Fetcher, catalogue.Source) {
	t.Helper()
	stepHex := strings.TrimPrefix(digestOf(step), "sha256:")
	index := "entries:\n  - name: nextcloud-base-ce\n    version: \"2.0.0\"\n    digest: " + digestOf(current) +
		"\n    upgradeFrom: \">=1.0.0\"\n    steps:\n      - version: \"1.0.0\"\n        digest: " + strings.ToUpper(stepHex) +
		"\n        platform: \">=0.5\"\n      - version: \"0.9.0\"\n        digest: not-a-digest\n"
	files := map[string]string{
		"/index.yaml":                                       index,
		"/profiles/nextcloud-base-ce.yaml":                  current,
		"/profiles/nextcloud-base-ce/" + stepHex + ".yaml": step,
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	f := catalogue.NewFetcher()
	f.Client = srv.Client()
	return f, catalogue.Source{Key: "cluster/main", Name: "main", URL: srv.URL}
}

func TestAStepBuildIsFetchedFromWhereItsSourceKeepsIt(t *testing.T) {
	current := strings.Replace(nextcloudProfile, `version: "1.0.0"`+"\n  package", `version: "2.0.0"`+"\n  package", 1)
	f, src := stepSource(t, current, nextcloudProfile)
	ctx := context.Background()

	got, err := f.Fetch(ctx, src, "nextcloud-base-ce", digestOf(nextcloudProfile))
	if err != nil {
		t.Fatalf("the step build: %v", err)
	}
	if got.Definition.Spec.Version != "1.0.0" || got.Digest != digestOf(nextcloudProfile) {
		t.Fatalf("fetched %s at %s, want the step build 1.0.0", got.Definition.Spec.Version, got.Digest)
	}
	if got, err := f.Fetch(ctx, src, "nextcloud-base-ce", digestOf(current)); err != nil || got.Definition.Spec.Version != "2.0.0" {
		t.Fatalf("the current build: %v", err)
	}
	// A build it serves neither as current nor as a step is still the
	// mismatch it always was.
	if _, err := f.Fetch(ctx, src, "nextcloud-base-ce", digestOf("something else")); !errors.Is(err, catalogue.ErrDigestMismatch) {
		t.Fatalf("a build the source does not serve: %v, want a digest mismatch", err)
	}
}

func TestTheIndexListsAnEntrysStepsAndDropsOnesThatNameNoBuild(t *testing.T) {
	current := strings.Replace(nextcloudProfile, `version: "1.0.0"`+"\n  package", `version: "2.0.0"`+"\n  package", 1)
	f, src := stepSource(t, current, nextcloudProfile)
	listing, err := f.Index(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Entries) != 1 {
		t.Fatalf("entries: %+v", listing.Entries)
	}
	e := listing.Entries[0]
	if e.UpgradeFrom != ">=1.0.0" || len(e.Steps) != 1 || e.Steps[0].Digest != digestOf(nextcloudProfile) {
		t.Fatalf("entry: %+v", e)
	}
	builds := e.Builds()
	if len(builds) != 2 || builds[0].Version != "2.0.0" || builds[1].Version != "1.0.0" ||
		builds[1].Platform != ">=0.5" || builds[1].Name != "nextcloud-base-ce" || len(builds[1].Steps) != 0 {
		t.Fatalf("builds: %+v", builds)
	}
}
