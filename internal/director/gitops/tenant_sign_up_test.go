/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops_test

import (
	"context"
	"strings"
	"testing"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// A tenant made with sign-up keeps the manifest's explanation and its mail
// block when its options are written: the block is replaced in place, its
// texts are written as YAML reads them back, and open admission -- the
// default -- is not written.
func TestASignUpTenantsOptionsReplaceTheBlockInPlace(t *testing.T) {
	remote := dt.Remote(t, "demo")
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	if _, err := g.CreateTenant(ctx, gitops.NewTenant{Name: "shop", DisplayName: "Shop", SignUp: true}, tenantMeta()); err != nil {
		t.Fatal(err)
	}
	opts := gitops.SignUpOptions{
		Admission: "open",
		Texts: &gentianov1alpha1.TenantSignUpTexts{Pending: map[string]string{
			"en": "Hello {address},\nyou wait: \"approval\" # soon",
			"de": "Hallo {address}",
		}},
	}
	// The nightly removal is switched on by the cluster's administrators;
	// the tenant's options then carry its time.
	if res, err := g.SetTenantSignUpGrants(ctx, "shop", gitops.SignUpGrants{Enabled: true, NightlyRemoval: true}, tenantMeta()); err != nil || !res.Changed {
		t.Fatalf("grants: %+v, %v", res, err)
	}
	opts.Expiry = &gentianov1alpha1.TenantSignUpExpiry{}
	if res, err := g.SetTenantSignUpOptions(ctx, "shop", opts, tenantMeta()); err != nil || !res.Changed {
		t.Fatalf("set: %+v, %v", res, err)
	}
	doc := dt.RemoteFile(t, remote, dt.TenantPath("shop"))
	for _, want := range []string{"# Anybody may make an account in the realm", "  signUp:\n    enabled: true\n", "  mail:\n    mode: transport-only"} {
		if !strings.Contains(doc, want) {
			t.Fatalf("the manifest lost %q:\n%s", want, doc)
		}
	}
	if strings.Contains(doc, "admission:") {
		t.Fatalf("open admission is written:\n%s", doc)
	}
	got, err := g.TenantSignUp(ctx, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Enabled || got.Admission != "open" || got.Texts == nil || got.Texts.Pending["en"] != opts.Texts.Pending["en"] || got.Expiry == nil || !got.NightlyRemoval {
		t.Fatalf("read back: %+v", got)
	}
	if res, err := g.SetTenantSignUpOptions(ctx, "shop", opts, tenantMeta()); err != nil || res.Changed {
		t.Fatalf("the same again: %+v, %v", res, err)
	}
}
