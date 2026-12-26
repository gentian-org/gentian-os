/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A bridge to the home carries a person's data from an outside service to
// the tenant's home, with pods of its own and while the person is away.
// These are the rules the way carries at admission: what such a bridge
// must say, and what it alone among bridges may.
func TestHomeBridgeProfileRules(t *testing.T) {
	v := loadCRD(t, "gentianos.io_componentprofiles.yaml")
	head := `
apiVersion: gentianos.io/v1alpha1
kind: ComponentProfile
metadata: {name: x}
spec:
  version: "1.0.0"
  classes: [bridge]
  launch: none
  trustTier: certified
`
	chart := "  package: {chart: {repository: \"oci://charts.example\", name: sync, version: \"1.0.0\"}}\n"
	api := "  package: {api: {baseUrl: \"https://service.example\"}}\n"
	vouching := "  requires:\n    services:\n      vouching: {keys: {}, consent: liaison}\n"
	signIn := func(issuer, more string) string {
		return "signIn: {oauth: {issuer: \"" + issuer + "\", scopes: [files.read]" + more + "}}"
	}
	way := func(name, protocol, rest string) string {
		return "    - {name: " + name + ", caller: outside, callee: home, protocol: " + protocol + ", speaksAs: person" + rest + "}\n"
	}
	files := way("files", "webdav", ", "+signIn("https://sign-in.example", ""))
	calendars := way("calendars", "caldav", ", "+signIn("https://sign-in.example", ""))
	homes := func(contracts ...string) string {
		var out []string
		for _, c := range contracts {
			out = append(out, "{contract: "+c+", endpointKey: homes."+c+".url, scopeKey: homes."+c+".scope}")
		}
		return "    homes: [" + strings.Join(out, ", ") + "]\n"
	}
	bridge := func(ways string, homes string) string { return "  bridge:\n    ways:\n" + ways + homes }

	for _, c := range []struct{ name, spec, want string }{
		{"a bridge to the file home", bridge(files, homes("file-store")) + chart + vouching, ""},
		{"a bridge to two homes with one sign-in", bridge(files+calendars, homes("file-store", "calendar-store")) + chart + vouching, ""},
		{"a sign-in with parameters and a second host", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", parameters: [{name: access_type, value: offline}], endpointHosts: [tokens.example]")),
			homes("file-store")) + chart + vouching, ""},
		{"a way that can go both ways", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", scopesBothWays: [files.write]")),
			homes("file-store")) + chart + vouching, ""},
		{"one of two ways that can go both ways", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", scopesBothWays: [files.write, offline]"))+calendars,
			homes("file-store", "calendar-store")) + chart + vouching, ""},
		{"scopes for both ways with none for one way", bridge(
			way("files", "webdav", ", signIn: {oauth: {issuer: \"https://sign-in.example\", scopesBothWays: [files.write]}}"),
			homes("file-store")) + chart + vouching, "names the scopes it asks for when it goes one way"},
		{"scopes for both ways that name none", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", scopesBothWays: []")),
			homes("file-store")) + chart + vouching, "scopesBothWays"},
		{"a scope for both ways that is no scope", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", scopesBothWays: [\"files write\"]")),
			homes("file-store")) + chart + vouching, "should match"},
		{"scopes for both ways on a tool server outside", "  bridge:\n    ways:\n" +
			"    - {name: tools, caller: agents, callee: outside, protocol: mcp, speaksAs: person, outside: {tools: [{name: find, version: 1, class: read, description: Finds.}], " +
			"signIn: {oauth: {issuer: \"https://sign-in.example\", scopes: [read], scopesBothWays: [write]}}}}\n" + api,
			"only on the signIn of a way whose callee is home"},

		{"a way to the home with no sign-in", bridge(way("files", "webdav", ""), homes("file-store")) + chart + vouching, "present exactly for a way whose callee is home"},
		{"a sign-in on a way to the app", "  bridge:\n    app: {profile: nextcloud}\n    ways:\n" +
			"    - {name: files, caller: device, callee: app, protocol: webdav, speaksAs: person, paths: [/dav/], " + signIn("https://sign-in.example", "") + "}\n" +
			"  package: {api: {backend: {service: nextcloud, port: 8080}}}\n", "present exactly for a way whose callee is home"},
		{"a way to the home from a device", bridge(
			"    - {name: files, caller: device, callee: home, protocol: webdav, speaksAs: person, "+signIn("https://sign-in.example", "")+"}\n",
			homes("file-store")) + chart + vouching, "its caller is outside"},
		{"a way to the home in mcp", bridge(way("files", "mcp", ", "+signIn("https://sign-in.example", "")), homes("file-store")) + chart + vouching, "in webdav, caldav or carddav"},
		{"a way to the home for the tenant", bridge(
			"    - {name: files, caller: outside, callee: home, protocol: webdav, speaksAs: tenant, "+signIn("https://sign-in.example", "")+"}\n",
			homes("file-store")) + chart + vouching, "it speaks as the person"},
		{"two ways to the file home", bridge(files+way("more", "webdav", ", "+signIn("https://sign-in.example", "")), homes("file-store")) + chart + vouching, "at most one way to the home per protocol"},
		{"two authorization servers", bridge(files+way("calendars", "caldav", ", "+signIn("https://other.example", "")), homes("file-store", "calendar-store")) + chart + vouching, "one authorization server and one client"},
		{"a way whose home is not named", bridge(files+calendars, homes("file-store")) + chart + vouching, "needs the home named under homes"},
		{"a way to the home beside a way from the agents", "  bridge:\n    ways:\n" + files +
			"    - {name: tools, caller: agents, callee: outside, protocol: mcp, speaksAs: person, endpoint: {service: x, port: 80, path: /mcp}}\n" +
			homes("file-store") + chart + vouching, "has ways to the home only"},
		{"a parameter the sign-in sets itself", bridge(
			way("files", "webdav", ", "+signIn("https://sign-in.example", ", parameters: [{name: redirect_uri, value: \"https://elsewhere.example\"}]")),
			homes("file-store")) + chart + vouching, "the sign-in sets this parameter itself"},

		{"a bridge to the home that runs nothing", bridge(files, homes("file-store")) + api + vouching, "runs pods of its own"},
		{"a bridge to the home that does not vouch", bridge(files, homes("file-store")) + chart, "vouches with keys"},
		{"a bridge to the home that exchanges", bridge(files, homes("file-store")) + chart +
			"  requires:\n    services:\n      vouching: {keys: {}, exchange: true}\n", "with keys and nothing else"},
		{"a bridge to the home given every home", bridge(files, homes("file-store")) + chart +
			"  requires:\n    services:\n      vouching: {keys: {}, homes: true}\n", "with keys and nothing else"},

		// No other bridge vouches, and an agent bridge is told no scope.
		{"a door bridge that vouches", "  bridge:\n    app: {profile: nextcloud}\n    ways:\n" +
			"    - {name: files, caller: device, callee: app, protocol: webdav, speaksAs: person, paths: [/dav/]}\n" +
			"  package: {api: {backend: {service: nextcloud, port: 8080}}}\n" + vouching, "a bridge does not vouch for people"},
		{"an agent bridge told a scope", "  bridge:\n    app: {profile: editor}\n    ways:\n" +
			"    - {name: tools, caller: agents, callee: app, protocol: mcp, speaksAs: person, endpoint: {service: tools, port: 8765, path: /mcp}}\n" +
			"    homes: [{contract: file-store, endpointKey: home.url, scopeKey: home.scope}]\n" + chart, "an agent bridge is handed the token with each call"},
	} {
		expect(t, c.name, v.check(t, head+c.spec, ""), c.want)
	}

	// The direction a way goes is a term of its approval alone, on the
	// Tenant's entry and on the Component's copy of it.
	tv := loadCRD(t, "gentianos.io_tenants.yaml")
	cv := loadCRD(t, "gentianos.io_components.yaml")
	for _, c := range []struct{ name, terms, want string }{
		{"an approval of a way both ways", "kind: bridgeWay, direction: twoWay", ""},
		{"an approval of a way one way", "kind: bridgeWay, direction: oneWay", ""},
		{"an approval of a way that names no direction", "kind: bridgeWay", ""},
		{"a direction there is not", "kind: bridgeWay, direction: sideways", "Unsupported value"},
		{"a direction on a token entry", "kind: tokenEntry, direction: twoWay", "direction is for an approval of kind bridgeWay"},
		{"a direction on an approval that names no kind", "direction: oneWay", "direction is for an approval of kind bridgeWay"},
	} {
		tenant := "apiVersion: gentianos.io/v1alpha1\nkind: Tenant\nmetadata: {name: acme}\nspec:\n  displayName: Acme\n" +
			"  exposures:\n  - {install: drive, exposureName: files, owner: u-pat, reviewAt: \"2026-11-01T00:00:00Z\", " + c.terms + "}\n"
		expect(t, "the tenant's entry: "+c.name, tv.check(t, tenant, ""), c.want)
		component := "apiVersion: gentianos.io/v1alpha1\nkind: Component\nmetadata: {name: drive, namespace: tenant-acme}\nspec:\n  profileRef: {name: drive}\n  class: bridge\n" +
			"  exposures:\n  - {exposureName: files, owner: u-pat, reviewAt: \"2026-11-01T00:00:00Z\", " + c.terms + "}\n"
		expect(t, "the component's copy: "+c.name, cv.check(t, component, ""), c.want)
	}

	// Below certified, nothing vouches: a bridge to the home is no exception.
	community := strings.Replace(head, "trustTier: certified", "trustTier: community", 1)
	expect(t, "a community bridge to the home",
		v.check(t, community+bridge(files, homes("file-store"))+chart+vouching, ""), "requires.services.vouching requires trustTier platform")
}

// The direction is carried from the Tenant's entry to the Component's, and
// a way goes both ways only where the approval in force says so and the
// profile's way names the scopes to write with.
func TestTheDirectionOfAnApprovedWay(t *testing.T) {
	way := func(name string, protocol v1alpha1.BridgeProtocolName, both ...string) v1alpha1.BridgeWay {
		return v1alpha1.BridgeWay{
			Name: name, Caller: v1alpha1.BridgeCallerOutside, Callee: v1alpha1.BridgeCalleeHome, Protocol: protocol,
			SpeaksAs: v1alpha1.BridgeSpeakerPerson,
			SignIn: &v1alpha1.OutsideSignIn{OAuth: &v1alpha1.OutsideOAuth{
				Issuer: "https://sign-in.example", Scopes: []string{name + ".read"}, ScopesBothWays: both,
			}},
		}
	}
	p := &v1alpha1.ComponentProfile{}
	p.Spec.Bridge = &v1alpha1.BridgeSpec{Ways: []v1alpha1.BridgeWay{
		way("files", v1alpha1.BridgeProtocolWebDAV, "files.write"), way("calendars", v1alpha1.BridgeProtocolCalDAV),
	}}
	now := time.Now()
	past := metav1.NewTime(now.Add(-time.Hour))
	approval := func(name string, direction v1alpha1.ExposureDirection) v1alpha1.TenantExposure {
		return v1alpha1.TenantExposure{Install: "drive", ExposureName: name, Kind: v1alpha1.ExposureKindBridgeWay, Direction: direction, Owner: "u-pat"}
	}
	if got := approval("files", v1alpha1.ExposureDirectionTwoWay); got.Enablement().Direction != v1alpha1.ExposureDirectionTwoWay {
		t.Errorf("the component's copy = %+v", got.Enablement())
	}
	expired := approval("files", v1alpha1.ExposureDirectionTwoWay)
	expired.ExpiresAt = &past
	for _, c := range []struct {
		name      string
		way       string
		approvals []v1alpha1.TenantExposure
		approved  bool
		both      bool
	}{
		{"not approved", "files", nil, false, false},
		{"approved with no direction", "files", []v1alpha1.TenantExposure{approval("files", "")}, true, false},
		{"approved one way", "files", []v1alpha1.TenantExposure{approval("files", v1alpha1.ExposureDirectionOneWay)}, true, false},
		{"approved both ways", "files", []v1alpha1.TenantExposure{approval("files", v1alpha1.ExposureDirectionTwoWay)}, true, true},
		{"approved both ways until an hour ago", "files", []v1alpha1.TenantExposure{expired}, false, false},
		{"another install's approval", "files", []v1alpha1.TenantExposure{{Install: "other", ExposureName: "files", Kind: v1alpha1.ExposureKindBridgeWay, Direction: v1alpha1.ExposureDirectionTwoWay}}, false, false},
		{"both ways of a way that names no scopes for it", "calendars", []v1alpha1.TenantExposure{approval("calendars", v1alpha1.ExposureDirectionTwoWay)}, true, false},
	} {
		if got := p.BridgeWayApproved("drive", c.way, c.approvals, now); got != c.approved {
			t.Errorf("%s: approved = %v", c.name, got)
		}
		if got := p.BridgeWayBothWays("drive", c.way, c.approvals, now); got != c.both {
			t.Errorf("%s: both ways = %v", c.name, got)
		}
	}
	files, calendars := p.BridgeWay("files"), p.BridgeWay("calendars")
	if !files.BothWays() || calendars.BothWays() {
		t.Errorf("can go both ways: files %v, calendars %v", files.BothWays(), calendars.BothWays())
	}
	if got := files.ScopesFor(true); len(got) != 1 || got[0] != "files.write" {
		t.Errorf("the scopes of files both ways = %v", got)
	}
	if got := files.ScopesFor(false); len(got) != 1 || got[0] != "files.read" {
		t.Errorf("the scopes of files one way = %v", got)
	}
	if got := calendars.ScopesFor(true); len(got) != 1 || got[0] != "calendars.read" {
		t.Errorf("the scopes of a way that cannot go both ways = %v", got)
	}
}
