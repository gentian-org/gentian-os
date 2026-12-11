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
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/layout"
)

func sweepDigest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

// A ProfileBuild Argo CD lists as requiring pruning is deleted when no
// tenant pins it and no component pins, runs or moves to it. One a tenant
// or a component still names stays, and so does one Argo CD still declares
// or does not list at all.
func TestTheSweepDeletesOnlyTheBuildsNothingNeeds(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := gentianov1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	build := func(name, digest string) *gentianov1alpha1.ProfileBuild {
		return &gentianov1alpha1.ProfileBuild{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: catalogueNamespace()},
			Spec:       gentianov1alpha1.ProfileBuildSpec{Profile: "shop", Digest: digest},
		}
	}
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "demo"},
		Spec: gentianov1alpha1.TenantSpec{Apps: []gentianov1alpha1.TenantApp{
			{Profile: "shop", Digest: sweepDigest("b")},
			{Profile: "wiki", AddonPins: []gentianov1alpha1.AddonPin{{Name: "deck", Digest: sweepDigest("c")}}},
		}},
	}
	component := &gentianov1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: "tenant-demo"},
		Spec:       gentianov1alpha1.ComponentSpec{ProfileRef: gentianov1alpha1.ProfileRef{Name: "shop", Digest: sweepDigest("b")}},
		Status: gentianov1alpha1.ComponentStatus{
			Rollout: &gentianov1alpha1.RolloutStatus{Digest: sweepDigest("d"), Target: sweepDigest("b")},
		},
	}
	entry := func(name string, prune bool) any {
		r := map[string]any{"group": "gentianos.io", "kind": "ProfileBuild", "namespace": catalogueNamespace(), "name": name}
		if prune {
			r["requiresPruning"] = true
		}
		return r
	}
	app := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": map[string]any{"name": "gentian-catalogue-prod", "namespace": layout.Namespace(layout.GitOps)},
		"status": map[string]any{"resources": []any{
			entry("shop-aaaaaaaaaaaa", true),
			entry("shop-bbbbbbbbbbbb", true),
			entry("deck-cccccccccccc", true),
			entry("shop-dddddddddddd", true),
			entry("shop-eeeeeeeeeeee", false),
		}},
	}}
	objs := []client.Object{
		build("shop-aaaaaaaaaaaa", sweepDigest("a")),
		build("shop-bbbbbbbbbbbb", sweepDigest("b")),
		build("deck-cccccccccccc", sweepDigest("c")),
		build("shop-dddddddddddd", sweepDigest("d")),
		build("shop-eeeeeeeeeeee", sweepDigest("e")),
		build("shop-ffffffffffff", sweepDigest("f")),
		tenant, component, app,
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithStatusSubresource(component).Build()
	sweep := &ProfileBuildSweep{Client: c, Reader: c}

	deleted, err := sweep.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(deleted, []string{"shop-aaaaaaaaaaaa"}) {
		t.Fatalf("deleted = %v, want only shop-aaaaaaaaaaaa", deleted)
	}
	for _, name := range []string{"shop-bbbbbbbbbbbb", "deck-cccccccccccc", "shop-dddddddddddd", "shop-eeeeeeeeeeee", "shop-ffffffffffff"} {
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: catalogueNamespace(), Name: name}, &gentianov1alpha1.ProfileBuild{}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	err = c.Get(context.Background(), types.NamespacedName{Namespace: catalogueNamespace(), Name: "shop-aaaaaaaaaaaa"}, &gentianov1alpha1.ProfileBuild{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("shop-aaaaaaaaaaaa: %v, want gone", err)
	}
}

// Without Argo CD's Application for the catalog nothing is known to be
// gone from the directory, and nothing is deleted.
func TestTheSweepDeletesNothingWithoutTheCatalogueApplication(t *testing.T) {
	s := runtime.NewScheme()
	if err := gentianov1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	b := &gentianov1alpha1.ProfileBuild{
		ObjectMeta: metav1.ObjectMeta{Name: "shop-aaaaaaaaaaaa", Namespace: catalogueNamespace()},
		Spec:       gentianov1alpha1.ProfileBuildSpec{Profile: "shop", Digest: sweepDigest("a")},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(b).Build()
	deleted, err := (&ProfileBuildSweep{Client: c, Reader: c}).Pass(context.Background())
	if err != nil || len(deleted) != 0 {
		t.Fatalf("deleted = %v, %v", deleted, err)
	}
}
