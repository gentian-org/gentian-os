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
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
)

// A write-protected (WORM) bucket refuses to delete a bundle before its lock
// ends. The cleanup Job then deletes nothing and says until when; the export
// stays, being deleted, and the cleanup runs again after that date, the way
// backup software treats a locked store. A legal hold, which has no end, is
// looked at again in a day. Until then the finished Job stays, and no other
// runs: taking it away would wake the export to run a new one, without end.
// Once nothing holds, the bundle goes and the export is released.
func TestALockedBundleIsDeletedWhenItsLockEnds(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := gentianov1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	export := &gentianov1alpha1.TenantExport{
		ObjectMeta: metav1.ObjectMeta{Name: "export-x", Namespace: "tenant-demo", Finalizers: []string{exportFinalizer}},
		Status: gentianov1alpha1.TenantExportStatus{
			Phase:  gentianov1alpha1.TenantExportPhaseReady,
			Bundle: &gentianov1alpha1.BundleRef{Bucket: "demo-gentian-backup", Prefix: "export-x"},
		},
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "tenant-demo"}}
	liveTenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	c := fake.NewClientBuilder().WithScheme(s).
		WithObjects(export, ns, liveTenant).
		WithStatusSubresource(export).Build()
	r := &TenantExportReconciler{Client: c, Scheme: s, Reconciler: &TenantReconciler{Client: c, Scheme: s}}
	ctx := context.Background()
	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "export-x", Namespace: "tenant-demo"}}
	jobName := bundleDeleteJobName("demo", "export-x")
	jobKey := types.NamespacedName{Name: jobName, Namespace: s3Namespace}

	if err := c.Delete(ctx, export); err != nil {
		t.Fatal(err)
	}

	// finish runs the cleanup Job to completion, its container saying msg.
	finish := func(msg string) {
		t.Helper()
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		job := &batchv1.Job{}
		if err := c.Get(ctx, jobKey, job); err != nil {
			t.Fatalf("cleanup Job not created: %v", err)
		}
		job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
		if err := c.Status().Update(ctx, job); err != nil {
			t.Fatal(err)
		}
		_ = c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(s3Namespace))
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: jobName + "-abcde", Namespace: s3Namespace, Labels: map[string]string{"job-name": jobName}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "bundle-delete",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: msg}},
			}}},
		}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	// held checks the export waits about want with the finished Job kept,
	// and that a pass before then runs no new Job.
	held := func(want time.Duration) {
		t.Helper()
		job := &batchv1.Job{}
		if err := c.Get(ctx, jobKey, job); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			res, err := r.Reconcile(ctx, req)
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if err := c.Get(ctx, req.NamespacedName, &gentianov1alpha1.TenantExport{}); err != nil {
				t.Fatalf("the export was released while its bundle is locked: %v", err)
			}
			if res.RequeueAfter < want-time.Minute || res.RequeueAfter > want+2*time.Minute {
				t.Errorf("comes back in %v, want about %v", res.RequeueAfter, want)
			}
			kept := &batchv1.Job{}
			if err := c.Get(ctx, jobKey, kept); err != nil {
				t.Fatalf("the finished cleanup Job was taken away while the bundle is held, so the next pass runs a new one: %v", err)
			}
			if kept.UID != job.UID {
				t.Fatal("a new cleanup Job ran while the bundle is held")
			}
		}
	}
	// ended checks a hold that has ended takes the finished Job away, so
	// the next pass runs the cleanup again.
	ended := func() {
		t.Helper()
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if err := c.Get(ctx, req.NamespacedName, &gentianov1alpha1.TenantExport{}); err != nil {
			t.Fatalf("the export was released though nothing was deleted: %v", err)
		}
		if err := c.Get(ctx, jobKey, &batchv1.Job{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the finished cleanup Job was kept after the hold ended, so the cleanup never runs again: %v", err)
		}
	}

	finish(backup.BundleLockedUntil + " " + time.Now().Add(48*time.Hour).UTC().Format(time.RFC3339))
	held(48 * time.Hour)

	// The lock ends: the Job said a date that has passed.
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Name: jobName + "-abcde", Namespace: s3Namespace}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.ContainerStatuses[0].State.Terminated.Message = backup.BundleLockedUntil + " " + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	ended()

	finish(backup.BundleLegalHold)
	held(24 * time.Hour)

	// A day after the Job, the legal hold is looked at again.
	job := &batchv1.Job{}
	if err := c.Get(ctx, jobKey, job); err != nil {
		t.Fatal(err)
	}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now().Add(-25 * time.Hour)}
	if err := c.Status().Update(ctx, job); err != nil {
		t.Fatal(err)
	}
	ended()

	// A lock that ended between the Job and this pass: nothing was deleted,
	// so the cleanup runs again, not never.
	finish(backup.BundleLockedUntil + " " + time.Now().Add(-time.Hour).UTC().Format(time.RFC3339))
	ended()

	finish("")
	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, req.NamespacedName, &gentianov1alpha1.TenantExport{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the export was kept after its bundle was deleted: %v", err)
	}
}
