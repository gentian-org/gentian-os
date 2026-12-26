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

	// Below certified, nothing vouches: a bridge to the home is no exception.
	community := strings.Replace(head, "trustTier: certified", "trustTier: community", 1)
	expect(t, "a community bridge to the home",
		v.check(t, community+bridge(files, homes("file-store"))+chart+vouching, ""), "requires.services.vouching requires trustTier platform")
}
