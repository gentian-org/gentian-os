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
	"errors"
	"fmt"
	"sort"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/branding"
	"github.com/gentian-org/gentian-os/internal/controller/provisioner"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/meta"
)

// The brand's images as a declared requirement
// (requires.services.storage.branding): a component that shows the cluster's
// default desktop background reads the image from the kernel's object store
// with a key of its own. Each such component of a tenant gets:
//
//   - a key pair, seeded in the vault at the app's "branding" path, which the
//     store knows as an identity allowed Read alone on the brand bucket's
//     background prefix: it fetches an image whose hash it was told, and can
//     neither list, write nor delete, nor read anything else in the store;
//   - the Secret branding-reader-<app> in the tenant's namespace, with the
//     address, the bucket and the key, under names a chart takes with
//     envFrom, and the Secret's name where valueMapping.branding says;
//   - a network path to the store's port.
//
// A key per tenant and component, so taking one away touches no other. A
// component that stops declaring it, or leaves the tenant, loses the identity
// and the Secret; the tenant's deletion removes every one of its identities.

const (
	brandReaderCategory      = "branding"
	brandReaderLabel         = "gentianos.io/brand-reader"
	brandReaderKeyAnnotation = "gentianos.io/brand-reader-key"
	brandReaderRegion        = "us-east-1"
)

// The keys of the reader's Secret.
const (
	brandReaderEndpointKey  = "BRANDING_S3_ENDPOINT"
	brandReaderBucketKey    = "BRANDING_S3_BUCKET"
	brandReaderRegionKey    = "BRANDING_S3_REGION"
	brandReaderAccessKey    = "BRANDING_S3_ACCESS_KEY" //nolint:gosec // Secret key name, not a credential.
	brandReaderSecretKeyKey = "BRANDING_S3_SECRET_KEY" //nolint:gosec // Secret key name, not a credential.
)

// brandReaderSecretName is the Secret a component's key is delivered in, in
// the tenant's namespace.
func brandReaderSecretName(app string) string { return "branding-reader-" + app }

// brandReaderIdentity is the store's name for the key. An underscore, which
// no bucket name holds, keeps it apart from every identity named after a
// bucket.
func brandReaderIdentity(tenant, app string) string { return "branding_" + tenant + "_" + app }

func brandReaderJobName(tenant, app string) string { return "s3-branding-" + tenant + "-" + app }

func brandReaderRemovalJobName(tenant, app string) string {
	return "s3-branding-rm-" + tenant + "-" + app
}

func brandReaderPath(tenant, app string) string {
	return secrets.CategoryPath(tenant, app, brandReaderCategory)
}

// brandReaderState is what one pass found, for the log line and the tests.
type brandReaderState struct {
	served, waiting, removed []string
}

// ensureBrandReaders serves requires.services.storage.branding for a
// tenant's components, and takes it from those that no longer declare it.
// A store that is not ready makes the declaring components wait -- each
// runs without the background meanwhile -- and fails nothing else.
func (r *TenantReconciler) ensureBrandReaders(ctx context.Context, tenant *gentianov1alpha1.Tenant, profiles map[string]*gentianov1alpha1.ComponentProfile) (brandReaderState, error) {
	var state brandReaderState
	declaring := brandReaderApps(tenant, profiles)
	held, err := r.heldBrandReaders(ctx, tenant)
	if err != nil {
		return state, err
	}
	want := map[string]bool{}
	for _, app := range declaring {
		want[app] = true
	}
	for _, app := range held {
		if want[app] {
			continue
		}
		done, err := r.removeBrandReader(ctx, tenant, app)
		if err != nil {
			return state, err
		}
		if done {
			state.removed = append(state.removed, app)
		} else {
			state.waiting = append(state.waiting, app+": its key is being removed")
		}
	}
	if len(declaring) > 0 && r.Seeder == nil {
		// Without a vault the key would have nowhere to be kept; the
		// components run without the background.
		return state, nil
	}
	endpoint := r.storageEndpoint(ctx)
	for _, app := range declaring {
		if endpoint == "" {
			state.waiting = append(state.waiting, app+": the object store's address is not known yet")
			continue
		}
		ready, err := r.ensureBrandReader(ctx, tenant, app, endpoint)
		if err != nil {
			return state, err
		}
		if ready {
			state.served = append(state.served, app)
		} else {
			state.waiting = append(state.waiting, app+": its key is being made")
		}
	}
	if len(state.removed)+len(state.waiting) > 0 {
		log.FromContext(ctx).Info("brand readers", "tenant", tenant.Name, "served", state.served, "waiting", state.waiting, "removed", state.removed)
	}
	return state, nil
}

// brandReaderApps are the tenant's components whose profile declares the
// requirement.
func brandReaderApps(tenant *gentianov1alpha1.Tenant, profiles map[string]*gentianov1alpha1.ComponentProfile) []string {
	var out []string
	for _, app := range tenant.Spec.Apps {
		name := app.Profile
		if name == "" && app.ProfileRef != nil {
			name = app.ProfileRef.Name
		}
		if profile, ok := profileFromIndex(profiles, name); ok && provisioner.MatchBrandReaderProfile(profile) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// heldBrandReaders are the components that hold a reader's Secret now.
func (r *TenantReconciler) heldBrandReaders(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	var list corev1.SecretList
	if err := r.List(ctx, &list, client.InNamespace(tenantNamespaceName(tenant)),
		client.MatchingLabels{brandReaderLabel: "true", managedByLabel: managedByValue}); err != nil {
		return nil, fmt.Errorf("list the brand readers of %s: %w", tenant.Name, err)
	}
	var out []string
	for _, s := range list.Items {
		if app := s.Labels[appLabel]; app != "" && s.Name == brandReaderSecretName(app) {
			out = append(out, app)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ensureBrandReader seeds one component's key, has the store know it, and
// delivers it. ready is false while the store is being told, which is no
// error. As for the snapshot store's key (OpenBaoSnapshots.EnsureStore), the
// Job that made the identity stays, annotated with the record it made it
// from: a record written anew makes it again.
func (r *TenantReconciler) ensureBrandReader(ctx context.Context, tenant *gentianov1alpha1.Tenant, app, endpoint string) (bool, error) {
	path := brandReaderPath(tenant.Name, app)
	creds, err := r.Seeder.SeedS3(ctx, path, secrets.S3Creds{Endpoint: endpoint, Bucket: branding.Bucket, Region: brandReaderRegion})
	if err != nil {
		return false, fmt.Errorf("seed the brand reader of %s: %w", app, err)
	}
	if creds.AccessKey == "" || creds.SecretKey == "" {
		return false, fmt.Errorf("the record at %s holds no key", path)
	}
	creds.Endpoint, creds.Bucket, creds.Region = endpoint, branding.Bucket, brandReaderRegion
	record, err := r.Seeder.Metadata(ctx, path)
	if err != nil {
		return false, fmt.Errorf("the record at %s: %w", path, err)
	}
	keyID := snapshotStoreFingerprint(record, branding.Bucket, branding.BackgroundPrefix+"/")

	name := types.NamespacedName{Name: brandReaderJobName(tenant.Name, app), Namespace: s3Namespace}
	job := &batchv1.Job{}
	err = r.readerForJobs().Get(ctx, name, job)
	switch {
	case apierrors.IsNotFound(err):
		job = makeBrandReaderJob(tenant.Name, app, keyID)
		if err := r.Create(ctx, job); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return false, fmt.Errorf("make the brand reader Job %s: %w", name.Name, err)
			}
			if err := r.readerForJobs().Get(ctx, name, job); err != nil {
				return false, err
			}
		}
		return false, ensureJobSecret(ctx, r.Client, job, backup.ObjectStorageKeySecret(job, creds.AccessKey, creds.SecretKey))
	case err != nil:
		return false, err
	case job.DeletionTimestamp != nil:
		return false, nil
	case job.Annotations[brandReaderKeyAnnotation] != keyID || meta.JobFailed(job):
		prop := metav1.DeletePropagationBackground
		if err := r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &prop}); err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("remove the brand reader Job %s to run it again: %w", name.Name, err)
		}
		return false, nil
	case !meta.JobComplete(job):
		return false, ensureJobSecret(ctx, r.Client, job, backup.ObjectStorageKeySecret(job, creds.AccessKey, creds.SecretKey))
	}
	if err := deleteJobSecret(ctx, r.Client, job); err != nil {
		return false, err
	}
	return true, r.deliverBrandReader(ctx, tenant, app, creds)
}

// deliverBrandReader writes the component's Secret.
func (r *TenantReconciler) deliverBrandReader(ctx context.Context, tenant *gentianov1alpha1.Tenant, app string, creds secrets.S3Creds) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: brandReaderSecretName(app), Namespace: tenantNamespaceName(tenant)}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, secret, func() error {
		if secret.Labels == nil {
			secret.Labels = map[string]string{}
		}
		secret.Labels[managedByLabel] = managedByValue
		secret.Labels[appLabel] = app
		secret.Labels[brandReaderLabel] = "true"
		secret.Type = corev1.SecretTypeOpaque
		secret.Data = map[string][]byte{
			brandReaderEndpointKey:  []byte(creds.Endpoint),
			brandReaderBucketKey:    []byte(creds.Bucket),
			brandReaderRegionKey:    []byte(creds.Region),
			brandReaderAccessKey:    []byte(creds.AccessKey),
			brandReaderSecretKeyKey: []byte(creds.SecretKey),
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("deliver the brand reader of %s: %w", app, err)
	}
	return nil
}

// removeBrandReader takes a component's key away: the store forgets the
// identity first, then the Secret goes. done once both are gone.
func (r *TenantReconciler) removeBrandReader(ctx context.Context, tenant *gentianov1alpha1.Tenant, app string) (bool, error) {
	if err := r.ensureDeleteJobs(ctx, s3Namespace, tenant, []string{app}, brandReaderRemovalJobName, makeBrandReaderRemovalJob); err != nil {
		if errors.Is(err, errDeleteJobPending) {
			return false, nil
		}
		return false, err
	}
	prop := metav1.DeletePropagationBackground
	for _, name := range []string{brandReaderJobName(tenant.Name, app), brandReaderRemovalJobName(tenant.Name, app)} {
		job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s3Namespace}}
		if err := r.Delete(ctx, job, &client.DeleteOptions{PropagationPolicy: &prop}); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: brandReaderSecretName(app), Namespace: tenantNamespaceName(tenant)}}
	if err := r.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return true, nil
}

// deleteBrandReaders removes every identity the tenant's components read the
// brand with, when the tenant is deleted: the bucket is the cluster's and
// stays, so the identities are removed on their own.
func (r *TenantReconciler) deleteBrandReaders(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	profiles, err := loadComponentProfileIndex(ctx, r.Client)
	if err != nil {
		return err
	}
	apps := brandReaderApps(tenant, profiles)
	held, err := r.heldBrandReaders(ctx, tenant)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var all []string
	for _, app := range append(apps, held...) {
		if !seen[app] {
			seen[app] = true
			all = append(all, app)
		}
	}
	if len(all) == 0 {
		return nil
	}
	return r.ensureDeleteJobs(ctx, s3Namespace, tenant, all, brandReaderRemovalJobName, makeBrandReaderRemovalJob)
}

// readerForJobs reads past the cache when the reconciler has an uncached
// reader: a Job made a moment ago is there, and its key is handed to it on
// this pass, not the next.
func (r *TenantReconciler) readerForJobs() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// makeBrandReaderJob makes the brand's bucket, if it is not there yet, and
// the component's identity, allowed Read on its background prefix alone.
func makeBrandReaderJob(tenant, app, keyID string) *batchv1.Job {
	name := brandReaderJobName(tenant, app)
	container := backup.ObjectStorageProvisionContainerWith("brand-reader", branding.Bucket, name,
		backup.ObjectStorageOptions{Prefix: branding.BackgroundPrefix, Identity: brandReaderIdentity(tenant, app), ReadOnly: true})
	job := brandReaderJob(name, tenant, app, container)
	job.Annotations = map[string]string{brandReaderKeyAnnotation: keyID}
	return job
}

// makeBrandReaderRemovalJob removes the component's identity, and nothing
// else.
func makeBrandReaderRemovalJob(tenant *gentianov1alpha1.Tenant, app string) *batchv1.Job {
	return brandReaderJob(brandReaderRemovalJobName(tenant.Name, app), tenant.Name, app,
		backup.ObjectStorageIdentityRemovalContainer("remove-brand-reader", brandReaderIdentity(tenant.Name, app)))
}

func brandReaderJob(name, tenant, app string, container corev1.Container) *batchv1.Job {
	deadline := meta.ProvisioningJobActiveDeadlineSeconds
	backoff := int32(3)
	labels := map[string]string{
		managedByLabel:                managedByValue,
		"app.kubernetes.io/component": "brand-reader",
		tenantLabel:                   tenant,
		appLabel:                      app,
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s3Namespace, Labels: labels},
		Spec: batchv1.JobSpec{
			ActiveDeadlineSeconds: &deadline,
			BackoffLimit:          &backoff,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{managedByLabel: managedByValue}},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyOnFailure,
					Containers:    []corev1.Container{container},
				},
			},
		},
	}
	// The container administers the store through the master and the
	// filer, which admit this pod by its label and its client certificate.
	backup.ObjectStoreShellPod(&job.Spec.Template)
	return job
}

// brandReaderValues tells a component's chart where its key is, where its
// profile's valueMapping.branding says: the Secret's name, and whether it is
// there. Before it is, the name is empty and available is false, so a chart
// renders the same keys either way and runs without the background.
func brandReaderValues(ctx context.Context, c client.Reader, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	vm := profile.Spec.Package.ValueMapping
	if vm == nil || vm.Branding == nil || !provisioner.MatchBrandReaderProfile(profile) {
		return out, nil
	}
	secret := &corev1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Name: brandReaderSecretName(comp.Name), Namespace: comp.Namespace}, secret)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("read the brand reader of %s: %w", comp.Name, err)
	}
	delivered := err == nil
	name := ""
	if delivered {
		name = secret.Name
	}
	if vm.Branding.SecretNameKey != "" {
		setPath(out, vm.Branding.SecretNameKey, name)
	}
	if vm.Branding.AvailableKey != "" {
		setPath(out, vm.Branding.AvailableKey, delivered)
	}
	return out, nil
}

// componentsOfBrandReader reconciles the component a reader's Secret is for
// when it arrives or goes, so its chart is told.
func componentsOfBrandReader() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		labels := obj.GetLabels()
		app := labels[appLabel]
		if labels[brandReaderLabel] != "true" || labels[managedByLabel] != managedByValue || app == "" || obj.GetName() != brandReaderSecretName(app) {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: app, Namespace: obj.GetNamespace()}}}
	})
}
