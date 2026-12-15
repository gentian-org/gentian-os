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

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
)

// APIServerTwinReconciler writes, beside every NetworkPolicy the platform
// manages that admits the API server's endpoints by address, a
// CiliumNetworkPolicy that admits them by Cilium's kube-apiserver identity
// (netpolicy.APIServerTwin), and removes it when the policy no longer does.
//
// It covers every writer at once -- the kernel's policies the installer
// applies, the tenants' baseline, the agent bridges, the model gateway's
// PostgreSQL -- because it reads the policies, not their writers. The twin
// is owned by its policy, so it goes with it. A cluster without Cilium has
// no such type, and the reconciler writes nothing there.
type APIServerTwinReconciler struct {
	client.Client
}

// +kubebuilder:rbac:groups=cilium.io,resources=ciliumnetworkpolicies,verbs=get;create;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch

func (r *APIServerTwinReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	policy := &networkingv1.NetworkPolicy{}
	if err := r.Get(ctx, req.NamespacedName, policy); err != nil {
		// Gone: its twin is garbage collected with it.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if policy.DeletionTimestamp != nil || policy.Labels[managedByLabel] != managedByValue {
		return ctrl.Result{}, nil
	}
	twin := netpolicy.APIServerTwin(policy, loadClusterServices(ctx, r.Client))
	if twin == nil {
		stale := &unstructured.Unstructured{}
		stale.SetGroupVersionKind(netpolicy.CiliumNetworkPolicyGVK)
		stale.SetName(policy.Name + netpolicy.APIServerTwinSuffix)
		stale.SetNamespace(policy.Namespace)
		err := r.Delete(ctx, stale)
		if apierrors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := ensureSpec(ctx, r.Client, twin); err != nil {
		if apimeta.IsNoMatchError(err) {
			log.FromContext(ctx).V(1).Info("no CiliumNetworkPolicy type on this cluster; no twin written", "policy", req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *APIServerTwinReconciler) SetupWithManager(mgr ctrl.Manager) error {
	managed := predicate.NewPredicateFuncs(func(o client.Object) bool {
		return o.GetLabels()[managedByLabel] == managedByValue
	})
	// A change of the API server's addresses rereads every managed policy.
	everyPolicy := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		list := &networkingv1.NetworkPolicyList{}
		if err := mgr.GetClient().List(ctx, list, client.MatchingLabels{managedByLabel: managedByValue}); err != nil {
			log.FromContext(ctx).Error(err, "list the managed NetworkPolicies for their API server twins")
			return nil
		}
		out := make([]reconcile.Request, 0, len(list.Items))
		for i := range list.Items {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].Namespace, Name: list.Items[i].Name,
			}})
		}
		return out
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("apiserver-twin").
		For(&networkingv1.NetworkPolicy{}, builder.WithPredicates(managed)).
		Watches(&discoveryv1.EndpointSlice{}, everyPolicy, builder.WithPredicates(clusterServiceChanged())).
		Watches(&corev1.Service{}, everyPolicy, builder.WithPredicates(clusterServiceChanged())).
		Complete(r)
}
