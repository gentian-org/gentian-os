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
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The hybrid group comes first, so a client that has it gets it, and the
// proxy's own defaults follow, so a client without it connects as before.
func TestEdgeKeyExchangeGroups(t *testing.T) {
	want := []string{"X25519MLKEM768", "X25519", "P-256"}
	if !reflect.DeepEqual(edgeKeyExchangeGroups, want) {
		t.Fatalf("groups %v, want %v", edgeKeyExchangeGroups, want)
	}
	tls := edgeTLSSettings(map[string]interface{}{"alpnProtocols": []interface{}{"h2"}})
	if _, has := tls["alpnProtocols"]; !has {
		t.Fatal("what a policy sets beside the groups is lost")
	}
	if got := tls["ecdhCurves"]; !reflect.DeepEqual(got, []interface{}{"X25519MLKEM768", "X25519", "P-256"}) {
		t.Fatalf("ecdhCurves %v", got)
	}
}

// Each Gateway that terminates TLS and stands has a policy of its own; one
// that does not stand has none.
func TestEnsureGatewayClientTrafficPolicies(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	var standing []client.Object
	for _, name := range []string{AuthenticatedGatewayName, PerimeterGatewayName} {
		standing = append(standing, &gatewayv1.Gateway{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: servicesNamespace}})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(standing...).Build()
	r := &GatewayPlatformReconciler{Client: c}

	written, err := r.ensureGatewayClientTrafficPolicies(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"ctp-gateway-authenticated", "ctp-gateway-perimeter"}; !reflect.DeepEqual(written, want) {
		t.Fatalf("wrote %v, want %v: the inside Gateway does not stand", written, want)
	}
	for _, name := range written {
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(clientTrafficPolicyGVK)
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: servicesNamespace, Name: name}, got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		groups, _, _ := unstructured.NestedStringSlice(got.Object, "spec", "tls", "ecdhCurves")
		if !reflect.DeepEqual(groups, edgeKeyExchangeGroups) {
			t.Fatalf("%s agrees on keys with %v", name, groups)
		}
		refs, _, _ := unstructured.NestedSlice(got.Object, "spec", "targetRefs")
		if len(refs) != 1 || refs[0].(map[string]interface{})["sectionName"] != nil {
			t.Fatalf("%s targets %v, want its whole Gateway", name, refs)
		}
		if got.GetLabels()[gatewayComponentLabel] != gatewayComponentKernel {
			t.Fatalf("%s is not labeled as the kernel's, so nothing would take it away again", name)
		}
	}
}
