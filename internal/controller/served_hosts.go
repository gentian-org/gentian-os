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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/addresses"
	"github.com/gentian-org/gentian-os/internal/envvar"
)

// kernelServedHosts are the kernel's own hosts the edge serves.
func kernelServedHosts(kernelDomain string) map[string]struct{} {
	hosts := []string{
		kernelDomain,
		// Both desktops a kernel host can be: the platform's, and
		// desktop.<kernel>, which is the user tenant's on a single-tenancy
		// cluster and an alias of the bare domain otherwise.
		desktopHost(kernelDomain),
		platformDesktopHost(kernelDomain),
		"id." + kernelDomain,
		"argocd." + kernelDomain,
	}
	out := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		out[h] = struct{}{}
	}
	return out
}

// submissionHost is the name every app and realm submits mail to:
// Postfix's Service, under a name the kernel wildcard certificate covers.
// It has no public record: a pod that submits mail is given the name in its
// host table (ways_in.go), on every cluster, whether it hosts mailboxes or
// not. mail.<kernelDomain> is not used for this: where the
// mailboxes are not hosted, it may be the organization's own mail server.
func submissionHost(kernelDomain string) string {
	return "submission." + kernelDomain
}

// postfixServiceName is the Service in front of the cluster's Postfix.
func postfixServiceName() string {
	return "postfix-" + envvar.Or("GENTIAN_STAGE", envvar.Or("ENV", "dev"))
}

// postfixClusterIP is the ClusterIP of Postfix's Service, or "" while there is
// none: not synced yet, or no address assigned.
func postfixClusterIP(ctx context.Context, c client.Client) (string, error) {
	svc := &corev1.Service{}
	err := c.Get(ctx, types.NamespacedName{Name: postfixServiceName(), Namespace: postfixNamespace}, svc)
	if errors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get Postfix's service: %w", err)
	}
	if ip := svc.Spec.ClusterIP; ip != corev1.ClusterIPNone {
		return ip, nil
	}
	return "", nil
}

// servedAddresses is every host the cluster serves at its Gateways, with the
// address it answers at inside the cluster: the kernel's hosts and edgeHosts at the edge's ClusterIP,
// and insideHosts at the inside Gateway's.
//
// A host the edge serves stays the edge's even where an inside entry answers
// at the same name: the edge's hosts are what the cluster's own pages and
// consoles are fetched at, and an inside entry is not given the way to take
// one of them over. An inside host with no address -- the inside Gateway's
// Service has no ClusterIP yet -- is left out, and with it every way to it.
func servedAddresses(edgeIP, kernelDomain string, edgeHosts map[string]struct{}, insideIP string, insideHosts map[string]struct{}) map[string]string {
	out := map[string]string{}
	if insideIP != "" {
		for host := range insideHosts {
			out[host] = insideIP
		}
	}
	if edgeIP == "" {
		return out
	}
	for host := range kernelServedHosts(kernelDomain) {
		out[host] = edgeIP
	}
	for host := range edgeHosts {
		out[host] = edgeIP
	}
	return out
}

func kernelEdgeClusterIP(ctx context.Context, c client.Client) (string, error) {
	svc, err := findKernelEdgeService(ctx, c)
	if err != nil {
		return "", err
	}
	ip := svc.Spec.ClusterIP
	if ip == "" {
		return "", fmt.Errorf("kernel Envoy Gateway service has no ClusterIP")
	}
	return ip, nil
}

// insideClusterIP is the ClusterIP of the inside Gateway's Service, or ""
// while it has none: no Gateway, no fleet yet, or no address assigned.
func insideClusterIP(ctx context.Context, c client.Client) (string, error) {
	list := &corev1.ServiceList{}
	if err := c.List(ctx, list, insideServiceLabels()); err != nil {
		return "", fmt.Errorf("list the inside Gateway's service: %w", err)
	}
	for i := range list.Items {
		if ip := list.Items[i].Spec.ClusterIP; ip != "" && ip != corev1.ClusterIPNone {
			return ip, nil
		}
	}
	return "", nil
}

// servedHosts is every host the cluster serves itself, with the address it
// answers at inside the cluster: the kernel's hosts and the hosts of the
// edge's routes at the edge's Service, the hosts of the inside Gateway's
// routes at that Gateway's Service, and the name mail is submitted at, at
// Postfix's.
func servedHosts(ctx context.Context, c client.Client, kernelDomain, tenancyMode, kernelRealm string) (map[string]string, error) {
	edgeIP, err := kernelEdgeClusterIP(ctx, c)
	if err != nil {
		return nil, err
	}

	tenantHosts, err := tenantAppHosts(ctx, c, kernelDomain, tenancyMode, kernelRealm)
	if err != nil {
		return nil, err
	}
	edgeHosts, insideHosts, err := routeHosts(ctx, c)
	if err != nil {
		return nil, err
	}
	for host := range edgeHosts {
		tenantHosts[host] = struct{}{}
	}
	insideIP, err := insideClusterIP(ctx, c)
	if err != nil {
		return nil, err
	}
	postfixIP, err := postfixClusterIP(ctx, c)
	if err != nil {
		return nil, err
	}
	hosts := servedAddresses(edgeIP, kernelDomain, tenantHosts, insideIP, insideHosts)
	// Postfix's own address, not the edge's: submission never passes the
	// edge.
	if postfixIP != "" && kernelDomain != "" {
		hosts[submissionHost(kernelDomain)] = postfixIP
	}
	return hosts, nil
}

// tenantAppHosts are the hosts of every tenant's installed
// apps, each where its route answers (addresses.Host). An entry with no host
// there -- an apex entry of a tenant without the bare domain -- adds none.
func tenantAppHosts(ctx context.Context, c client.Client, kernelDomain, tenancyMode, kernelRealm string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if kernelDomain == "" {
		return out, nil
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, tenants); err != nil {
		return nil, fmt.Errorf("list tenants : %w", err)
	}
	for i := range tenants.Items {
		tenant := &tenants.Items[i]
		zone := addresses.ZoneOf(tenant, kernelDomain, tenancyMode, kernelRealm)
		if zone.Domain == "" {
			continue
		}
		intents, err := collectTenantIngressIntents(ctx, c, tenant)
		if err != nil {
			return nil, err
		}
		for _, intent := range intents {
			if intent.ingress == nil {
				continue
			}
			if host := addresses.Host(zone, intent.component, intent.ingress); host != "" {
				out[host] = struct{}{}
			}
		}
	}
	return out, nil
}

// routeHosts returns every hostname a route on the edge
// Gateways serves, and apart from them every hostname a route on the inside
// Gateway serves. The hosts the operator derives itself cover the kernel and
// the catalog's apps, but not the consoles a tenant's install routes: their
// names left the cluster for the public address, and a server-side fetch to
// one -- the desktop asking whether the Admin Console may be framed -- timed
// out there. What the edge serves is the list.
func routeHosts(ctx context.Context, c client.Client) (edge, inside map[string]struct{}, err error) {
	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes); err != nil {
		return nil, nil, fmt.Errorf("list HTTPRoutes : %w", err)
	}
	edge, inside = map[string]struct{}{}, map[string]struct{}{}
	for i := range routes.Items {
		route := &routes.Items[i]
		into := edge
		switch {
		case routeOnEdge(route):
		case routeOnInside(route):
			into = inside
		default:
			continue
		}
		for _, h := range route.Spec.Hostnames {
			// A hosts entry names one host; a wildcard is not one.
			if host := string(h); host != "" && !strings.HasPrefix(host, "*") {
				into[host] = struct{}{}
			}
		}
	}
	return edge, inside, nil
}

// routeOnEdge reports whether route attaches to one of the edge Gateways.
func routeOnEdge(route *gatewayv1.HTTPRoute) bool {
	return routeOnGateway(route, AuthenticatedGatewayName, PerimeterGatewayName)
}

// routeOnInside reports whether route attaches to the inside Gateway, and so
// answers only inside the cluster.
func routeOnInside(route *gatewayv1.HTTPRoute) bool {
	return routeOnGateway(route, InsideGatewayName)
}

// routeOnGateway reports whether route attaches to one of the named Gateways
// in the edge namespace.
func routeOnGateway(route *gatewayv1.HTTPRoute, names ...string) bool {
	for _, ref := range route.Spec.ParentRefs {
		if ref.Group != nil && *ref.Group != "" && *ref.Group != gatewayv1.GroupName {
			continue
		}
		if ref.Kind != nil && *ref.Kind != "Gateway" {
			continue
		}
		ns := route.Namespace
		if ref.Namespace != nil {
			ns = string(*ref.Namespace)
		}
		if ns != servicesNamespace {
			continue
		}
		for _, name := range names {
			if string(ref.Name) == name {
				return true
			}
		}
	}
	return false
}
