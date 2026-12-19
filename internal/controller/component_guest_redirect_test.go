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
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// nextcloudWithGuestRedirect publishes share links and asks for browsers
// without a session to be sent from its own host to them.
func nextcloudWithGuestRedirect(paths ...string) *gentianov1alpha1.ComponentProfile {
	p := nextcloudWithPerimeter()
	e := &p.Spec.Expose[len(p.Spec.Expose)-1]
	e.RedirectWithoutSession = &gentianov1alpha1.RedirectWithoutSession{From: "web", Paths: paths}
	return p
}

func guestRedirectRig(t *testing.T, profile *gentianov1alpha1.ComponentProfile, expiry time.Time) (*ComponentReconciler, *gentianov1alpha1.Component, *gentianov1alpha1.Tenant) {
	t.Helper()
	scheme := perimeterScheme()
	tenant := acmeTenantFixture()
	comp := componentFor("nextcloud-base-ce", tenantNamespaceName(tenant))
	comp.Spec.Exposures = enabledShares(expiry)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tenant.DeepCopy(), profile, comp).Build()
	return &ComponentReconciler{Client: c, Scheme: scheme, KernelDomain: "k.example"}, comp, tenant
}

// While the share links are published, the app's own host sends a page load
// without a session to them, and serves it as before to one with a session.
func TestABrowserWithoutASessionIsSentToThePublishedGuestPage(t *testing.T) {
	ctx := context.Background()
	profile := nextcloudWithGuestRedirect("/s", "/public.php")
	r, comp, tenant := guestRedirectRig(t, profile, time.Now().Add(720*time.Hour))
	zone := r.zoneOf(tenant)

	guests, err := r.guestRedirectsFor(ctx, comp, profile, tenant, zone)
	if err != nil {
		t.Fatal(err)
	}
	if len(guests["web"]) != 1 || guests["web"][0].host != "share.acme.k.example" {
		t.Fatalf("redirects = %+v", guests)
	}
	web := &profile.Spec.Expose[0]
	if err := r.ensureGuestRedirectRoutes(ctx, comp, tenant.Name, zone, []*gentianov1alpha1.ExposureSpec{web}, guests, false); err != nil {
		t.Fatal(err)
	}

	route := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, types.NamespacedName{Name: guestRedirectRouteName(comp.Name, "web"), Namespace: comp.Namespace}, route); err != nil {
		t.Fatalf("no redirect route: %v", err)
	}
	if got := string(route.Spec.Hostnames[0]); got != "cloud.acme.k.example" {
		t.Fatalf("the redirect is on %s, not the app's own host", got)
	}
	if route.Labels[bouncerRouteLabel] != "" {
		t.Fatal("the redirect is a line of the bouncer's table: it has no backend and asks nothing")
	}
	if len(route.Spec.Rules) != 2 {
		t.Fatalf("%d rules, want one per path", len(route.Spec.Rules))
	}
	for _, rule := range route.Spec.Rules {
		if len(rule.BackendRefs) != 0 {
			t.Fatalf("a redirect reaches a backend: %+v", rule.BackendRefs)
		}
		redirect := rule.Filters[0].RequestRedirect
		if redirect == nil || string(*redirect.Hostname) != "share.acme.k.example" || *redirect.Scheme != "https" || redirect.Path != nil {
			t.Fatalf("redirect = %+v; want the same path on the public host", redirect)
		}
		for _, m := range rule.Matches {
			if m.Method == nil || (*m.Method != gatewayv1.HTTPMethodGet && *m.Method != gatewayv1.HTTPMethodHead) || len(m.Headers) != 0 {
				t.Fatalf("the redirect matches %+v; want a page load, whatever its cookies", m)
			}
		}
	}

	// The app's own route serves the same paths to a request with a session
	// cookie: same backend, and its policy applies, being its rule.
	name, err := r.ensureExposureRoute(ctx, comp, tenant.Name, profile, zone, web, routeAuthz{}, nil, guests["web"], false, nil)
	if err != nil {
		t.Fatal(err)
	}
	own := &gatewayv1.HTTPRoute{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: comp.Namespace}, own); err != nil {
		t.Fatal(err)
	}
	withSession := 0
	for _, rule := range own.Spec.Rules {
		for _, m := range rule.Matches {
			if len(m.Headers) == 0 {
				continue
			}
			withSession++
			if m.Method == nil {
				t.Fatal("a session rule without a method loses a page load to the redirect")
			}
			if string(rule.BackendRefs[0].Name) != "nextcloud" {
				t.Fatalf("a session rule goes to %s", rule.BackendRefs[0].Name)
			}
		}
	}
	if withSession != 4 {
		t.Fatalf("%d session matches, want GET and HEAD for each of two paths", withSession)
	}

	// Withdrawn, the redirect goes with it.
	if err := r.ensureGuestRedirectRoutes(ctx, comp, tenant.Name, zone, []*gentianov1alpha1.ExposureSpec{web}, nil, false); err != nil {
		t.Fatal(err)
	}
	if err := r.Get(ctx, types.NamespacedName{Name: route.Name, Namespace: comp.Namespace}, &gatewayv1.HTTPRoute{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the redirect outlived its entry: %v", err)
	}
}

// An expired entry redirects nobody, and neither does one that asks for a
// path it does not publish, from an entry that is not behind sign-in, or as
// an entry that passes a credential.
func TestARedirectNeedsALiveEntryThatPublishesThePath(t *testing.T) {
	ctx := context.Background()
	expired := nextcloudWithGuestRedirect("/s")
	r, comp, tenant := guestRedirectRig(t, expired, time.Now().Add(-time.Hour))
	if g, err := r.guestRedirectsFor(ctx, comp, expired, tenant, r.zoneOf(tenant)); err != nil || len(g) != 0 {
		t.Fatalf("an expired entry redirects: %+v %v", g, err)
	}

	for what, profile := range map[string]*gentianov1alpha1.ComponentProfile{
		"a path it does not publish": nextcloudWithGuestRedirect("/apps/files"),
		"a path that leaves its own": nextcloudWithGuestRedirect("/s/../apps"),
		"from no entry of its": func() *gentianov1alpha1.ComponentProfile {
			p := nextcloudWithGuestRedirect("/s")
			p.Spec.Expose[1].RedirectWithoutSession.From = "nope"
			return p
		}(),
	} {
		r, comp, tenant := guestRedirectRig(t, profile, time.Now().Add(time.Hour))
		if g, err := r.guestRedirectsFor(ctx, comp, profile, tenant, r.zoneOf(tenant)); err != nil || len(g) != 0 {
			t.Errorf("%s: redirects %+v %v", what, g, err)
		}
	}
}

// The header match finds a session cookie of the zone wherever it is in the
// header, and nothing that only looks like one.
func TestTheSessionMatchFindsTheZonesCookies(t *testing.T) {
	zone := edgeZone{cookie: "gentian-acme-access", idCookie: "gentian-acme-id"}
	m := sessionCookieHeaderMatch(zone)
	re := regexp.MustCompile(m.Value)
	for header, want := range map[string]bool{
		"gentian-acme-access=x":                            true,
		"a=b; gentian-acme-id=y":                           true,
		"a=b;gentian-acme-access=y; c=d":                   true,
		"RefreshToken-7f3a=z":                              true,
		"a=b; RefreshToken-7f3a=z":                         true,
		"oc_session=1; __Host-nc_sameSiteCookielax=true":   false,
		"xgentian-acme-access=y":                           false,
		"gentian-acme-accessx=y":                           false,
		"a=gentian-acme-access":                            false,
		"":                                                 false,
		"gentian-other-access=y; NotRefreshToken-1=z; q=r": false,
	} {
		if got := re.MatchString(header); got != want {
			t.Errorf("%q: session = %v, want %v", header, got, want)
		}
	}
}
