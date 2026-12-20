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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The edge reads the PROXY header exactly where its load balancer sends one:
// on both Gateways behind the balancer, on every listener's own policy too,
// and not on the inside Gateway, which no balancer is in front of (#1997).
func TestTheEdgeReadsTheProxyHeaderWhereItsBalancerSendsOne(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	edge := &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "envoy-edge", Namespace: servicesNamespace,
		Labels:      map[string]string{"gateway.envoyproxy.io/owning-gatewayclass": GentianGatewayClassName},
		Annotations: map[string]string{edgeProxyProtocolAnnotation: "true"},
	}}
	objects := []client.Object{edge}
	for _, name := range []string{AuthenticatedGatewayName, PerimeterGatewayName, InsideGatewayName} {
		objects = append(objects, &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: servicesNamespace}})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	r := &GatewayPlatformReconciler{Client: c}

	optional := func(name string) (bool, bool) {
		t.Helper()
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(clientTrafficPolicyGVK)
		if err := c.Get(ctx, client.ObjectKey{Namespace: servicesNamespace, Name: name}, got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		_, present, _ := unstructured.NestedMap(got.Object, "spec", "proxyProtocol")
		value, _, _ := unstructured.NestedBool(got.Object, "spec", "proxyProtocol", "optional")
		return present, value
	}
	write := func() {
		t.Helper()
		if _, err := r.ensureGatewayClientTrafficPolicies(ctx); err != nil {
			t.Fatal(err)
		}
		if err := r.ensureKernelClientTrafficPolicyNamed(ctx, "kernel-wildcard", wildcardListenerName, wildcardListenerClientTrafficPolicySpec(false)); err != nil {
			t.Fatal(err)
		}
	}

	write()
	for _, name := range []string{"ctp-gateway-authenticated", "ctp-gateway-perimeter", "ctp-kernel-wildcard"} {
		if present, opt := optional(name); !present || !opt {
			t.Fatalf("%s: PROXY header read = %v, optional = %v; want an optional header, as pods reach Envoy without the balancer", name, present, opt)
		}
	}
	if present, _ := optional("ctp-gateway-inside"); present {
		t.Fatal("the inside Gateway reads a PROXY header, though no load balancer is in front of it")
	}

	// Switched off on the Service, the setting goes from every policy again.
	edge.Annotations = nil
	if err := c.Update(ctx, edge); err != nil {
		t.Fatal(err)
	}
	write()
	for _, name := range []string{"ctp-gateway-authenticated", "ctp-gateway-perimeter", "ctp-kernel-wildcard"} {
		if present, _ := optional(name); present {
			t.Fatalf("%s still reads a PROXY header after the Service stopped saying it gets one", name)
		}
	}
}
