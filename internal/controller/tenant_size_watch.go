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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A component is rendered at its tenant's size (tenantSize): the tenant's
// spec.size, or the cluster's default for tenants that name none. Both are
// another object's, so a change to either is carried to the components from
// here. Without it a new size reached an app only when something else
// re-rendered it, such as a new build.

// sizeChanged admits a Tenant update whose spec.size differs.
func sizeChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok1 := e.ObjectOld.(*gentianov1alpha1.Tenant)
			after, ok2 := e.ObjectNew.(*gentianov1alpha1.Tenant)
			return ok1 && ok2 && before.Spec.Size != after.Spec.Size
		},
	}
}

// componentsOfResizedTenant re-runs every component of the tenant whose
// size changed.
func componentsOfResizedTenant(c client.Reader) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		tenant, ok := obj.(*gentianov1alpha1.Tenant)
		if !ok {
			return nil
		}
		return componentsOfTenant(ctx, c, tenant)
	})
}

// defaultSizeChanged admits a change to the cluster's default size for
// tenants in gentian-cluster-config.
func defaultSizeChanged() predicate.Predicate {
	size := func(o client.Object) (string, bool) {
		cm, ok := o.(*corev1.ConfigMap)
		if !ok || cm.Namespace != clusterConfigNamespace || cm.Name != clusterConfigName {
			return "", false
		}
		return cm.Data[tenantSizeKey], true
	}
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok1 := size(e.ObjectOld)
			after, ok2 := size(e.ObjectNew)
			return ok1 && ok2 && before != after
		},
	}
}

// componentsFollowingTheDefaultSize re-runs every component of each tenant
// that names no size of its own, and so follows the cluster's default.
func componentsFollowingTheDefaultSize(c client.Reader) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return componentsOfTenantsOnTheDefaultSize(ctx, c)
	})
}

// componentsOfTenantsOnTheDefaultSize is a request for every Component of
// each tenant that names no size of its own.
func componentsOfTenantsOnTheDefaultSize(ctx context.Context, c client.Reader) []reconcile.Request {
	tenants := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, tenants); err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range tenants.Items {
		if tenants.Items[i].Spec.Size == "" {
			out = append(out, componentsOfTenant(ctx, c, &tenants.Items[i])...)
		}
	}
	return out
}

// componentsOfTenant is a request for every Component in the tenant's
// namespace.
func componentsOfTenant(ctx context.Context, c client.Reader, tenant *gentianov1alpha1.Tenant) []reconcile.Request {
	components := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, components, client.InNamespace(tenant.NamespaceName())); err != nil {
		return nil
	}
	out := make([]reconcile.Request, 0, len(components.Items))
	for i := range components.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{
			Name: components.Items[i].Name, Namespace: components.Items[i].Namespace}})
	}
	return out
}
