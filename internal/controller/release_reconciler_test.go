/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testIndex = `releases:
  - version: v0.5.0
    line: "0.5"
    upgradesFrom: []
    ui: {desktop: 0.1.0-v0.5.0, adminConsole: 0.1.1-v0.5.0, concierge: 0.1.0-v0.5.0}
  - version: v0.5.1
    line: "0.5"
    notes: https://example.org/v0.5.1
    upgradesFrom: ["0.5"]
    ui: {desktop: 0.1.0-v0.5.1, adminConsole: 0.1.1-v0.5.1, concierge: 0.1.0-v0.5.1}
  - version: v0.6.0
    line: "0.6"
    notes: https://example.org/v0.6.0
    upgradesFrom: []
`

type fakeResolver struct {
	head   string
	images map[string]bool
	charts map[string]string
	err    error
}

func (f fakeResolver) BranchHead(context.Context, string, string) (string, error) {
	return f.head, f.err
}
func (f fakeResolver) ImageExists(_ context.Context, image string) (bool, error) {
	return f.images[image], nil
}
func (f fakeResolver) NewestBuild(_ context.Context, repo string) (string, error) {
	if v, ok := f.charts[repo]; ok {
		return v, nil
	}
	return "", errors.New("not published")
}

func releaseFixtures(release map[string]any) []client.Object {
	claim := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gentianos.io/v1alpha1", "kind": "Cluster",
		"metadata": map[string]any{"name": "cluster", "namespace": clusterConfigNamespace},
		"spec": map[string]any{"resourceRef": map[string]any{
			"apiVersion": "gentianos.io/v1alpha1", "kind": "XCluster", "name": "cluster-abc12",
		}},
	}}
	if release != nil {
		_ = unstructured.SetNestedMap(claim.Object, release, "spec", "release")
	}
	xr := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "gentianos.io/v1alpha1", "kind": "XCluster",
		"metadata": map[string]any{"name": "cluster-abc12"},
		"status":   map[string]any{"kernelNamespaces": []any{"kernel-control"}},
	}}
	app := func(name string, spec map[string]any) *unstructured.Unstructured {
		a := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
			"metadata": map[string]any{"name": name, "namespace": argocdNamespace},
			"spec":     spec,
		}}
		return a
	}
	root := app(rootApplication, map[string]any{
		"sources": []any{
			map[string]any{
				"repoURL": "https://github.com/gentian-org/gentian-os", "targetRevision": "0123456789abcdef0123456789abcdef01234567", "path": bootstrapChartPath,
				"helm": map[string]any{"valuesObject": map[string]any{
					"gentianOsRevision": "0123456789abcdef0123456789abcdef01234567",
					"stage":             "dev",
					"operator":          map[string]any{"enabled": true, "tag": "develop-0123456"},
					"desktop":           map[string]any{"chartVersion": "0.1.0-develop.0123456"},
					"adminConsole":      map[string]any{"chartVersion": "0.1.1-develop.0123456"},
					"concierge":         map[string]any{"chartVersion": "0.1.0-develop.0123456"},
					"homesync":          map[string]any{"chartVersion": "0.1.0-develop.0123456"},
				}},
			},
			map[string]any{"repoURL": "https://github.com/example/deployments", "targetRevision": "main", "ref": "deployments"},
		},
	})
	cnpg := app("cnpg", map[string]any{
		"source": map[string]any{"repoURL": "https://github.com/gentian-org/gentian-os", "targetRevision": "0123456789abcdef0123456789abcdef01234567", "path": "charts/infra/cnpg"},
	})
	child := app("tenant-x", map[string]any{
		"source": map[string]any{"repoURL": "https://github.com/gentian-org/gentian-os", "targetRevision": "0123456789abcdef0123456789abcdef01234567", "path": "kernel/services/x"},
	})
	child.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: "argoproj.io/v1alpha1", Kind: "ApplicationSet", Name: "gentian-definitions", UID: "1"}})
	other := app("deployments-thing", map[string]any{
		"source": map[string]any{"repoURL": "https://github.com/example/deployments", "targetRevision": "main", "path": "clusters/x"},
	})
	return []client.Object{claim, xr, root, cnpg, child, other}
}

// releaseClient is a fake cluster holding the fixtures, the composite with a
// status subresource.
func releaseClient(objs []client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(objs...).WithStatusSubresource(objs[1]).Build()
}

var xclusterGVK = schema.GroupVersionKind{Group: "gentianos.io", Version: "v1alpha1", Kind: "XCluster"}

func indexServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(testIndex))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func getApp(t *testing.T, c client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	a := &unstructured.Unstructured{}
	a.SetGroupVersionKind(argoApplicationGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: argocdNamespace, Name: name}, a); err != nil {
		t.Fatal(err)
	}
	return a
}

func releaseStatus(t *testing.T, c client.Client) map[string]any {
	t.Helper()
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(xclusterGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Name: "cluster-abc12"}, xr); err != nil {
		t.Fatal(err)
	}
	status, _, _ := unstructured.NestedMap(xr.Object, "status", "release")
	return status
}

func newReconciler(c client.Client, index string, res ReleaseResolver) *ReleaseReconciler {
	at := time.Date(2026, 11, 9, 3, 0, 0, 0, time.UTC)
	return &ReleaseReconciler{Reader: c, Client: c, IndexURL: index, Resolver: res, Now: func() time.Time { return at }}
}

func TestAVersionMovesTheRootApplicationToTheRelease(t *testing.T) {
	objs := releaseFixtures(map[string]any{"version": "v0.5.1", "autoUpgrade": "patch"})
	c := releaseClient(objs)
	r := newReconciler(c, indexServer(t).URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	src := applicationSources(getApp(t, c, rootApplication))
	if rev, _, _ := unstructured.NestedString(src[0], "targetRevision"); rev != "v0.5.1" {
		t.Fatalf("the chart's revision = %q", rev)
	}
	if rev, _, _ := unstructured.NestedString(src[0], "helm", "valuesObject", "gentianOsRevision"); rev != "v0.5.1" {
		t.Fatalf("the revision the chart hands its Applications = %q", rev)
	}
	if tag, _, _ := unstructured.NestedString(src[0], "helm", "valuesObject", "operator", "tag"); tag != "0.5.1" {
		t.Fatalf("operator image tag = %q", tag)
	}
	if v, _, _ := unstructured.NestedString(src[0], "helm", "valuesObject", "adminConsole", "chartVersion"); v != "0.1.1-v0.5.1" {
		t.Fatalf("admin console chart = %q", v)
	}
	if enabled, _, _ := unstructured.NestedBool(src[0], "helm", "valuesObject", "operator", "enabled"); !enabled {
		t.Fatal("the rest of the values must stay")
	}
	if v, _, _ := unstructured.NestedString(src[0], "helm", "valuesObject", "stage"); v != "dev" {
		t.Fatal("the values beyond the release must stay")
	}
	// The home sync chart follows the image tag; an earlier plan's pin goes.
	if _, found, _ := unstructured.NestedFieldNoCopy(src[0], "helm", "valuesObject", "homesync"); found {
		t.Fatal("the home sync chart pin must be taken out")
	}
	// The deployments source of the root Application is not the platform's.
	if rev, _, _ := unstructured.NestedString(src[1], "targetRevision"); rev != "main" {
		t.Fatalf("deployments source revision = %q", rev)
	}
	// Nothing but the root Application is written: the chart's own
	// Applications follow by being rendered, an ApplicationSet's child
	// follows its set, and another repository's Application is not ours.
	for _, name := range []string{"cnpg", "tenant-x"} {
		if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, name))[0], "targetRevision"); rev == "v0.5.1" {
			t.Fatalf("Application %s must not be patched", name)
		}
	}
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, "deployments-thing"))[0], "targetRevision"); rev != "main" {
		t.Fatal("another repository's Application must not be patched")
	}
	status := releaseStatus(t, c)
	if status["state"] != releaseApplied || status["desired"] != "v0.5.1" || status["revision"] != "v0.5.1" || status["image"] != "0.5.1" || status["appliedAt"] != "2026-11-09T03:00:00Z" {
		t.Fatalf("status.release = %v", status)
	}
	// patch mode: nothing newer on the line, v0.6.0 waits for a person.
	if _, ok := status["available"]; ok || status["pending"] != "v0.6.0" || status["pendingNotes"] != "https://example.org/v0.6.0" {
		t.Fatalf("status.release offers = %v", status)
	}
}

func TestTheReleaseIsExportedForTheAlertRules(t *testing.T) {
	objs := releaseFixtures(map[string]any{"version": "v0.5.1", "autoUpgrade": "patch"})
	c := releaseClient(objs)
	r := newReconciler(c, indexServer(t).URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(releaseInfo.WithLabelValues("v0.5.1")); got != 1 {
		t.Fatalf("gentianos_release_info{version=v0.5.1} = %v", got)
	}
	if got := testutil.ToFloat64(releasePendingInfo.WithLabelValues("v0.6.0", "v0.5.1")); got != 1 {
		t.Fatalf("gentianos_release_pending_info{release=v0.6.0,running=v0.5.1} = %v", got)
	}
	// An index that cannot be read takes no pending release away.
	r.IndexURL = "http://127.0.0.1:1/index.yaml"
	_ = r.Once(context.Background())
	if n := testutil.CollectAndCount(releasePendingInfo); n != 1 {
		t.Fatalf("pending series after an unreadable index = %d", n)
	}
	// The cluster moves to v0.6.0: one release series, nothing pending.
	r.IndexURL = indexServer(t).URL
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(clusterClaimGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: clusterConfigNamespace, Name: "cluster"}, claim); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(claim.Object, "v0.6.0", "spec", "release", "version")
	if err := c.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(releaseInfo); n != 1 || testutil.ToFloat64(releaseInfo.WithLabelValues("v0.6.0")) != 1 {
		t.Fatalf("gentianos_release_info after the move: %d series", n)
	}
	if n := testutil.CollectAndCount(releasePendingInfo); n != 0 {
		t.Fatalf("pending series after the move = %d", n)
	}
}

func TestAVersionTheIndexDoesNotListIsRefused(t *testing.T) {
	objs := releaseFixtures(map[string]any{"version": "v0.9.9"})
	c := releaseClient(objs)
	if err := newReconciler(c, indexServer(t).URL, fakeResolver{}).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, "cnpg"))[0], "targetRevision"); rev == "v0.9.9" {
		t.Fatal("a refused version must move nothing")
	}
	if status := releaseStatus(t, c); status["state"] != releaseRefused {
		t.Fatalf("status.release = %v", status)
	}
}

func TestATrackFollowsTheBranchOnceItsBuildIsPublished(t *testing.T) {
	objs := releaseFixtures(map[string]any{"track": "develop"})
	c := releaseClient(objs)
	head := "89abcdef0123456789abcdef0123456789abcdef"
	res := fakeResolver{head: head, images: map[string]bool{}, charts: map[string]string{
		"ghcr.io/gentian-org/charts/gentian-portal": "0.5.3-dev.690.g1111111",
		"ghcr.io/gentian-org/charts/admin-console":  "0.5.3-dev.688.g2222222",
		"ghcr.io/gentian-org/charts/concierge":      "0.5.3-dev.671.g3333333",
		"ghcr.io/gentian-org/charts/homesync":       "0.5.3-dev.4410.g89abcde",
		"ghcr.io/gentian-org/charts/porter":         "0.5.3-dev.4410.g89abcde",
		"ghcr.io/gentian-org/charts/liaison":        "0.5.3-dev.4410.g89abcde",
	}}
	r := newReconciler(c, indexServer(t).URL, res)
	// Not built yet: the cluster waits where it is.
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status := releaseStatus(t, c); status["state"] != releasePending || status["desired"] != "develop" {
		t.Fatalf("status.release before the build = %v", status)
	}
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, rootApplication))[0], "targetRevision"); rev == head {
		t.Fatal("an unpublished build must move nothing")
	}
	// Built: everything follows the commit.
	res.images["ghcr.io/gentian-org/gentian-os:develop-89abcde"] = true
	r.Resolver = res
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	src := applicationSources(getApp(t, c, rootApplication))[0]
	if rev, _, _ := unstructured.NestedString(src, "targetRevision"); rev != head {
		t.Fatalf("the chart's revision = %q", rev)
	}
	if rev, _, _ := unstructured.NestedString(src, "helm", "valuesObject", "gentianOsRevision"); rev != head {
		t.Fatalf("the revision the chart hands its Applications = %q", rev)
	}
	if tag, _, _ := unstructured.NestedString(src, "helm", "valuesObject", "operator", "tag"); tag != "develop-89abcde" {
		t.Fatalf("operator image tag = %q", tag)
	}
	if v, _, _ := unstructured.NestedString(src, "helm", "valuesObject", "desktop", "chartVersion"); v != "0.5.3-dev.690.g1111111" {
		t.Fatalf("desktop chart = %q", v)
	}
	// A branch build's image tag does not say its chart's version, so the
	// components published with the operator are named too.
	for _, key := range []string{"homesync", "porter", "liaison"} {
		if v, _, _ := unstructured.NestedString(src, "helm", "valuesObject", key, "chartVersion"); v != "0.5.3-dev.4410.g89abcde" {
			t.Fatalf("%s chart = %q", key, v)
		}
	}
	status := releaseStatus(t, c)
	if status["state"] != releaseApplied || status["revision"] != head || status["image"] != "develop-89abcde" {
		t.Fatalf("status.release = %v", status)
	}
	if _, ok := status["pending"]; ok {
		t.Fatal("a track has no pending release")
	}
}

func TestAClusterWithoutTheRootApplicationWaitsForTheInstaller(t *testing.T) {
	objs := releaseFixtures(map[string]any{"version": "v0.5.1"})
	var kept []client.Object
	for _, o := range objs {
		if o.GetName() != rootApplication {
			kept = append(kept, o)
		}
	}
	c := releaseClient(kept)
	r := newReconciler(c, indexServer(t).URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	if status["state"] != releasePending || !strings.Contains(fmt.Sprint(status["message"]), rootApplication) {
		t.Fatalf("status.release = %v", status)
	}
	if _, ok := status["revision"]; ok {
		t.Fatalf("nothing was applied, and the status must not say otherwise: %v", status)
	}
	// The Applications the installer applied itself are left as they are.
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, "cnpg"))[0], "targetRevision"); rev == "v0.5.1" {
		t.Fatal("an Application of the chart must not be patched")
	}
}

func TestAClaimWithoutAReleaseIsUnmanagedButToldWhatExists(t *testing.T) {
	objs := releaseFixtures(nil)
	c := releaseClient(objs)
	if err := newReconciler(c, indexServer(t).URL, fakeResolver{}).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	if status["state"] != releaseUnmanaged || status["pending"] == "" {
		t.Fatalf("status.release = %v", status)
	}
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, "cnpg"))[0], "targetRevision"); rev != "0123456789abcdef0123456789abcdef01234567" {
		t.Fatal("an unmanaged cluster must move nothing")
	}
}

func TestTheReleaseStatusIsReplacedNotMerged(t *testing.T) {
	objs := releaseFixtures(map[string]any{"version": "v0.5.1", "autoUpgrade": "patch"})
	c := releaseClient(objs)
	r := newReconciler(c, indexServer(t).URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	if releaseStatus(t, c)["pending"] != "v0.6.0" {
		t.Fatal("v0.6.0 should be pending")
	}
	// The index moves on: v0.6.0 is now in place from 0.5 and the mode is minor.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("releases:\n  - version: v0.5.1\n    line: \"0.5\"\n  - version: v0.6.0\n    line: \"0.6\"\n    upgradesFrom: [\"0.5\"]\n"))
	}))
	defer srv.Close()
	r.IndexURL = srv.URL
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(clusterClaimGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: clusterConfigNamespace, Name: "cluster"}, claim); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(claim.Object, "minor", "spec", "release", "autoUpgrade")
	if err := c.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	if status["available"] != "v0.6.0" {
		t.Fatalf("available = %v", status)
	}
	if _, ok := status["pending"]; ok {
		t.Fatalf("pending must be gone once the mode takes the release: %v", status)
	}
	// And what the composition wrote is still there.
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(xclusterGVK)
	_ = c.Get(context.Background(), types.NamespacedName{Name: "cluster-abc12"}, xr)
	if ns, _, _ := unstructured.NestedStringSlice(xr.Object, "status", "kernelNamespaces"); len(ns) != 1 {
		t.Fatalf("status.kernelNamespaces = %v", ns)
	}
}

func TestMainIsNoTrack(t *testing.T) {
	objs := releaseFixtures(map[string]any{"track": "main"})
	c := releaseClient(objs)
	head := "89abcdef0123456789abcdef0123456789abcdef"
	res := fakeResolver{head: head, images: map[string]bool{"ghcr.io/gentian-org/gentian-os:main-89abcde": true}}
	if err := newReconciler(c, indexServer(t).URL, res).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	message, _ := status["message"].(string)
	if status["state"] != releaseRefused || !strings.Contains(message, "kubectl gentian release set") || !strings.Contains(message, "the newest is v0.6.0") {
		t.Fatalf("status.release = %v", status)
	}
	if rev, _, _ := unstructured.NestedString(applicationSources(getApp(t, c, "cnpg"))[0], "targetRevision"); rev == head {
		t.Fatal("a refused track must move nothing")
	}
}

func TestTheNewestBuildIsTheHighestBySemver(t *testing.T) {
	best := ""
	for _, tag := range []string{
		"0.1.0-develop", "0.1.0-develop.89abcde", "0.1.0-v0.5.2", "0.5.2", "0.5.3",
		"0.5.3-dev.9.gaaaaaaa", "0.5.3-dev.812.g0123456", "0.5.3-dev.90.gbbbbbbb",
		"0.5.4-dev.3.gccccccc", "0.5.4-dev.3", "sha256-abc.sig",
	} {
		if newerBuild(tag, best) {
			best = tag
		}
	}
	if best != "0.5.4-dev.3.gccccccc" {
		t.Fatalf("newest build = %q", best)
	}
	if newerBuild("0.5.3", "") || newerBuild("0.1.0-develop.89abcde", "") {
		t.Fatal("a release and a version of the old scheme are no builds of a branch")
	}
}

func TestTheNextPageOfAListIsReadOffItsLinkHeader(t *testing.T) {
	for link, want := range map[string]string{
		"": "",
		`</v2/org/charts/x/tags/list?last=0.5.3&n=1000>; rel="next"`: "https://ghcr.io/v2/org/charts/x/tags/list?last=0.5.3&n=1000",
		`<https://r.example/v2/x/tags/list?last=a>; rel="next"`:      "https://r.example/v2/x/tags/list?last=a",
		`</v2/x/tags/list?last=a>; rel="prev"`:                       "",
	} {
		if got := nextPage("ghcr.io", link); got != want {
			t.Errorf("nextPage(%q) = %q, want %q", link, got, want)
		}
	}
}

func TestAReleaseThatNeedsAPersonIsReportedWithWhatItNeeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`releases:
  - {version: v0.5.1, upgradesFrom: ["0.5"], manual: "installer run", notes: "https://example.org/v0.5.1"}
  - {version: v0.5.2, upgradesFrom: [], manual: "vault restart", notes: "https://example.org/v0.5.2"}
  - {version: v0.5.3, upgradesFrom: ["0.5"]}
`))
	}))
	defer srv.Close()
	// The cluster was set to v0.5.1 by a person; nobody confirmed its steps.
	c := releaseClient(releaseFixtures(map[string]any{"version": "v0.5.1", "autoUpgrade": "patch"}))
	r := newReconciler(c, srv.URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	if _, ok := status["available"]; ok {
		t.Fatalf("nothing is taken past a release that needs a person: %v", status)
	}
	if status["pending"] != "v0.5.2" || status["pendingManual"] != "vault restart" {
		t.Fatalf("the barrier and what it needs = %v", status)
	}
	if status["unconfirmed"] != "v0.5.1" || status["unconfirmedManual"] != "installer run" || status["unconfirmedNotes"] != "https://example.org/v0.5.1" {
		t.Fatalf("the release whose steps nobody confirmed = %v", status)
	}

	// A person sets v0.5.2 and confirms it: v0.5.3 is taken.
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(clusterClaimGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: clusterConfigNamespace, Name: "cluster"}, claim); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(claim.Object, "v0.5.2", "spec", "release", "version")
	_ = unstructured.SetNestedField(claim.Object, "v0.5.2", "spec", "release", "confirmed")
	if err := c.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status = releaseStatus(t, c)
	if status["available"] != "v0.5.3" {
		t.Fatalf("confirmed, the next patch is taken: %v", status)
	}
	for _, k := range []string{"pending", "pendingManual", "unconfirmed", "unconfirmedManual"} {
		if _, ok := status[k]; ok {
			t.Fatalf("%s must be gone: %v", k, status)
		}
	}
}

func TestAReleaseInsideTheClustersDelayWaitsForNobody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`releases:
  - {version: v0.5.1, date: 2026-11-01, upgradesFrom: ["0.5"]}
  - {version: v0.5.2, date: 2026-11-08, upgradesFrom: ["0.5"]}
`))
	}))
	defer srv.Close()
	// The reconciler's clock is 2026-11-09T03:00:00Z; the default delay is three days.
	c := releaseClient(releaseFixtures(map[string]any{"version": "v0.5.1", "autoUpgrade": "patch"}))
	r := newReconciler(c, srv.URL, fakeResolver{})
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status := releaseStatus(t, c)
	if status["waiting"] != "v0.5.2" || status["waitingUntil"] != "2026-11-11T00:00:00Z" {
		t.Fatalf("the release inside its delay = %v", status)
	}
	for _, k := range []string{"available", "pending"} {
		if _, ok := status[k]; ok {
			t.Fatalf("a release that waits for a day is neither taken nor a person's: %v", status)
		}
	}
	// The cluster says one day: the release is old enough.
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(clusterClaimGVK)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: clusterConfigNamespace, Name: "cluster"}, claim); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(claim.Object, int64(1), "spec", "release", "delayDays")
	if err := c.Update(context.Background(), claim); err != nil {
		t.Fatal(err)
	}
	if err := r.Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	status = releaseStatus(t, c)
	if _, ok := status["waiting"]; ok || status["available"] != "v0.5.2" {
		t.Fatalf("after the delay = %v", status)
	}
}
