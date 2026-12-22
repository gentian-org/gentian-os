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
	"fmt"
	"slices"
	"sort"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// The tenant's token entries, as its other apps reach them.
//
// An app that signs people in itself may connect to the edge inside the
// cluster (internal/kernel/netpolicy), for the realm's sign-in. The tenant's
// token entries answer at the same edge, and a program that connects to one
// signs the person in the same way: a chat app that calls a gateway for
// tools is one. The entry's host resolves to the cluster's public address,
// which the app's policy does not admit, so its pods are given the host at
// the platform's own Service in front of the edge (ways_in.go).
//
// This opens no way: the app reaches the edge already, and the entry takes
// nothing but a token the realm made out to it for a person.

// reachesTokenEntries reports whether a component's pods are given the hosts
// of the tenant's token entries: its profile signs people in itself, which is
// what opens the edge to it.
func reachesTokenEntries(profile *gentianov1alpha1.ComponentProfile) bool {
	kr := profile.Services()
	return kr != nil && kr.Identity != nil && (kr.Identity.OIDC != nil || kr.Identity.SAML != nil)
}

// tokenEntryHosts are the hosts of the token entries served in the
// component's namespace, its own apart. The route of an entry is there for
// exactly as long as the entry is served (ensureTokenEntry), so an entry
// whose approval is missing, withdrawn or expired adds none.
func tokenEntryHosts(ctx context.Context, c client.Reader, comp *gentianov1alpha1.Component) ([]string, error) {
	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes, client.InNamespace(comp.Namespace),
		client.MatchingLabels{tokenEntryRouteLabel: "true", managedByLabel: managedByValue}); err != nil {
		return nil, fmt.Errorf("list the routes of the token entries: %w", err)
	}
	var hosts []string
	for i := range routes.Items {
		route := &routes.Items[i]
		if route.Labels[componentLabel] == comp.Name || route.DeletionTimestamp != nil || !routeOnEdge(route) {
			continue
		}
		for _, h := range route.Spec.Hostnames {
			if h != "" && !slices.Contains(hosts, string(h)) {
				hosts = append(hosts, string(h))
			}
		}
	}
	sort.Strings(hosts)
	return hosts, nil
}

// tokenEntryHostsChanged passes a token entry's route that came, went or
// answers on another host.
func tokenEntryHostsChanged() predicate.Predicate {
	is := func(o client.Object) bool { return o.GetLabels()[tokenEntryRouteLabel] == "true" }
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return is(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return is(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok := e.ObjectOld.(*gatewayv1.HTTPRoute)
			n, ok2 := e.ObjectNew.(*gatewayv1.HTTPRoute)
			if !ok || !ok2 {
				return false
			}
			return is(o) != is(n) || is(n) && (!slices.Equal(o.Spec.Hostnames, n.Spec.Hostnames) || routeOnEdge(o) != routeOnEdge(n))
		},
	}
}

// componentsReachingTokenEntries wakes the components beside a token entry's
// route whose pods are given its host.
func componentsReachingTokenEntries(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, route client.Object) []reconcile.Request {
		comps := &gentianov1alpha1.ComponentList{}
		if err := c.List(ctx, comps, client.InNamespace(route.GetNamespace())); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range comps.Items {
			comp := &comps.Items[i]
			profile := &gentianov1alpha1.ComponentProfile{}
			if comp.Name == route.GetLabels()[componentLabel] ||
				c.Get(ctx, client.ObjectKey{Name: comp.Spec.ProfileRef.Name}, profile) != nil || !reachesTokenEntries(profile) {
				continue
			}
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(comp)})
		}
		return out
	})
}
