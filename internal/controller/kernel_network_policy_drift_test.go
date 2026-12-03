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

	"github.com/prometheus/client_golang/prometheus/testutil"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/gentian-org/gentian-os/internal/kernel/kernelnet"
)

func TestKernelNetworkPolicyDriftIsExported(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = networkingv1.AddToScheme(scheme)
	// One labeled policy the set does not have, and none of the set: every
	// rendered policy is missing, the stray one is extra. An unlabeled
	// policy is not the kernel's and is not looked at.
	stray := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{
		Name: "kernel-ingress-retired", Namespace: "kernel-control", Labels: map[string]string{kernelnet.PolicyLabel: "true"},
	}}
	other := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "an-app", Namespace: "tenant-x"}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(stray, other).Build()
	if err := (&KernelNetworkPolicyDrift{Reader: c}).Once(context.Background()); err != nil {
		t.Fatal(err)
	}
	inv, err := kernelnet.Load()
	if err != nil {
		t.Fatal(err)
	}
	want := len(inv.Policies()) + 1
	if got := testutil.ToFloat64(kernelNetworkPoliciesOutOfStep); int(got) != want {
		t.Fatalf("out of step = %v, want %d", got, want)
	}
	if got := testutil.ToFloat64(kernelNetworkPolicyOutOfStepInfo.WithLabelValues("kernel-control", "kernel-ingress-retired", kernelnet.DriftExtra)); got != 1 {
		t.Fatal("the stray policy must be reported extra")
	}
	if n := testutil.CollectAndCount(kernelNetworkPolicyOutOfStepInfo); n != want {
		t.Fatalf("%d info series, want %d", n, want)
	}
}
