/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package resourceplan

import (
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// Refused names the workloads of a tenant's namespace whose pods its quota
// refuses, sorted.
//
// A tenant's size decides what its components request, and its plan what the
// namespace may request in all. The two are set apart, and nothing knows what
// a size requests before its charts are rendered, so a size too large for the
// plan shows only here: Kubernetes refuses the pod that does not fit, the
// workload stays short of its replicas, and nothing else says why.
//
// A Deployment says so itself: its ReplicaFailure condition carries the
// quota's refusal. A StatefulSet has no such condition, so one that is short
// of its replicas is named when a pod of its template asks for more than the
// quota has left.
func Refused(quota *corev1.ResourceQuota, deployments []appsv1.Deployment, statefulSets []appsv1.StatefulSet) []string {
	if quota == nil {
		return nil
	}
	var out []string
	for i := range deployments {
		d := &deployments[i]
		for _, c := range d.Status.Conditions {
			if c.Type == appsv1.DeploymentReplicaFailure && c.Status == corev1.ConditionTrue &&
				strings.Contains(c.Message, "exceeded quota") {
				out = append(out, "deployment/"+d.Name)
				break
			}
		}
	}
	left := headroom(quota)
	for i := range statefulSets {
		s := &statefulSets[i]
		want := int32(1)
		if s.Spec.Replicas != nil {
			want = *s.Spec.Replicas
		}
		if s.Status.Replicas >= want {
			continue
		}
		if exceeds(podRequests(&s.Spec.Template.Spec), left) {
			out = append(out, "statefulset/"+s.Name)
		}
	}
	sort.Strings(out)
	return out
}

// headroom is what the quota has left of the requests it limits.
func headroom(quota *corev1.ResourceQuota) corev1.ResourceList {
	left := corev1.ResourceList{}
	for _, name := range []corev1.ResourceName{corev1.ResourceRequestsCPU, corev1.ResourceRequestsMemory} {
		hard, limited := quota.Status.Hard[name]
		if !limited {
			continue
		}
		rest := hard.DeepCopy()
		rest.Sub(quota.Status.Used[name])
		left[name] = rest
	}
	return left
}

// podRequests is what one pod of the template requests, under the quota's
// names for it.
func podRequests(spec *corev1.PodSpec) corev1.ResourceList {
	cpu, memory := resource.Quantity{}, resource.Quantity{}
	for i := range spec.Containers {
		requests := spec.Containers[i].Resources.Requests
		cpu.Add(requests[corev1.ResourceCPU])
		memory.Add(requests[corev1.ResourceMemory])
	}
	return corev1.ResourceList{corev1.ResourceRequestsCPU: cpu, corev1.ResourceRequestsMemory: memory}
}

// exceeds reports whether the requests are more than what is left of any
// resource the quota limits.
func exceeds(requests, left corev1.ResourceList) bool {
	for name, rest := range left {
		if want := requests[name]; want.Cmp(rest) > 0 {
			return true
		}
	}
	return false
}
