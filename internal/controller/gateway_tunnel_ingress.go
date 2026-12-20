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
	"sort"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/addresses"
)

// ensureKernelGatewayTunnelIngress programs explicit kernel and tenant apex hostnames,
// and every host the perimeter publishes, on the Cloudflare tunnel to reach the
// edge Gateways. Wildcard tunnel hostname
// rules such as *.platform.example.com are unreliable for multi-label kernel domains;
// tenant app wildcards (*.demo.platform.example.com) are handled per-tenant separately.
func ensureKernelGatewayTunnelIngress(
	ctx context.Context,
	c client.Client,
	ing EdgeIngress,
	kernelDomain, tenancyMode, mainAddressTenant, kernelRealm string,
) error {
	if ing == nil || kernelDomain == "" {
		return nil
	}
	origin, err := kernelGatewayTunnelOrigin(ctx, c)
	if err != nil {
		return fmt.Errorf("resolve kernel gateway tunnel origin: %w", err)
	}

	tenantList := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, tenantList); err != nil {
		return fmt.Errorf("list tenants for kernel tunnel ingress: %w", err)
	}
	effectiveDomains, tenantNames := zonedTenantDomains(tenantList.Items, kernelDomain, tenancyMode)
	framers, err := signInFramers(ctx, c, tenantList.Items, kernelDomain, tenancyMode, kernelRealm)
	if err != nil {
		return fmt.Errorf("collect the pages that may frame sign-in: %w", err)
	}

	hosts := map[string]struct{}{
		kernelDomain: {},
	}
	// The hostnames are the routes': a kernel UI is published only once it
	// is routed, which is only once the kernel zone exists. The cluster id
	// does not reach a hostname.
	for _, spec := range kernelHTTPRouteSpecs(kernelDomain, effectiveDomains, framers, tenantNames,
		kernelConsolesRouted(ctx, c), "", kernelZoneReadyWith(ctx, c), desktopPresent(ctx, c),
		kernelFrontDoorOf(tenantList.Items, kernelDomain, kernelRealm, tenancyMode)) {
		if spec.host != "" {
			hosts[spec.host] = struct{}{}
		}
	}
	// A component's exposures are routes in its tenant's namespace, the
	// desktop's host among them; they are published the same way.
	componentRoutes, err := componentRouteTableEntries(ctx, c)
	if err != nil {
		return fmt.Errorf("list component routes for kernel tunnel ingress: %w", err)
	}
	for _, route := range componentRoutes {
		hosts[route.Host] = struct{}{}
	}
	for _, d := range effectiveDomains {
		hosts[d] = struct{}{}
	}
	// A published surface's alias is a name directly under the cluster's
	// domain that no kernel route and no tenant's zone covers: the wildcard
	// rule is gone (below), so it needs a rule and a record of its own.
	aliasInputs := addresses.Inputs{
		Tenants: tenantList.Items, KernelDomain: kernelDomain, KernelRealm: kernelRealm, TenancyMode: tenancyMode,
	}
	for i := range tenantList.Items {
		tenant := &tenantList.Items[i]
		if tenant.DeletionTimestamp != nil {
			continue
		}
		for _, e := range tenant.Spec.Exposures {
			if alias := addresses.AliasHost(aliasInputs, tenant.Name, e.Install, e.ExposureName); alias != "" {
				hosts[alias] = struct{}{}
			}
		}
	}

	// What the perimeter publishes, each host with a rule of its own.
	// cloudflared keeps one connection pool per rule, and matchSNItoHost
	// names a host only when a connection is opened: a published host left
	// to the tenant's wildcard rule rides a connection opened for a host
	// behind sign-in, arrives on the authenticated listener, and is answered
	// 421 there (misdirected.go), which cloudflared does not retry. A rule
	// of its own carries one Host only, so its connections name that host.
	profileList := &gentianov1alpha1.ComponentProfileList{}
	if err := c.List(ctx, profileList); err != nil {
		return fmt.Errorf("list profiles for kernel tunnel ingress: %w", err)
	}
	profiles := make(map[string]*gentianov1alpha1.ComponentProfile, len(profileList.Items))
	for i := range profileList.Items {
		profiles[profileList.Items[i].Name] = &profileList.Items[i]
	}
	perimeter := buildPerimeterGateway(kernelDomain, tenancyMode, mainAddressTenant, kernelRealm, tenantList.Items, profiles)
	for _, host := range perimeterHTTPSHosts(perimeter) {
		hosts[host] = struct{}{}
	}

	logger := ctrl.LoggerFrom(ctx)
	sorted := make([]string, 0, len(hosts))
	for host := range hosts {
		sorted = append(sorted, host)
	}
	sort.Strings(sorted)
	for _, host := range sorted {
		// Routes only. What these hostnames RESOLVE to is external-dns's job,
		// from the annotations this ingress puts on the kernel Gateway — the
		// same path a static-ip cluster uses, where the Gateway's own address
		// answers instead. The operator writing records itself is what made a
		// Route 53 cluster have no DNS writer at all.
		if err := edgeEnsureRoute(ctx, ing, host, origin); err != nil {
			logger.Error(err, "ensure kernel edge route", "host", host, "origin", origin)
			return err
		}
	}
	// The same hostnames, as records — through a DNSEndpoint the crd source
	// reads, not the gateway-httproute source. That source takes its target
	// from the Gateway's status addresses, which a tunneled Gateway never
	// has; see edge_dnsendpoint.go for the deadlock that surfaced this. A
	// no-op when the ingress supplies no target, which is the static-ip
	// cluster — its records keep coming from gateway-httproute exactly as
	// they do today.
	if err := syncEdgeDNSEndpoint(ctx, c, ing, defaultServicesNamespace(), sorted); err != nil {
		logger.Error(err, "sync edge DNSEndpoint")
		return err
	}
	return nil
}
