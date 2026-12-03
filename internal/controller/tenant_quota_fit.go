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
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/resourceplan"
	"github.com/gentian-org/gentian-os/internal/usage"
)

// conditionQuotaFits says whether the tenant's quota admits the pods its
// components ask for. False names the workloads it refuses.
const conditionQuotaFits = "QuotaFits"

// reportQuotaFit records on the tenant whether its quota refuses any of its
// workloads' pods.
//
// A tenant's size sets what its components request and its plan what the
// namespace may request in all; a size too large for the plan is refused by
// Kubernetes one pod at a time, and the workload is merely short of a
// replica. This is where it is said, with the size and the plan beside it.
//
// It reports and holds nothing: the condition is not one the tenant's phase
// waits for, and a read that fails leaves the condition as it was. The reads
// are uncached, so the operator keeps no copy of every workload of every
// tenant.
func (r *TenantReconciler) reportQuotaFit(ctx context.Context, tenant *gentianov1alpha1.Tenant, namespace string) {
	reader := client.Reader(r.Client)
	if r.APIReader != nil {
		reader = r.APIReader
	}
	logger := log.FromContext(ctx).WithName("quota-fit").WithValues("tenant", tenant.Name)

	quota := &corev1.ResourceQuota{}
	if err := reader.Get(ctx, types.NamespacedName{Name: usage.TenantQuotaName, Namespace: namespace}, quota); err != nil {
		if errors.IsNotFound(err) {
			r.setCondition(tenant, conditionQuotaFits, metav1.ConditionTrue, "NoQuota", "The tenant has no quota.")
			return
		}
		logger.Error(err, "reading the tenant's quota")
		return
	}
	deployments := &appsv1.DeploymentList{}
	if err := reader.List(ctx, deployments, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "listing the tenant's Deployments")
		return
	}
	statefulSets := &appsv1.StatefulSetList{}
	if err := reader.List(ctx, statefulSets, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "listing the tenant's StatefulSets")
		return
	}

	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "listing the tenant's pods")
		return
	}
	claims := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, claims, client.InNamespace(namespace)); err != nil {
		logger.Error(err, "listing the tenant's volume claims")
		return
	}

	refused := union(
		resourceplan.Refused(quota, deployments.Items, statefulSets.Items),
		resourceplan.Waiting(quota, pods.Items, claims.Items))
	if len(refused) == 0 {
		r.setCondition(tenant, conditionQuotaFits, metav1.ConditionTrue, "WithinQuota", "The tenant's quota admits every pod its components ask for.")
		return
	}
	r.setCondition(tenant, conditionQuotaFits, metav1.ConditionFalse, "QuotaExceeded", quotaRefusal(tenant, quota, refused))
}

// quotaRefusal says what the quota refuses, what it allows, and the two
// settings that decide it: the tenant's size and its plan.
func quotaRefusal(tenant *gentianov1alpha1.Tenant, quota *corev1.ResourceQuota, refused []string) string {
	size := "the cluster's default for tenants"
	if tenant.Spec.Size != "" {
		size = tenant.Spec.Size
	}
	plan := tenant.Annotations[gentianov1alpha1.ResourcePlanAnnotation]
	if plan == "" {
		plan = "none"
	}
	var allowed []string
	for _, name := range []corev1.ResourceName{corev1.ResourceRequestsCPU, corev1.ResourceRequestsMemory, corev1.ResourceRequestsStorage} {
		if hard, ok := quota.Status.Hard[name]; ok {
			used := quota.Status.Used[name]
			allowed = append(allowed, fmt.Sprintf("%s %s of %s", name, used.String(), hard.String()))
		}
	}
	return fmt.Sprintf("The tenant's quota refuses pods of %s, or the volumes they wait for. Size: %s. Plan: %s. In use: %s. A smaller size or a larger plan lets them start.",
		strings.Join(refused, ", "), size, plan, strings.Join(allowed, ", "))
}

// union is the names of both lists, each once, sorted.
func union(a, b []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(a)+len(b))
	for _, name := range append(append([]string{}, a...), b...) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
