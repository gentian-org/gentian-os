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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func lbNode(name string, addrs ...string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, a := range addrs {
		n.Status.Addresses = append(n.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: a})
	}
	return n
}

func lbService(name string, typ corev1.ServiceType) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kernel-edge",
			Annotations: map[string]string{"owner": "kept"}},
		Spec: corev1.ServiceSpec{Type: typ},
	}
}

func TestNodesDigestOrderAndAddresses(t *testing.T) {
	a, b := *lbNode("a", "10.0.0.1"), *lbNode("b", "10.0.0.2")
	if NodesDigest([]corev1.Node{a, b}) != NodesDigest([]corev1.Node{b, a}) {
		t.Fatal("the digest depends on the listing's order")
	}
	noAddr := *lbNode("b")
	if NodesDigest([]corev1.Node{a, noAddr}) == NodesDigest([]corev1.Node{a, b}) {
		t.Fatal("a node getting its address does not change the digest")
	}
}

func TestLoadBalancerNodesStampsAndRestamps(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	ctx := context.Background()
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		lbNode("a", "10.0.0.1"), lbNode("b"),
		lbService("edge", corev1.ServiceTypeLoadBalancer),
		lbService("inside", corev1.ServiceTypeClusterIP),
	).Build()
	r := &LoadBalancerNodes{Client: c}
	key := client.ObjectKey{Namespace: "kernel-edge", Name: "edge"}

	stamp := func() string {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var svc corev1.Service
		if err := c.Get(ctx, key, &svc); err != nil {
			t.Fatal(err)
		}
		if svc.Annotations["owner"] != "kept" {
			t.Fatal("another annotation was lost")
		}
		return svc.Annotations[LoadBalancerNodesAnnotation]
	}
	first := stamp()
	if first == "" {
		t.Fatal("the LoadBalancer Service was not stamped")
	}

	// Node b gets its address: the stamp changes, so the cloud controller
	// ensures the load balancer again.
	var b corev1.Node
	_ = c.Get(ctx, client.ObjectKey{Name: "b"}, &b)
	b.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.2"}}
	if err := c.Status().Update(ctx, &b); err != nil {
		t.Fatal(err)
	}
	if second := stamp(); second == first {
		t.Fatal("a node's new address did not change the stamp")
	}

	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "kernel-edge", Name: "inside"}}); err != nil {
		t.Fatal(err)
	}
	var inside corev1.Service
	_ = c.Get(ctx, client.ObjectKey{Namespace: "kernel-edge", Name: "inside"}, &inside)
	if _, ok := inside.Annotations[LoadBalancerNodesAnnotation]; ok {
		t.Fatal("a ClusterIP Service was stamped")
	}

	if got := r.allLoadBalancers(ctx, nil); len(got) != 1 || got[0].Name != "edge" {
		t.Fatalf("a node change requeues %v, want only the LoadBalancer Service", got)
	}
}

func TestNodeSetChangedIgnoresHeartbeats(t *testing.T) {
	p := nodeSetChanged()
	old := lbNode("a", "10.0.0.1")
	beat := old.DeepCopy()
	beat.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: beat}) {
		t.Fatal("a status heartbeat requeues every load balancer")
	}
	moved := lbNode("a", "10.0.0.9")
	if !p.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: moved}) {
		t.Fatal("a changed address is not noticed")
	}
}
