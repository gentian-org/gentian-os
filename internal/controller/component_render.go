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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/apprender"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// What a component's chart is installed with is rendered by apprender and
// applied here: the release, the Secrets its values read, its registration
// at the tenant's realm, its post-install job, its extensions. Each object
// carries the component's labels; one in the component's namespace is owned
// by it, and the rest -- cluster-scoped, or in a kernel namespace -- are
// found again through the component's inventory (renderedAnnotation), which
// is how an object no longer rendered is removed and how all of them go with
// the component.

// What a render makes outside the component's namespace: its registration at
// the tenant's realm. And the realm's redirect rule a request-bound client is
// registered against.
// +kubebuilder:rbac:groups=openidclient.keycloak.crossplane.io,resources=clients;clientscopes;clientdefaultscopes;clientoptionalscopes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=client.keycloak.crossplane.io,resources=protocolmappers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=group.keycloak.crossplane.io,resources=groups;roles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=role.keycloak.crossplane.io,resources=roles,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=samlclient.keycloak.crossplane.io,resources=clients,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=realm.keycloak.crossplane.io,resources=clientpolicyprofilepolicies,verbs=get;list;watch

// renderedAnnotation lists, on the Component, every object applied for it
// outside its own namespace's owner references: one "apiVersion|kind|
// namespace|name" per object, sorted.
const renderedAnnotation = "gentianos.io/rendered"

// takenAnnotation lists, like renderedAnnotation, what a component's handoff
// took over from the composite it was installed as, outside its namespace's
// owner references. It is removed with the component, and never because a
// render does not name it: what the render and the Composition name
// differently is left where it is rather than deleted.
const takenAnnotation = "gentianos.io/taken-over"

// compositeAnnotation names, on a Component the platform's former app
// Composition installed, the composite it was installed as. The objects taken
// over from it keep their names, and the release and its keep rule are named
// after it as the Composition named them (renderNames).
const compositeAnnotation = "gentianos.io/composite"

// helmReleaseAnnotation names, on a Component taken over from a composite,
// the Helm release its app was installed as (recordHelmRelease).
const helmReleaseAnnotation = "gentianos.io/helm-release"

// renderNames are the names of the release object, the Helm release it
// installs, the ConfigMap its keep rule is read from, and the name the rest
// of what the Composition named after its composite is named after.
func renderNames(comp *gentianov1alpha1.Component) (releaseObject, helmRelease, keepVolumes, composite string) {
	if xr := comp.Annotations[compositeAnnotation]; xr != "" {
		helm := comp.Annotations[helmReleaseAnnotation]
		if helm == "" {
			helm = comp.Name + composedReleaseSuffix
		}
		return xr + composedReleaseSuffix, helm, helm + "-keep-volumes", xr
	}
	return releaseName(comp), releaseName(comp), keepVolumesName(comp), releaseName(comp)
}

// renderInput gathers what one component is rendered from.
func (r *ComponentReconciler) renderInput(
	ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile,
	tenant *gentianov1alpha1.Tenant, zone edgeZone, pull pullSecrets, mailboxTokenSignIn bool,
	signIn *signInSidecar, operatorValues map[string]interface{},
) (*apprender.Input, error) {
	releaseObject, helmRelease, keepVolumes, composite := renderNames(comp)
	in := &apprender.Input{
		App:                comp.Name,
		Namespace:          comp.Namespace,
		TenantName:         tenant.Name,
		Realm:              keycloakRealmName(tenant),
		Domain:             zone.domain,
		ReleaseObject:      releaseObject,
		HelmRelease:        helmRelease,
		KeepVolumes:        keepVolumes,
		Composite:          composite,
		ProfileName:        comp.Spec.ProfileRef.Name,
		Profile:            &profile.Spec,
		MailboxTokenSignIn: mailboxTokenSignIn,
		Observed:           map[string]*unstructured.Unstructured{},
	}
	// The profile's own annotations, not a build's: they say what the app is
	// across every build of it.
	own := &gentianov1alpha1.ComponentProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: comp.Spec.ProfileRef.Name}, own); err != nil {
		return nil, err
	}
	in.ProfileAnnotations = own.Annotations
	in.PullSecrets.Images = append(in.PullSecrets.Images, pull.images...)
	for _, c := range pull.charts {
		in.PullSecrets.Charts = append(in.PullSecrets.Charts, apprender.ChartPullSecret{Repository: c.repository, SecretName: c.secretName})
	}
	if signIn != nil {
		in.SignInSidecar = signIn.claim
	}
	ids, err := r.addonIDs(ctx, comp)
	if err != nil {
		return nil, err
	}
	in.Addons = ids
	roles, err := r.tokenRoles(ctx, comp, profile)
	if err != nil {
		return nil, err
	}
	in.Roles = roles
	// The granted hosts outside, in the pods' host table, at the address of
	// each host's Service on the gateway for outgoing connections. The
	// reconciler holds the chart until every one is carried.
	ways, err := readOutgoingWays(ctx, r.Client, comp.Status.OutgoingHosts)
	if err != nil {
		return nil, err
	}
	in.HostAliases = ways.aliases
	// And the public names of the cluster the pods dial, at the platform's
	// own Service of each name's way in (ways_in.go).
	names, _, err := r.publicNames(ctx, comp, profile, tenant)
	if err != nil {
		return nil, err
	}
	in.HostAliases = append(in.HostAliases, names...)
	if in.BridgedAddons, err = r.bridgedAddonIDs(ctx, comp, profile); err != nil {
		return nil, err
	}
	if in.SignInClients, err = signInClients(ctx, r.Client, profile, comp, tenant); err != nil {
		return nil, err
	}
	// The public clients among them hold no secret, and are plain values.
	if device := apprender.DeviceClientValues(in.SignInClients); device != nil {
		if operatorValues == nil {
			operatorValues = map[string]interface{}{}
		}
		mergeValues(operatorValues, device)
	}
	// A placed component's configuration is the platform's: it was never
	// read from the Component, and is not now.
	cfg := comp.Spec.Config
	if operatorPlaced(profile) {
		cfg = nil
	}
	in.Replicas, in.ExtraValues, err = componentValues(cfg, operatorValues)
	if err != nil {
		return nil, err
	}

	clusterConfig := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: clusterConfigName, Namespace: layout.Namespace(layout.Provisioning)}, clusterConfig); err != nil && !errors.IsNotFound(err) {
		return nil, err
	}
	in.ClusterConfig = map[string]string{}
	for k, v := range clusterConfig.Data {
		in.ClusterConfig[k] = v
	}
	// The tenant's size, or the cluster's default for tenants.
	in.Size = tenantSize(tenant, in.ClusterConfig)
	// Where the credential probes go is the kernel's layout, which the
	// operator knows whether or not the claim wrote it down.
	if in.ClusterConfig["kernel.controlNamespace"] == "" {
		in.ClusterConfig["kernel.controlNamespace"] = layout.Namespace(layout.Control)
	}
	in.ClusterConfigNamespace = layout.Namespace(layout.Provisioning)
	kernelServices := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Name: kernelServicesName, Namespace: layout.Namespace(layout.Control)}, kernelServices); err != nil && !errors.IsNotFound(err) {
		return nil, err
	}
	in.KernelServices = kernelServices.Data

	packs := &gentianov1alpha1.OIDCPackCatalogList{}
	if err := r.List(ctx, packs, client.MatchingLabels{"gentianos.io/profile-name": comp.Spec.ProfileRef.Name}); err != nil && !apimeta.IsNoMatchError(err) {
		return nil, err
	}
	if len(packs.Items) > 0 {
		in.Packs = &packs.Items[0].Spec
	}
	policies := &unstructured.UnstructuredList{}
	policies.SetGroupVersionKind(redirectPolicyGVK.GroupVersion().WithKind(redirectPolicyGVK.Kind + "List"))
	if err := r.List(ctx, policies, client.MatchingLabels{
		"gentianos.io/realm-rule":       "request-bound-redirect",
		"gentianos.io/tenant-namespace": comp.Namespace,
	}); err != nil && !apimeta.IsNoMatchError(err) {
		return nil, err
	}
	if len(policies.Items) > 0 {
		in.RedirectPolicy = &policies.Items[0]
	}
	return in, nil
}

// kernelServicesName is the ConfigMap of the kernel's service endpoints a
// chart's values may name.
const kernelServicesName = "gentian-kernel-services"

// renderedLabel marks an object in the component's namespace as rendered for
// it, which is what lets a pass remove one no longer rendered: the component
// owns other objects there that are not rendered.
const renderedLabel = "gentianos.io/rendered"

// redirectPolicyGVK is the tenant realm's client policy a request-bound
// client is registered against.
var redirectPolicyGVK = schema.GroupVersionKind{
	Group: "realm.keycloak.crossplane.io", Version: "v1alpha1", Kind: "ClientPolicyProfilePolicy",
}

// tenantSizeKey is where gentian-cluster-config states the size of a tenant
// that names none: the Cluster claim's tenantDefaults.size.
const tenantSizeKey = "tenant.size"

// tenantSize is the size a tenant's components are rendered at: its own, the
// cluster's default for tenants, and small on a cluster whose claim was
// composed before it stated one.
func tenantSize(tenant *gentianov1alpha1.Tenant, clusterConfig map[string]string) string {
	if tenant != nil && tenant.Spec.Size != "" {
		return tenant.Spec.Size
	}
	if size := clusterConfig[tenantSizeKey]; size != "" {
		return size
	}
	return "small"
}

// jsonNormalized passes values through JSON, so they hold only what the API
// server would give back: an int read back as int64 would otherwise differ
// from the int written, and the object be patched on every pass.
// componentValues is what a component's config asks of its chart: its
// replicas, nil when it names none, and its extraValues with what the operator
// tells the chart laid over them, nil when there are none. The operator's
// values lie over the component's own, which cannot override the platform's
// facts. The values go through JSON, so they hold only what the API server
// would give back: an int read back as int64 would otherwise differ from the
// int written, and what holds them be patched on every pass.
func componentValues(cfg *gentianov1alpha1.TenantAppConfig, operatorValues map[string]interface{}) (*int64, map[string]interface{}, error) {
	var replicas *int64
	values := map[string]interface{}{}
	if cfg != nil {
		if cfg.Replicas != nil {
			n := int64(*cfg.Replicas)
			replicas = &n
		}
		if cfg.ExtraValues != nil && len(cfg.ExtraValues.Raw) > 0 {
			if err := decodeJSONObject(cfg.ExtraValues.Raw, &values); err != nil {
				return nil, nil, fmt.Errorf("config.extraValues is not an object: %w", err)
			}
		}
	}
	mergeValues(values, operatorValues)
	if len(values) == 0 {
		return replicas, nil, nil
	}
	normalized, err := jsonNormalized(values)
	if err != nil {
		return nil, nil, fmt.Errorf("values: %w", err)
	}
	return replicas, normalized, nil
}

func jsonNormalized(values map[string]interface{}) (map[string]interface{}, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return nil, err
	}
	out := map[string]interface{}{}
	if err := utiljson.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// render renders a component: once to learn what it is made of, and again
// with those objects as they are now, which a few parts depend on (an id the
// realm assigned; an object that goes on being rendered once it exists).
func (r *ComponentReconciler) render(ctx context.Context, in *apprender.Input) (*apprender.Rendered, error) {
	first, err := apprender.Render(in)
	if err != nil {
		return nil, err
	}
	for _, ref := range append(apprender.Consulted(in), first.Objects...) {
		live, err := r.liveCopy(ctx, ref)
		if err != nil {
			return nil, err
		}
		if live != nil {
			in.Observed[live.GetName()] = live
		}
	}
	return apprender.Render(in)
}

// liveCopy reads the object a rendered one names, nil when there is none.
func (r *ComponentReconciler) liveCopy(ctx context.Context, ref *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(ref.GroupVersionKind())
	err := r.Get(ctx, types.NamespacedName{Name: ref.GetName(), Namespace: ref.GetNamespace()}, live)
	if errors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return live, nil
}

func inventoryKey(obj *unstructured.Unstructured) string {
	return strings.Join([]string{obj.GetAPIVersion(), obj.GetKind(), obj.GetNamespace(), obj.GetName()}, "|")
}

func inventoryObject(key string) (*unstructured.Unstructured, bool) {
	parts := strings.Split(key, "|")
	if len(parts) != 4 {
		return nil, false
	}
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(parts[0])
	obj.SetKind(parts[1])
	obj.SetNamespace(parts[2])
	obj.SetName(parts[3])
	return obj, true
}

func inventoryOf(comp *gentianov1alpha1.Component) []string {
	return keysIn(comp, renderedAnnotation)
}

func takenOf(comp *gentianov1alpha1.Component) []string {
	return keysIn(comp, takenAnnotation)
}

func keysIn(comp *gentianov1alpha1.Component, annotation string) []string {
	raw := comp.Annotations[annotation]
	if raw == "" {
		return nil
	}
	var keys []string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return nil
	}
	return keys
}

// recordInventory writes the inventory onto the Component.
func (r *ComponentReconciler) recordInventory(ctx context.Context, comp *gentianov1alpha1.Component, keys []string) error {
	return r.recordKeys(ctx, comp, renderedAnnotation, keys)
}

// recordTaken writes what the handoff took over onto the Component.
func (r *ComponentReconciler) recordTaken(ctx context.Context, comp *gentianov1alpha1.Component, keys []string) error {
	return r.recordKeys(ctx, comp, takenAnnotation, keys)
}

func (r *ComponentReconciler) recordKeys(ctx context.Context, comp *gentianov1alpha1.Component, annotation string, keys []string) error {
	sort.Strings(keys)
	keys = compactStrings(keys)
	raw := ""
	if len(keys) > 0 {
		b, err := json.Marshal(keys)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	if comp.Annotations[annotation] == raw {
		return nil
	}
	// On a copy: the patch's answer would replace what this pass has already
	// worked out of the status with the stored one.
	marked := comp.DeepCopy()
	patch := client.MergeFrom(marked.DeepCopy())
	if raw == "" {
		delete(marked.Annotations, annotation)
	} else {
		if marked.Annotations == nil {
			marked.Annotations = map[string]string{}
		}
		marked.Annotations[annotation] = raw
	}
	if err := r.Patch(ctx, marked, patch); err != nil {
		return err
	}
	if comp.Annotations == nil {
		comp.Annotations = map[string]string{}
	}
	comp.Annotations[annotation] = raw
	comp.ResourceVersion = marked.ResourceVersion
	return nil
}

func sortedUnion(a, b []string) []string {
	out := append(append([]string{}, a...), b...)
	sort.Strings(out)
	return out
}

func compactStrings(sorted []string) []string {
	out := sorted[:0]
	for i, s := range sorted {
		if i == 0 || s != sorted[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// ownedHere reports whether an object lives where the component's owner
// reference reaches it.
func ownedHere(comp *gentianov1alpha1.Component, obj *unstructured.Unstructured) bool {
	return obj.GetNamespace() == comp.Namespace
}

// isRelease reports whether an object is a provider-helm Release.
func isRelease(obj *unstructured.Unstructured) bool {
	return obj.GroupVersionKind() == helmReleaseGVK
}

// applyRendered applies what a component was rendered into, and removes what
// it no longer is. The releases come last, once the Secret their values read
// has arrived: a set entry naming a Secret that is not there yet fails the
// release rather than waiting for it.
func (r *ComponentReconciler) applyRendered(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, rendered *apprender.Rendered) (ready bool, reason, message string, err error) {
	var releases, rest []*unstructured.Unstructured
	for _, obj := range rendered.Objects {
		if isRelease(obj) {
			releases = append(releases, obj)
		} else {
			rest = append(rest, obj)
		}
	}
	previous := inventoryOf(comp)
	var current []string
	for _, obj := range rendered.Objects {
		if !ownedHere(comp, obj) {
			current = append(current, inventoryKey(obj))
		}
	}
	// What is about to be written is recorded first: an object written and
	// then lost track of by a pass that ends early would outlive the
	// component.
	if err := r.recordInventory(ctx, comp, append(append([]string{}, previous...), current...)); err != nil {
		return false, "", "", err
	}
	var held string
	for _, obj := range rest {
		if waiting, err := r.secretRefPending(ctx, obj); err != nil {
			return false, "", "", err
		} else if waiting != "" {
			if held == "" {
				held = waiting
			}
			continue
		}
		if _, err := r.applyObject(ctx, comp, tenantName, obj); err != nil {
			return false, "", "", fmt.Errorf("%s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
	}
	if held != "" {
		return false, "ValuesPending", held, nil
	}
	if waiting, err := r.sensitiveValuesPending(ctx, comp, rest); err != nil || waiting != "" {
		return false, "ValuesPending", waiting, err
	}
	// A release written on this pass has not deployed what it now says,
	// whatever it reported before.
	var written string
	for _, obj := range releases {
		changed, err := r.applyObject(ctx, comp, tenantName, obj)
		if err != nil {
			return false, "", "", fmt.Errorf("%s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
		if changed && written == "" {
			written = "release " + obj.GetName() + " written; waiting for the chart to deploy"
		}
	}
	// What was rendered before and is not now.
	keep := map[string]bool{}
	for _, k := range current {
		keep[k] = true
	}
	for _, k := range previous {
		if keep[k] {
			continue
		}
		if err := r.deleteInventoried(ctx, comp, tenantName, k); err != nil {
			return false, "", "", err
		}
	}
	if err := r.pruneOwned(ctx, comp, tenantName, rendered.Objects); err != nil {
		return false, "", "", err
	}
	if err := r.recordInventory(ctx, comp, current); err != nil {
		return false, "", "", err
	}
	if written != "" {
		return false, "Installing", written, nil
	}
	ready, message, err = r.renderedReady(ctx, rendered.Objects)
	return ready, "Installing", message, err
}

// applyObject writes one rendered object: created when missing, and brought
// back to what was rendered when it differs. What it holds is compared only
// at the paths the render names: what the API server or a provider fills in
// beside it is left alone, and comparing it found drift on every pass. What
// the render stopped saying is told by the hash of the last render
// (renderHashAnnotation), and is taken off by replacing what the object
// holds with what is rendered. It reports whether what the object holds was
// written.
//
// Its labels, annotations and owner are the component's, and are written on
// their own: an object taken over from the app Composition holds what is
// rendered and lacks only those, and is not rewritten for them.
func (r *ComponentReconciler) applyObject(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, rendered *unstructured.Unstructured) (bool, error) {
	desired, err := jsonNormalized(rendered.Object)
	if err != nil {
		return false, err
	}
	obj := &unstructured.Unstructured{Object: desired}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	for k, v := range componentLabels(comp, tenantName) {
		labels[k] = v
	}
	if ownedHere(comp, obj) {
		labels[renderedLabel] = "true"
	}
	obj.SetLabels(labels)
	if ownedHere(comp, obj) {
		if err := controllerutil.SetControllerReference(comp, obj, r.Scheme); err != nil {
			return false, err
		}
	}
	hash, err := renderHash(obj)
	if err != nil {
		return false, err
	}
	setAnnotation(obj, renderHashAnnotation, hash)
	var deploys string
	if isRelease(obj) {
		if deploys, err = releaseDeploysHash(obj); err != nil {
			return false, err
		}
		setAnnotation(obj, releaseDeploysAnnotation, deploys)
	}
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(obj.GroupVersionKind())
	err = r.Get(ctx, types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}, existing)
	if errors.IsNotFound(err) {
		return true, r.Create(ctx, obj)
	}
	if err != nil {
		return false, err
	}
	if !r.mayWrite(comp, tenantName, existing) {
		return false, fmt.Errorf("already exists and is not this component's")
	}
	last := existing.GetAnnotations()[renderHashAnnotation]
	// A Job runs what it was made with and cannot be changed: one that
	// should run something else is rendered under another name.
	content := contentHolds(existing, obj) && (last == "" || last == hash)
	if isJob(obj) {
		content = true
	}
	if content && metadataHolds(existing, obj) {
		return false, nil
	}
	// A release whose chart or values change is deployed by Helm as a new
	// revision, later; until then its conditions still say how the revision
	// before went. The one it holds now is noted, and it is not ready until
	// a later one has been deployed (renderedReady). A release Helm has not
	// deployed yet has no revision to wait past.
	//
	// What the revision it holds was deployed from is noted beside it. A
	// change Helm never deployed -- a chart that could not be pulled --
	// leaves that revision in place, and writing back what it was deployed
	// from makes no later one: there is nothing to wait for then, and the
	// notes are taken off.
	var awaited int64
	var deployedFrom string
	settled := false
	if !content && isRelease(obj) && releaseDeploysChange(existing, obj) {
		awaited = releaseRevision(existing)
		deployedFrom = existing.GetAnnotations()[releaseDeploysAnnotation]
		if releaseAwaitsRevision(existing) != "" {
			deployedFrom = existing.GetAnnotations()[releaseDeployedFromAnnotation]
			settled = deployedFrom != "" && deployedFrom == deploys
		}
	}
	patch := client.MergeFrom(existing.DeepCopy())
	if !content {
		for k, v := range obj.Object {
			switch k {
			case "apiVersion", "kind", "metadata", "status":
				continue
			}
			existing.Object[k] = v
		}
	}
	existingLabels := existing.GetLabels()
	if existingLabels == nil {
		existingLabels = map[string]string{}
	}
	for k, v := range obj.GetLabels() {
		existingLabels[k] = v
	}
	existing.SetLabels(existingLabels)
	existingAnnotations := existing.GetAnnotations()
	if existingAnnotations == nil {
		existingAnnotations = map[string]string{}
	}
	for k, v := range obj.GetAnnotations() {
		existingAnnotations[k] = v
	}
	switch {
	case settled:
		delete(existingAnnotations, releaseRevisionBeforeAnnotation)
		delete(existingAnnotations, releaseDeployedFromAnnotation)
	case awaited > 0:
		existingAnnotations[releaseRevisionBeforeAnnotation] = strconv.FormatInt(awaited, 10)
		if deployedFrom != "" {
			existingAnnotations[releaseDeployedFromAnnotation] = deployedFrom
		} else {
			delete(existingAnnotations, releaseDeployedFromAnnotation)
		}
	}
	existing.SetAnnotations(existingAnnotations)
	if ownedHere(comp, obj) {
		existing.SetOwnerReferences(obj.GetOwnerReferences())
	}
	return !content, r.Patch(ctx, existing, patch)
}

// releaseRevisionBeforeAnnotation is, on a Release, the Helm revision it had
// deployed when the operator last changed what it deploys. provider-helm's
// conditions carry no observed generation: right after the change they
// still report the revision before as ready.
const releaseRevisionBeforeAnnotation = "gentianos.io/helm-revision-before"

// releaseDeploysAnnotation is, on a Release, a hash of the chart and the
// inline values last written to it: what a Helm revision is deployed from.
// releaseDeployedFromAnnotation keeps, while a later revision is waited for,
// the one the revision in releaseRevisionBeforeAnnotation was deployed from.
const (
	releaseDeploysAnnotation      = "gentianos.io/helm-deploys"
	releaseDeployedFromAnnotation = "gentianos.io/helm-revision-before-deploys"
)

// releaseDeploysHash hashes what a Helm upgrade is known to follow from.
func releaseDeploysHash(release *unstructured.Unstructured) (string, error) {
	chart, _, _ := unstructured.NestedFieldNoCopy(release.Object, releaseChartPath...)
	values, _, _ := unstructured.NestedFieldNoCopy(release.Object, releaseValuesPath...)
	raw, err := json.Marshal([]interface{}{chart, values})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

// What a Helm upgrade is known to follow from: a change of the chart, or of
// the inline values. provider-helm compares the values it resolves, not the
// spec, so a change of set or valuesFrom alone may resolve to the same values
// -- a value moved from a set entry into a valuesFrom document -- and makes no
// new revision: waiting for one would wait for ever. The chart is compared one
// way, as the provider fills in beside what is rendered there; the inline
// values are the render's own and compared both ways, so a value the render
// stopped saying counts.
var (
	releaseChartPath  = []string{"spec", "forProvider", "chart"}
	releaseValuesPath = []string{"spec", "forProvider", "values"}
)

// releaseDeploysChange reports whether writing desired over live is known to
// make Helm deploy a new revision.
func releaseDeploysChange(live, desired *unstructured.Unstructured) bool {
	have, _, _ := unstructured.NestedFieldNoCopy(live.Object, releaseChartPath...)
	want, _, _ := unstructured.NestedFieldNoCopy(desired.Object, releaseChartPath...)
	if !covers(have, want) {
		return true
	}
	have, _, _ = unstructured.NestedFieldNoCopy(live.Object, releaseValuesPath...)
	want, _, _ = unstructured.NestedFieldNoCopy(desired.Object, releaseValuesPath...)
	return !covers(have, want) || !covers(want, have)
}

// releaseAwaitsRevision says what a release still waits for when the
// change last written to it has not been deployed: no revision after the
// one it held then. Empty when nothing is awaited.
func releaseAwaitsRevision(release *unstructured.Unstructured) string {
	before, err := strconv.ParseInt(release.GetAnnotations()[releaseRevisionBeforeAnnotation], 10, 64)
	if err != nil {
		return ""
	}
	if releaseRevision(release) > before {
		return ""
	}
	return fmt.Sprintf("waiting for the chart to deploy what was written (Helm revision %d is the one before it)", before)
}

func isJob(obj *unstructured.Unstructured) bool {
	return obj.GroupVersionKind().Group == "batch" && obj.GetKind() == "Job"
}

// renderHashAnnotation records, on each rendered object, a hash of what was
// rendered for it last: a render that stopped saying something is told from
// one that says the same by it.
const renderHashAnnotation = "gentianos.io/render-hash"

// renderHash hashes what is rendered of an object beside its metadata.
func renderHash(obj *unstructured.Unstructured) (string, error) {
	content := map[string]interface{}{}
	for k, v := range obj.Object {
		switch k {
		case "apiVersion", "kind", "metadata", "status":
			continue
		}
		content[k] = v
	}
	raw, err := json.Marshal(content)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8]), nil
}

func setAnnotation(obj *unstructured.Unstructured, key, value string) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[key] = value
	obj.SetAnnotations(annotations)
}

// contentHolds reports whether a live object already holds everything the
// render says of it beside its metadata.
func contentHolds(existing, desired *unstructured.Unstructured) bool {
	for k, v := range desired.Object {
		switch k {
		case "apiVersion", "kind", "metadata", "status":
			continue
		}
		if !covers(existing.Object[k], v) {
			return false
		}
	}
	return true
}

// metadataHolds reports whether a live object carries the labels,
// annotations and owner the render gives it.
func metadataHolds(existing, desired *unstructured.Unstructured) bool {
	if !covers(stringMap(existing.GetLabels()), stringMap(desired.GetLabels())) ||
		!covers(stringMap(existing.GetAnnotations()), stringMap(desired.GetAnnotations())) {
		return false
	}
	if len(desired.GetOwnerReferences()) > 0 && !equalOwners(existing.GetOwnerReferences(), desired.GetOwnerReferences()) {
		return false
	}
	return true
}

func stringMap(m map[string]string) map[string]interface{} {
	out := map[string]interface{}{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func equalOwners(have, want []metav1.OwnerReference) bool {
	if len(have) != len(want) {
		return false
	}
	for i := range want {
		if have[i].UID != want[i].UID || have[i].Kind != want[i].Kind || have[i].Name != want[i].Name ||
			(have[i].Controller == nil) != (want[i].Controller == nil) {
			return false
		}
	}
	return true
}

// mayWrite reports whether an existing object is this component's to write:
// one it rendered, or one its handoff took over from the composite it was
// installed as. An object of the same name that is neither is somebody
// else's, and is not taken.
func (r *ComponentReconciler) mayWrite(comp *gentianov1alpha1.Component, tenantName string, existing *unstructured.Unstructured) bool {
	labels := existing.GetLabels()
	if labels[componentLabel] == comp.Name && labels[tenantLabel] == tenantName {
		return true
	}
	if ownedBy(existing, comp) {
		return true
	}
	// A supplied credential's declaration as this reconciler wrote it before
	// it rendered it: named for the component as the provider.
	if labels[suppliedProviderLabel] == comp.Name && labels[tenantLabel] == tenantName &&
		labels[managedByLabel] == managedByValue {
		return true
	}
	xr := comp.Annotations[compositeAnnotation]
	return xr != "" && labels["crossplane.io/composite"] == xr
}

// suppliedProviderLabel names, on a supplied credential's declaration, the
// component that asks for it.
const suppliedProviderLabel = "gentianos.io/credential-provider"

// sensitiveValuesPending says what the release waits for while the Secret
// its values read has not arrived; empty once it has, or when nothing is
// read from one.
func (r *ComponentReconciler) sensitiveValuesPending(ctx context.Context, comp *gentianov1alpha1.Component, objs []*unstructured.Unstructured) (string, error) {
	for _, obj := range objs {
		if obj.GetKind() != "ExternalSecret" || obj.GetNamespace() != comp.Namespace || obj.GetName() != sensitiveValuesName(comp) {
			continue
		}
		live, err := r.liveCopy(ctx, obj)
		if err != nil {
			return "", err
		}
		if live == nil || !externalSecretSynced(live) {
			return "waiting for the values the profile maps from the tenant's store (" + sensitiveValuesName(comp) + ")", nil
		}
	}
	return "", nil
}

// secretRefPending holds back the creation of an object that reads a secret
// from a Secret (spec.forProvider.clientSecretSecretRef: a confidential
// client of the realm) while that Secret is not there with a value. The
// Secret is made by an ExternalSecret written on the same pass, a moment
// later; a client created before it gets a secret the realm made up, which
// the app does not hold, and its sign-in fails until the provider's next
// poll writes the right one (#908). An object that exists is not held: what
// it holds is the provider's to keep.
func (r *ComponentReconciler) secretRefPending(ctx context.Context, obj *unstructured.Unstructured) (string, error) {
	ref, found, _ := unstructured.NestedStringMap(obj.Object, "spec", "forProvider", "clientSecretSecretRef")
	if !found || ref["name"] == "" || ref["key"] == "" {
		return "", nil
	}
	live, err := r.liveCopy(ctx, obj)
	if err != nil || live != nil {
		return "", err
	}
	secret := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: ref["name"], Namespace: ref["namespace"]}, secret)
	if err != nil && !errors.IsNotFound(err) {
		return "", err
	}
	if err == nil && len(secret.Data[ref["key"]]) > 0 {
		return "", nil
	}
	return fmt.Sprintf("waiting for the secret of %s %s (%s/%s)", obj.GetKind(), obj.GetName(), ref["namespace"], ref["name"]), nil
}

// renderedReady reports whether what was rendered is in place: every
// release deployed and every object of the realm's registered. What is
// still missing is said in its provider's words.
func (r *ComponentReconciler) renderedReady(ctx context.Context, objs []*unstructured.Unstructured) (bool, string, error) {
	for _, obj := range objs {
		if !waitedFor(obj) {
			continue
		}
		live, err := r.liveCopy(ctx, obj)
		if err != nil {
			return false, "", err
		}
		if live == nil {
			return false, fmt.Sprintf("waiting for %s %s", obj.GetKind(), obj.GetName()), nil
		}
		if crossplaneObjectReady(live) {
			// A Ready release may still report the revision before the
			// change last written to it; one that is not Ready says why
			// first, below, a Helm error before any revision among it.
			if isRelease(obj) {
				if waiting := releaseAwaitsRevision(live); waiting != "" {
					return false, waiting, nil
				}
			}
			continue
		}
		if isRelease(obj) {
			return false, releaseMessageOf(live), nil
		}
		if msg := releaseFailureOf(live); msg != "" {
			return false, fmt.Sprintf("%s %s: %s", obj.GetKind(), obj.GetName(), msg), nil
		}
		return false, fmt.Sprintf("waiting for %s %s", obj.GetKind(), obj.GetName()), nil
	}
	return true, "", nil
}

// waitedFor are the objects a component is not ready without: its
// releases, and what registers it at the realm.
func waitedFor(obj *unstructured.Unstructured) bool {
	group := obj.GroupVersionKind().Group
	return isRelease(obj) || strings.HasSuffix(group, ".keycloak.crossplane.io")
}

// deleteInventoried deletes one object of the inventory, if it is still
// this component's.
func (r *ComponentReconciler) deleteInventoried(ctx context.Context, comp *gentianov1alpha1.Component, tenantName, key string) error {
	ref, ok := inventoryObject(key)
	if !ok {
		return nil
	}
	live, err := r.liveCopy(ctx, ref)
	if err != nil || live == nil {
		return err
	}
	if !r.mayWrite(comp, tenantName, live) || !live.GetDeletionTimestamp().IsZero() {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, live))
}

// pruneOwned removes what is owned by the component in its namespace, was
// rendered for it, and is not rendered now. Only the kinds a render makes.
func (r *ComponentReconciler) pruneOwned(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, objs []*unstructured.Unstructured) error {
	keep := map[string]bool{}
	for _, obj := range objs {
		if ownedHere(comp, obj) {
			keep[inventoryKey(obj)] = true
		}
	}
	for _, gvk := range apprender.NamespacedKinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		if err := r.List(ctx, list, client.InNamespace(comp.Namespace), client.MatchingLabels(componentLabels(comp, tenantName))); err != nil {
			if apimeta.IsNoMatchError(err) {
				continue
			}
			return err
		}
		for i := range list.Items {
			item := &list.Items[i]
			item.SetGroupVersionKind(gvk)
			if keep[inventoryKey(item)] || !ownedBy(item, comp) || !item.GetDeletionTimestamp().IsZero() {
				continue
			}
			if item.GetLabels()[renderedLabel] != "true" {
				continue
			}
			if err := client.IgnoreNotFound(r.Delete(ctx, item, client.PropagationPolicy(metav1.DeletePropagationBackground))); err != nil {
				return err
			}
		}
	}
	return nil
}

// deleteRendered removes everything rendered for a component outside its
// namespace's owner references, and reports whether it is all gone. The
// releases are waited for: "the component is gone" is what a purge waits
// for before it drops a database.
func (r *ComponentReconciler) deleteRendered(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string) (bool, error) {
	gone := true
	var left []string
	for _, k := range compactStrings(sortedUnion(inventoryOf(comp), takenOf(comp))) {
		ref, ok := inventoryObject(k)
		if !ok {
			continue
		}
		live, err := r.liveCopy(ctx, ref)
		if err != nil {
			return false, err
		}
		if live == nil || !r.mayWrite(comp, tenantName, live) {
			continue
		}
		left = append(left, k)
		if live.GetDeletionTimestamp().IsZero() {
			if err := client.IgnoreNotFound(r.Delete(ctx, live)); err != nil {
				return false, err
			}
		}
		if isRelease(live) {
			gone = false
		}
	}
	if gone {
		return true, nil
	}
	return false, r.recordInventory(ctx, comp, left)
}

// sensitiveValuesName is the Secret, and its ExternalSecret, a component's
// mapped values are read from.
func sensitiveValuesName(comp *gentianov1alpha1.Component) string {
	return comp.Name + "-sensitive-values"
}

// externalSecretSynced reports whether an ExternalSecret's Secret is the one
// its current spec asks for: Ready, and synced from this generation, so a
// Ready left from before a change does not count.
func externalSecretSynced(es *unstructured.Unstructured) bool {
	if !crossplaneObjectReady(es) {
		return false
	}
	synced, _, _ := unstructured.NestedString(es.Object, "status", "syncedResourceVersion")
	return synced == "" || strings.HasPrefix(synced, fmt.Sprintf("%d-", es.GetGeneration()))
}

// covers reports whether have holds everything want says, the same at every
// path; a key want does not name may hold anything. Lists are compared item
// by item and must be of the same length.
func covers(have, want interface{}) bool {
	switch w := want.(type) {
	case map[string]interface{}:
		h, ok := have.(map[string]interface{})
		if !ok {
			return false
		}
		for k, v := range w {
			if !covers(h[k], v) {
				return false
			}
		}
		return true
	case []interface{}:
		h, ok := have.([]interface{})
		if !ok || len(h) != len(w) {
			return false
		}
		for i := range w {
			if !covers(h[i], w[i]) {
				return false
			}
		}
		return true
	default:
		return equality.Semantic.DeepEqual(have, want)
	}
}

// tokenRoles is what the app's sign-in token says of a person's roles: the
// in-app names its profile gives its roles, and the ones each add-on
// activated in it gives its own. Nil when none of them names a role inside
// the app.
//
// The names are the profile's own, not a build's: what a role is called in
// the app is read where the rights store reads which roles there are.
func (r *ComponentReconciler) tokenRoles(
	ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile,
) (*apprender.TokenRoles, error) {
	out := &apprender.TokenRoles{Claim: profile.Spec.Roles.RolesClaim(), InApp: map[string]map[string][]string{}}
	if names := profile.Spec.Roles.InAppNames(); len(names) > 0 {
		out.InApp[comp.Spec.ProfileRef.Name] = names
	}
	for _, name := range comp.Spec.Addons {
		addon := &gentianov1alpha1.ComponentProfile{}
		if err := r.Get(ctx, types.NamespacedName{Name: name}, addon); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		if names := addon.Spec.Roles.InAppNames(); len(names) > 0 {
			out.InApp[name] = names
		}
	}
	if len(out.InApp) == 0 {
		return nil, nil
	}
	return out, nil
}
