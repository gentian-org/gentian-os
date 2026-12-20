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
	"net/url"
	"strconv"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/addresses"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/modelgateway"
)

const (
	kernelRouteKeycloakIDP   = "kernel-idp"
	kernelRouteKeycloakAdmin = "kernel-id-admin"
	// kernelRouteKeycloakRefused carries the paths id.<kernel> refuses -- the
	// master realm and the admin console -- as a route of its own, more
	// specific than the allow and closed by a policy: what a perimeter
	// surface refuses is written down, not left to absence.
	kernelRouteKeycloakRefused = "kernel-idp-refused"
	kernelRouteHTTPRedirect    = "kernel-http-redirect"
	kernelRouteArgoCD          = "kernel-argocd"
	kernelRouteHeadlamp        = "kernel-headlamp"
	kernelRouteGrafana         = "kernel-grafana"
	// The name people type: an alias of the bare domain, by redirect.
	kernelRouteWWWRedirect = "kernel-www-redirect"
	// desktop.<kernel> on a multi-tenancy cluster: nobody's desktop there,
	// and sent to the bare domain like www.
	kernelRouteDesktopRedirect = "kernel-desktop-redirect"
	// The bare domain on a single-tenancy cluster: its front page is sent to
	// the user tenant's desktop. Two routes, for the two listeners the bare
	// domain can be on: the perimeter's exact one while the concierge is
	// published there, and the catch-all when nothing is.
	kernelRouteApexRedirect          = "kernel-apex-redirect"
	kernelRouteApexPerimeterRedirect = "kernel-apex-perimeter-redirect"
	kernelRouteLiteLLM               = "kernel-llm"

	// desktopSubdomain is the desktop's host label in a tenant's zone
	// (networking.md §3): desktop.<t>.<kernel> for a tenant, desktop.<kernel>
	// for the user tenant of a single-tenancy cluster. The desktop profile
	// exposes it under this name, and every redirect and frame policy here
	// assumes it. The platform tenant's desktop is the one exception: the
	// same entry answers on the zone's own name, platform.<kernel>
	// (exposureHostIn).
	desktopSubdomain = addresses.DesktopLabel

	argocdServerServiceName = "argocd-server"
	headlampServiceName     = "headlamp"
	// The monitoring Application's Grafana: kube-prometheus-stack names it
	// after the release (fullnameOverride monitoring) and serves it on 80.
	grafanaServiceName      = "monitoring-grafana"
	litellmProxyServiceName = modelgateway.ServiceName
	litellmProxyPort        = modelgateway.Port
)

type kernelHTTPRouteSpec struct {
	name string
	// host empty means "match every hostname" — used by the :80 redirect, which
	// must catch apex, wildcard and tenant domains without enumerating them.
	host  string
	rules []gatewayv1.HTTPRouteRule
	// sectionName binds the route to a single Gateway listener. Without it a
	// route attaches to every listener whose hostname matches, which for the
	// HTTP->HTTPS redirect would include the :443 listeners and send TLS
	// requests into an infinite redirect back to themselves.
	sectionName string
	// gateway names the edge the route attaches to; empty is the
	// authenticated Gateway. Only the identity provider's realm endpoints
	// and the :80 redirect are the perimeter's.
	gateway      string
	policy       map[string]interface{}
	clientPolicy map[string]interface{}
	// securityPolicy is a SecurityPolicy of the route's own, for a route with
	// no zone session: the refusal on the identity provider's perimeter.
	securityPolicy map[string]interface{}
	// authz is the L2 question for a route behind the kernel zone's session;
	// nil for a route with no session (the perimeter's) or none yet.
	authz *routeAuthz
}

// keycloakHTTPServiceName is the keycloakx chart's HTTP Service, as the identity ApplicationSet releases it.
func keycloakHTTPServiceName() string {
	if v := envvar.Or("KEYCLOAK_HTTP_SERVICE", ""); v != "" {
		return v
	}
	return "gentian-idp-keycloak-keycloakx-http"
}

// keycloakRealmInternalURL is a realm at the identity provider's Service: the
// address a program inside the cluster calls the realm's endpoints at. The
// realm's issuer stays the public name, whichever way the realm is reached.
func keycloakRealmInternalURL(realm string) string {
	return keycloakInternalBaseURL() + "/realms/" + realm
}

// keycloakInternalBaseURL is the identity provider's base address at its
// Service, which every realm is below.
func keycloakInternalBaseURL() string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/auth",
		keycloakHTTPServiceName(), identityNamespace, keycloakHTTPPort)
}

func (r *GatewayPlatformReconciler) reconcileKernelHTTPRoutes(ctx context.Context) error {
	tenantList := &gentianov1alpha1.TenantList{}
	if err := r.List(ctx, tenantList); err != nil {
		return fmt.Errorf("list tenants for kernel HTTPRoutes: %w", err)
	}

	effectiveDomains, tenantNames := zonedTenantDomains(tenantList.Items, r.KernelDomain, r.TenancyMode)
	streamDuration, err := sessionStreamDuration(ctx, r.Client)
	if err != nil {
		return err
	}
	framers, err := signInFramers(ctx, r.Client, tenantList.Items, r.KernelDomain, r.TenancyMode, r.kernelRealm())
	if err != nil {
		return fmt.Errorf("collect the pages that may frame sign-in: %w", err)
	}
	consoles := kernelConsolesRouted(ctx, r.Client)
	for _, ns := range kernelRouteGrantNamespaces(consoles) {
		if err := r.ensureRouteReferenceGrant(ctx, ns); err != nil {
			return fmt.Errorf("ensure ReferenceGrant in %s: %w", ns, err)
		}
	}
	// The kernel routes' own SecurityPolicies are in the edge namespace and
	// name the identity provider's Service as their provider's backend.
	if err := ensureSpec(ctx, r.Client, buildReferenceGrantObject(identityNamespace, zoneProviderGrantName(servicesNamespace),
		zoneProviderGrantSpec(servicesNamespace), map[string]string{managedByLabel: managedByValue})); err != nil {
		return fmt.Errorf("ensure the zone provider's ReferenceGrant in %s: %w", identityNamespace, err)
	}

	if r.kernelZoneReady(ctx) {
		if err := r.ensureArgoCDBackendTLS(ctx); err != nil {
			return fmt.Errorf("ensure Argo CD backend TLS: %w", err)
		}
	}

	door := kernelFrontDoorOf(tenantList.Items, r.KernelDomain, r.kernelRealm(), r.TenancyMode)
	if door.userDesktop != "" {
		if door.website, err = r.mainAddressWebsiteServing(ctx, tenantList.Items); err != nil {
			return fmt.Errorf("main address: %w", err)
		}
	}
	specs := kernelHTTPRouteSpecs(r.KernelDomain, effectiveDomains, framers, tenantNames,
		consoles, r.Cluster, r.kernelZoneReady(ctx), desktopPresent(ctx, r.Client),
		door)
	profileList := &gentianov1alpha1.ComponentProfileList{}
	if err := r.List(ctx, profileList); err != nil {
		return fmt.Errorf("list profiles for kernel HTTPRoutes: %w", err)
	}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{}
	for i := range profileList.Items {
		profiles[profileList.Items[i].Name] = &profileList.Items[i]
	}
	withTenantWWW(specs, tenantWWW(tenantList.Items, profiles, r.KernelDomain, r.TenancyMode, r.kernelRealm(), time.Now()))
	homes := tenantHomes(tenantList.Items)
	withTenantHomes(specs, homes)
	bareNames, err := r.tenantBareNames(ctx, tenantList.Items, profiles)
	if err != nil {
		return fmt.Errorf("tenants' bare names: %w", err)
	}
	withTenantBareNames(specs, bareNames)
	// The identity provider's public route is held to a rate of sign-in
	// posts per client address, and its administration, behind the kernel
	// session, to the allowance of every route behind a session. Which
	// address that is has to be asked of the cluster
	// (edgeClientAddressHeader), so it is set here and not where the routes
	// are listed.
	clientAddressHeader := edgeClientAddressHeader(ctx, r.Client)
	for i := range specs {
		switch specs[i].name {
		case kernelRouteKeycloakIDP:
			specs[i].policy = keycloakRealmBackendTrafficPolicySpec(clientAddressHeader)
		case kernelRouteKeycloakAdmin:
			specs[i].policy = keycloakAdminBackendTrafficPolicySpec(clientAddressHeader)
		}
	}
	// The bouncer's table first: a route whose policy asks the bouncer before the
	// bouncer knows the host is refused, which is the right direction, but a
	// short one.
	if err := r.ensureBouncerExchangeSecrets(ctx); err != nil {
		return err
	}
	if err := r.ensureBouncerRouteTable(ctx, specs, deniedRedirects(tenantList.Items, homes, r.KernelDomain, r.TenancyMode)); err != nil {
		return fmt.Errorf("ensure bouncer route table: %w", err)
	}
	// The registrar's list of the components that vouch for people, written
	// from the same Secrets as the bouncer's checkers and at the same moment,
	// so a key is known in both places or in neither.
	if err := r.ensureRegistrarVouchingKeys(ctx); err != nil {
		return fmt.Errorf("ensure registrar vouching keys: %w", err)
	}
	// And its list of the components tenants let give positions, from the
	// same Secrets and the tenants that name them.
	if err := r.ensureRegistrarPositionGivers(ctx); err != nil {
		return fmt.Errorf("ensure registrar position givers: %w", err)
	}
	// And its list of the components that make accounts in the tenants
	// that name them, from the same Secrets.
	if err := r.ensureRegistrarAccountCommissioners(ctx); err != nil {
		return fmt.Errorf("ensure registrar account commissioners: %w", err)
	}
	// The confidant's list of the components that keep secrets of people,
	// from the same Secrets.
	if err := r.ensureConfidantKeys(ctx); err != nil {
		return fmt.Errorf("ensure confidant keys: %w", err)
	}
	// And the director's list of the components that commission
	// organizations, from the same Secrets and the tenants that name them.
	if err := r.ensureDirectorCommissionKeys(ctx); err != nil {
		return fmt.Errorf("ensure director commission keys: %w", err)
	}
	// After the bouncer's table, which is of the routes behind a session:
	// what the perimeter publishes under a wildcard listener's certificate is
	// answered 421 there (misdirected.go).
	perimeter := buildPerimeterGateway(r.KernelDomain, r.TenancyMode, r.MainAddressTenant, r.kernelRealm(), tenantList.Items, profiles)
	misdirected := misdirectedRouteSpecs(perimeterHTTPSHosts(perimeter), r.KernelDomain, effectiveDomains, tenantNames, specs)
	if len(misdirected) > 0 {
		if err := ensureMisdirectedFilter(ctx, r.Client); err != nil {
			return fmt.Errorf("ensure the misdirected-request answer: %w", err)
		}
		specs = append(specs, misdirected...)
	}
	expected := make(map[string]struct{}, len(specs))
	expectedPolicies := map[string]struct{}{}
	expectedClientPolicies := map[string]struct{}{}
	for _, spec := range specs {
		expected[spec.name] = struct{}{}
		route := buildKernelHTTPRoute(spec)
		if err := ensureHTTPRouteResource(ctx, r.Client, route); err != nil {
			return fmt.Errorf("ensure kernel HTTPRoute %s: %w", spec.name, err)
		}
		if spec.authz != nil || spec.securityPolicy != nil {
			expectedPolicies[kernelSecurityPolicyName(spec.name)] = struct{}{}
			if err := r.ensureKernelSecurityPolicy(ctx, spec); err != nil {
				return fmt.Errorf("ensure kernel SecurityPolicy %s: %w", spec.name, err)
			}
		}
		if spec.policy != nil {
			if err := r.ensureKernelBackendTrafficPolicy(ctx, spec, streamDuration); err != nil {
				return fmt.Errorf("ensure kernel BackendTrafficPolicy %s: %w", spec.name, err)
			}
		}
		if spec.clientPolicy != nil {
			expectedClientPolicies[kernelClientTrafficPolicyName(spec.name)] = struct{}{}
			if err := r.ensureKernelClientTrafficPolicy(ctx, spec); err != nil {
				return fmt.Errorf("ensure kernel ClientTrafficPolicy %s: %w", spec.name, err)
			}
		}
	}
	keepEscapedSlashes, err := clusterNeedsEscapedSlashesKeepUnchanged(ctx, r.Client)
	if err != nil {
		return fmt.Errorf("detect escaped-slashes gateway policy need: %w", err)
	}
	// One client policy per wildcard listener: Envoy Gateway takes one per
	// listener, so what the listener offers and how it reads a path are in
	// the same one.
	listenerPolicies := map[string]string{"kernel-wildcard": wildcardListenerName}
	for _, tenantName := range tenantNames {
		listenerPolicies[fmt.Sprintf("tenant-%s-wildcard", tenantName)] = tenantGatewayListenerName(tenantName)
	}
	for name, sectionName := range listenerPolicies {
		expectedClientPolicies[kernelClientTrafficPolicyName(name)] = struct{}{}
		if err := r.ensureKernelClientTrafficPolicyNamed(ctx, name, sectionName, wildcardListenerClientTrafficPolicySpec(keepEscapedSlashes)); err != nil {
			return fmt.Errorf("ensure the client policy of listener %s: %w", sectionName, err)
		}
	}
	gatewayPolicies, err := r.ensureGatewayClientTrafficPolicies(ctx)
	if err != nil {
		return err
	}
	for _, name := range gatewayPolicies {
		expectedClientPolicies[name] = struct{}{}
	}
	return r.deleteStaleKernelRoutesAndPolicies(ctx, expected, expectedPolicies, expectedClientPolicies)
}

// deleteStaleKernelRoutesAndPolicies removes what is no longer listed: the
// routes first, then their policies.
//
// In that order because a route's policy is what puts it behind the session.
// With the policy gone first, a route that is being withdrawn -- a console
// switched off -- would stand on the authenticated Gateway with its backend
// and no question for as long as the second delete took to follow, or for
// good if it failed. A policy that outlives its route targets nothing.
func (r *GatewayPlatformReconciler) deleteStaleKernelRoutesAndPolicies(ctx context.Context, routes, policies, clientPolicies map[string]struct{}) error {
	selected := []client.ListOption{
		client.InNamespace(servicesNamespace),
		client.MatchingLabels{managedByLabel: managedByValue, gatewayComponentLabel: gatewayComponentKernel},
	}
	if err := deleteUnlisted(ctx, r.Client, "HTTPRoute", &gatewayv1.HTTPRouteList{}, routes, selected...); err != nil {
		return fmt.Errorf("delete stale kernel HTTPRoutes: %w", err)
	}
	policyList := &unstructured.UnstructuredList{}
	policyList.SetGroupVersionKind(securityPolicyGVK.GroupVersion().WithKind(securityPolicyGVK.Kind + "List"))
	if err := deleteUnlisted(ctx, r.Client, securityPolicyGVK.Kind, policyList, policies, selected...); err != nil {
		return fmt.Errorf("delete stale kernel SecurityPolicies: %w", err)
	}
	// A listener takes one client policy, so one left behind under another
	// name, or for a tenant that is gone, would stand against the listed one.
	clientPolicyList := &unstructured.UnstructuredList{}
	clientPolicyList.SetGroupVersionKind(clientTrafficPolicyGVK.GroupVersion().WithKind(clientTrafficPolicyGVK.Kind + "List"))
	if err := deleteUnlisted(ctx, r.Client, clientTrafficPolicyGVK.Kind, clientPolicyList, clientPolicies, selected...); err != nil {
		return fmt.Errorf("delete stale kernel ClientTrafficPolicies: %w", err)
	}
	return nil
}

// mainAddressWebsiteServing reports whether the user tenant's website holds
// the cluster's main address and can answer on it: mainAddressHolder names
// it, and its publishing proxy in the tenant's DMZ has an available pod.
func (r *GatewayPlatformReconciler) mainAddressWebsiteServing(ctx context.Context, tenants []gentianov1alpha1.Tenant) (bool, error) {
	profileList := &gentianov1alpha1.ComponentProfileList{}
	if err := r.List(ctx, profileList); err != nil {
		return false, err
	}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{}
	for i := range profileList.Items {
		profiles[profileList.Items[i].Name] = &profileList.Items[i]
	}
	holder := mainAddressHolder(mainAddressInputs{
		Tenants: tenants, Profiles: profiles,
		KernelDomain: r.KernelDomain, KernelRealm: r.kernelRealm(), TenancyMode: r.TenancyMode,
		MainAddressTenant: r.MainAddressTenant,
		Now:               time.Now(),
	})
	if holder == nil {
		return false, nil
	}
	return r.proxyServing(ctx, holder)
}

// tenantBareName is a tenant's own bare name while a website of the tenant's
// holds it (addresses.HolderOf), and whether that website's proxy serves yet.
type tenantBareName struct {
	host    string
	serving bool
}

// tenantBareNames are the tenants whose own bare name a website of theirs
// holds, by name. Not the cluster's main address: its front door is
// kernelFrontDoor's.
func (r *GatewayPlatformReconciler) tenantBareNames(
	ctx context.Context, tenants []gentianov1alpha1.Tenant, profiles map[string]*gentianov1alpha1.ComponentProfile,
) (map[string]tenantBareName, error) {
	holders := addresses.BareNameHolders(mainAddressInputs{
		Tenants: tenants, Profiles: profiles,
		KernelDomain: r.KernelDomain, KernelRealm: r.kernelRealm(), TenancyMode: r.TenancyMode,
		MainAddressTenant: r.MainAddressTenant,
		Now:               time.Now(),
	})
	out := map[string]tenantBareName{}
	for name, holder := range holders {
		serving, err := r.proxyServing(ctx, holder)
		if err != nil {
			return nil, err
		}
		out[name] = tenantBareName{host: holder.Host, serving: serving}
	}
	return out, nil
}

// withTenantBareNames hands a tenant's bare name to the website that holds
// it. The tenant's apex route moves to the perimeter listener the website is
// on (perimeterTenantListeners adds it while the name is held): the exact
// listener takes the name off the catch-all, so a redirect left there would
// never be reached. Once the website's proxy serves, the route keeps /sign-in
// alone, which always leads to the tenant's desktop and so to sign-in; until
// then it redirects as before, and the bare name never answers with nothing.
// It runs last: an approved website on the bare name is the tenant's most
// explicit word on it, over a home and over a site at www.
func withTenantBareNames(specs []kernelHTTPRouteSpec, names map[string]tenantBareName) {
	for name, bare := range names {
		for i := range specs {
			if specs[i].name != fmt.Sprintf("tenant-%s-apex", name) || specs[i].host != bare.host {
				continue
			}
			specs[i].gateway = PerimeterGatewayName
			specs[i].sectionName = perimeterListenerName(bare.host)
			if bare.serving {
				specs[i].rules = []gatewayv1.HTTPRouteRule{signInRedirectRule(desktopHost(bare.host))}
			}
		}
	}
}

// proxyServing reports whether the publishing proxy of a surface that holds a
// bare name has an available pod.
func (r *GatewayPlatformReconciler) proxyServing(ctx context.Context, holder *mainAddressClaim) (bool, error) {
	namespace, name := mainAddressProxyName(holder)
	proxy := &appsv1.Deployment{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, proxy); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return proxy.Status.AvailableReplicas > 0, nil
}

// desktopPresent reports whether this cluster ships a desktop at all: the
// profile the operator chart installs (admin-console.md §1.2). Without it
// there is no desktop anywhere, and nothing is redirected to one.
func desktopPresent(ctx context.Context, c client.Reader) bool {
	profile := &gentianov1alpha1.ComponentProfile{}
	return c.Get(ctx, client.ObjectKey{Name: DesktopProfileName}, profile) == nil
}

// desktopHost is where a tenant's desktop answers, desktop.<zone>
// (networking.md §3): the name the desktop profile exposes and the
// component reconciler routes. Not the platform tenant's, which is
// platformDesktopHost.
func desktopHost(zoneDomain string) string {
	return desktopSubdomain + "." + zoneDomain
}

// zonedTenantDomains are the tenants with a domain of their own -- one that
// is not the cluster's -- and those domains, index for index.
//
// A tenant on the cluster's domain itself, the user tenant of a
// single-tenancy cluster, has the kernel's listener and certificate, so it
// adds no apex route, no listener policy and no frame origin of its own.
func zonedTenantDomains(tenants []gentianov1alpha1.Tenant, kernelDomain, tenancyMode string) (domains, names []string) {
	for i := range tenants {
		if tenants[i].DeletionTimestamp != nil {
			continue
		}
		if d := tenants[i].EffectiveDomain(kernelDomain, tenancyMode); d != "" && !servedByKernelEdge(d, kernelDomain) {
			domains = append(domains, d)
			names = append(names, tenants[i].Name)
		}
	}
	return domains, names
}

// kernelFrontDoor is what the cluster's own first addresses do, which is the
// one thing about the kernel's routes that differs by tenancy mode.
//
//	multi   <kernel>          the concierge's address form (the platform
//	                          tenant publishes it; not routed here)
//	        www.<kernel>      -> <kernel>
//	        desktop.<kernel>  -> <kernel>
//	single  <kernel>/         -> the user tenant's desktop
//	        <kernel>/branding  still the concierge's: the cluster's brand,
//	                          which every desktop loads from the bare domain
//	        www.<kernel>      -> the user tenant's desktop
//	        desktop.<kernel>  the user tenant's desktop itself (its component)
//
// A multi-tenancy cluster whose claim names a tenant for the main address
// (main_address.go) changes nothing here: the website and the sign-in form
// share the bare domain's perimeter listener, the form steps back to the
// platform's paths and /sign-in, and www already leads to the bare domain.
//
// And on a single-tenancy cluster whose user tenant has a website on the
// main address (main_address.go), once that website's proxy is up:
//
//	<kernel>/         the website (its component's route)
//	<kernel>/sign-in  -> the user tenant's desktop, still
//	<kernel>/branding  still the concierge's
//	www.<kernel>      -> <kernel>, path kept
type kernelFrontDoor struct {
	single bool
	// userDesktop is the user tenant's desktop on a single-tenancy cluster:
	// desktop.<kernel>, or desktop.<its custom domain> when a TenantDomain
	// binds one. Empty until that tenant is Ready, and the bare domain is the
	// concierge's form until then: before that the desktop does not answer,
	// and a browser sent to a name that is not published yet remembers that
	// it is missing.
	userDesktop string
	// website says the user tenant's website is serving the main address:
	// approved for it, and its publishing proxy has a pod that answers. The
	// front page is then the website's and only /sign-in is sent on. Until
	// the proxy answers the front page still leads to the desktop, so the
	// main address never shows an error while a website is coming up.
	website bool
}

// kernelFrontDoorOf reads the front door off the tenants and the mode.
func kernelFrontDoorOf(tenants []gentianov1alpha1.Tenant, kernelDomain, kernelRealm, tenancyMode string) kernelFrontDoor {
	if gentianov1alpha1.NormalizeTenancyMode(tenancyMode) != gentianov1alpha1.TenancyModeSingle {
		return kernelFrontDoor{}
	}
	door := kernelFrontDoor{single: true}
	for i := range tenants {
		t := &tenants[i]
		if t.DeletionTimestamp != nil || tenantAdoptsKernelRealm(t, kernelRealm) ||
			t.Name != gentianov1alpha1.SingleUserTenantName || t.Status.Phase != gentianov1alpha1.TenantPhaseReady {
			continue
		}
		if domain := t.EffectiveDomain(kernelDomain, tenancyMode); domain != "" {
			door.userDesktop = desktopHost(domain)
		}
	}
	return door
}

func kernelHTTPRouteSpecs(
	kernelDomain string,
	tenantEffectiveDomains []string,
	signInFramers []string,
	tenantNames []string,
	consoles kernelConsoles,
	cluster string,
	kernelZoneReady bool,
	desktop bool,
	door kernelFrontDoor,
) []kernelHTTPRouteSpec {
	idHost := fmt.Sprintf("id.%s", kernelDomain)

	kcService := keycloakHTTPServiceName()
	kcPort := int32(keycloakHTTPPort)

	idFilters := keycloakGatewayResponseFilters(signInFramers)
	specs := []kernelHTTPRouteSpec{
		// The identity provider is a kernel-owned perimeter surface: no
		// session, because it is the issuer, and a path allowlist, because it
		// is public. Realm endpoints and the theme assets they load are the
		// whole of it; the master realm is refused by name, and the
		// administration console is a route of its own on this same hostname
		// behind the kernel session (networking.md §3).
		{
			name:        kernelRouteKeycloakIDP,
			host:        idHost,
			gateway:     PerimeterGatewayName,
			sectionName: perimeterIDListenerName,
			rules: []gatewayv1.HTTPRouteRule{
				kernelBackendRulePrefixNS(kcService, identityNamespace, kcPort, "/auth/realms/", idFilters...),
				kernelBackendRulePrefixNS(kcService, identityNamespace, kcPort, "/auth/resources/", idFilters...),
			},
			policy: keycloakProxyBackendTrafficPolicySpec(),
		},
		// What id.<kernel> refuses, as a route: these prefixes are more
		// specific than the allow above, so Gateway API ranks them first, and
		// the policy on them denies every caller. A refusal that is an object
		// can be read, listed and tested; an absence cannot.
		{
			name:        kernelRouteKeycloakRefused,
			host:        idHost,
			gateway:     PerimeterGatewayName,
			sectionName: perimeterIDListenerName,
			rules: []gatewayv1.HTTPRouteRule{
				kernelBackendRulePrefixNS(kcService, identityNamespace, kcPort, "/auth/realms/master/"),
				// The activation-link endpoint the platform's Keycloak extension
				// adds to every realm. Only the director and the installer call
				// it, both from inside the cluster; it refuses a caller without
				// manage-users anyway, and the perimeter refuses it as well.
				kernelBackendRuleNS(kcService, identityNamespace, kcPort,
					pathMatch(gatewayv1.PathMatchRegularExpression, `/auth/realms/[^/]+/gentian-activation(/.*)?`)),
			},
			securityPolicy: map[string]interface{}{
				"authorization": map[string]interface{}{"defaultAction": "Deny"},
			},
		},
	}
	clusterObject := "cluster:" + cluster
	if kernelZoneReady {
		// Keycloak's administration, on the SAME hostname that issues the
		// tokens, behind the kernel session.
		//
		// It had a hostname of its own, id-admin.<kernel>, which is the shape
		// every other kernel UI has. Keycloak cannot serve it that way: with
		// KC_HOSTNAME and KC_HOSTNAME_ADMIN different, the console takes a
		// token stamped with the issuer's hostname and calls the Admin REST
		// API on the admin hostname, which refuses it, and the console never
		// finishes loading. Upstream closed that as not planned
		// (keycloak/keycloak#42264), so it is a constraint and not a bug to
		// wait out. One hostname carrying two classes of route, told apart by
		// path, is the only shape that works.
		specs = append(specs, kernelHTTPRouteSpec{
			name:        kernelRouteKeycloakAdmin,
			host:        idHost,
			gateway:     PerimeterGatewayName,
			sectionName: perimeterIDListenerName,
			rules: []gatewayv1.HTTPRouteRule{
				kernelBackendRulePrefixNS(kcService, identityNamespace, kcPort, "/auth/admin/",
					kernelConsoleFrameFilters(kernelDomain)...),
				// The zone's code flow lands on /oauth2/callback: the OIDC
				// filter answers it, but only on a path the route carries.
				kernelBackendRulePrefixNS(kcService, identityNamespace, kcPort, edgeOAuth2Prefix),
			},
			policy: keycloakProxyBackendTrafficPolicySpec(),
			// The bearer on this route is the console's own. Keep it; do not
			// replace it.
			//
			// Keycloak's administration console runs its own code flow inside
			// the page and calls the Admin REST API with the token that flow
			// produced. Stripping Authorization -- what every other kernel
			// route wants, so a backend gets identity headers instead of a
			// token it has no use for -- answered 401 and left the console on
			// its spinner. Forwarding the EDGE's token instead answered "Token
			// issued for an application that is not the admin console", which
			// is true: it was minted for the zone's client. The console needs
			// neither, only to be left alone.
			authz: &routeAuthz{relation: "can_configure", object: clusterObject, keepClientToken: true},
		})
	}
	// The desktop is the tenant's own component, routed where it runs
	// (tenant-<t>): desktop.<zone> for a tenant, platform.<kernel> for the
	// platform tenant.
	//
	// The cluster's bare domain is the first thing anybody typing the
	// cluster's address meets, before any session, and what it does depends
	// on how many user tenants the cluster is for.
	//
	// Multi-tenancy: it is a perimeter surface -- the concierge, a component
	// of the platform tenant, published from that tenant's DMZ on a listener
	// of the perimeter Gateway (networking.md §1) -- and is not routed here at
	// all. www.<kernel> and desktop.<kernel> are the other names people type,
	// and both are sent to it. desktop.<kernel> is nobody's desktop there: it
	// is a tenant's desktop address with the tenant left out, and it lands
	// on the form that asks who is asking.
	//
	// Single-tenancy: there is one user tenant and so nothing to ask. The
	// bare domain's front page and www are sent to its desktop, once it is
	// Ready, and desktop.<kernel> is that desktop -- routed by the tenant's
	// component, so it is not claimed here. The concierge stays published on
	// the bare domain underneath, because the cluster's brand is served from
	// there (/branding/) to every desktop; only the paths a person lands on,
	// / and the form's /sign-in, are sent on. Those two are more specific than
	// the concierge's whole-host route on the same listener, so they win.
	// With a website on the main address the bare domain is the one name
	// for it: www leads there, path kept, as it does on a multi-tenancy
	// cluster. The website cannot take /sign-in: that redirect is the
	// kernel's and more specific than the website's whole-host route.
	frontDoor := kernelDomain
	bareDomainRule := frontPageRedirectRule
	if door.single && door.userDesktop != "" {
		if door.website {
			bareDomainRule = signInRedirectRule
		} else {
			frontDoor = door.userDesktop
		}
	}
	specs = append(specs, kernelHTTPRouteSpec{
		name:        kernelRouteWWWRedirect,
		host:        "www." + kernelDomain,
		sectionName: wildcardListenerName,
		rules:       []gatewayv1.HTTPRouteRule{hostRedirectRule(frontDoor)},
	})
	switch {
	case !door.single:
		specs = append(specs, kernelHTTPRouteSpec{
			name:        kernelRouteDesktopRedirect,
			host:        desktopHost(kernelDomain),
			sectionName: wildcardListenerName,
			rules:       []gatewayv1.HTTPRouteRule{hostRedirectRule(kernelDomain)},
		})
	case door.userDesktop != "":
		specs = append(specs,
			kernelHTTPRouteSpec{
				name:        kernelRouteApexPerimeterRedirect,
				host:        kernelDomain,
				gateway:     PerimeterGatewayName,
				sectionName: perimeterListenerName(kernelDomain),
				rules:       []gatewayv1.HTTPRouteRule{bareDomainRule(door.userDesktop)},
			},
			// Where nothing is published on the bare domain, it has no
			// listener on the perimeter and arrives on the catch-all.
			kernelHTTPRouteSpec{
				name:        kernelRouteApexRedirect,
				host:        kernelDomain,
				sectionName: wildcardListenerName,
				rules:       []gatewayv1.HTTPRouteRule{bareDomainRule(door.userDesktop)},
			})
	}
	// A tenant's apex likewise sends the browser to the tenant's own desktop.
	// The apex is published with the tenant either way (it is the tenant's
	// name), so the redirect is what makes it answer. Not the platform
	// tenant's: platform.<kernel> is its desktop, not a name beside it.
	if desktop {
		for i, domain := range tenantEffectiveDomains {
			if i >= len(tenantNames) {
				break
			}
			if domain == platformDesktopHost(kernelDomain) {
				continue
			}
			spec := kernelHTTPRouteSpec{
				name:        fmt.Sprintf("tenant-%s-apex", tenantNames[i]),
				host:        domain,
				sectionName: wildcardListenerName,
				rules:       []gatewayv1.HTTPRouteRule{hostRedirectRule(desktopHost(domain))},
			}
			// A domain of the tenant's own has a listener of its own on the
			// perimeter, with the certificate that names its bare name; the
			// catch-all would answer it with the cluster's.
			if ownDomainApex(domain, kernelDomain) {
				spec.gateway = PerimeterGatewayName
				spec.sectionName = perimeterListenerName(domain)
			}
			specs = append(specs, spec)
		}
	}
	specs = append(specs,
		kernelHTTPRouteSpec{
			// Plaintext :80 -> https, bound to the http-redirect listener only.
			name:        kernelRouteHTTPRedirect,
			gateway:     PerimeterGatewayName,
			sectionName: httpRedirectListenerName,
			rules:       []gatewayv1.HTTPRouteRule{kernelHTTPSRedirectRule()},
		},
	)
	// The kernel UIs: "hidden" means behind a session with a platform role,
	// not an internal hostname, and each tool's own login is the second
	// factor (networking.md §3). No zone, no route: never an open one.
	if kernelZoneReady {
		specs = append(specs, kernelHTTPRouteSpec{
			name:        kernelRouteArgoCD,
			host:        fmt.Sprintf("argocd.%s", kernelDomain),
			sectionName: wildcardListenerName,
			rules: []gatewayv1.HTTPRouteRule{
				kernelBackendRuleCrossNamespace(argocdServerServiceName, argocdNamespace, argocdServerHTTPSPort,
					kernelConsoleFrameFilters(kernelDomain)...),
			},
			authz: &routeAuthz{relation: "can_configure", object: clusterObject},
		})
		// The cluster as Kubernetes sees it: for who runs the cluster, its
		// administrators and its service administrators, and not for who
		// reads or approves (the tile asks the same). A route the operator owns is the one that gets a tunnel hostname and a DNS
		// record; only where the layout has an observability namespace, since
		// a route to a Service that does not exist would still claim the host.
		if observabilityNamespace != "" {
			specs = append(specs, kernelHTTPRouteSpec{
				name:        kernelRouteHeadlamp,
				host:        fmt.Sprintf("headlamp.%s", kernelDomain),
				sectionName: wildcardListenerName,
				rules: []gatewayv1.HTTPRouteRule{
					kernelBackendRuleCrossNamespace(headlampServiceName, observabilityNamespace, 80,
						kernelConsoleFrameFilters(kernelDomain)...),
				},
				authz: &routeAuthz{relation: "can_open_kernel_tools", object: clusterObject},
			})
		}
		// The platform's metrics dashboards (Grafana) at monitoring.<kernel>,
		// a name for the function rather than the product, so a tenant's own
		// Grafana keeps its name. Where the claim switches monitoring on
		// (monitoring.enabled; clusterMonitoringEnabled): for whoever may
		// audit the cluster -- its administrators, its security officers and
		// its auditors -- with Grafana's own kernel-realm sign-in as the
		// second step, like the consoles above.
		if consoles.grafana && observabilityNamespace != "" {
			specs = append(specs, kernelHTTPRouteSpec{
				name:        kernelRouteGrafana,
				host:        fmt.Sprintf("monitoring.%s", kernelDomain),
				sectionName: wildcardListenerName,
				rules: []gatewayv1.HTTPRouteRule{
					kernelBackendRuleCrossNamespace(grafanaServiceName, observabilityNamespace, 80,
						kernelConsoleFrameFilters(kernelDomain)...),
				},
				authz: &routeAuthz{relation: "can_audit", object: clusterObject},
			})
		}
	}
	// The model gateway's console (LiteLLM's: models, keys, spend), for
	// platform administrators and only where the claim switches it on
	// (llm.console.enabled, off by default; clusterLLMConsoleRouted). A
	// system service has no public route, and nothing the platform does needs
	// this one: apps and the desktop reach the gateway inside the cluster,
	// and so does the operator. Tenants get no route of their own either way
	// (docs/concepts/llms.md).
	//
	// Only once the kernel zone exists, like the other consoles: before it
	// there is no session to put the route behind, and a console that is not
	// routed is the safe way to be early.
	if consoles.llm && kernelZoneReady {
		specs = append(specs, kernelHTTPRouteSpec{
			name:        kernelRouteLiteLLM,
			host:        fmt.Sprintf("llm.%s", kernelDomain),
			sectionName: wildcardListenerName,
			rules: []gatewayv1.HTTPRouteRule{
				// The LLM namespace, not the services one. servicesNamespace is
				// the edge on v5, so this route pointed at a litellm-proxy that
				// was never there -- and a route whose backend does not resolve
				// answers 503 on a host that looks configured.
				kernelBackendRulePrefixNS(litellmProxyServiceName, llmNamespace, litellmProxyPort, "/",
					kernelConsoleFrameFilters(kernelDomain)...),
			},
			// Behind the kernel session, and for whoever may configure the
			// cluster, like every other kernel console. It had no question
			// at all: a route on the authenticated Gateway with a backend
			// and no authz gets no session policy, so the console and its
			// API answered anyone who knew the hostname, with only LiteLLM's
			// own key check between the internet and the model gateway.
			//
			// The bearer on this route is the console's own, as on the
			// identity provider's: the page signs in to LiteLLM and sends
			// the key that sign-in gave it in the Authorization header of
			// every call. The edge putting the session's token there instead
			// left the console signed in to nothing. Kept, so no token of the
			// platform's reaches LiteLLM: the session is proved to the
			// bouncer by its ID token in a header the bouncer removes.
			authz: &routeAuthz{relation: "can_configure", object: clusterObject, keepClientToken: true},
		})
	}
	return specs
}

// kernelBackendRuleNS routes one match to one Service, optionally cross-namespace.
//
// The prefix and exact variants below were full copies of this, differing in
// which path matcher they called.
func kernelBackendRuleNS(serviceName, namespace string, port int32, match gatewayv1.HTTPRouteMatch, filters ...gatewayv1.HTTPRouteFilter) gatewayv1.HTTPRouteRule {
	p := gatewayv1.PortNumber(port)
	ref := gatewayv1.BackendObjectReference{
		Name: gatewayv1.ObjectName(serviceName),
		Port: &p,
	}
	if namespace != "" {
		ns := gatewayv1.Namespace(namespace)
		ref.Namespace = &ns
	}
	rule := gatewayv1.HTTPRouteRule{
		Matches: []gatewayv1.HTTPRouteMatch{match},
		BackendRefs: []gatewayv1.HTTPBackendRef{
			{BackendRef: gatewayv1.BackendRef{BackendObjectReference: ref}},
		},
	}
	if len(filters) > 0 {
		rule.Filters = filters
	}
	return rule
}

func kernelBackendRulePrefixNS(serviceName, namespace string, port int32, prefix string, filters ...gatewayv1.HTTPRouteFilter) gatewayv1.HTTPRouteRule {
	return kernelBackendRuleNS(serviceName, namespace, port, pathPrefixMatch(prefix), filters...)
}

// kernelConsoleFrameFilters lets the platform's desktop open a kernel console
// in a window, and nothing else frame one.
//
// Each console defends itself against being framed, which is right against a
// stranger and wrong here: the tile is how a platform administrator is meant
// to reach it. Argo CD is the strict one -- x-frame-options: sameorigin, which
// it cannot be told to drop, because an empty setting falls back to the
// default.
//
// So the Gateway decides, for every kernel host the same way: the header that
// cannot express an exception is removed, and the one that can names the
// platform's desktop. Not the kernel domain as a whole. That named every host
// under it, which on a cluster whose tenants are under the cluster's domain is
// every tenant's every app, and a page of any of them could then put the
// cluster's administration in a frame under a button of its own.
func kernelConsoleFrameFilters(kernelDomain string) []gatewayv1.HTTPRouteFilter {
	if kernelDomain == "" {
		return nil
	}
	return frameAncestorsFilters([]string{platformDesktopHost(kernelDomain)})
}

// frameAncestorsFilters is the frame policy of a route: the page itself and
// the named hosts may frame it, and nobody else. X-Frame-Options goes because
// it cannot name an exception, and the backend's own Content-Security-Policy
// is replaced because the edge, which knows where the desktop is, is the one
// place that can say who the framer may be.
func frameAncestorsFilters(hosts []string) []gatewayv1.HTTPRouteFilter {
	value := "frame-ancestors 'self'"
	for _, h := range hosts {
		if h != "" {
			value += " https://" + h
		}
	}
	return []gatewayv1.HTTPRouteFilter{{
		Type: gatewayv1.HTTPRouteFilterResponseHeaderModifier,
		ResponseHeaderModifier: &gatewayv1.HTTPHeaderFilter{
			Remove: []string{"X-Frame-Options"},
			Set:    []gatewayv1.HTTPHeader{{Name: "Content-Security-Policy", Value: value}},
		},
	}}
}

func kernelBackendRuleCrossNamespace(serviceName, namespace string, port int32, filters ...gatewayv1.HTTPRouteFilter) gatewayv1.HTTPRouteRule {
	p := gatewayv1.PortNumber(port)
	ns := gatewayv1.Namespace(namespace)
	return gatewayv1.HTTPRouteRule{
		Filters: filters,
		Matches: []gatewayv1.HTTPRouteMatch{pathPrefixMatch("/")},
		BackendRefs: []gatewayv1.HTTPBackendRef{
			{
				BackendRef: gatewayv1.BackendRef{
					BackendObjectReference: gatewayv1.BackendObjectReference{
						Name:      gatewayv1.ObjectName(serviceName),
						Namespace: &ns,
						Port:      &p,
					},
				},
			},
		},
	}
}

// ensureRouteReferenceGrant lets the kernel gateway's HTTPRoutes, which live in
// the services namespace, reference Services in ns.
//
// This was two functions — one for argocd, one for platform-kernel — identical
// for forty lines apart from the namespace they targeted. Which is exactly the
// shape that goes wrong quietly: a change to the grant made in one and not the
// other leaves half the kernel's routes unable to resolve their backend, and the
// symptom is a 500 from the gateway rather than anything naming a ReferenceGrant.
// kernelRouteGrantNamespaces are the namespaces that grant the kernel routes
// their backends. A route lives beside the Gateway; the Services it points at
// live where their own function does, so each of those namespaces grants the
// reference. Deduplicated: two functions may be given one namespace.
//
// The model gateway's namespace only while its console is routed: it exists
// only on a cluster that serves models, and without the grant Envoy Gateway
// refuses the route's backend and answers every request with a 500.
func kernelRouteGrantNamespaces(consoles kernelConsoles) []string {
	namespaces := []string{argocdNamespace, identityNamespace, servicesNamespace, observabilityNamespace}
	if consoles.llm {
		namespaces = append(namespaces, llmNamespace)
	}
	return dedupe(namespaces...)
}

func (r *GatewayPlatformReconciler) ensureRouteReferenceGrant(ctx context.Context, ns string) error {
	spec := map[string]interface{}{
		"from": []interface{}{
			map[string]interface{}{
				"group":     gatewayv1.GroupName,
				"kind":      "HTTPRoute",
				"namespace": servicesNamespace,
			},
		},
		"to": []interface{}{
			map[string]interface{}{
				"group": "",
				"kind":  "Service",
			},
		},
	}
	desired := &unstructured.Unstructured{}
	desired.SetGroupVersionKind(referenceGrantGVK)
	desired.SetName("allow-kernel-gateway-routes")
	desired.SetNamespace(ns)
	desired.SetLabels(map[string]string{
		managedByLabel: managedByValue,
	})
	if err := unstructured.SetNestedField(desired.Object, spec, "spec"); err != nil {
		return err
	}

	return ensureSpec(ctx, r.Client, desired)
}

// kernelHTTPSRedirectRule sends any plaintext request straight to https on the
// same host and path.
//
// 301 (permanent) is the industry-standard status for http->https: it is
// cacheable, and it is what HSTS preload and every scanner expects. Gateway API
// permits only 301 or 302 here, so 308 — which would additionally preserve the
// request method — is not available; that is immaterial in practice because the
// requests reaching :80 are browsers issuing GET on a bare hostname.
//
// Hostname is deliberately not set, so the requested host is preserved and one
// rule covers apex, wildcard and tenant domains.
func kernelHTTPSRedirectRule() gatewayv1.HTTPRouteRule {
	scheme := "https"
	status := 301
	port := gatewayv1.PortNumber(443)
	return gatewayv1.HTTPRouteRule{
		Matches: []gatewayv1.HTTPRouteMatch{pathPrefixMatch("/")},
		Filters: []gatewayv1.HTTPRouteFilter{
			{
				Type: gatewayv1.HTTPRouteFilterRequestRedirect,
				RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
					Scheme:     &scheme,
					Port:       &port,
					StatusCode: &status,
				},
			},
		},
	}
}

// hostRedirectRule sends every request on a host to another host, keeping
// path and query: a redirect that replaced them dropped whatever traveled on
// the request, which is why the portal used to be served on these names
// rather than redirected. Nothing travels on them now -- the session is in
// cookies on the zone's domain -- so an alias by redirect loses nothing.
func hostRedirectRule(target string) gatewayv1.HTTPRouteRule {
	scheme := "https"
	status := 302
	port := gatewayv1.PortNumber(443)
	host := gatewayv1.PreciseHostname(target)
	return gatewayv1.HTTPRouteRule{
		Matches: []gatewayv1.HTTPRouteMatch{pathPrefixMatch("/")},
		Filters: []gatewayv1.HTTPRouteFilter{
			{
				Type: gatewayv1.HTTPRouteFilterRequestRedirect,
				RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
					Scheme:     &scheme,
					Hostname:   &host,
					Port:       &port,
					StatusCode: &status,
				},
			},
		},
	}
}

// tenantHomes are the tenants that send their people somewhere other than
// their desktop (spec.signUp.home), by name. A home that is not an https
// address of the shape the CRD admits is no home: the tenant's apex and
// desktop stay as for any tenant.
func tenantHomes(tenants []gentianov1alpha1.Tenant) map[string]string {
	homes := map[string]string{}
	for i := range tenants {
		if tenants[i].DeletionTimestamp != nil {
			continue
		}
		home := tenants[i].SignUpHome()
		if _, ok := urlRedirectRule(home); home != "" && ok {
			homes[tenants[i].Name] = home
		}
	}
	return homes
}

// tenantWWW are the tenants that publish a public site at www.<their zone>,
// by name, with that host.
//
// The bare name then leads to the site rather than to the desktop: whoever
// types acme.com is looking for Acme, not for its sign-in. It is derived from
// what the tenant's approver already published, so it needs no setting, and
// it ends with the publication -- an approval that has expired leads back to
// the desktop. A home the tenant set (spec.signUp.home) is a choice and wins
// over it (withTenantHomes runs after).
func tenantWWW(tenants []gentianov1alpha1.Tenant, profiles map[string]*gentianov1alpha1.ComponentProfile, kernelDomain, tenancyMode, kernelRealm string, now time.Time) map[string]string {
	out := map[string]string{}
	for i := range tenants {
		tenant := &tenants[i]
		if tenant.DeletionTimestamp != nil {
			continue
		}
		zone := zoneNamesOf(tenant, kernelDomain, tenancyMode, kernelRealm)
		www := "www." + zone.domain
		for j := range tenant.Spec.Exposures {
			e := &tenant.Spec.Exposures[j]
			if e.ExpiresAt != nil && !now.Before(e.ExpiresAt.Time) {
				continue
			}
			if publishedHost(e, profiles, zone, kernelDomain) == www {
				out[tenant.Name] = www
				break
			}
		}
	}
	return out
}

// withTenantWWW points the apex of a tenant with a site at www there instead
// of at its desktop, path and query kept.
func withTenantWWW(specs []kernelHTTPRouteSpec, www map[string]string) {
	for name, host := range www {
		for i := range specs {
			if specs[i].name == fmt.Sprintf("tenant-%s-apex", name) {
				specs[i].rules = []gatewayv1.HTTPRouteRule{hostRedirectRule(host)}
			}
		}
	}
}

// withTenantHomes points the apex of a tenant with a home at that home
// instead of at its desktop.
func withTenantHomes(specs []kernelHTTPRouteSpec, homes map[string]string) {
	for name, home := range homes {
		rule, ok := urlRedirectRule(home)
		if !ok {
			continue
		}
		for i := range specs {
			if specs[i].name == fmt.Sprintf("tenant-%s-apex", name) {
				specs[i].rules = []gatewayv1.HTTPRouteRule{rule}
			}
		}
	}
}

// urlRedirectRule sends every path of a host to one https address: its
// host, port and path, the request's path dropped.
func urlRedirectRule(target string) (gatewayv1.HTTPRouteRule, bool) {
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return gatewayv1.HTTPRouteRule{}, false
	}
	rule := hostRedirectRule(u.Hostname())
	redirect := rule.Filters[0].RequestRedirect
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return gatewayv1.HTTPRouteRule{}, false
		}
		port := gatewayv1.PortNumber(n)
		redirect.Port = &port
	}
	path := u.Path
	if path == "" {
		path = "/"
	}
	redirect.Path = &gatewayv1.HTTPPathModifier{Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: &path}
	return rule, true
}

// frontPageRedirectRule sends the bare domain's front page to a desktop: the
// root, and the concierge's form under /sign-in, each to the desktop's root.
// Nothing else on the host is touched -- the brand under /branding/ is the
// concierge's to serve.
func frontPageRedirectRule(desktop string) gatewayv1.HTTPRouteRule {
	return desktopRedirectRule(desktop,
		pathMatch(gatewayv1.PathMatchExact, "/"),
		pathPrefixMatch(mainAddressSignInPrefix))
}

// signInRedirectRule is what is left of that redirect while a website holds
// the main address: /sign-in alone, which always leads to the desktop and so
// to sign-in, whatever the website does.
func signInRedirectRule(desktop string) gatewayv1.HTTPRouteRule {
	return desktopRedirectRule(desktop, pathPrefixMatch(mainAddressSignInPrefix))
}

func desktopRedirectRule(desktop string, matches ...gatewayv1.HTTPRouteMatch) gatewayv1.HTTPRouteRule {
	scheme := "https"
	status := 302
	port := gatewayv1.PortNumber(443)
	host := gatewayv1.PreciseHostname(desktop)
	root := "/"
	return gatewayv1.HTTPRouteRule{
		Matches: matches,
		Filters: []gatewayv1.HTTPRouteFilter{{
			Type: gatewayv1.HTTPRouteFilterRequestRedirect,
			RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
				Scheme:     &scheme,
				Hostname:   &host,
				Port:       &port,
				StatusCode: &status,
				Path: &gatewayv1.HTTPPathModifier{
					Type:            gatewayv1.FullPathHTTPPathModifier,
					ReplaceFullPath: &root,
				},
			},
		}},
	}
}

func keycloakProxyBackendTrafficPolicySpec() map[string]interface{} {
	return map[string]interface{}{
		"targetRefs": []interface{}{
			map[string]interface{}{
				"group": "gateway.networking.k8s.io",
				"kind":  "HTTPRoute",
			},
		},
		"connection": map[string]interface{}{
			"bufferLimit": "128k",
		},
	}
}

// keycloakRealmBackendTrafficPolicySpec is the policy of the identity
// provider's public route: the proxy's, and a limit on how fast one client
// address may post to a sign-in page (edge_rate_limit.go). Pages, their
// assets and the token endpoint are not limited.
func keycloakRealmBackendTrafficPolicySpec(clientAddressHeader string) map[string]interface{} {
	spec := keycloakProxyBackendTrafficPolicySpec()
	if limit := edgeSignInRateLimit(keycloakSignInPostPattern, clientAddressHeader); limit != nil {
		spec["rateLimit"] = limit
	}
	return spec
}

// keycloakAdminBackendTrafficPolicySpec is the policy of the identity
// provider's administration route: the proxy's, and the allowance of a route
// behind a session (edge_rate_limit.go), and its sign-in restart
// (edge_sign_in_restart.go). The route is on the perimeter Gateway, so it
// does not inherit the authenticated Gateway's.
func keycloakAdminBackendTrafficPolicySpec(clientAddressHeader string) map[string]interface{} {
	spec := keycloakProxyBackendTrafficPolicySpec()
	if limit := edgeSessionRateLimit(clientAddressHeader); limit != nil {
		spec["rateLimit"] = limit
	}
	spec["responseOverride"] = edgeSignInRestart()
	return spec
}

func escapedSlashesKeepUnchangedClientTrafficPolicySpec() map[string]interface{} {
	return map[string]interface{}{
		"path": map[string]interface{}{
			// WOPI/WebSocket URLs may embed encoded paths (%3A, %2F, …).
			// Envoy default normalization rejects them with path_normalization_failed.
			"escapedSlashesAction": "KeepUnchanged",
		},
	}
}

func buildKernelHTTPRoute(spec kernelHTTPRouteSpec) *gatewayv1.HTTPRoute {
	gateway := spec.gateway
	if gateway == "" {
		gateway = AuthenticatedGatewayName
	}
	parentRef := gatewayParentRef(gateway)
	if spec.sectionName != "" {
		s := gatewayv1.SectionName(spec.sectionName)
		parentRef.SectionName = &s
	}

	// An empty Hostnames list matches every host, which is what the :80
	// redirect needs. Emitting []Hostname{""} instead would be rejected.
	var hostnames []gatewayv1.Hostname
	if spec.host != "" {
		hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(spec.host)}
	}

	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      spec.name,
			Namespace: servicesNamespace,
			Labels: map[string]string{
				managedByLabel:        managedByValue,
				gatewayComponentLabel: gatewayComponentKernel,
			},
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{
				ParentRefs: []gatewayv1.ParentReference{
					parentRef,
				},
			},
			Hostnames: hostnames,
			Rules:     spec.rules,
		},
	}
}

var clientTrafficPolicyGVK = schema.GroupVersionKind{
	Group:   "gateway.envoyproxy.io",
	Version: "v1alpha1",
	Kind:    "ClientTrafficPolicy",
}

func (r *GatewayPlatformReconciler) ensureKernelClientTrafficPolicy(ctx context.Context, spec kernelHTTPRouteSpec) error {
	if spec.clientPolicy == nil {
		return nil
	}
	return r.ensureKernelClientTrafficPolicyNamed(ctx, spec.name, wildcardListenerName, spec.clientPolicy)
}

func kernelClientTrafficPolicyName(policyName string) string {
	return fmt.Sprintf("ctp-%s", policyName)
}

func (r *GatewayPlatformReconciler) ensureKernelClientTrafficPolicyNamed(
	ctx context.Context,
	policyName, sectionName string,
	clientPolicy map[string]interface{},
) error {
	policySpec := withEdgeProxyProtocol(cloneMap(clientPolicy), edgeProxyProtocol(ctx, r.Client))
	attachKernelClientTrafficPolicyTarget(policySpec, sectionName)

	desired := &unstructured.Unstructured{}
	desired.SetGroupVersionKind(clientTrafficPolicyGVK)
	desired.SetName(kernelClientTrafficPolicyName(policyName))
	desired.SetNamespace(servicesNamespace)
	desired.SetLabels(map[string]string{
		managedByLabel:        managedByValue,
		gatewayComponentLabel: gatewayComponentKernel,
	})
	if err := unstructured.SetNestedField(desired.Object, policySpec, "spec"); err != nil {
		return err
	}

	return ensureSpec(ctx, r.Client, desired)
}

func attachKernelClientTrafficPolicyTarget(spec map[string]interface{}, sectionName string) {
	spec["targetRefs"] = []interface{}{
		map[string]interface{}{
			"group":       gatewayv1.GroupName,
			"kind":        "Gateway",
			"name":        AuthenticatedGatewayName,
			"sectionName": sectionName,
		},
	}
}

// ensureKernelBackendTrafficPolicy is a kernel route's own policy. It
// replaces the Gateway's, so it carries the stream limit too.
func (r *GatewayPlatformReconciler) ensureKernelBackendTrafficPolicy(ctx context.Context, spec kernelHTTPRouteSpec, streamDuration string) error {
	if spec.policy == nil {
		return nil
	}
	policySpec := withMaxStreamDuration(spec.policy, streamDuration)
	attachBackendTrafficPolicyTarget(policySpec, spec.name)
	return r.ensureKernelBackendTrafficPolicyNamed(ctx, fmt.Sprintf("btp-%s", spec.name), policySpec)
}

func (r *GatewayPlatformReconciler) ensureKernelBackendTrafficPolicyNamed(
	ctx context.Context, name string, policySpec map[string]interface{},
) error {
	desired := &unstructured.Unstructured{}
	desired.SetGroupVersionKind(backendTrafficPolicyGVK)
	desired.SetName(name)
	desired.SetNamespace(servicesNamespace)
	desired.SetLabels(map[string]string{
		managedByLabel:        managedByValue,
		gatewayComponentLabel: gatewayComponentKernel,
	})
	if err := unstructured.SetNestedField(desired.Object, policySpec, "spec"); err != nil {
		return err
	}

	return ensureSpec(ctx, r.Client, desired)
}

func kernelKeycloakHTTPRouteName() string {
	return kernelRouteKeycloakIDP
}

func cloneMap(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// dedupe returns the distinct namespaces, in order. Two functions may be
// given one namespace (GENTIAN_NS_*), and a grant applied twice is a conflict.
func dedupe(ns ...string) []string {
	seen := make(map[string]bool, len(ns))
	out := make([]string, 0, len(ns))
	for _, n := range ns {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}
