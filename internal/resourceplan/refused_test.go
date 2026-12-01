/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package resourceplan

import (
	"reflect"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func quotaOf(hardCPU, usedCPU, hardMemory, usedMemory string) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{Status: corev1.ResourceQuotaStatus{
		Hard: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse(hardCPU), corev1.ResourceRequestsMemory: resource.MustParse(hardMemory)},
		Used: corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse(usedCPU), corev1.ResourceRequestsMemory: resource.MustParse(usedMemory)},
	}}
}

func deployment(name, failure string) appsv1.Deployment {
	d := appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if failure != "" {
		d.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: failure}}
	}
	return d
}

func statefulSet(name string, want, have int32, cpu, memory string) appsv1.StatefulSet {
	return appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: appsv1.StatefulSetSpec{Replicas: &want, Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(memory)}},
		}}}}},
		Status: appsv1.StatefulSetStatus{Replicas: have},
	}
}

// A Deployment is named when the quota refused its pod, and not for any
// other failure to create one; a StatefulSet when it is short of its replicas
// and a pod of it asks for more than the quota has left.
func TestRefusedNamesWhatTheQuotaRefuses(t *testing.T) {
	quota := quotaOf("2", "1500m", "4Gi", "3Gi")
	got := Refused(quota,
		[]appsv1.Deployment{
			deployment("web", `pods "web-1" is forbidden: exceeded quota: tenant-quota, requested: requests.memory=2Gi, used: requests.memory=3Gi, limited: requests.memory=4Gi`),
			deployment("api", `pods "api-1" is forbidden: violates PodSecurity "restricted:latest"`),
			deployment("fine", ""),
		},
		[]appsv1.StatefulSet{
			statefulSet("db", 1, 0, "100m", "2Gi"),      // memory: 2Gi asked, 1Gi left
			statefulSet("cache", 1, 0, "100m", "256Mi"), // fits; short for another reason
			statefulSet("search", 1, 1, "1", "8Gi"),     // running: not short
			statefulSet("queue", 2, 1, "600m", "64Mi"),  // cpu: 600m asked, 500m left
		})
	want := []string{"deployment/web", "statefulset/db", "statefulset/queue"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("refused %v, want %v", got, want)
	}
}

// No quota, or one that limits no requests, refuses nothing.
func TestRefusedWithoutAQuotaOnRequests(t *testing.T) {
	short := []appsv1.StatefulSet{statefulSet("db", 1, 0, "4", "64Gi")}
	if got := Refused(nil, nil, short); got != nil {
		t.Errorf("no quota: refused %v", got)
	}
	if got := Refused(&corev1.ResourceQuota{}, nil, short); len(got) != 0 {
		t.Errorf("a quota that limits no requests: refused %v", got)
	}
}
