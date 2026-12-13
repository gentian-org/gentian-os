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
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/addresses"
	"github.com/gentian-org/gentian-os/internal/envvar"
)

const (
	coreDNSNamespace     = "kube-system"
	coreDNSConfigMapName = "coredns"
	coreDNSDeployment    = "coredns"
	hairpinBeginMarker   = "# BEGIN gentian-hairpin"
	hairpinEndMarker     = "# END gentian-hairpin"
)

// kernelHTTPSHairpinHosts returns kernel hostnames that tenant and kernel pods
// resolve via CoreDNS hosts overrides to reach the edge proxy in-cluster.
func kernelHTTPSHairpinHosts(kernelDomain string) map[string]struct{} {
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

func kernelMailHairpinHost(kernelDomain string) string {
	return "mail." + kernelDomain
}

// submissionHairpinHost is the name every app and realm submits mail to:
// Postfix's Service, under a name the kernel wildcard certificate covers.
// It resolves inside the cluster only, on every cluster, whether it hosts
// mailboxes or not. mail.<kernelDomain> is not used for this: where the
// mailboxes are not hosted, it may be the organization's own mail server.
func submissionHairpinHost(kernelDomain string) string {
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

// hairpinAddresses is every host the hairpin block names, with the address
// it answers at: the kernel's hosts and edgeHosts at the edge's ClusterIP,
// and insideHosts at the inside Gateway's.
//
// A host the edge serves stays the edge's even where an inside entry answers
// at the same name: the edge's hosts are what the cluster's own pages and
// consoles are fetched at, and an inside entry is not given the way to take
// one of them over. An inside host with no address -- the inside Gateway's
// Service has no ClusterIP yet -- is left out, and with it every way to it.
func hairpinAddresses(edgeIP, kernelDomain string, edgeHosts map[string]struct{}, insideIP string, insideHosts map[string]struct{}) map[string]string {
	out := map[string]string{}
	if insideIP != "" {
		for host := range insideHosts {
			out[host] = insideIP
		}
	}
	if edgeIP == "" {
		return out
	}
	for host := range kernelHTTPSHairpinHosts(kernelDomain) {
		out[host] = edgeIP
	}
	for host := range edgeHosts {
		out[host] = edgeIP
	}
	return out
}

// patchHairpinCorefile updates the gentian-hairpin block so each host of
// hosts resolves to its address (hairpinAddresses). The mail.<kernelDomain>
// entry is preserved (Dovecot).
func patchHairpinCorefile(corefile, kernelDomain string, hosts map[string]string) (string, bool) {
	if kernelDomain == "" || len(hosts) == 0 {
		return corefile, false
	}

	mailHost := kernelMailHairpinHost(kernelDomain)

	beginIdx := strings.Index(corefile, hairpinBeginMarker)
	endIdx := strings.Index(corefile, hairpinEndMarker)
	if beginIdx == -1 || endIdx == -1 || endIdx < beginIdx {
		block := buildHairpinBlock(hosts, "")
		if idx := strings.Index(corefile, "hosts {"); idx != -1 {
			insertAt := idx + len("hosts {")
			patched := corefile[:insertAt] + "\n" + block + corefile[insertAt:]
			return patched, true
		}
		// No hosts plugin to insert into. Managed CoreDNS distributions ship a
		// stock Corefile that has none, so there is nothing to extend and the
		// hairpin would silently never apply -- which is exactly how it failed:
		// no markers, no error, and every server-side fetch to a tenant host
		// leaving the cluster for the load balancer's public address, where the
		// tenant NetworkPolicy drops it. Create the block instead.
		return insertHostsBlock(corefile, block)
	}

	block := corefile[beginIdx : endIdx+len(hairpinEndMarker)]
	lines := strings.Split(block, "\n")
	present := make(map[string]bool)
	changed := false
	var outLines []string

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == hairpinBeginMarker || trimmed == hairpinEndMarker || trimmed == "" {
			outLines = append(outLines, line)
			continue
		}

		parts := strings.Fields(trimmed)
		if len(parts) < 2 {
			outLines = append(outLines, line)
			continue
		}

		ip, host := parts[0], parts[1]
		if host == mailHost {
			outLines = append(outLines, line)
			present[host] = true
			continue
		}

		if want, ok := hosts[host]; ok && !present[host] {
			present[host] = true
			if ip != want {
				changed = true
			}
			outLines = append(outLines, fmt.Sprintf("          %s %s", want, host))
			continue
		}

		// A host inside our own markers that nothing wants any more: a tenant
		// that was deleted, an app that was uninstalled, or a kernel domain
		// this cluster was installed under before. It goes. Keeping it was
		// not harmless -- the line pins a name to an address that may now
		// belong to something else, and it does so for every pod in the
		// cluster, which is the one place a stale override is hardest to see.
		changed = true
	}

	ordered := make([]string, 0, len(hosts))
	for host := range hosts {
		ordered = append(ordered, host)
	}
	sort.Strings(ordered)
	for _, host := range ordered {
		if present[host] {
			continue
		}
		outLines = insertBeforeMarker(outLines, hairpinEndMarker, fmt.Sprintf("          %s %s", hosts[host], host))
		changed = true
	}

	if !changed {
		return corefile, false
	}

	patchedBlock := strings.Join(outLines, "\n")
	return corefile[:beginIdx] + patchedBlock + corefile[endIdx+len(hairpinEndMarker):], true
}

// buildHairpinBlock renders the marker-delimited host lines for every host in
// hosts, each at its own address. It takes the resolved set rather than
// deriving the kernel hosts itself: a block created from scratch must carry
// the tenant app hostnames as well, or the very hosts the hairpin exists for
// are missing until some later reconcile happens to add them.
func buildHairpinBlock(hosts map[string]string, existingMailLine string) string {
	ordered := make([]string, 0, len(hosts))
	for host := range hosts {
		ordered = append(ordered, host)
	}
	sort.Strings(ordered)

	var b strings.Builder
	b.WriteString("          ")
	b.WriteString(hairpinBeginMarker)
	b.WriteByte('\n')
	for _, host := range ordered {
		fmt.Fprintf(&b, "          %s %s\n", hosts[host], host)
	}
	if existingMailLine != "" {
		b.WriteString(existingMailLine)
		if !strings.HasSuffix(existingMailLine, "\n") {
			b.WriteByte('\n')
		}
	}
	b.WriteString("          ")
	b.WriteString(hairpinEndMarker)
	return b.String()
}

// insertHostsBlock injects a complete hosts plugin block into a Corefile that
// has none, before the kubernetes directive and at its indentation.
//
// This is case 3 of the original spliceHairpinHosts (e38da902). When that
// reconciler was removed (75cf9fd8) and a reduced one reintroduced (44b7157c),
// only "sentinels already present" and "hosts block exists" came back. Clusters
// provisioned before the removal kept the block CoreDNS already had, so nothing
// looked broken; a cluster installed since gets a stock Corefile with no hosts
// plugin, patchHairpinCorefile returns "unchanged", and the hairpin silently
// never applies. Every server-side fetch to a tenant host then leaves for the
// load balancer's public address, where the tenant NetworkPolicy drops it.
//
// fallthrough is what keeps the rest of DNS working: without it the hosts
// plugin answers authoritatively for every name it does not know.
func insertHostsBlock(corefile, block string) (string, bool) {
	kubeIdx := strings.Index(corefile, "kubernetes ")
	if kubeIdx < 0 {
		return corefile, false
	}
	indent := ""
	if lineStart := strings.LastIndex(corefile[:kubeIdx], "\n"); lineStart >= 0 {
		indent = corefile[lineStart+1 : kubeIdx]
	}
	hostsBlock := fmt.Sprintf("%shosts {\n%s\n%s  fallthrough\n%s}\n", indent, block, indent, indent)
	return corefile[:kubeIdx] + hostsBlock + corefile[kubeIdx:], true
}

func insertBeforeMarker(lines []string, marker, newLine string) []string {
	for i, line := range lines {
		if strings.TrimSpace(line) == marker {
			out := append([]string{}, lines[:i]...)
			out = append(out, newLine)
			out = append(out, lines[i:]...)
			return out
		}
	}
	return append(lines, newLine)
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

	tenantHosts, err := collectTenantAppHairpinHosts(ctx, c, kernelDomain, tenancyMode, kernelRealm)
	if err != nil {
		return nil, err
	}
	routeHosts, insideHosts, err := collectRouteHairpinHosts(ctx, c)
	if err != nil {
		return nil, err
	}
	for host := range routeHosts {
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
	hosts := hairpinAddresses(edgeIP, kernelDomain, tenantHosts, insideIP, insideHosts)
	// Postfix's own address, not the edge's: submission never passes the
	// edge, and the name has no public record.
	if postfixIP != "" && kernelDomain != "" {
		hosts[submissionHairpinHost(kernelDomain)] = postfixIP
	}
	return hosts, nil
}

func ensureCoreDNSHairpin(ctx context.Context, c client.Client, kernelDomain, tenancyMode, kernelRealm string) error {
	hosts, err := servedHosts(ctx, c, kernelDomain, tenancyMode, kernelRealm)
	if err != nil {
		return err
	}

	cmName, err := resolveCoreDNSConfigMapName(ctx, c)
	if err != nil {
		return err
	}

	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{
		Namespace: coreDNSNamespace, Name: cmName,
	}, cm); err != nil {
		return fmt.Errorf("get CoreDNS ConfigMap %q: %w", cmName, err)
	}

	corefile := cm.Data["Corefile"]
	patched, changed := patchHairpinCorefile(corefile, kernelDomain, hosts)

	if !changed {
		// Distinguish "already correct" from "could not be placed". The latter
		// used to return nil, so a Corefile the hairpin never landed in looked
		// exactly like a converged one.
		if !strings.Contains(corefile, hairpinBeginMarker) {
			return fmt.Errorf("could not place hairpin block in CoreDNS ConfigMap %q: no kubernetes directive to anchor a hosts block to", cmName)
		}
		return nil
	}

	patch := client.MergeFrom(cm.DeepCopy())
	cm.Data["Corefile"] = patched
	if err := c.Patch(ctx, cm, patch); err != nil {
		return fmt.Errorf("patch CoreDNS ConfigMap: %w", err)
	}
	// A Corefile with the reload plugin is read again by CoreDNS itself once
	// the kubelet has the new ConfigMap in the pod, without dropping a query.
	// A restart is then only an outage: a cluster that runs one CoreDNS
	// replica resolves nothing until the new pod is ready, and every lookup
	// in that window fails -- the Gateway renewing a session against
	// Keycloak among them, which signs people out.
	if corefileReloads(patched) {
		return nil
	}
	return restartCoreDNSDeployment(ctx, c)
}

// corefileReloads reports whether a Corefile loads the reload plugin: a line
// that is the directive "reload", with or without an interval.
func corefileReloads(corefile string) bool {
	for _, line := range strings.Split(corefile, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "reload" {
			return true
		}
	}
	return false
}

// resolveCoreDNSConfigMapName finds the ConfigMap backing CoreDNS by reading
// the volume the CoreDNS Deployment actually mounts, falling back to the
// upstream "coredns" name.
//
// The name is not portable. kubeadm and most distributions use "coredns", but
// managed providers prefix it per cluster — Infomaniak serves this cluster's
// CoreDNS from "pck-whmxvl2-addon-coredns". Hardcoding the upstream name made
// every hairpin reconcile fail with `ConfigMap "coredns" not found`, and
// because that error propagates up through the tenant stage pipeline it
// short-circuited the reconcile before Finalize: the tenant's NamespaceReady
// and CrossplaneReady conditions froze at their initial "waiting" values while
// the namespace was Active and the XTenant already Ready, and the phase stayed
// Provisioning forever. The visible symptom was a tenant that never converged,
// with nothing pointing at DNS.
//
// Reading the Deployment is the reliable discovery path: whatever CoreDNS is
// actually serving, it is mounted there. A cluster whose CoreDNS Deployment is
// itself named differently still falls back to the constant, which fails with
// the same clear error as before rather than silently doing nothing.
func resolveCoreDNSConfigMapName(ctx context.Context, c client.Client) (string, error) {
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{
		Namespace: coreDNSNamespace, Name: coreDNSDeployment,
	}, dep); err != nil {
		if errors.IsNotFound(err) {
			return coreDNSConfigMapName, nil
		}
		return "", fmt.Errorf("get CoreDNS Deployment for ConfigMap discovery: %w", err)
	}

	for _, v := range dep.Spec.Template.Spec.Volumes {
		if v.ConfigMap != nil && v.ConfigMap.Name != "" {
			return v.ConfigMap.Name, nil
		}
	}
	return coreDNSConfigMapName, nil
}

// collectTenantAppHairpinHosts are the hosts of every tenant's installed
// apps, each where its route answers (addresses.Host). An entry with no host
// there -- an apex entry of a tenant without the bare domain -- adds none.
func collectTenantAppHairpinHosts(ctx context.Context, c client.Client, kernelDomain, tenancyMode, kernelRealm string) (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if kernelDomain == "" {
		return out, nil
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, tenants); err != nil {
		return nil, fmt.Errorf("list tenants for CoreDNS hairpin: %w", err)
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

// collectRouteHairpinHosts returns every hostname a route on the edge
// Gateways serves, and apart from them every hostname a route on the inside
// Gateway serves. The hosts the operator derives itself cover the kernel and
// the catalog's apps, but not the consoles a tenant's install routes: their
// names left the cluster for the public address, and a server-side fetch to
// one -- the desktop asking whether the Admin Console may be framed -- timed
// out there. What the edge serves is the list.
func collectRouteHairpinHosts(ctx context.Context, c client.Client) (edge, inside map[string]struct{}, err error) {
	routes := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, routes); err != nil {
		return nil, nil, fmt.Errorf("list HTTPRoutes for CoreDNS hairpin: %w", err)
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

func restartCoreDNSDeployment(ctx context.Context, c client.Client) error {
	dep := &appsv1.Deployment{}
	if err := c.Get(ctx, types.NamespacedName{
		Namespace: coreDNSNamespace, Name: coreDNSDeployment,
	}, dep); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get CoreDNS Deployment: %w", err)
	}

	patch := client.MergeFrom(dep.DeepCopy())
	if dep.Spec.Template.Annotations == nil {
		dep.Spec.Template.Annotations = map[string]string{}
	}
	dep.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] = time.Now().UTC().Format(time.RFC3339)
	if err := c.Patch(ctx, dep, patch); err != nil {
		return fmt.Errorf("restart CoreDNS Deployment: %w", err)
	}
	return nil
}
