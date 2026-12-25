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
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/controller/provisioner"
	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/meta"
)

const (
	conditionCacheReady     = "CacheReady"
	cacheAdminSecret        = backup.CacheAdminSecret
	cacheRequeueAfter       = 2 * time.Second
	memcachedServiceName    = "memcached"
	memcachedDeploymentName = "memcached"
	memcachedPort           = provisioner.MemcachedPort
	// memcachedUser is the memcache user the official image runs as.
	memcachedUser int64 = 11211
)

// ensureCache provisions per-app ACL users on the shared cache (via a Job) and per-tenant
// Memcached instances (via Deployment + Service named "memcached"). CacheReady is set
// to True once all Jobs complete and Memcached reports ready replicas.
func (r *TenantReconciler) ensureCache(ctx context.Context, tenant *gentianov1alpha1.Tenant, waits appWaits) (ctrl.Result, error) {
	redisApps, memcachedApps, err := r.collectCacheApps(ctx, tenant, CollectForProvision)
	if err != nil {
		return ctrl.Result{}, err
	}

	if len(redisApps) == 0 && len(memcachedApps) == 0 {
		r.setCondition(tenant, conditionCacheReady, metav1.ConditionTrue,
			"NoCacheRequired", "No apps require cache provisioning")
		return ctrl.Result{}, nil
	}

	allDone := true
	var pendingJobs []string

	// One ACL Job per app on the shared cache.
	for _, appName := range redisApps {
		done, err := r.ensureCacheACLJob(ctx, tenant, appName)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure the cache ACL Job for app %s: %w", appName, err)
		}
		if !done {
			allDone = false
			pendingJobs = append(pendingJobs, cacheACLJobName(tenant.Name, appName))
			waits.add(appName, "its cache user")
		}
	}

	// One Memcached Deployment per tenant (covers all apps needing Memcached).
	if len(memcachedApps) > 0 {
		done, err := r.ensureMemcached(ctx, tenant)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure Memcached: %w", err)
		}
		if !done {
			allDone = false
			waits.addAll(memcachedApps, "the tenant's Memcached")
		}
	}

	if !allDone {
		r.setCondition(tenant, conditionCacheReady, metav1.ConditionFalse,
			"Provisioning", "Waiting for cache resources to be ready")
		return r.requeueForPendingJob(ctx, tenant.Name, pendingJobs...), nil
	}

	r.setCondition(tenant, conditionCacheReady, metav1.ConditionTrue,
		"Provisioned", "All cache resources are ready")
	return ctrl.Result{}, nil
}

// collectCacheApps partitions the tenant's apps by cache engine, by the one
// collection routine every store uses (collectKernelApps). Memcached is one
// Deployment per tenant in the tenant's own namespace and has nothing to
// find afterwards, so it is never read from a Job or the record.
func (r *TenantReconciler) collectCacheApps(ctx context.Context, tenant *gentianov1alpha1.Tenant, mode AppCollectionMode) (redisApps, memcachedApps []string, err error) {
	redisApps, err = r.collectKernelApps(ctx, tenant, mode, matchRedisProfile, func(tenantName string) string {
		return cacheACLJobName(tenantName, "")
	}, func(p backup.Provisioned) bool { return p.Has(backup.KindCache) })
	if err != nil {
		return nil, nil, err
	}
	memcachedApps, err = r.collectKernelApps(ctx, tenant, mode, matchMemcachedProfile, nil, nil)
	if err != nil {
		return nil, nil, err
	}
	return redisApps, memcachedApps, nil
}

// ensureCacheACLJob waits for the Crossplane-owned cache ACL Job.
func (r *TenantReconciler) ensureCacheACLJob(ctx context.Context, tenant *gentianov1alpha1.Tenant, appName string) (bool, error) {
	return r.waitForProvisioningJob(ctx, tenant.Name, cacheACLJobName(tenant.Name, appName))
}

// ensureMemcached waits for the Crossplane-provisioned Memcached Deployment.
func (r *TenantReconciler) ensureMemcached(ctx context.Context, tenant *gentianov1alpha1.Tenant) (bool, error) {
	nsName := tenantNamespaceName(tenant)
	dep := &appsv1.Deployment{}
	depKey := types.NamespacedName{Name: memcachedDeploymentName, Namespace: nsName}
	err := r.Get(ctx, depKey, dep)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return deploymentIsReady(dep), nil
}

// deleteCache handles cache cleanup on tenant deletion.
// DeletionPolicy=Delete:
//   - Creates ACL DELUSER Jobs for the per-app users of the shared cache.
//   - Deletes the Memcached Deployment and Service.
//
// DeletionPolicy=Retain:
//   - No-op — the shared cache's keys and Memcached data are preserved for recovery.
func (r *TenantReconciler) deleteCache(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if tenant.Spec.DeletionPolicy != gentianov1alpha1.DeletionPolicyDelete {
		return nil
	}
	redisApps, memcachedApps, err := r.collectCacheApps(ctx, tenant, CollectForDelete)
	if err != nil {
		return err
	}

	if err := r.ensureDeleteJobs(ctx, cacheNamespace, tenant, redisApps, cacheACLDeleteJobName, makeCacheACLDeleteJob); err != nil {
		return err
	}

	nsName := tenantNamespaceName(tenant)
	prop := metav1.DeletePropagationBackground
	deleteOpts := &client.DeleteOptions{PropagationPolicy: &prop}

	if len(memcachedApps) > 0 {
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: memcachedDeploymentName, Namespace: nsName},
		}
		if err := r.Delete(ctx, dep, deleteOpts); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete Memcached Deployment: %w", err)
		}
		svc := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: memcachedServiceName, Namespace: nsName},
		}
		if err := r.Delete(ctx, svc, deleteOpts); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete Memcached Service: %w", err)
		}
	}

	return nil
}

// --- Job constructors --------------------------------------------------------

// makeCacheACLJob creates a Job that provisions a per-app ACL user on the shared cache.
// The script is idempotent: ACL SETUSER creates or overwrites the user entry.
// When withPassword is set the pod reads the user's password from the Secret
// of the Job's name, which the Job owns (jobSecret); it is in no Job spec,
// no ConfigMap and no composed Object.
func makeCacheACLJob(tenant *gentianov1alpha1.Tenant, appName string, withPassword bool) *batchv1.Job {
	username := cacheACLUsername(tenant.Name, appName)
	keyPrefix := cacheKeyPrefix(tenant.Name, appName)
	jobName := cacheACLJobName(tenant.Name, appName)
	c := cacheContainer("set-acl-user", username, keyPrefix, cacheSetUserScript(username, keyPrefix))
	if withPassword {
		c.Env = append(c.Env, meta.SecretEnv("CACHE_USER_PASSWORD", jobName, jobSecretPasswordKey))
	}
	return newKernelProvisioningJob(jobName, cacheNamespace, tenant, appName, c)
}

// makeCacheACLDeleteJob removes an app's user from the shared cache: the Job
// the purge of one app runs too.
func makeCacheACLDeleteJob(tenant *gentianov1alpha1.Tenant, appName string) *batchv1.Job {
	return backup.CacheDestroyJob(tenant, appName, backup.DestroyInTheBackground)
}

// --- Memcached workload constructors -----------------------------------------

func makeMemcachedDeployment(tenant *gentianov1alpha1.Tenant) *appsv1.Deployment {
	nsName := tenantNamespaceName(tenant)
	replicas := int32(1)
	podLabels := map[string]string{
		"app.kubernetes.io/name":     "memcached",
		"app.kubernetes.io/instance": memcachedDeploymentName,
		meta.ComponentLabel:          meta.TenantCacheComponentValue,
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      memcachedDeploymentName,
			Namespace: nsName,
			Labels: map[string]string{
				"app.kubernetes.io/name":     "memcached",
				"app.kubernetes.io/instance": memcachedDeploymentName,
				tenantLabel:                  tenant.Name,
				managedByLabel:               managedByValue,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					// Tenant namespaces admit no pod without these (Kyverno's
					// gentian-disallow-privilege-escalation and
					// gentian-require-seccomp): the ReplicaSet is refused and
					// the Deployment stays at zero pods.
					SecurityContext: meta.NonRootPod(memcachedUser),
					Containers: []corev1.Container{
						{
							Name:            "memcached",
							Image:           kernel.MemcachedImage(),
							SecurityContext: meta.ReadOnlyContainer(),
							Ports: []corev1.ContainerPort{
								{
									Name:          "memcached",
									ContainerPort: memcachedPort,
									Protocol:      corev1.ProtocolTCP,
								},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("10m"),
									corev1.ResourceMemory: resource.MustParse("32Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("128Mi"),
								},
							},
						},
					},
				},
			},
		},
	}
}

func makeMemcachedService(tenant *gentianov1alpha1.Tenant) *corev1.Service {
	nsName := tenantNamespaceName(tenant)
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      memcachedServiceName,
			Namespace: nsName,
			Labels: map[string]string{
				"app.kubernetes.io/name":     "memcached",
				"app.kubernetes.io/instance": memcachedDeploymentName,
				tenantLabel:                  tenant.Name,
				managedByLabel:               managedByValue,
			},
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				"app.kubernetes.io/name":     "memcached",
				"app.kubernetes.io/instance": memcachedDeploymentName,
			},
			Ports: []corev1.ServicePort{
				{
					Name:       "memcached",
					Port:       memcachedPort,
					TargetPort: intstr.FromInt32(memcachedPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
}

// --- Container constructor ---------------------------------------------------

// cacheContainer returns a Container running the cache's command-line client
// with admin credentials injected from the cache-admin Secret and
// user-specific values as literal env vars.
func cacheContainer(name, username, keyPrefix, script string) corev1.Container {
	return corev1.Container{
		Name:            name,
		Image:           kernel.CacheProvisionerImage(),
		Command:         []string{"/bin/sh", "-c", script},
		SecurityContext: meta.RestrictedContainer(),
		// The admin connection by the inventory's one block, then the
		// per-user values as safe literals.
		Env: append(backup.CacheAdminEnv(),
			corev1.EnvVar{Name: "CACHE_USERNAME", Value: username},
			corev1.EnvVar{Name: "CACHE_KEY_PREFIX", Value: keyPrefix},
		),
	}
}

// --- Shell scripts -----------------------------------------------------------

// cacheUserCommands is what an app may ask of the shared cache. A key pattern
// does not hold the commands that take no key: FLUSHALL, SWAPDB and KEYS are in
// @write and @read and reach every tenant, so @dangerous comes off, with the two
// that list or sample other tenants' key names outside it. An app's scripts run
// under these same rules.
//
// Of SCRIPT an app has LOAD only: a client library that runs a script by its
// hash stores it with that when the server does not know it, which is how the
// usual lock is released. It stores and runs nothing. Function libraries are
// one set for the whole server and @write holds the commands that store and
// remove them, so FUNCTION comes off: no app can call a function.
const cacheUserCommands = `+@read +@write +@connection +eval +evalsha +script|load +@pubsub +@transaction -@dangerous -function +info -randomkey -scan`

// quotedCacheUserCommands is cacheUserCommands as words of a shell command.
func quotedCacheUserCommands() string {
	rules := strings.Fields(cacheUserCommands)
	for i, rule := range rules {
		rules[i] = "'" + rule + "'"
	}
	return strings.Join(rules, " ")
}

// cacheSetUserScript returns an idempotent ACL SETUSER script.
// reset takes the user back to nothing first, so what a Job leaves is these
// rules and no earlier ones. The server answers an error with exit code 0, so
// every answer is read.
//
// ACL SAVE comes first as well as last: a server that has no file to save to
// loses its users on a restart, and this Job fails there without changing
// anything, and is run again until the server that keeps them is up.
//
// Each command rule is quoted: one of them holds a |, which the shell would
// take for a pipe and cut the rule short there.
func cacheSetUserScript(username, keyPrefix string) string {
	return fmt.Sprintf(
		`set -eu
USER_PW="${CACHE_USER_PASSWORD:-$CACHE_PASSWORD}"
`+backup.CacheCLI+`
expect_ok() {
  answer="$(cli "$@")"
  [ "$answer" = OK ] || { echo "ERROR: $1 $2: $answer" >&2; exit 1; }
}
expect_ok ACL SAVE
expect_ok ACL SETUSER %[1]s reset on ">$USER_PW" "~%[2]s*" "&%[2]s*" "&%[3]s" %[4]s
expect_ok ACL SAVE
echo "ACL user %[1]s provisioned"`,
		username, keyPrefix, strings.TrimSuffix(keyPrefix, ":"), quotedCacheUserCommands(),
	)
}

// cacheEndpoint returns the shared cache's host and port from its cache-admin Secret.
func (r *TenantReconciler) cacheEndpoint(ctx context.Context) (host, port string, err error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: cacheAdminSecret, Namespace: cacheNamespace}, secret); err != nil {
		return "", "", fmt.Errorf("get the cache-admin secret: %w", err)
	}
	host = string(secret.Data["host"])
	port = string(secret.Data["port"])
	if port == "" {
		port = fmt.Sprint(provisioner.CachePort)
	}
	if host == "" {
		return "", "", fmt.Errorf("the cache-admin secret has no host")
	}
	return host, port, nil
}

// cacheAddressAnnotation is written on each ExternalSecret that reads an
// app's cache record, with the address the record names. A change of it is a
// change to the object, which has the secrets operator read the record again
// now rather than at its next refresh, an hour away: an app whose cache moved
// is handed the new address while the old one already answers nobody.
const cacheAddressAnnotation = "gentianos.io/cache-address"

// refreshCacheReaders stamps the cache's address on the ExternalSecrets of
// the namespace that read the record at path, and on none that carry it
// already. Best effort: a refresh that does not happen here happens at the
// ExternalSecret's interval.
func (r *TenantReconciler) refreshCacheReaders(ctx context.Context, ns, path, address string) {
	log := ctrl.LoggerFrom(ctx)
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(secrets.ExternalSecretGVK.GroupVersion().WithKind(secrets.ExternalSecretGVK.Kind + "List"))
	if err := r.List(ctx, list, client.InNamespace(ns)); err != nil {
		if !apimeta.IsNoMatchError(err) {
			log.Error(err, "cannot list the ExternalSecrets that read a cache record", "namespace", ns)
		}
		return
	}
	for i := range list.Items {
		es := &list.Items[i]
		if es.GetAnnotations()[cacheAddressAnnotation] == address || !readsRemoteKey(es, path) {
			continue
		}
		patch := client.MergeFrom(es.DeepCopy())
		annotations := es.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[cacheAddressAnnotation] = address
		es.SetAnnotations(annotations)
		if err := r.Patch(ctx, es, patch); err != nil {
			log.Error(err, "cannot refresh an ExternalSecret that reads a cache record",
				"namespace", ns, "externalSecret", es.GetName())
		}
	}
}

// readsRemoteKey reports whether an ExternalSecret reads anything from the
// vault path key, entry by entry (spec.data) or whole (spec.dataFrom).
func readsRemoteKey(es *unstructured.Unstructured, key string) bool {
	for _, field := range []string{"data", "dataFrom"} {
		entries, _, _ := unstructured.NestedSlice(es.Object, "spec", field)
		for _, raw := range entries {
			entry, _ := raw.(map[string]any)
			for _, refField := range []string{"remoteRef", "extract"} {
				if ref, ok := entry[refField].(map[string]any); ok && ref["key"] == key {
					return true
				}
			}
		}
	}
	return false
}

// --- Status helpers ----------------------------------------------------------

func deploymentIsReady(dep *appsv1.Deployment) bool {
	if dep.Spec.Replicas == nil {
		return false
	}
	desired := *dep.Spec.Replicas
	return dep.Status.ReadyReplicas >= desired &&
		dep.Status.UpdatedReplicas >= desired &&
		dep.Status.AvailableReplicas >= desired
}

// --- Name helpers ------------------------------------------------------------

// cacheACLUsername returns the shared cache's ACL username for a tenant + app.
func cacheACLUsername(tenantName, appName string) string {
	return backup.CacheACLUser(tenantName, appName)
}

// cacheKeyPrefix returns the cache key prefix scoped to a tenant + app.
// ACL key patterns use glob syntax; the trailing * is part of the ACL rule,
// not the prefix value stored here. A profile writes it as
// ${TENANT_ID}:${APP_ID}: and may use the same text without the colon as a
// channel.
func cacheKeyPrefix(tenantName, appName string) string {
	return fmt.Sprintf("%s:%s:", tenantName, appName)
}

func cacheACLJobName(tenantName, appName string) string {
	return fmt.Sprintf("cache-acl-%s-%s", tenantName, appName)
}

func cacheACLDeleteJobName(tenantName, appName string) string {
	return backup.CacheDestroyJobName(tenantName, appName)
}
