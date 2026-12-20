/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"bytes"
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/gentian-org/gentian-os/internal/layout"
)

// kernelWildcardSourceSecretName is the Secret the kernel wildcard
// certificate is issued into, by cert-manager or by a Gardener shoot's
// certificate service, in the edge namespace where cert-manager runs.
const kernelWildcardSourceSecretName = "wildcard-kernel-tls"

// kernelWildcardReconcileKey is the one request this reconciler works on.
const kernelWildcardReconcileKey = "kernel-wildcard-copies"

// kernelWildcardKeys are what a copy carries of the source: the chain, the
// key and, where the issuer names one, its CA.
var kernelWildcardKeys = []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, "ca.crt"}

// kernelWildcardTargets are the namespaces that read the kernel wildcard as
// wildcard-tls: the edge, whose Gateway listeners name it; the GitOps
// namespace; and the mail namespace, where Postfix and Dovecot mount it. The
// installer's step C-03 writes the first copies, from the same list, before
// the operator runs.
func kernelWildcardTargets() []string {
	return []string{layout.Namespace(layout.Edge), layout.Namespace(layout.GitOps), layout.System("mail")}
}

// KernelWildcardReconciler keeps every wildcard-tls copy equal to the kernel
// wildcard certificate.
//
// The certificate is renewed in the cluster, and the readers of a copy see
// the renewal only when the copy changes with it: Envoy takes a changed
// Secret as it comes, and the mail servers are restarted by Reloader when
// theirs changes. A namespace this cluster does not have is skipped, and
// nothing is written while the source holds no certificate yet.
//
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
type KernelWildcardReconciler struct {
	client.Client
}

func (r *KernelWildcardReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	logger := log.FromContext(ctx)
	source := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: layout.Namespace(layout.Edge), Name: kernelWildcardSourceSecretName}, source); err != nil {
		if errors.IsNotFound(err) {
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	data := map[string][]byte{}
	for _, k := range kernelWildcardKeys {
		if v := source.Data[k]; len(v) > 0 {
			data[k] = v
		}
	}
	if len(data[corev1.TLSCertKey]) == 0 || len(data[corev1.TLSPrivateKeyKey]) == 0 {
		// Issued, not yet: cert-manager creates the Secret before it fills it.
		return reconcile.Result{}, nil
	}
	for _, ns := range kernelWildcardTargets() {
		namespace := &corev1.Namespace{}
		if err := r.Get(ctx, types.NamespacedName{Name: ns}, namespace); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return reconcile.Result{}, err
		}
		if namespace.DeletionTimestamp != nil {
			continue
		}
		changed, err := r.ensureCopy(ctx, ns, data)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("the kernel wildcard's copy in %s: %w", ns, err)
		}
		if changed {
			logger.Info("the kernel wildcard's copy follows the certificate", "namespace", ns, "secret", kernelWildcardTLSSecretName)
		}
	}
	return reconcile.Result{}, nil
}

// ensureCopy writes data into the namespace's wildcard-tls, creating it when
// it is missing, and says whether anything was written. Only the data is
// kept in step: the labels and annotations a copy already carries stay.
func (r *KernelWildcardReconciler) ensureCopy(ctx context.Context, ns string, data map[string][]byte) (bool, error) {
	have := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: kernelWildcardTLSSecretName}, have)
	if errors.IsNotFound(err) {
		return true, r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      kernelWildcardTLSSecretName,
				Namespace: ns,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Type: corev1.SecretTypeTLS,
			Data: data,
		})
	}
	if err != nil {
		return false, err
	}
	if sameSecretData(have.Data, data) {
		return false, nil
	}
	if have.Type != corev1.SecretTypeTLS {
		// A Secret's type cannot be changed; this one was not made as a copy.
		return false, fmt.Errorf("it is of type %q, not %q", have.Type, corev1.SecretTypeTLS)
	}
	patch := client.MergeFrom(have.DeepCopy())
	have.Data = data
	return true, r.Patch(ctx, have, patch)
}

func sameSecretData(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

func (r *KernelWildcardReconciler) SetupWithManager(mgr ctrl.Manager) error {
	one := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, _ client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: kernelWildcardReconcileKey, Namespace: layout.Namespace(layout.Edge)}}}
	})
	isTarget := func(ns string) bool {
		for _, t := range kernelWildcardTargets() {
			if t == ns {
				return true
			}
		}
		return false
	}
	// The source, and every copy: a copy changed or removed by hand is put
	// back as the certificate has it.
	secrets := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		switch obj.GetName() {
		case kernelWildcardSourceSecretName:
			return obj.GetNamespace() == layout.Namespace(layout.Edge)
		case kernelWildcardTLSSecretName:
			return isTarget(obj.GetNamespace())
		}
		return false
	})
	// A target namespace that comes later, such as mail added to a running
	// cluster, gets its copy when it does.
	namespaces := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return isTarget(obj.GetName())
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("kernel-wildcard-copies").
		Watches(&corev1.Secret{}, one, builder.WithPredicates(secrets)).
		Watches(&corev1.Namespace{}, one, builder.WithPredicates(namespaces)).
		Complete(r)
}
