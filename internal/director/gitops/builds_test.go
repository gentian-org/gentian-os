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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"os"
	"strings"
	"testing"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"

	"sigs.k8s.io/yaml"
)

func publicKeyPEM(t *testing.T) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// A key is proposed, trusted only once the key approved is the key
// proposed, and written into the manifest as the Tenant reads it.
func TestABuildKeyIsTrustedOnlyOnceTheProposedKeyIsApproved(t *testing.T) {
	remote := dt.Remote(t, "demo", "other")
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	for _, d := range []struct{ tenant, name, url, kind string }{
		{"demo", "builds", "oci://registry.example.com/demo/builds", "oci"},
		{"other", "theirs", "oci://registry.example.com/other", "oci"},
	} {
		if _, err := g.DeclareRepository(ctx, d.tenant, d.name, gitops.RepositoryDeclaration{Role: "apps", Type: d.kind, URL: d.url}, repoMeta()); err != nil {
			t.Fatal(err)
		}
	}
	first, second := publicKeyPEM(t), publicKeyPEM(t)

	if _, err := g.ProposeTenantBuildKey(ctx, "demo", "builds", "not a key", repoMeta()); !errors.Is(err, gitops.ErrBuildKeyInvalid) {
		t.Fatalf("not a key: %v", err)
	}
	if _, err := g.ProposeTenantBuildKey(ctx, "demo", "theirs", first, repoMeta()); !errors.Is(err, gitops.ErrRepositoryNotFound) {
		t.Fatalf("another tenant's repository: %v", err)
	}
	if _, err := g.ApproveTenantBuildKey(ctx, "demo", "00", repoMeta()); !errors.Is(err, gitops.ErrBuildKeyNotProposed) {
		t.Fatalf("nothing proposed: %v", err)
	}

	if res, err := g.ProposeTenantBuildKey(ctx, "demo", "builds", first, repoMeta()); err != nil || !res.Changed {
		t.Fatalf("propose: %+v %v", res, err)
	}
	have, err := g.TenantBuilds(ctx, "demo")
	if err != nil || have.Trusted != nil || have.Proposed == nil || len(have.Proposed.Fingerprint) != 64 {
		t.Fatalf("proposed: %+v %v", have, err)
	}
	firstPrint := have.Proposed.Fingerprint

	// Proposed again, by somebody else, before it was approved: the approval
	// of what was seen before is refused.
	if _, err := g.ProposeTenantBuildKey(ctx, "demo", "builds", second, repoMeta()); err != nil {
		t.Fatal(err)
	}
	if _, err := g.ApproveTenantBuildKey(ctx, "demo", firstPrint, repoMeta()); !errors.Is(err, gitops.ErrBuildKeyChanged) {
		t.Fatalf("approving a key no longer proposed: %v", err)
	}
	have, _ = g.TenantBuilds(ctx, "demo")
	if res, err := g.ApproveTenantBuildKey(ctx, "demo", have.Proposed.Fingerprint, repoMeta()); err != nil || !res.Changed {
		t.Fatalf("approve: %+v %v", res, err)
	}
	secondPrint := have.Proposed.Fingerprint
	have, _ = g.TenantBuilds(ctx, "demo")
	if have.Proposed != nil || have.Trusted == nil || have.Trusted.Fingerprint != secondPrint || have.Trusted.Repository != "builds" {
		t.Fatalf("trusted: %+v", have)
	}

	// The manifest reads as a Tenant, with the key as it was given.
	file, err := g.TenantFile(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	var tenant gentianov1alpha1.Tenant
	if err := yaml.UnmarshalStrict(raw, &tenant); err != nil {
		t.Fatalf("the manifest is not a Tenant: %v\n%s", err, raw)
	}
	if tenant.Spec.Builds == nil || tenant.Spec.Builds.Trusted == nil ||
		strings.TrimSpace(tenant.Spec.Builds.Trusted.PublicKey) != strings.TrimSpace(second) {
		t.Fatalf("the manifest's builds: %+v", tenant.Spec.Builds)
	}

	// A new proposal leaves the trusted key as it is.
	if _, err := g.ProposeTenantBuildKey(ctx, "demo", "builds", first, repoMeta()); err != nil {
		t.Fatal(err)
	}
	have, _ = g.TenantBuilds(ctx, "demo")
	if have.Trusted.Fingerprint != secondPrint || have.Proposed.Fingerprint != firstPrint {
		t.Fatalf("a proposal changed what is trusted: %+v", have)
	}

	if res, err := g.RemoveTenantBuildKeys(ctx, "demo", repoMeta()); err != nil || !res.Changed {
		t.Fatalf("remove: %+v %v", res, err)
	}
	raw, _ = os.ReadFile(file)
	if strings.Contains(string(raw), "builds:") {
		t.Fatalf("builds stayed in the manifest:\n%s", raw)
	}
}
