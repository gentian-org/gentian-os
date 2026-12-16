/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func node(name, arch string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{Architecture: arch}},
	}
}

// The nodes' architectures, each once and sorted; a node whose kubelet has
// not reported one adds nothing.
func TestNodeArchitecturesAreEachOnceAndSorted(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		node("a", "arm64"), node("b", "amd64"), node("c", "arm64"), node("d", ""),
	).Build()
	got, err := NodeArchitectures(c)(context.Background())
	if err != nil || !reflect.DeepEqual(got, []string{"amd64", "arm64"}) {
		t.Fatalf("got %v, %v", got, err)
	}
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	if got, err := NodeArchitectures(empty)(context.Background()); err != nil || len(got) != 0 || got == nil {
		t.Fatalf("no nodes: %#v, %v", got, err)
	}
}
