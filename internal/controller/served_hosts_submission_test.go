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
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// submission.<kernelDomain> is served at Postfix's own Service, not the
// edge's, and only once that Service has an address.
func TestSubmissionIsServedAtPostfix(t *testing.T) {
	t.Setenv("GENTIAN_STAGE", "prod")
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)

	edge := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "envoy-edge", Namespace: "kernel-edge",
			Labels: map[string]string{"gateway.envoyproxy.io/owning-gatewayclass": GentianGatewayClassName}},
		Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.10"},
	}

	// No Postfix Service yet: no entry, and nothing else is held back.
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(edge).Build()
	got, err := servedHosts(context.Background(), c, "platform.example.test", "multi", "kernel")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["submission.platform.example.test"]; ok || got["id.platform.example.test"] != "10.0.0.10" {
		t.Fatalf("without Postfix's Service: want the kernel's hosts and no submission entry, got %v", got)
	}

	postfix := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "postfix-prod", Namespace: postfixNamespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.25"},
	}
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(edge, postfix).Build()
	got, err = servedHosts(context.Background(), c, "platform.example.test", "multi", "kernel")
	if err != nil {
		t.Fatal(err)
	}
	if got["submission.platform.example.test"] != "10.0.0.25" {
		t.Fatalf("want submission.<kernelDomain> at Postfix's ClusterIP, got %v", got)
	}
}
