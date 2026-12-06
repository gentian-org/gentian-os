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
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// The nodes a load balancer is told of, again.
//
// When a node joins, the cloud controller adds it to the pool of every
// LoadBalancer Service. A node that has no address yet cannot be added: the
// update fails ("no address found for host") and is not tried again, because
// the node set the service controller compares does not change when the
// address arrives. The node stays out of the pool until the Service itself
// changes, and with externalTrafficPolicy: Local a proxy that runs only there
// is unreachable from outside while everything inside works.
//
// So every LoadBalancer Service carries a digest of the nodes and their
// addresses (LoadBalancerNodesAnnotation). A node that joins, leaves or gets
// an address changes it, and the cloud provider's service controller counts
// an annotation change as an update of the Service: it ensures the load
// balancer again, with the nodes as they are now. Envoy Gateway applies its
// Service server-side, so it keeps an annotation it does not own.

// LoadBalancerNodesAnnotation is the digest of the nodes on a LoadBalancer
// Service.
const LoadBalancerNodesAnnotation = "gentianos.io/load-balancer-nodes"

// LoadBalancerNodes stamps LoadBalancer Services with the node digest.
type LoadBalancerNodes struct {
	Client client.Client
}

// NodesDigest is the digest of the nodes' names and addresses, in an order
// that does not depend on the listing.
func NodesDigest(nodes []corev1.Node) string {
	lines := make([]string, 0, len(nodes))
	for _, n := range nodes {
		addrs := make([]string, 0, len(n.Status.Addresses))
		for _, a := range n.Status.Addresses {
			addrs = append(addrs, string(a.Type)+"="+a.Address)
		}
		sort.Strings(addrs)
		lines = append(lines, n.Name+" "+strings.Join(addrs, ","))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:8])
}

func isLoadBalancer(obj client.Object) bool {
	svc, ok := obj.(*corev1.Service)
	return ok && svc.Spec.Type == corev1.ServiceTypeLoadBalancer
}

// Reconcile stamps one LoadBalancer Service with the current digest.
func (r *LoadBalancerNodes) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var svc corev1.Service
	if err := r.Client.Get(ctx, req.NamespacedName, &svc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if svc.Spec.Type != corev1.ServiceTypeLoadBalancer || !svc.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var nodes corev1.NodeList
	if err := r.Client.List(ctx, &nodes); err != nil {
		return ctrl.Result{}, err
	}
	digest := NodesDigest(nodes.Items)
	if svc.Annotations[LoadBalancerNodesAnnotation] == digest {
		return ctrl.Result{}, nil
	}
	patch := client.MergeFrom(svc.DeepCopy())
	if svc.Annotations == nil {
		svc.Annotations = map[string]string{}
	}
	svc.Annotations[LoadBalancerNodesAnnotation] = digest
	if err := r.Client.Patch(ctx, &svc, patch); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	ctrl.LoggerFrom(ctx).Info("the load balancer is told of the nodes again", "service", req.NamespacedName, "nodes", len(nodes.Items))
	return ctrl.Result{}, nil
}

// SetupWithManager watches LoadBalancer Services, and every node change
// requeues all of them.
func (r *LoadBalancerNodes) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Service{}, builder.WithPredicates(predicate.NewPredicateFuncs(isLoadBalancer))).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.allLoadBalancers),
			builder.WithPredicates(nodeSetChanged())).
		Named("loadbalancernodes").
		Complete(r)
}

// nodeSetChanged passes a node that joins or leaves, and one whose addresses
// change; not the status updates a node writes every few seconds.
func nodeSetChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*corev1.Node)
			n, ok2 := e.ObjectNew.(*corev1.Node)
			if !ok1 || !ok2 {
				return false
			}
			return NodesDigest([]corev1.Node{*o}) != NodesDigest([]corev1.Node{*n})
		},
	}
}

func (r *LoadBalancerNodes) allLoadBalancers(ctx context.Context, _ client.Object) []reconcile.Request {
	var svcs corev1.ServiceList
	if err := r.Client.List(ctx, &svcs); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing the Services for a node change")
		return nil
	}
	var reqs []reconcile.Request
	for i := range svcs.Items {
		if isLoadBalancer(&svcs.Items[i]) {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&svcs.Items[i])})
		}
	}
	return reqs
}
