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
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// recordingIngress is an edge ingress that remembers the routes it was asked
// to program.
type recordingIngress struct {
	routes map[string]string
}

func (r *recordingIngress) EnsureRoute(_ context.Context, hostname, service string) error {
	if r.routes == nil {
		r.routes = map[string]string{}
	}
	r.routes[hostname] = service
	return nil
}

func (r *recordingIngress) DeleteRoute(_ context.Context, hostname string) error {
	delete(r.routes, hostname)
	return nil
}

func (r *recordingIngress) DNSAnnotations() map[string]string { return nil }

// A host the perimeter publishes gets a tunnel rule of its own. Left to the
// tenant's wildcard rule it shares that rule's connections with the hosts
// behind sign-in, reaches the authenticated listener and is answered 421.
func TestEveryPublishedHostGetsATunnelRuleOfItsOwn(t *testing.T) {
	ctx := context.Background()
	tenant := acmeTenantFixture()
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{{
		Install: "nextcloud-base-ce", ExposureName: "shares", Owner: "u-tom",
		ExpiresAt: exposureEnds(time.Now().Add(24 * time.Hour)),
	}}
	edge := &corev1.Service{}
	edge.Name, edge.Namespace = "envoy-edge", "kernel-edge"
	edge.Labels = kernelEdgeServiceLabels()
	edge.Spec.Ports = []corev1.ServicePort{{Port: 443}}
	objects := []client.Object{tenant, edge}
	for _, p := range perimeterProfiles() {
		objects = append(objects, p)
	}
	c := fake.NewClientBuilder().WithScheme(perimeterScheme()).WithObjects(objects...).Build()

	ing := &recordingIngress{}
	if err := ensureKernelGatewayTunnelIngress(ctx, c, ing, "k.example", "", "", "kernel"); err != nil {
		t.Fatal(err)
	}
	origin := "https://envoy-edge.kernel-edge.svc.cluster.local:443"
	if got, ok := ing.routes["share.acme.k.example"]; !ok || got != origin {
		t.Fatalf("the published host is routed to %q (present %v); want a rule of its own to %s; routes %v",
			got, ok, origin, ing.routes)
	}
}
