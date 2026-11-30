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
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/meta"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A capture pod pinned to the node that holds its volume, which the
// scheduler reports Unschedulable: what #1463 saw on the Aluvian cluster.
func pinnedUnschedulablePod(job string, age time.Duration, node string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: job + "-abc", Namespace: "tenant-demo",
		Labels:            map[string]string{"job-name": job},
		CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
	}}
	if node != "" {
		pod.Spec.NodeSelector = map[string]string{corev1.LabelHostname: node}
	}
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: corev1.ConditionFalse,
		Reason:  corev1.PodReasonUnschedulable,
		Message: "0/3 nodes are available: 1 Insufficient cpu, 2 node(s) didn't match Pod's node affinity/selector.",
	}}
	return pod
}

func TestAPinnedCapturePodOnAFullNodeIsGivenUpOnAfterTwoMinutes(t *testing.T) {
	s := quiesceScheme(t)
	const name = "tx-e-nextcloud-vol0"
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-demo"}}

	for _, tc := range []struct {
		why  string
		age  time.Duration
		node string
		want bool
	}{
		{"pinned, waited past the deadline", 3 * time.Minute, "node-a", true},
		{"pinned, still young", 30 * time.Second, "node-a", false},
		{"not pinned: the scheduler may still find another node", 3 * time.Minute, "", false},
	} {
		c := fake.NewClientBuilder().WithScheme(s).
			WithObjects(job, pinnedUnschedulablePod(name, tc.age, tc.node)).Build()
		r := &TenantExportReconciler{Client: c, Scheme: s}
		got := r.pinnedNodeFull(context.Background(), job)
		if (got != "") != tc.want {
			t.Errorf("%s: pinnedNodeFull = %q, want given up on: %v", tc.why, got, tc.want)
		}
		if tc.want && (!strings.Contains(got, "node-a") || !strings.Contains(got, "Insufficient cpu")) {
			t.Errorf("%s: message does not name the node and the scheduler's reason: %q", tc.why, got)
		}
	}
}

// One attempt, not three: the app is failed at once, which is what resumes
// it, instead of waiting on the same full node again with the app paused.
func TestAPinnedCapturePodOnAFullNodeFailsTheAppWithoutRetrying(t *testing.T) {
	s := quiesceScheme(t)
	const name = "tx-demo-export-x-nextcloud-vol0"
	export := &gentianov1alpha1.TenantExport{
		ObjectMeta: metav1.ObjectMeta{Name: "export-x", Namespace: "tenant-demo"},
	}
	labels := map[string]string{meta.AppLabel: "nextcloud", tenantLabel: "demo", backup.ExportLabel: "export-x"}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-demo", Labels: labels}}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(export, job, pinnedUnschedulablePod(name, 3*time.Minute, "node-a")).
		WithStatusSubresource(export).Build()
	r := &TenantExportReconciler{Client: c, Scheme: s}

	unit := captureUnit{JobName: name, Job: job.DeepCopy()}
	done, err := r.ensureCaptureJob(context.Background(), export, unit)
	if err != nil {
		t.Fatalf("ensureCaptureJob: %v", err)
	}
	if done {
		t.Fatal("a capture that never ran was reported done")
	}
	entry := appStatus(&export.Status.Apps, "nextcloud")
	if entry.Attempts <= exportMaxAttempts {
		t.Errorf("attempts = %d, want more than %d so the app fails now", entry.Attempts, exportMaxAttempts)
	}
	if !strings.Contains(entry.LastFailure, "node-a") {
		t.Errorf("last failure does not say why: %q", entry.LastFailure)
	}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: "tenant-demo"}, &batchv1.Job{}); !apierrors.IsNotFound(err) {
		t.Errorf("the stuck Job was left behind: %v", err)
	}
}
