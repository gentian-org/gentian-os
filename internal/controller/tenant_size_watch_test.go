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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A tenant's size is read when a component is rendered, so the components
// are told when it changes, and by nothing else that changes on a tenant.
func TestOnlyASizeChangeTellsTheComponentsOfTheTenant(t *testing.T) {
	medium := &gentianov1alpha1.Tenant{Spec: gentianov1alpha1.TenantSpec{Size: "medium"}}
	small := medium.DeepCopy()
	small.Spec.Size = "small"
	unset := medium.DeepCopy()
	unset.Spec.Size = ""
	other := medium.DeepCopy()
	other.Status.Phase = gentianov1alpha1.TenantPhaseReady

	p := sizeChanged()
	if !p.Update(event.UpdateEvent{ObjectOld: medium, ObjectNew: small}) {
		t.Error("a tenant moved from medium to small tells nobody")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: medium, ObjectNew: unset}) {
		t.Error("a tenant put back on the cluster's default tells nobody")
	}
	if p.Update(event.UpdateEvent{ObjectOld: medium, ObjectNew: other}) {
		t.Error("a change that is not the size tells the components")
	}
}

// The cluster's default is in gentian-cluster-config; only a change to that
// key of that ConfigMap counts.
func TestOnlyTheDefaultSizeOfTheClusterConfigCounts(t *testing.T) {
	config := func(name, size, other string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: clusterConfigNamespace},
			Data:       map[string]string{tenantSizeKey: size, "mail.serviceMode": other},
		}
	}
	p := defaultSizeChanged()
	if !p.Update(event.UpdateEvent{ObjectOld: config(clusterConfigName, "small", "relay"), ObjectNew: config(clusterConfigName, "medium", "relay")}) {
		t.Error("a new default size tells nobody")
	}
	if p.Update(event.UpdateEvent{ObjectOld: config(clusterConfigName, "small", "relay"), ObjectNew: config(clusterConfigName, "small", "internal")}) {
		t.Error("another key of the cluster's config tells the components")
	}
	if p.Update(event.UpdateEvent{ObjectOld: config("something-else", "small", ""), ObjectNew: config("something-else", "large", "")}) {
		t.Error("a ConfigMap that is not the cluster's config tells the components")
	}
}

// A new default re-renders the tenants that follow it, and not those that
// name a size of their own.
func TestTheDefaultSizeReachesOnlyTheTenantsThatFollowIt(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := gentianov1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	follows := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	own := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "corp"}, Spec: gentianov1alpha1.TenantSpec{Size: "large"}}
	comp := func(name, ns string) *gentianov1alpha1.Component {
		return &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(follows, own,
		comp("wiki", follows.NamespaceName()), comp("tasks", follows.NamespaceName()),
		comp("erp", own.NamespaceName())).Build()

	var got []string
	for _, r := range componentsOfTenantsOnTheDefaultSize(context.Background(), c) {
		got = append(got, r.Namespace+"/"+r.Name)
	}
	slices.Sort(got)
	want := []string{follows.NamespaceName() + "/tasks", follows.NamespaceName() + "/wiki"}
	if !slices.Equal(got, want) {
		t.Fatalf("re-rendered %v, want %v", got, want)
	}

	got = nil
	for _, r := range componentsOfTenant(context.Background(), c, own) {
		got = append(got, r.Namespace+"/"+r.Name)
	}
	if !slices.Equal(got, []string{own.NamespaceName() + "/erp"}) {
		t.Fatalf("a resized tenant re-rendered %v, want its one component", got)
	}
}
