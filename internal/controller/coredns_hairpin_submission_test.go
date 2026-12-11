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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// submission.<kernelDomain> is answered with the address of Postfix's own
// Service, not the edge's, and only once that Service has one.
func TestCoreDNSHairpin_SubmissionAtPostfix(t *testing.T) {
	t.Setenv("GENTIAN_STAGE", "prod")
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = gatewayv1.Install(scheme)
	corefile := `.:53 {
    errors
    kubernetes cluster.local in-addr.arpa ip6.arpa {
        pods insecure
        fallthrough in-addr.arpa ip6.arpa
    }
    forward . /etc/resolv.conf
}`
	edge := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "envoy-edge", Namespace: "kernel-edge",
			Labels: map[string]string{"gateway.envoyproxy.io/owning-gatewayclass": GentianGatewayClassName}},
		Spec: corev1.ServiceSpec{ClusterIP: "10.0.0.10"},
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: coreDNSConfigMapName, Namespace: coreDNSNamespace},
		Data:       map[string]string{"Corefile": corefile + "\n    reload\n"},
	}
	corefileOf := func(c client.Client) string {
		got := &corev1.ConfigMap{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: coreDNSConfigMapName, Namespace: coreDNSNamespace}, got); err != nil {
			t.Fatal(err)
		}
		return got.Data["Corefile"]
	}

	// No Postfix Service yet: no entry, and nothing else is held back.
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(edge, cm.DeepCopy()).Build()
	if err := ensureCoreDNSHairpin(context.Background(), c, "platform.example.test", "multi", "kernel"); err != nil {
		t.Fatal(err)
	}
	if got := corefileOf(c); strings.Contains(got, "submission.platform.example.test") || !strings.Contains(got, "10.0.0.10 id.platform.example.test") {
		t.Fatalf("without Postfix's Service: want the kernel's hosts and no submission entry, got:\n%s", got)
	}

	postfix := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "postfix-prod", Namespace: postfixNamespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.0.0.25"},
	}
	c = fake.NewClientBuilder().WithScheme(scheme).WithObjects(edge, cm.DeepCopy(), postfix).Build()
	if err := ensureCoreDNSHairpin(context.Background(), c, "platform.example.test", "multi", "kernel"); err != nil {
		t.Fatal(err)
	}
	got := corefileOf(c)
	if !strings.Contains(got, "10.0.0.25 submission.platform.example.test") {
		t.Fatalf("want submission.<kernelDomain> at Postfix's ClusterIP, got:\n%s", got)
	}
	if strings.Contains(got, "10.0.0.10 submission.") {
		t.Fatalf("submission.<kernelDomain> must not be the edge's, got:\n%s", got)
	}
}
