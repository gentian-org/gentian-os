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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A list a restore puts back is read as the export read it, tells nobody
// until the registrar has looked, and never replaces a list that is there.
func TestARestoredAlertListTellsNobodyAndReplacesNothing(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(alertmanagerConfigGVK, &unstructured.Unstructured{})
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	ctx := context.Background()
	name := gentianov1alpha1.AlertSubscriptionsTenantPrefix + "demo"

	if list, err := readAlertList(ctx, c, name); err != nil || list != nil {
		t.Fatalf("a tenant with no list: %v, %v", list, err)
	}
	bundled := []gentianov1alpha1.AlertSubscriber{{Person: "u1", Address: "ada@demo.example", MinSeverity: "warning"}}
	if err := putAlertList(ctx, c, name, "demo", bundled); err != nil {
		t.Fatal(err)
	}
	obj := alertListObject(name)
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	if obj.GetLabels()[gentianov1alpha1.AlertSubscriptionsLabel] != "true" || obj.GetLabels()[tenantLabel] != "demo" {
		t.Errorf("labels %v", obj.GetLabels())
	}
	receivers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "receivers")
	if len(receivers) != 1 || len(receivers[0].(map[string]any)) != 1 {
		t.Errorf("a restored list tells somebody before the registrar looked: %v", receivers)
	}
	if list, err := readAlertList(ctx, c, name); err != nil || len(list) != 1 || list[0].Address != "ada@demo.example" {
		t.Errorf("read back %v, %v", list, err)
	}
	// A list that is there stays.
	other := []gentianov1alpha1.AlertSubscriber{{Person: "u2", Address: "bert@demo.example", MinSeverity: "critical"}}
	if err := putAlertList(ctx, c, name, "demo", other); err != nil {
		t.Fatal(err)
	}
	if list, _ := readAlertList(ctx, c, name); len(list) != 1 || list[0].Person != "u1" {
		t.Errorf("a restore replaced the list that was there: %v", list)
	}
	// An empty list makes no object.
	if err := putAlertList(ctx, c, gentianov1alpha1.AlertSubscriptionsClusterObject, "", nil); err != nil {
		t.Fatal(err)
	}
	cluster := alertListObject(gentianov1alpha1.AlertSubscriptionsClusterObject)
	if err := c.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err == nil {
		t.Error("an empty list made an object")
	}
}
