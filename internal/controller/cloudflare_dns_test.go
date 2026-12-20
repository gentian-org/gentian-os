/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import "testing"

func TestUpsertTunnelIngress(t *testing.T) {
	t.Parallel()
	rules := []cfTunnelIngressRule{
		{Hostname: "desktop.example.com", Service: "https://envoy:443"},
		{Service: "http_status:404"},
	}
	got := upsertTunnelIngress(rules, tunnelIngressRuleForService("*.demo.example.com", "https://envoy:443"))
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	if got[1].Hostname != "*.demo.example.com" || got[1].Service != "https://envoy:443" {
		t.Fatalf("inserted rule = %+v", got[1])
	}
	if got[1].OriginRequest == nil || !got[1].OriginRequest.MatchSNItoHost || !got[1].OriginRequest.NoTLSVerify {
		t.Fatalf("expected matchSNItoHost and noTLSVerify on HTTPS rule, got %+v", got[1].OriginRequest)
	}
	if got[2].Service != "http_status:404" {
		t.Fatalf("catch-all moved: %+v", got[2])
	}

	got = upsertTunnelIngress(got, tunnelIngressRuleForService("*.demo.example.com", "https://envoy-new:443"))
	if len(got) != 3 {
		t.Fatalf("update len = %d", len(got))
	}
	if got[1].Service != "https://envoy-new:443" {
		t.Fatalf("updated service = %q", got[1].Service)
	}
}

func TestTunnelIngressRuleForService(t *testing.T) {
	t.Parallel()
	httpRule := tunnelIngressRuleForService("app.example.com", "http://svc:8080")
	if httpRule.OriginRequest != nil {
		t.Fatalf("HTTP origin should not set originRequest: %+v", httpRule.OriginRequest)
	}
	httpsRule := tunnelIngressRuleForService("*.app.example.com", "https://envoy.svc:443")
	if httpsRule.OriginRequest == nil || !httpsRule.OriginRequest.MatchSNItoHost || !httpsRule.OriginRequest.NoTLSVerify {
		t.Fatalf("HTTPS origin should set matchSNItoHost and noTLSVerify: %+v", httpsRule.OriginRequest)
	}
}

func TestTunnelIngressRulesEqual(t *testing.T) {
	t.Parallel()
	base := tunnelIngressRuleForService("*.demo.example.com", "https://envoy:443")
	if !tunnelIngressRulesEqual(base, base) {
		t.Fatal("identical rules should be equal")
	}
	stale := cfTunnelIngressRule{Hostname: "*.demo.example.com", Service: "https://envoy:443"}
	if tunnelIngressRulesEqual(base, stale) {
		t.Fatal("missing originRequest should not equal desired rule")
	}
}

func TestParseTunnelID(t *testing.T) {
	t.Parallel()
	if got := parseTunnelID("e053a404-0dc1-4b56-bc8c-e0033dd4a016.cfargotunnel.com"); got != "e053a404-0dc1-4b56-bc8c-e0033dd4a016" {
		t.Fatalf("got %q", got)
	}
}

// A host's own rule must come before a wildcard that matches it, or
// cloudflared never uses it (#1979).
func TestAHostRuleIsPlacedAheadOfTheWildcardThatMatchesIt(t *testing.T) {
	t.Parallel()
	live := []cfTunnelIngressRule{
		{Hostname: "other.example.org", Service: "http://web:8080"},
		tunnelIngressRuleForService("desktop.t.example.com", "https://envoy:443"),
		tunnelIngressRuleForService("*.t.example.com", "https://envoy:443"),
		tunnelIngressRuleForService("nextcloud.t.example.com", "https://envoy:443"),
		{Service: "http_status:404"},
	}

	got := orderTunnelIngress(upsertTunnelIngress(live, tunnelIngressRuleForService("share.t.example.com", "https://envoy:443")))
	want := []string{"other.example.org", "desktop.t.example.com", "nextcloud.t.example.com", "share.t.example.com", "*.t.example.com", ""}
	if len(got) != len(want) {
		t.Fatalf("rules = %+v, want hostnames %v", got, want)
	}
	for i, h := range want {
		if got[i].Hostname != h {
			t.Fatalf("rule %d is %q, want %q (all: %+v)", i, got[i].Hostname, h, got)
		}
	}
	if got[len(got)-1].Service != "http_status:404" {
		t.Fatalf("catch-all moved: %+v", got[len(got)-1])
	}
}

func TestOrderingLeavesAWellOrderedTunnelAsItIs(t *testing.T) {
	t.Parallel()
	rules := []cfTunnelIngressRule{
		tunnelIngressRuleForService("b.example.com", "https://envoy:443"),
		tunnelIngressRuleForService("a.example.com", "https://envoy:443"),
		tunnelIngressRuleForService("*.x.example.com", "https://envoy:443"),
		tunnelIngressRuleForService("*.example.com", "https://envoy:443"),
		{Service: "http_status:404"},
	}
	got := orderTunnelIngress(rules)
	for i := range rules {
		if !tunnelIngressRulesEqual(got[i], rules[i]) {
			t.Fatalf("rule %d moved: got %+v, want %+v", i, got[i], rules[i])
		}
	}
}
