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
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gentian-org/gentian-os/internal/layout"
)

// InterruptedInstalls has provider-helm install again what its own restart
// cut off.
//
// Crossplane marks a create with external-create-pending before it calls the
// provider, and records the outcome afterwards. When provider-helm is
// replaced in between -- Argo CD rolls it with the package, the runtime
// config and the cluster's size -- no outcome is recorded: Crossplane refuses
// the Release from then on, and Helm's own record stays at pending-install,
// which no later install gets past.
//
// Only a create the running provider can no longer finish is cleared: its mark
// is newer than any recorded outcome and older than every running
// provider-helm pod, so the pod that started it is gone. A pod being deleted
// may still finish what it was doing, so nothing is judged while one exists.
// Clearing deletes the pending-install record and then the mark;
// provider-helm installs again, and Helm adopts the objects the cut-off
// install already made.
//
// The installer does the same on a first install, before there is an operator
// (clear_interrupted_helm_installs, scripts/lib/common.sh).
type InterruptedInstalls struct {
	Client client.Client
	// Reader reads the provider's pods and the Releases past the cache: what
	// is judged is what the cluster holds now.
	Reader   client.Reader
	Recorder record.EventRecorder
	// Interval is the time between two passes; zero is interruptedInstallsTick.
	Interval time.Duration
}

const (
	interruptedInstallsTick = 5 * time.Minute

	providerPodLabel     = "pkg.crossplane.io/provider"
	providerHelm         = "provider-helm"
	createPendingMark    = "crossplane.io/external-create-pending"
	createSucceededMark  = "crossplane.io/external-create-succeeded"
	createFailedMark     = "crossplane.io/external-create-failed"
	externalNameMark     = "crossplane.io/external-name"
	reasonInstallRetried = "InterruptedInstallCleared"
)

var helmReleaseListGVK = schema.GroupVersionKind{Group: "helm.crossplane.io", Version: "v1beta1", Kind: "ReleaseList"}

// A Helm record is a Secret in the namespace the chart installs into, a
// tenant's included.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list
// +kubebuilder:rbac:groups="",resources=secrets,verbs=list;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=helm.crossplane.io,resources=releases,verbs=get;list;patch

// NeedLeaderElection implements manager.LeaderElectionRunnable: one operator
// repairs.
func (i *InterruptedInstalls) NeedLeaderElection() bool { return true }

// Start runs a pass now and then every interval, until the manager stops.
func (i *InterruptedInstalls) Start(ctx context.Context) error {
	every := i.Interval
	if every <= 0 {
		every = interruptedInstallsTick
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, err := i.Pass(ctx); err != nil {
			log.FromContext(ctx).Error(err, "interrupted Helm installs")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Pass clears what is due and answers the names of the Releases it cleared.
// One that fails does not keep the others from being cleared.
func (i *InterruptedInstalls) Pass(ctx context.Context) ([]string, error) {
	started, ok, err := i.providerStarted(ctx)
	if err != nil || !ok {
		return nil, err
	}
	releases := &unstructured.UnstructuredList{}
	releases.SetGroupVersionKind(helmReleaseListGVK)
	if err := i.Reader.List(ctx, releases); err != nil {
		if apimeta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list the Releases: %w", err)
	}
	var cleared []string
	var failed []error
	for n := range releases.Items {
		rel := &releases.Items[n]
		if !interrupted(rel, started) {
			continue
		}
		if err := i.clear(ctx, rel); err != nil {
			failed = append(failed, fmt.Errorf("release %s: %w", rel.GetName(), err))
			continue
		}
		cleared = append(cleared, rel.GetName())
	}
	return cleared, errors.Join(failed...)
}

// providerStarted is when the oldest running provider-helm pod was created.
// False while none runs, or while one is shutting down.
func (i *InterruptedInstalls) providerStarted(ctx context.Context) (time.Time, bool, error) {
	pods := &corev1.PodList{}
	if err := i.Reader.List(ctx, pods, client.InNamespace(layout.Namespace(layout.Provisioning)),
		client.MatchingLabels{providerPodLabel: providerHelm}); err != nil {
		return time.Time{}, false, fmt.Errorf("list the provider-helm pods: %w", err)
	}
	var started time.Time
	for n := range pods.Items {
		pod := &pods.Items[n]
		if pod.DeletionTimestamp != nil {
			return time.Time{}, false, nil
		}
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if started.IsZero() || pod.CreationTimestamp.Time.Before(started) {
			started = pod.CreationTimestamp.Time
		}
	}
	return started, !started.IsZero(), nil
}

// interrupted says the Release's create was begun before started and has no
// outcome. One being deleted is not installed again: its Helm record is what
// its uninstall goes by.
func interrupted(rel *unstructured.Unstructured, started time.Time) bool {
	if rel.GetDeletionTimestamp() != nil {
		return false
	}
	pending, ok := markTime(rel, createPendingMark)
	if !ok || !pending.Before(started) {
		return false
	}
	for _, outcome := range []string{createSucceededMark, createFailedMark} {
		if at, ok := markTime(rel, outcome); ok && !pending.After(at) {
			return false
		}
	}
	return true
}

// markTime is the time an annotation of crossplane-runtime's states; false
// where it is absent or no time.
func markTime(obj *unstructured.Unstructured, mark string) (time.Time, bool) {
	at, err := time.Parse(time.RFC3339, obj.GetAnnotations()[mark])
	return at, err == nil
}

// clear deletes the Release's pending-install record, then takes the mark
// off. In that order: a pass that fails in between finds the mark again.
func (i *InterruptedInstalls) clear(ctx context.Context, rel *unstructured.Unstructured) error {
	name := rel.GetAnnotations()[externalNameMark]
	if name == "" {
		name = rel.GetName()
	}
	namespace, _, _ := unstructured.NestedString(rel.Object, "spec", "forProvider", "namespace")
	if namespace != "" {
		// Their metadata alone: a record holds the chart's values.
		records := &metav1.PartialObjectMetadataList{}
		records.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
		if err := i.Reader.List(ctx, records, client.InNamespace(namespace),
			client.MatchingLabels{"owner": "helm", "name": name, "status": "pending-install"}); err != nil {
			return fmt.Errorf("list its pending Helm records: %w", err)
		}
		for n := range records.Items {
			r := &records.Items[n]
			err := i.Client.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.Name, Namespace: r.Namespace}},
				client.Preconditions{UID: &r.UID, ResourceVersion: &r.ResourceVersion})
			if client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("delete its pending Helm record %s/%s: %w", r.Namespace, r.Name, err)
			}
		}
	}
	before := rel.DeepCopy()
	marks := rel.GetAnnotations()
	delete(marks, createPendingMark)
	rel.SetAnnotations(marks)
	if err := i.Client.Patch(ctx, rel, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("take the unfinished create's mark off: %w", err)
	}
	log.FromContext(ctx).Info("provider-helm was replaced while installing a Release; it is installed again",
		"release", rel.GetName(), "helmRelease", name, "namespace", namespace)
	if i.Recorder != nil {
		i.Recorder.Eventf(rel, corev1.EventTypeNormal, reasonInstallRetried,
			"provider-helm was replaced while installing %s in %s; the unfinished install was cleared and is run again", name, namespace)
	}
	return nil
}
