/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/event"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The hosts the cluster serves itself in these tests, at the edge's address.
var ownHostsFixture = map[string]string{
	"aluvian.io":               "10.96.42.170",
	"store-service.aluvian.io": "10.96.42.170",
}

// A granted host the cluster serves itself is not the gateway's: it would
// resolve to the edge's private address, which the gateway may not reach.
func TestAHostTheClusterServesItselfLeavesTheGateway(t *testing.T) {
	own := ownHostsFixture
	outside, inside := splitOwnHosts([]string{"api.stripe.com", "store-service.aluvian.io", "mcp.plaud.ai:8443"}, own)
	if !slices.Equal(outside, []string{"api.stripe.com", "mcp.plaud.ai:8443"}) {
		t.Errorf("carried by the gateway: %v", outside)
	}
	if !slices.Equal(inside, []string{"store-service.aluvian.io"}) {
		t.Errorf("served by the cluster: %v", inside)
	}
}

// The component reaches a host the cluster serves itself at the edge's
// pods, on the port the host's port forwards to, and on no other.
func TestAHostTheClusterServesItselfOpensTheEdgesPodsOnItsPort(t *testing.T) {
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kernel-edge", Name: "edge"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "edge"},
			Ports: []corev1.ServicePort{
				{Name: "http", Port: 80, TargetPort: intstr.FromInt32(10080)},
				{Name: "https", Port: 443, TargetPort: intstr.FromInt32(10443)},
			},
		},
	}
	rule := ownHostsEgress(svc, []string{"store-service.aluvian.io"})
	if rule == nil {
		t.Fatal("no rule for a host the cluster serves itself")
	}
	if len(rule.Ports) != 1 || rule.Ports[0].Port.IntVal != 10443 {
		t.Fatalf("ports %v, want 10443 alone", rule.Ports)
	}
	peer := rule.To[0]
	if peer.NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kernel-edge" || peer.PodSelector.MatchLabels["app"] != "edge" {
		t.Fatalf("peer %+v, want the edge Service's pods", peer)
	}
	if ownHostsEgress(svc, []string{"store-service.aluvian.io:8443"}) != nil {
		t.Error("a port the edge does not serve opened something")
	}
	if ownHostsEgress(svc, nil) != nil {
		t.Error("no host opened something")
	}
}

// A route whose hosts or Gateway change wakes the apps asking for egress;
// any other change to a route does not.
func TestAChangeToTheServedHostsWakesTheAppsAskingForEgress(t *testing.T) {
	changed := servedHostsChanged()
	route := func(parent string, hosts ...string) *gatewayv1.HTTPRoute {
		return servedTestRoute("tenant-acme", "web", edgeTestParentRef(parent), hosts...)
	}
	old := route(AuthenticatedGatewayName, "wiki.acme.k.example")
	if !changed.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: route(AuthenticatedGatewayName, "docs.acme.k.example")}) {
		t.Error("a host leaving a route woke nothing")
	}
	if !changed.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: route(InsideGatewayName, "wiki.acme.k.example")}) {
		t.Error("a route moving to the inside Gateway woke nothing")
	}
	relabeled := route(AuthenticatedGatewayName, "wiki.acme.k.example")
	relabeled.Labels = map[string]string{"x": "y"}
	if changed.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: relabeled}) {
		t.Error("a change that moves no host woke the apps")
	}
	if !changed.Create(event.CreateEvent{Object: old}) || !changed.Delete(event.DeleteEvent{Object: old}) {
		t.Error("a route appearing or going woke nothing")
	}
}
