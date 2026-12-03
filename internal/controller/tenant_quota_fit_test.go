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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/usage"
)

// A tenant whose quota refuses a pod says so in a condition that names the
// workload, the tenant's size and its plan; one whose quota admits everything
// says that, and so does one with no quota at all.
func TestATenantSaysWhatItsQuotaRefuses(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = gentianov1alpha1.AddToScheme(scheme)
	const ns = "tenant-acme"
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: usage.TenantQuotaName, Namespace: ns},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("4Gi")},
			Used: corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("3Gi")},
		},
	}
	refused := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "nextcloud", Namespace: ns},
		Status: appsv1.DeploymentStatus{Conditions: []appsv1.DeploymentCondition{{
			Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate",
			Message: `pods "nextcloud-1" is forbidden: exceeded quota: tenant-quota, requested: requests.memory=2Gi, used: requests.memory=3Gi, limited: requests.memory=4Gi`,
		}}},
	}
	running := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "desktop", Namespace: ns}}
	// A namespace at its storage limit, and a pod whose own volume it refuses:
	// the pod exists and waits, so its Deployment reports nothing.
	full := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: usage.TenantQuotaName, Namespace: ns},
		Status: corev1.ResourceQuotaStatus{
			Hard: corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("100Gi")},
			Used: corev1.ResourceList{corev1.ResourceRequestsStorage: resource.MustParse("97Gi")},
		},
	}
	controller := true
	waiting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "openproject-web-86c4cd456f-72vgr", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "openproject-web-86c4cd456f", Controller: &controller}}},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "tmp", VolumeSource: corev1.VolumeSource{
			Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{
				Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("5Gi")},
				}},
			}},
		}}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	tenant := func() *gentianov1alpha1.Tenant {
		return &gentianov1alpha1.Tenant{
			ObjectMeta: metav1.ObjectMeta{Name: "acme", Annotations: map[string]string{gentianov1alpha1.ResourcePlanAnnotation: "base"}},
			Spec:       gentianov1alpha1.TenantSpec{Size: "large"},
		}
	}
	for _, c := range []struct {
		name    string
		objects []client.Object
		status  metav1.ConditionStatus
		reason  string
		says    []string
	}{
		{"a pod the quota refuses", []client.Object{quota, refused, running}, metav1.ConditionFalse, "QuotaExceeded",
			[]string{"deployment/nextcloud", "Size: large", "Plan: base", "requests.memory 3Gi of 4Gi"}},
		{"a pod waiting for a volume the quota refuses", []client.Object{full, waiting, running}, metav1.ConditionFalse, "QuotaExceeded",
			[]string{"deployment/openproject-web", "requests.storage 97Gi of 100Gi"}},
		{"everything admitted", []client.Object{quota, running}, metav1.ConditionTrue, "WithinQuota", nil},
		{"no quota", []client.Object{running}, metav1.ConditionTrue, "NoQuota", nil},
	} {
		r := &TenantReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(c.objects...).WithStatusSubresource().Build()}
		got := tenant()
		r.reportQuotaFit(context.Background(), got, ns)
		cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionQuotaFits)
		if cond == nil {
			t.Errorf("%s: no %s condition", c.name, conditionQuotaFits)
			continue
		}
		if cond.Status != c.status || cond.Reason != c.reason {
			t.Errorf("%s: %s/%s, want %s/%s", c.name, cond.Status, cond.Reason, c.status, c.reason)
		}
		for _, want := range c.says {
			if !strings.Contains(cond.Message, want) {
				t.Errorf("%s: the message does not say %q: %s", c.name, want, cond.Message)
			}
		}
	}
}
