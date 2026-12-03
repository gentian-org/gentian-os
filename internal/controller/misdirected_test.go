/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"reflect"
	"testing"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// A published host is answered 421 on the wildcard listener whose certificate
// names it, and on no other.
func TestMisdirectedListener(t *testing.T) {
	domains, names := []string{"team.k.example", "acme.example"}, []string{"team", "acme"}
	for host, want := range map[string]string{
		// The cluster's certificate: the cluster's domain and one label under it.
		"id.k.example":   wildcardListenerName,
		"k.example":      wildcardListenerName,
		"team.k.example": wildcardListenerName,
		// A tenant's wildcard: one label under its domain.
		"matrix.team.k.example": tenantGatewayListenerName("team"),
		"share.acme.example":    tenantGatewayListenerName("acme"),
		// No wildcard certificate names these, so no connection is reused
		// for them: a domain's bare name, a deeper host, a stranger.
		"acme.example":         "",
		"a.share.acme.example": "",
		"other.example":        "",
	} {
		if got := misdirectedListener(host, "k.example", domains, names); got != want {
			t.Errorf("%s: listener %q, want %q", host, got, want)
		}
	}
}

func TestMisdirectedRouteSpecs(t *testing.T) {
	hosts := []string{"id.k.example", "matrix.team.k.example", "acme.example", "taken.k.example"}
	routed := []kernelHTTPRouteSpec{
		// Routed on the catch-all already: left to that route.
		{name: "taken", host: "taken.k.example", sectionName: wildcardListenerName},
		// The perimeter's own route for a host does not stand in the way.
		{name: "idp", host: "id.k.example", sectionName: perimeterIDListenerName, gateway: PerimeterGatewayName},
	}
	specs := misdirectedRouteSpecs(hosts, "k.example", []string{"team.k.example"}, []string{"team"}, routed)
	got := map[string]string{}
	for _, s := range specs {
		got[s.host] = s.sectionName
		if s.gateway != "" || s.authz != nil || s.securityPolicy != nil {
			t.Errorf("%s: a misdirected route is the authenticated Gateway's and asks for no session", s.host)
		}
		route := buildKernelHTTPRoute(s)
		if len(route.Spec.Rules) != 1 || len(route.Spec.Rules[0].BackendRefs) != 0 {
			t.Fatalf("%s: the route leads somewhere: %+v", s.host, route.Spec.Rules)
		}
		f := route.Spec.Rules[0].Filters
		if len(f) != 1 || f[0].Type != gatewayv1.HTTPRouteFilterExtensionRef || string(f[0].ExtensionRef.Name) != misdirectedFilterName {
			t.Fatalf("%s: not answered by the misdirected-request filter: %+v", s.host, f)
		}
	}
	want := map[string]string{
		"id.k.example":          wildcardListenerName,
		"matrix.team.k.example": tenantGatewayListenerName("team"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("misdirected routes %v, want %v", got, want)
	}
}

// The hosts are read off the perimeter Gateway as it is built: its HTTPS
// listeners with a name, not :80.
func TestPerimeterHTTPSHosts(t *testing.T) {
	perimeter := buildPerimeterGateway("k.example", "multi", "", "kernel", nil, nil)
	got := perimeterHTTPSHosts(perimeter)
	if !reflect.DeepEqual(got, []string{"id.k.example"}) {
		t.Fatalf("perimeter hosts %v, want the identity provider's alone", got)
	}
}

func TestWildcardListenerClientTrafficPolicySpec(t *testing.T) {
	plain := wildcardListenerClientTrafficPolicySpec(false)
	alpn := plain["tls"].(map[string]interface{})["alpnProtocols"]
	if !reflect.DeepEqual(alpn, []interface{}{"h2", "http/1.1"}) {
		t.Fatalf("offers %v, want h2 and http/1.1", alpn)
	}
	if groups := plain["tls"].(map[string]interface{})["ecdhCurves"]; !reflect.DeepEqual(groups, []interface{}{"X25519MLKEM768", "X25519", "P-256"}) {
		t.Fatalf("agrees on keys with %v; a listener's policy stands in place of its Gateway's, so it names the edge's groups itself", groups)
	}
	if _, has := plain["path"]; has {
		t.Fatal("escaped slashes are passed through on a cluster that did not ask for it")
	}
	if _, has := wildcardListenerClientTrafficPolicySpec(true)["path"]; !has {
		t.Fatal("escaped slashes are not passed through on a cluster that asked for it")
	}
	if code := misdirectedFilterSpec()["directResponse"].(map[string]interface{})["statusCode"]; code != int64(421) {
		t.Fatalf("answers %v, want 421", code)
	}
}
