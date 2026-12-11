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
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/dispatcher"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// Actions a tenant built itself.
//
// A profile at trustTier workspace-built is an action whose one image the
// tenant's own build server built, signed with the tenant's key and pushed
// to the tenant's repository. The tenant's administrator states that key and
// repository, and the tenant's perimeter approver approves them (Tenant
// spec.builds.trusted). Such an action runs only once its image is found
// signed with that key:
//
//   - The image must lie inside the repository's address, and its signature
//     is read with the repository's credential: the pull Secret its
//     Composition makes in the tenant's namespace for runs. Here, and only
//     here, a pull Secret is read rather than named.
//   - The component's reconcile holds the action short of Ready until the
//     signature is found (BuildUnverified), and says why.
//   - The runs' reconcile asks again, under the key trusted at that moment,
//     before the action enters the dispatcher's table, and writes the builds
//     it found signed into the ConfigMap workspace-builds of the namespace
//     for runs. Admission refuses a pod labeled workspace-built whose image
//     is not listed there, and refuses one when the list cannot be read
//     (kernel/security/kyverno/policies/gentian-workspace-builds.yaml).
//
// A signature found is remembered for the key, the repository and the build
// it was found for: a build does not change under its digest. A key that
// changes is a new question for every build.

// WorkspaceBuildsConfigMap is the list admission reads in a tenant's
// namespace for runs.
const WorkspaceBuildsConfigMap = "workspace-builds"

// workspaceBuildsKey is the ConfigMap's entry: a JSON list of image
// references, repository@digest.
const workspaceBuildsKey = "images"

// SignatureVerifier says whether an image carries a signature by key, read
// with reg's credential (catalogue.Fetcher).
type SignatureVerifier interface {
	VerifyImageSignature(ctx context.Context, reg catalogue.Registry, image, digest string, key crypto.PublicKey) error
}

// WorkspaceBuilds checks the actions tenants built. One is shared by the
// reconcilers that ask, so a signature is read once.
type WorkspaceBuilds struct {
	Verifier SignatureVerifier

	mu       sync.Mutex
	verified map[string]bool
}

// NewWorkspaceBuilds checks signatures with verifier.
func NewWorkspaceBuilds(verifier SignatureVerifier) *WorkspaceBuilds {
	return &WorkspaceBuilds{Verifier: verifier, verified: map[string]bool{}}
}

func isWorkspaceBuilt(profile *gentianov1alpha1.ComponentProfile) bool {
	return profile.Spec.TrustTier == gentianov1alpha1.TrustTierWorkspaceBuilt
}

// Refusal is why the tenant's action at profile may not run, "" when its
// image is found signed with the tenant's trusted key. An error is one of
// reading the cluster, not an answer.
func (w *WorkspaceBuilds) Refusal(ctx context.Context, c client.Reader, tenant *gentianov1alpha1.Tenant, profile *gentianov1alpha1.ComponentProfile) (string, error) {
	if w == nil || w.Verifier == nil {
		return "this cluster checks no workspace builds, so none runs", nil
	}
	if len(profile.Spec.Package.Images) != 1 {
		return "a workspace-built action is one image", nil
	}
	image := profile.Spec.Package.Images[0]
	builds := tenant.Spec.Builds
	if builds == nil || builds.Trusted == nil {
		return "the workspace trusts no build key: its administrator sets one and its perimeter approver approves it", nil
	}
	key, fingerprint, err := catalogue.ParsePublicKey(builds.Trusted.PublicKey)
	if err != nil {
		return "the workspace's build key cannot be used: " + err.Error(), nil
	}
	reg, refusal, err := buildRegistry(ctx, c, tenant.Name, builds.Trusted.Repository)
	if err != nil || refusal != "" {
		return refusal, err
	}
	cacheKey := strings.Join([]string{tenant.Name, fingerprint, reg.Prefix, image.Repository, image.Digest}, "\n")
	w.mu.Lock()
	done := w.verified[cacheKey]
	w.mu.Unlock()
	if done {
		return "", nil
	}
	if err := w.Verifier.VerifyImageSignature(ctx, reg, image.Repository, image.Digest, key); err != nil {
		return fmt.Sprintf("the build %s@%s is not found signed with the workspace's key: %v", image.Repository, image.Digest, err), nil
	}
	w.mu.Lock()
	w.verified[cacheKey] = true
	w.mu.Unlock()
	return "", nil
}

// buildRegistry is the repository the tenant's builds come from, with its
// credential: a Repository the tenant declared, of type oci, and the pull
// Secret its Composition made in the tenant's namespace for runs.
func buildRegistry(ctx context.Context, c client.Reader, tenant, name string) (catalogue.Registry, string, error) {
	claim := &unstructured.Unstructured{}
	claim.SetGroupVersionKind(repositoryClaimGVK)
	err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: repositoryClaimNamespace}, claim)
	if errors.IsNotFound(err) {
		return catalogue.Registry{}, fmt.Sprintf("the workspace's build repository %s is not declared", name), nil
	}
	if err != nil {
		return catalogue.Registry{}, "", fmt.Errorf("read repository %s: %w", name, err)
	}
	spec, _, _ := unstructured.NestedMap(claim.Object, "spec")
	if owner, _ := spec["tenant"].(string); owner != tenant {
		// Another's, or the cluster's: to this tenant it does not exist.
		return catalogue.Registry{}, fmt.Sprintf("the workspace's build repository %s is not declared", name), nil
	}
	if kind, _ := spec["type"].(string); kind != "oci" {
		return catalogue.Registry{}, fmt.Sprintf("the workspace's build repository %s is not a registry", name), nil
	}
	address, _, _ := unstructured.NestedString(spec, "endpoints", "inCluster")
	host, path := registryAddress(address)
	if host == "" {
		return catalogue.Registry{}, fmt.Sprintf("the workspace's build repository %s has no address", name), nil
	}
	reg := catalogue.Registry{Prefix: strings.Join(append([]string{host}, path...), "/")}
	if cred, _ := spec["credential"].(map[string]interface{}); len(cred) == 0 {
		return reg, "", nil
	}
	secret := &corev1.Secret{}
	repo := pullRepository{name: name}
	err = c.Get(ctx, types.NamespacedName{Name: repo.secretName(), Namespace: layout.TenantRuns(tenant)}, secret)
	if errors.IsNotFound(err) {
		return catalogue.Registry{}, fmt.Sprintf("the credential of the workspace's build repository %s is not set", name), nil
	}
	if err != nil {
		return catalogue.Registry{}, "", fmt.Errorf("read the credential of repository %s: %w", name, err)
	}
	user, password := string(secret.Data["username"]), string(secret.Data["password"])
	if user == "" {
		reg.Token = password
	} else {
		reg.Username, reg.Password = user, password
	}
	return reg, "", nil
}

// workspaceBuildsList is the ConfigMap admission reads in a namespace for
// runs: the builds of the tenant's workspace-built actions found signed,
// and the run program every run's pod names beside its own.
func (r *RunsReconciler) workspaceBuildsList(runs *tenantRuns, namespace string, labels map[string]string) (*corev1.ConfigMap, error) {
	images := []string{}
	if r.ProgramImage != "" {
		images = append(images, r.ProgramImage)
	}
	for _, action := range runs.actions {
		if action.runnable.TrustTier == string(gentianov1alpha1.TrustTierWorkspaceBuilt) {
			images = append(images, action.runnable.Ref())
		}
	}
	raw, err := json.Marshal(images)
	if err != nil {
		return nil, err
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: WorkspaceBuildsConfigMap, Namespace: namespace, Labels: labels},
		Data:       map[string]string{workspaceBuildsKey: string(raw)},
	}, nil
}

// ensureWorkspaceBuildsList writes the list.
func (r *RunsReconciler) ensureWorkspaceBuildsList(ctx context.Context, runs *tenantRuns, namespace string, labels map[string]string) error {
	desired, err := r.workspaceBuildsList(runs, namespace, labels)
	if err != nil {
		return err
	}
	return ensureObject(ctx, r.Client, desired, func(existing *corev1.ConfigMap) bool {
		if existing.Data[workspaceBuildsKey] == desired.Data[workspaceBuildsKey] && len(existing.Data) == 1 {
			return false
		}
		existing.Data = desired.Data
		return true
	})
}

// workspaceBuiltLabel marks the runnable of a workspace-built action so its
// pods carry the tier.
func workspaceBuiltLabel(runnable *dispatcher.Runnable, profile *gentianov1alpha1.ComponentProfile) {
	if isWorkspaceBuilt(profile) {
		runnable.TrustTier = string(gentianov1alpha1.TrustTierWorkspaceBuilt)
	}
}
