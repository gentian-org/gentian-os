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
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/gentian-org/gentian-os/internal/layout"
)

const (
	installBegun   = "2026-12-10T18:09:11Z"
	providerBefore = "2026-12-10T18:05:00Z"
	providerAfter  = "2026-12-10T18:11:36Z"
)

func helmPod(t *testing.T, name, created string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
	t.Helper()
	at, err := time.Parse(time.RFC3339, created)
	if err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: layout.Namespace(layout.Provisioning),
			Labels:            map[string]string{providerPodLabel: providerHelm},
			CreationTimestamp: metav1.NewTime(at),
		},
		Status: corev1.PodStatus{Phase: phase},
	}
	if deleting {
		now := metav1.Now()
		pod.DeletionTimestamp, pod.Finalizers = &now, []string{"test/held"}
	}
	return pod
}

func helmReleaseWith(name string, marks map[string]string) *unstructured.Unstructured {
	rel := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "helm.crossplane.io/v1beta1", "kind": "Release",
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"forProvider": map[string]any{"namespace": "tenant-demo"}},
	}}
	rel.SetAnnotations(marks)
	return rel
}

func helmRecord(namespace, release, status, version string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "sh.helm.release.v1." + release + "." + version, Namespace: namespace,
		Labels: map[string]string{"owner": "helm", "name": release, "status": status},
	}}
}

func interruptedFixture(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) (*InterruptedInstalls, client.Client, *record.FakeRecorder) {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypeWithName(helmReleaseListGVK.GroupVersion().WithKind("Release"), &unstructured.Unstructured{})
	s.AddKnownTypeWithName(helmReleaseListGVK, &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	rec := record.NewFakeRecorder(10)
	return &InterruptedInstalls{Client: c, Reader: c, Recorder: rec}, c, rec
}

func stillPending(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	rel := &unstructured.Unstructured{}
	rel.SetGroupVersionKind(helmReleaseListGVK.GroupVersion().WithKind("Release"))
	if err := c.Get(context.Background(), types.NamespacedName{Name: name}, rel); err != nil {
		t.Fatal(err)
	}
	_, pending := rel.GetAnnotations()[createPendingMark]
	return pending
}

func helmRecords(t *testing.T, c client.Client) []string {
	t.Helper()
	list := &corev1.SecretList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range list.Items {
		out = append(out, s.Namespace+"/"+s.Name)
	}
	slices.Sort(out)
	return out
}

// The record deleted is the one of this release, in its namespace, that never
// finished: a deployed one, another release's and another namespace's stay.
func TestAnInstallAProviderRestartCutOffIsRunAgain(t *testing.T) {
	marks := map[string]string{createPendingMark: installBegun, externalNameMark: "shop", "keep": "me"}
	i, c, rec := interruptedFixture(t, interceptor.Funcs{},
		helmPod(t, "new", providerAfter, corev1.PodRunning, false),
		helmPod(t, "done", "2026-12-10T10:00:00Z", corev1.PodSucceeded, false),
		helmReleaseWith("demo-shop-x1", marks),
		helmRecord("tenant-demo", "shop", "pending-install", "v1"),
		helmRecord("tenant-demo", "shop", "deployed", "v0"),
		helmRecord("tenant-demo", "wiki", "pending-install", "v1"),
		helmRecord("tenant-other", "shop", "pending-install", "v1"),
	)
	cleared, err := i.Pass(context.Background())
	if err != nil || !slices.Equal(cleared, []string{"demo-shop-x1"}) {
		t.Fatalf("cleared %v, %v", cleared, err)
	}
	if stillPending(t, c, "demo-shop-x1") {
		t.Error("the unfinished create's mark is still there")
	}
	want := []string{
		"tenant-demo/sh.helm.release.v1.shop.v0",
		"tenant-demo/sh.helm.release.v1.wiki.v1",
		"tenant-other/sh.helm.release.v1.shop.v1",
	}
	if got := helmRecords(t, c); !slices.Equal(got, want) {
		t.Errorf("Helm records left: %v, want %v", got, want)
	}
	select {
	case e := <-rec.Events:
		if !strings.Contains(e, reasonInstallRetried) || !strings.Contains(e, "shop in tenant-demo") {
			t.Errorf("event %q", e)
		}
	default:
		t.Error("the repair was not reported as an event")
	}
	if cleared, err := i.Pass(context.Background()); err != nil || len(cleared) != 0 {
		t.Errorf("a second pass cleared %v, %v", cleared, err)
	}
}

func TestAnInstallThatMayStillFinishOrHasFinishedIsLeftAlone(t *testing.T) {
	pending := map[string]string{createPendingMark: installBegun}
	with := func(mark, at string) map[string]string {
		return map[string]string{createPendingMark: installBegun, mark: at}
	}
	running := func(t *testing.T) []client.Object {
		return []client.Object{helmPod(t, "new", providerAfter, corev1.PodRunning, false)}
	}
	deleting := helmReleaseWith("r", pending)
	now := metav1.Now()
	deleting.SetDeletionTimestamp(&now)
	deleting.SetFinalizers([]string{"finalizer.managedresource.crossplane.io"})
	for name, tc := range map[string]struct {
		pods func(*testing.T) []client.Object
		rel  *unstructured.Unstructured
	}{
		"begun by the running pod": {func(t *testing.T) []client.Object {
			return []client.Object{helmPod(t, "new", providerBefore, corev1.PodRunning, false)}
		}, helmReleaseWith("r", pending)},
		"begun by the older of two running pods": {func(t *testing.T) []client.Object {
			return []client.Object{helmPod(t, "new", providerAfter, corev1.PodRunning, false), helmPod(t, "old", providerBefore, corev1.PodRunning, false)}
		}, helmReleaseWith("r", pending)},
		"an old pod is shutting down": {func(t *testing.T) []client.Object {
			return []client.Object{helmPod(t, "new", providerAfter, corev1.PodRunning, false), helmPod(t, "old", providerBefore, corev1.PodRunning, true)}
		}, helmReleaseWith("r", pending)},
		"no pod runs": {func(t *testing.T) []client.Object {
			return []client.Object{helmPod(t, "new", providerAfter, corev1.PodPending, false)}
		}, helmReleaseWith("r", pending)},
		"it succeeded afterwards":     {running, helmReleaseWith("r", with(createSucceededMark, "2026-12-10T18:09:40Z"))},
		"it failed afterwards":        {running, helmReleaseWith("r", with(createFailedMark, "2026-12-10T18:09:40Z"))},
		"it succeeded in that second": {running, helmReleaseWith("r", with(createSucceededMark, installBegun))},
		"no create is pending":        {running, helmReleaseWith("r", nil)},
		"the mark is no time":         {running, helmReleaseWith("r", map[string]string{createPendingMark: "soon"})},
		"it is being deleted":         {running, deleting},
	} {
		t.Run(name, func(t *testing.T) {
			objs := append(tc.pods(t), tc.rel.DeepCopy(), helmRecord("tenant-demo", "r", "pending-install", "v1"))
			i, c, rec := interruptedFixture(t, interceptor.Funcs{}, objs...)
			cleared, err := i.Pass(context.Background())
			if err != nil || len(cleared) != 0 {
				t.Fatalf("cleared %v, %v", cleared, err)
			}
			if len(helmRecords(t, c)) != 1 {
				t.Error("its Helm record was deleted")
			}
			if len(rec.Events) != 0 {
				t.Error("an event was written")
			}
		})
	}
}

// A record that cannot be deleted keeps its Release's mark, so the next pass
// finds it again, and keeps no other Release from being cleared.
func TestAFailedClearingIsTriedAgainAndStopsNoOther(t *testing.T) {
	refuse := true
	funcs := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if refuse && strings.Contains(obj.GetName(), ".a.") {
			return errors.New("refused")
		}
		return c.Delete(ctx, obj, opts...)
	}}
	marks := map[string]string{createPendingMark: installBegun}
	i, c, _ := interruptedFixture(t, funcs,
		helmPod(t, "new", providerAfter, corev1.PodRunning, false),
		helmReleaseWith("a", marks), helmReleaseWith("b", marks),
		helmRecord("tenant-demo", "a", "pending-install", "v1"),
		helmRecord("tenant-demo", "b", "pending-install", "v1"),
	)
	cleared, err := i.Pass(context.Background())
	if err == nil || !slices.Equal(cleared, []string{"b"}) {
		t.Fatalf("cleared %v, %v", cleared, err)
	}
	if !stillPending(t, c, "a") {
		t.Fatal("a's mark is gone although its Helm record is not")
	}
	refuse = false
	if cleared, err := i.Pass(context.Background()); err != nil || !slices.Equal(cleared, []string{"a"}) {
		t.Fatalf("the next pass cleared %v, %v", cleared, err)
	}
}
