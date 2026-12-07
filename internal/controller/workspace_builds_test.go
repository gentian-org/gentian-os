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
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/dispatcher"
)

// stubVerifier finds signed the images it is told of, and records what it
// was asked with.
type stubVerifier struct {
	mu     sync.Mutex
	signed map[string]bool
	asked  []catalogue.Registry
	calls  int
}

func (s *stubVerifier) VerifyImageSignature(_ context.Context, reg catalogue.Registry, image, digest string, _ crypto.PublicKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.asked = append(s.asked, reg)
	if s.signed[image+"@"+digest] {
		return nil
	}
	return errors.New("no signature by the trusted key")
}

func signingKeyPEM(t *testing.T) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

// workspaceBuiltFixture is a Ready action of the tenant at trustTier
// workspace-built, its image in the tenant's build repository.
func workspaceBuiltFixture(tenant, name string) (*gentianov1alpha1.Component, *gentianov1alpha1.ComponentProfile) {
	comp, profile := actionFixture(tenant, name, true)
	profile.Spec.TrustTier = gentianov1alpha1.TrustTierWorkspaceBuilt
	profile.Spec.Package.Images = []gentianov1alpha1.PinnedImage{{Repository: "registry.example/acme-builds/" + name, Digest: stepDigest}}
	return comp, profile
}

// An action the tenant built runs once its image is found signed with the
// key the tenant trusts, read with the build repository's credential: it
// is in the dispatcher's table with its tier, and its build is on the list
// admission holds such a pod to. One not found signed is in neither.
func TestAWorkspaceBuiltActionRunsOnlyAtASignedBuild(t *testing.T) {
	ctx := context.Background()
	tenant := rightsTenant("acme")
	tenant.Spec.Builds = &gentianov1alpha1.TenantBuilds{Trusted: &gentianov1alpha1.TenantBuildKey{Repository: "builds", PublicKey: signingKeyPEM(t)}}
	flow := rightsComponent("acme", "flow")
	ocr, ocrProfile := workspaceBuiltFixture("acme", "ocr")
	scan, scanProfile := workspaceBuiltFixture("acme", "scan")
	plain, plainProfile := actionFixture("acme", "plain", true)
	credential := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "repository-builds-pull", Namespace: "tenant-acme-runs"},
		Data:       map[string][]byte{"username": []byte("robot"), "password": []byte("secret")},
	}
	c, r := runsHarness(t, tenant, flow, runsProfile("flow"), ocr, ocrProfile, scan, scanProfile, plain, plainProfile, credential,
		repositoryClaimFixture(repositoryClaimNamespace, "builds", ociRepositorySpec("acme", "https://registry.example/acme-builds")))
	verifier := &stubVerifier{signed: map[string]bool{"registry.example/acme-builds/ocr@" + stepDigest: true}}
	r.Builds = NewWorkspaceBuilds(verifier)
	if err := (&ComponentReconciler{Client: c, Scheme: c.Scheme()}).ensureRuns(ctx, flow, "acme", runsProfile("flow")); err != nil {
		t.Fatal(err)
	}
	reconcile := func() (*dispatcher.Table, []string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, runsRequest); err != nil {
			t.Fatal(err)
		}
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Name: WorkspaceBuildsConfigMap, Namespace: "tenant-acme-runs"}, cm); err != nil {
			t.Fatalf("the list admission reads: %v", err)
		}
		var images []string
		if err := json.Unmarshal([]byte(cm.Data["images"]), &images); err != nil {
			t.Fatal(err)
		}
		return runsTable(t, c), images
	}

	table, images := reconcile()
	caller := &table.Callers[0]
	got, _, found := table.Runnable(caller, "ocr")
	if !found || got.TrustTier != "workspace-built" {
		t.Fatalf("ocr = %+v found=%v", got, found)
	}
	if _, _, found := table.Runnable(caller, "scan"); found {
		t.Fatal("an action not found signed can be run")
	}
	if p, _, found := table.Runnable(caller, "plain"); !found || p.TrustTier != "" {
		t.Fatalf("an action of another tier: %+v found=%v", p, found)
	}
	if strings.Join(images, " ") != programImage+" registry.example/acme-builds/ocr@"+stepDigest {
		t.Fatalf("the list = %v", images)
	}
	asked := verifier.asked[0]
	if asked.Prefix != "registry.example/acme-builds" || asked.Username != "robot" || asked.Password != "secret" {
		t.Fatalf("the signature was read with %+v", asked)
	}

	// A signature found is not read again for the same key and build; the
	// one not found is asked again.
	calls := verifier.calls
	reconcile()
	if verifier.calls != calls+1 {
		t.Fatalf("%d more reads, want 1", verifier.calls-calls)
	}

	// A tenant that no longer trusts a key runs none of its builds, and
	// admission is told so.
	tenant.Spec.Builds = nil
	if err := c.Update(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	table, images = reconcile()
	if _, _, found := table.Runnable(&table.Callers[0], "ocr"); found {
		t.Fatal("a build runs with no key trusted")
	}
	if strings.Join(images, " ") != programImage {
		t.Fatalf("the list = %v", images)
	}
}

// Why a build does not run is said in words a person can act on.
func TestWhyAWorkspaceBuildDoesNotRun(t *testing.T) {
	ctx := context.Background()
	key := signingKeyPEM(t)
	trusting := func(repository, publicKey string) *gentianov1alpha1.Tenant {
		tenant := rightsTenant("acme")
		tenant.Spec.Builds = &gentianov1alpha1.TenantBuilds{Trusted: &gentianov1alpha1.TenantBuildKey{Repository: repository, PublicKey: publicKey}}
		return tenant
	}
	_, profile := workspaceBuiltFixture("acme", "ocr")
	c, _ := runsHarness(t,
		repositoryClaimFixture(repositoryClaimNamespace, "builds", ociRepositorySpec("acme", "https://registry.example/acme-builds")),
		repositoryClaimFixture(repositoryClaimNamespace, "theirs", ociRepositorySpec("other", "https://registry.example/other")))
	builds := NewWorkspaceBuilds(&stubVerifier{})

	for name, c2 := range map[string]struct {
		builds *WorkspaceBuilds
		tenant *gentianov1alpha1.Tenant
		want   string
	}{
		"no checker":            {nil, trusting("builds", key), "checks no workspace builds"},
		"no key":                {builds, rightsTenant("acme"), "trusts no build key"},
		"a key that is no key":  {builds, trusting("builds", "nonsense"), "cannot be used"},
		"another's repository":  {builds, trusting("theirs", key), "is not declared"},
		"a repository not made": {builds, trusting("absent", key), "is not declared"},
		"no credential yet":     {builds, trusting("builds", key), "credential of the workspace's build repository builds is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := c2.builds.Refusal(ctx, c, c2.tenant, profile)
			if err != nil || !strings.Contains(got, c2.want) {
				t.Fatalf("got %q, %v; want %q", got, err, c2.want)
			}
		})
	}
}
