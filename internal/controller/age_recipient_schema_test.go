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

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// The API server takes an age public key in either of its forms, the hybrid
// of ML-KEM-768 and X25519 at its full 1,959 characters and eight of them in
// one list, and nothing of another length. Asked of an API server, because
// it is the one that compiles the schema's pattern: a repeat count above
// 1,000 is refused there and nowhere before. Dry runs: each kind has one name
// its rules allow here, and every case uses it.
func TestTheSchemasTakeHybridAndX25519Recipients(t *testing.T) {
	c := guardEnv(t)("admin")
	ctx := context.Background()
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	hybrid := func(n int) string { return "age1pq1" + strings.Repeat(charset, 61)[:n] }
	x25519 := "age1" + strings.Repeat(charset, 2)[:58]

	eight := make([]string, 8)
	for i := range eight {
		eight[i] = hybrid(1952)
	}
	for _, tc := range []struct {
		name       string
		recipients []string
		taken      bool
	}{
		{"x25519", []string{x25519}, true},
		{"hybrid", []string{hybrid(1952)}, true},
		{"eight-hybrid", eight, true},
		{"hybrid-short", []string{hybrid(1951)}, false},
		{"hybrid-long", []string{hybrid(1952) + "q"}, false},
		{"x25519-long", []string{x25519 + "q"}, false},
		{"other-charset", []string{"age1" + strings.Repeat("b", 58)}, false},
	} {
		policy := &gentianov1alpha1.BackupPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "default"},
			Spec: gentianov1alpha1.BackupPolicySpec{Scope: "cluster",
				Encryption: &gentianov1alpha1.BackupEncryption{Recipients: tc.recipients}},
		}
		if err := c.Create(ctx, policy, client.DryRunAll); (err == nil) != tc.taken {
			t.Errorf("BackupPolicy, %s: taken=%v, err=%v", tc.name, err == nil, err)
		}
		source := &gentianov1alpha1.BundleSource{
			ObjectMeta: metav1.ObjectMeta{Name: "demo.offsite"},
			Spec: gentianov1alpha1.BundleSourceSpec{Endpoint: "https://s3.example", Bucket: "bundles",
				Tenant: "demo", Recipients: tc.recipients},
		}
		if err := c.Create(ctx, source, client.DryRunAll); (err == nil) != tc.taken {
			t.Errorf("BundleSource, %s: taken=%v, err=%v", tc.name, err == nil, err)
		}
	}
}
