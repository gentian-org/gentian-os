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
	"regexp"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// The redirect without a session (ExposureSpec.RedirectWithoutSession).
//
// An app hands out links to its guest pages on its own host, which is behind
// sign-in. A guest who opens one would meet the realm's sign-in page, because
// the OAuth2 filter answers a request without a session before anything else
// sees it. So, while the perimeter entry that publishes those pages is live,
// the gateway entry's host gets two things for each redirected path:
//
//   - on the entry's own route, a rule for the path that matches only a
//     request carrying a session cookie of the zone. It is a rule of that
//     route, so the route's policy -- the session and the bouncer -- applies
//     to it as to every other: a person who is signed in stays and is
//     themselves, and a cookie that is no session is sent to sign in.
//   - a route of its own, with no policy, that answers a page load (GET or
//     HEAD) of the path with a redirect to the same path and query on the
//     perimeter entry's host. It has no backend: it reaches nothing and
//     grants nothing, and it is no line of the bouncer's table.
//
// Both match a GET or HEAD of the path. Gateway API ranks the rule with a
// header match above the redirect, and both above the entry's own rule for
// "/", by the longer path. Any other method of the path meets that rule for
// "/" and its session, as before. Which of the two a
// request meets decides only where the browser is sent; what it may do there
// is decided where it lands.

// guestRedirectRouteLabel marks a component's redirect routes, so the ones
// no live entry asks for any more can be found and removed.
const guestRedirectRouteLabel = "gentianos.io/guest-redirect"

// guestRedirect is one live redirect: from a gateway entry's paths to a
// perimeter entry's host.
type guestRedirect struct {
	// entry is the perimeter entry that publishes the paths.
	entry string
	// host is that entry's public host.
	host string
	// paths are the redirected prefixes, sorted.
	paths []string
}

// guestRedirectsFor are the live redirects of a component, by the name of
// the gateway entry they leave from.
func (r *ComponentReconciler) guestRedirectsFor(
	ctx context.Context, comp *gentianov1alpha1.Component,
	profile *gentianov1alpha1.ComponentProfile, tenant *gentianov1alpha1.Tenant, zone edgeZone,
) (map[string][]guestRedirect, error) {
	asks := false
	for i := range profile.Spec.Expose {
		asks = asks || profile.Spec.Expose[i].RedirectWithoutSession != nil
	}
	if !asks || len(comp.Spec.Exposures) == 0 {
		return nil, nil
	}
	main, err := r.mainAddressFor(ctx, comp, profile, tenant)
	if err != nil {
		return nil, err
	}
	return guestRedirectsOf(profile, livePerimeterExposures(comp, profile, zone, time.Now(), main)), nil
}

// guestRedirectsOf picks, from the live perimeter surfaces, the redirects the
// platform serves: from a gateway entry of the same profile behind the zone's
// session, to a public entry that passes no credential, for paths that entry
// publishes. Anything else is left out rather than half served.
func guestRedirectsOf(profile *gentianov1alpha1.ComponentProfile, live []perimeterEnablement) map[string][]guestRedirect {
	gateway := map[string]bool{}
	for i := range profile.Spec.Expose {
		e := &profile.Spec.Expose[i]
		if e.Surface == gentianov1alpha1.SurfaceGateway && e.AuthMode == gentianov1alpha1.AuthModeOIDC {
			gateway[e.Name] = true
		}
	}
	out := map[string][]guestRedirect{}
	for i := range live {
		p := &live[i]
		want := p.spec.RedirectWithoutSession
		if want == nil || p.inside || p.website || p.spec.AuthMode != gentianov1alpha1.AuthModeNone || !gateway[want.From] {
			continue
		}
		published := perimeterPrefixes(p.spec)
		var paths []string
		for _, path := range want.Paths {
			if guestPathPublished(path, published) {
				paths = append(paths, path)
			}
		}
		if len(paths) == 0 {
			continue
		}
		sort.Strings(paths)
		out[want.From] = append(out[want.From], guestRedirect{entry: p.spec.Name, host: p.host, paths: paths})
	}
	for from := range out {
		sort.Slice(out[from], func(i, j int) bool { return out[from][i].entry < out[from][j].entry })
	}
	return out
}

// guestPathPublished reports a path that lies within one of the prefixes an
// entry publishes, and is a path the redirect can name as it is.
func guestPathPublished(path string, published []string) bool {
	if !guestRedirectPath.MatchString(path) || strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") {
		return false
	}
	for _, prefix := range published {
		if pathWithin(path, prefix) {
			return true
		}
	}
	return false
}

var guestRedirectPath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,511}$`)

// sessionCookieHeaderMatch matches a Cookie header that carries a session
// cookie of the zone: one of the two it names, or the refresh token the
// OAuth2 filter keeps under a name of its own, which outlives them. A whole-
// value match, in the order Envoy joins a request's cookies.
func sessionCookieHeaderMatch(zone edgeZone) gatewayv1.HTTPHeaderMatch {
	names := make([]string, 0, 3)
	for _, n := range zone.sessionCookies() {
		names = append(names, regexp.QuoteMeta(n))
	}
	names = append(names, "RefreshToken-[^=;]*")
	regex := gatewayv1.HeaderMatchRegularExpression
	return gatewayv1.HTTPHeaderMatch{
		Type:  &regex,
		Name:  "Cookie",
		Value: `^(.*;)?\s*(` + strings.Join(names, "|") + `)=.*$`,
	}
}

// guestSessionRules are the rules an entry's own route gets for the paths a
// redirect leaves from: the same backend and filters as the route's rule for
// "/", for a request that carries a session cookie.
func guestSessionRules(e *gentianov1alpha1.ExposureSpec, namespace string, zone edgeZone, redirects []guestRedirect, filters ...gatewayv1.HTTPRouteFilter) []gatewayv1.HTTPRouteRule {
	//
	// Each match names the method as the redirect's does. Gateway API ranks a
	// match by its method before its headers, so a session rule without one
	// would lose a page load to the redirect, cookie or not; with it, the
	// header decides.
	var rules []gatewayv1.HTTPRouteRule
	for _, g := range redirects {
		for _, path := range g.paths {
			rule := kernelBackendRulePrefixNS(e.Backend.Service, namespace, e.Backend.Port, path, filters...)
			rule.Matches = guestMatches(path, sessionCookieHeaderMatch(zone))
			rules = append(rules, rule)
		}
	}
	return rules
}

// guestMatches are a page load of a path, GET or HEAD, with the headers
// given.
func guestMatches(path string, headers ...gatewayv1.HTTPHeaderMatch) []gatewayv1.HTTPRouteMatch {
	var out []gatewayv1.HTTPRouteMatch
	for _, method := range []gatewayv1.HTTPMethod{gatewayv1.HTTPMethodGet, gatewayv1.HTTPMethodHead} {
		m := pathPrefixMatch(path)
		m.Method = &method
		if len(headers) > 0 {
			m.Headers = append([]gatewayv1.HTTPHeaderMatch{}, headers...)
		}
		out = append(out, m)
	}
	return out
}

// guestRedirectRouteName is the redirect route of one gateway entry.
func guestRedirectRouteName(component, entry string) string {
	return component + "-" + entry + "-guests"
}

// buildGuestRedirectRoute is the route that sends a page load without a
// session from the entry's host to the public one.
func buildGuestRedirectRoute(comp *gentianov1alpha1.Component, tenantName, host string, zone edgeZone, e *gentianov1alpha1.ExposureSpec, redirects []guestRedirect, kernelDomain string) *gatewayv1.HTTPRoute {
	parent := gatewayParentRef(AuthenticatedGatewayName)
	ns := gatewayv1.Namespace(servicesNamespace)
	parent.Namespace = &ns
	section := gatewayv1.SectionName(zone.listenerFor(host, kernelDomain))
	parent.SectionName = &section

	scheme := "https"
	status := 302
	port := gatewayv1.PortNumber(443)
	var rules []gatewayv1.HTTPRouteRule
	for _, g := range redirects {
		target := gatewayv1.PreciseHostname(g.host)
		for _, path := range g.paths {
			rules = append(rules, gatewayv1.HTTPRouteRule{
				Matches: guestMatches(path),
				Filters: []gatewayv1.HTTPRouteFilter{{
					Type: gatewayv1.HTTPRouteFilterRequestRedirect,
					// The path and the query stay as they came: the same
					// page, on the host that publishes it.
					RequestRedirect: &gatewayv1.HTTPRequestRedirectFilter{
						Scheme: &scheme, Hostname: &target, Port: &port, StatusCode: &status,
					},
				}},
			})
		}
	}
	labels := componentLabels(comp, tenantName)
	labels[guestRedirectRouteLabel] = "true"
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:      guestRedirectRouteName(comp.Name, e.Name),
			Namespace: comp.Namespace,
			Labels:    labels,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parent}},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(host)},
			Rules:           rules,
		},
	}
}

// ensureGuestRedirectRoutes keeps the redirect route of every routed entry a
// live redirect leaves from, and removes every other: one whose perimeter
// entry was withdrawn or expired, or whose profile stopped asking.
func (r *ComponentReconciler) ensureGuestRedirectRoutes(
	ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, zone edgeZone,
	routable []*gentianov1alpha1.ExposureSpec, redirects map[string][]guestRedirect, held bool,
) error {
	keep := map[string]bool{}
	for _, e := range routable {
		g := redirects[e.Name]
		if len(g) == 0 || e.AuthMode != gentianov1alpha1.AuthModeOIDC {
			continue
		}
		route := buildGuestRedirectRoute(comp, tenantName, exposureHost(zone, comp, e), zone, e, g, r.KernelDomain)
		if err := controllerutil.SetControllerReference(comp, route, r.Scheme); err != nil {
			return err
		}
		if err := withRestoreHold(ctx, r.Client, held, route); err != nil {
			return err
		}
		if err := ensureHTTPRouteResource(ctx, r.Client, route); err != nil {
			return err
		}
		keep[route.Name] = true
	}
	list := &gatewayv1.HTTPRouteList{}
	if err := r.List(ctx, list, client.InNamespace(comp.Namespace),
		client.MatchingLabels{componentLabel: comp.Name, managedByLabel: managedByValue, guestRedirectRouteLabel: "true"}); err != nil {
		return err
	}
	for i := range list.Items {
		if keep[list.Items[i].Name] {
			continue
		}
		if err := r.Delete(ctx, &list.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
