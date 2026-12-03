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
	"k8s.io/apimachinery/pkg/types"
)

// The logins the claim gives a sending limit of their own reach the file the
// container beside Postfix reads, and leave it when the claim drops them.
func TestSendingLimitsFromTheClaim(t *testing.T) {
	config := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: clusterConfigName, Namespace: clusterConfigNamespace},
		Data:       map[string]string{clusterConfigMailSendingLimitsKey: "news@acme.com 5000 50000\n"},
	}
	w := newMailboxWorld(t, mailRegistry(map[string]string{
		kernelMailRegistryKey: "k.example",
		"acme":                "acme.com",
	}), config)

	if got := w.postfixMaps()[postfixSendingLimitsKey]; got != "news@acme.com 5000 50000\n" {
		t.Fatalf("sending_limits = %q, want the claim's line", got)
	}

	config.Data[clusterConfigMailSendingLimitsKey] = ""
	if err := w.c.Update(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	got, written := w.postfixMaps()[postfixSendingLimitsKey]
	if !written || got != "" {
		t.Fatalf("sending_limits = %q (written: %v), want the key there and empty: the login has the default again", got, written)
	}
}

// A ConfigMap written before the key existed gets it, empty, although every
// other value in it is already as wanted.
func TestSendingLimitsAddedToAnOlderConfigMap(t *testing.T) {
	w := newMailboxWorld(t, mailRegistry(map[string]string{kernelMailRegistryKey: "k.example"}))
	w.postfixMaps()

	maps := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: postfixVirtualMailboxMapsConfigMap, Namespace: postfixNamespace}
	if err := w.c.Get(context.Background(), key, maps); err != nil {
		t.Fatal(err)
	}
	delete(maps.Data, postfixSendingLimitsKey)
	if err := w.c.Update(context.Background(), maps); err != nil {
		t.Fatal(err)
	}

	got, written := w.postfixMaps()[postfixSendingLimitsKey]
	if !written || got != "" {
		t.Fatalf("sending_limits = %q (written: %v), want the key added and empty", got, written)
	}
}

// A cluster whose config does not carry the key yet gives every login the
// default: the file is there and empty.
func TestSendingLimitsWithoutTheKey(t *testing.T) {
	w := newMailboxWorld(t, mailRegistry(map[string]string{kernelMailRegistryKey: "k.example"}))
	got, written := w.postfixMaps()[postfixSendingLimitsKey]
	if !written || got != "" {
		t.Fatalf("sending_limits = %q (written: %v), want the key there and empty", got, written)
	}
}
