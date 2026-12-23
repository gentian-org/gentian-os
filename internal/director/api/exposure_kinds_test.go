/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

// kindsProfile is an app that asks for all three things an approver decides:
// a public address for anyone, a public address that passes the caller's
// credential to the app, and, behind sign-in, its own Authorization header.
// extra goes on the entry behind sign-in.
func kindsProfile(name, davMode, extra string) string {
	return dt.ProfileYAML(name) +
		"  expose:\n" +
		"    - name: web\n      surface: gateway\n      authMode: oidc\n" + extra +
		"      backend:\n        service: " + name + "\n        port: 8080\n" +
		"    - name: shares\n      surface: perimeter\n      authMode: none\n      subDomain: share-" + name + "\n      paths: [\"/s/\"]\n" +
		"      backend:\n        service: " + name + "\n        port: 8080\n" +
		"    - name: dav\n      surface: perimeter\n      authMode: " + davMode + "\n      subDomain: dav-" + name + "\n      paths: [\"/remote.php/dav/\"]\n" +
		"      backend:\n        service: " + name + "\n        port: 8080\n"
}

func startKinds(t *testing.T, davMode, webExtra string, more map[string]string) *harness {
	t.Helper()
	return startSeeded(t, nil, func(remote string) {
		files := map[string]string{dt.CataloguePath("nextcloud.yaml"): kindsProfile("nextcloud", davMode, webExtra)}
		for k, v := range more {
			files[k] = v
		}
		dt.Commit(t, remote, files)
	})
}

const keepsHeader = "      clientAuthorization: app\n"

func registryOf(t *testing.T, h *harness, tenant string) string {
	t.Helper()
	return dt.Git(t, "", "--git-dir", h.remote, "show",
		"main:"+strings.TrimSuffix(dt.TenantPath(tenant), "tenant.yaml")+"exposures.yaml")
}

// Every entry says which kind it is and, in the director's own words, what
// approving it allows. The words are what the console and the command line
// show, so each sentence the approver has to have read is held here.
func TestEveryRequestSaysItsKindAndWhatApprovingItAllows(t *testing.T) {
	h := startKinds(t, "app", keepsHeader, nil)
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	if n := len(body["entries"].([]any)); n != 3 {
		t.Fatalf("entries = %v, want the three that ask for something", body["entries"])
	}
	kinds, _ := body["kinds"].(map[string]any)
	for _, k := range []string{"public", "publicAppCredential", "signInAppAuthorization"} {
		if s, _ := kinds[k].(string); s == "" {
			t.Fatalf("kinds = %v: no words for %s", body["kinds"], k)
		}
	}

	public := entryOf(t, body, "nextcloud", "shares")
	if public["kind"] != "public" || public["kindLabel"] != "Public address" || public["publicAddress"] != true ||
		public["passesCredential"] != false || public["anyoneWithoutSignIn"] != true {
		t.Fatalf("a public address for anyone = %v", public)
	}
	for _, says := range []string{"anyone on the internet without sign-in", "No credential is passed to the app"} {
		if !strings.Contains(public["access"].(string), says) {
			t.Errorf("a public address does not say %q: %v", says, public["access"])
		}
	}
	if !strings.Contains(public["rateLimit"].(string), "20 requests a second") || !strings.Contains(public["rateLimit"].(string), "429") {
		t.Errorf("the limit of a public address = %v", public["rateLimit"])
	}

	passes := entryOf(t, body, "nextcloud", "dav")
	if passes["kind"] != "publicAppCredential" || passes["publicAddress"] != true || passes["passesCredential"] != true ||
		passes["anyoneWithoutSignIn"] != false || passes["authMode"] != "app" || passes["state"] != "requested" {
		t.Fatalf("a public address that passes the credential = %v", passes)
	}
	if passes["kindLabel"] != "Public address that passes the caller's credential to the app" {
		t.Fatalf("kindLabel = %v", passes["kindLabel"])
	}
	if passes["host"] != "dav-nextcloud.demo."+dt.KernelDomain {
		t.Fatalf("host = %v", passes["host"])
	}
	for _, says := range []string{
		"The caller's credential (the Authorization header) is passed to the app as the caller sent it, and the app alone checks it.",
		"The platform does not know or check who calls.",
		"An app password or token of a person who was removed from the tenant keeps working until the app itself revokes it.",
		"Cookies are not passed to the app",
	} {
		if !strings.Contains(passes["access"].(string), says) {
			t.Errorf("the approver is not told %q: %v", says, passes["access"])
		}
	}
	limit, _ := passes["rateLimit"].(string)
	if !strings.Contains(limit, "5 requests a second") || !strings.Contains(limit, "429") || !strings.Contains(limit, "guess at a password") {
		t.Errorf("the limit of an entry that passes a credential = %v", limit)
	}

	kept := entryOf(t, body, "nextcloud", "web")
	if kept["kind"] != "signInAppAuthorization" || kept["publicAddress"] != false || kept["passesCredential"] != true ||
		kept["anyoneWithoutSignIn"] != false || kept["mainAddress"] != false || kept["rateLimit"] != nil {
		t.Fatalf("an entry behind sign-in that keeps its header = %v", kept)
	}
	if kept["kindLabel"] != "Behind sign-in: keeps the app's own Authorization header" {
		t.Fatalf("kindLabel = %v", kept["kindLabel"])
	}
	// Its address is the one it already has behind sign-in, and the whole of it.
	if kept["host"] != "nextcloud.demo."+dt.KernelDomain {
		t.Fatalf("host = %v", kept["host"])
	}
	if paths, _ := kept["paths"].([]any); len(paths) != 1 || paths[0] != "/" {
		t.Fatalf("paths = %v", kept["paths"])
	}
	for _, says := range []string{
		"This is not a public address.",
		"People still have to sign in, and still have to be allowed to use the app",
		"puts no token of its own there",
		"Until approved, the header is removed before the app",
	} {
		if !strings.Contains(kept["access"].(string), says) {
			t.Errorf("the approver is not told %q: %v", says, kept["access"])
		}
	}
}

// An approval records the kind the entry declares, in the registry and in
// the commit, whatever the request's body says; and the registry's lists
// carry it, so a reader can tell what is a public address and what is not.
func TestAnApprovalRecordsTheKindTheEntryDeclares(t *testing.T) {
	h := startKinds(t, "app", keepsHeader, nil)
	tom := h.token(t, "tenant-demo", "tom")
	for entry, kind := range map[string]string{"shares": "public", "dav": "publicAppCredential", "web": "signInAppAuthorization"} {
		path := "/v1/tenants/demo/exposures/nextcloud/" + entry
		if code, body := h.do(t, "PUT", path, tom, `{"reason":"asked for","kind":"`+kind+`"}`); code != http.StatusAccepted {
			t.Fatalf("approve %s as %s = %d %v", entry, kind, code, body)
		}
		message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main")
		switch kind {
		case "publicAppCredential":
			if !strings.Contains(message, "passes the caller's credential to the app") {
				t.Errorf("the commit does not say a credential is passed on: %q", message)
			}
		case "signInAppAuthorization":
			if !strings.HasPrefix(message, "Approve ") || !strings.Contains(message, "not a public address") {
				t.Errorf("the commit reads as a publication: %q", message)
			}
		}
	}
	file := registryOf(t, h, "demo")
	for _, want := range []string{
		"exposureName: dav\n      kind: publicAppCredential\n      owner: tom",
		"exposureName: shares\n      kind: public\n      owner: tom",
		"exposureName: web\n      kind: signInAppAuthorization\n      owner: tom",
	} {
		if !strings.Contains(file, want) {
			t.Errorf("the registry lacks %q:\n%s", want, file)
		}
	}
	_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	live, _ := body["live"].([]any)
	if len(live) != 3 {
		t.Fatalf("live = %v", body["live"])
	}
	for _, l := range live {
		e := l.(map[string]any)
		if e["kind"] == nil || e["kind"] == "" {
			t.Errorf("a registry entry without its kind: %v", e)
		}
	}
	for _, entry := range []string{"shares", "dav", "web"} {
		if got := entryOf(t, body, "nextcloud", entry); got["state"] != "approved" {
			t.Errorf("%s = %v, want approved", entry, got)
		}
	}

	// Withdrawn the same way, whatever the kind.
	if code, body := h.do(t, "DELETE", "/v1/tenants/demo/exposures/nextcloud/web", tom, ""); code != http.StatusAccepted {
		t.Fatalf("withdraw = %d %v", code, body)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "nextcloud", "web"); got["state"] != "requested" || got["approval"] != nil {
		t.Fatalf("after the withdrawal = %v", got)
	}
}

// What the approver was shown is what is approved: an approval that names
// another kind than the entry declares is refused and commits nothing.
func TestAnApprovalOfAnotherKindThanTheEntryDeclaresIsRefused(t *testing.T) {
	h := startKinds(t, "app", keepsHeader, nil)
	tom := h.token(t, "tenant-demo", "tom")
	before := h.tip(t)
	for path, shown := range map[string]string{
		"/v1/tenants/demo/exposures/nextcloud/dav":    "public",
		"/v1/tenants/demo/exposures/nextcloud/web":    "public",
		"/v1/tenants/demo/exposures/nextcloud/shares": "publicAppCredential",
	} {
		code, body := h.do(t, "PUT", path, tom, `{"kind":"`+shown+`"}`)
		msg, _ := body["error"].(string)
		if code != http.StatusConflict || !strings.Contains(msg, "Nothing was changed") || !strings.Contains(msg, "catalog entry declares") {
			t.Errorf("%s approved as %s: %d %v", path, shown, code, body)
		}
	}
	// Behind sign-in there is no main address to ask for.
	code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/web", tom, `{"apex":true,"acknowledgeMainAddressRule":true}`)
	if msg, _ := body["error"].(string); code != http.StatusUnprocessableEntity || !strings.Contains(msg, "is not a public address") {
		t.Errorf("an entry behind sign-in for the main address: %d %v", code, body)
	}
	if h.tip(t) != before {
		t.Fatal("a refused approval committed anyway")
	}
}

// Only the perimeter approver decides, for either kind: the relation asked is
// the one publishing asks, and a member who may see the tenant may not.
func TestOnlyThePerimeterApproverApprovesEitherKind(t *testing.T) {
	h := startKinds(t, "app", keepsHeader, nil)
	mia := h.token(t, "tenant-demo", "mia")
	before := h.tip(t)
	for _, entry := range []string{"web", "dav"} {
		if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/"+entry, mia, `{}`); code != http.StatusForbidden {
			t.Errorf("%s approved by somebody who may not publish: %d %v", entry, code, body)
		}
	}
	if h.tip(t) != before {
		t.Fatal("a refused approval committed anyway")
	}
}

// An approval covers the kind it was given for. When the app's catalog
// entry comes to ask for something else, the entry is a request again, with
// the earlier approval beside it and the reason said.
func TestAnApprovalDoesNotCoverWhatTheEntryAsksForLater(t *testing.T) {
	path, file := registryFile("demo", "nextcloud dav "+stamp(48*time.Hour), "nextcloud web "+stamp(48*time.Hour))
	// Recorded with no kind, as every approval was: a public address.
	h := startKinds(t, "app", keepsHeader, map[string]string{path: file})
	tom := h.token(t, "tenant-demo", "tom")
	_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	for _, entry := range []string{"dav", "web"} {
		got := entryOf(t, body, "nextcloud", entry)
		note, _ := got["note"].(string)
		if got["state"] != "requested" || got["approval"] == nil ||
			!strings.Contains(note, `was approved by olga as "Public address"`) ||
			!strings.Contains(note, "does not cover that") {
			t.Errorf("%s = %v, want a request again with the earlier approval said", entry, got)
		}
	}
	// Approved again, it is recorded as what it is now.
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/dav", tom, `{}`); code != http.StatusAccepted {
		t.Fatalf("PUT = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "exposureName: dav\n      kind: publicAppCredential") {
		t.Fatalf("the registry after the new approval:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "nextcloud", "dav"); got["state"] != "approved" || got["note"] != nil {
		t.Fatalf("after the new approval = %v", got)
	}
}

// An entry behind sign-in that asks for nothing is not listed, and a
// perimeter entry in a mode the platform does not offer is neither listed nor
// approved: nothing would be published for it.
func TestAnEntryInAModeThePlatformDoesNotOfferIsNotApproved(t *testing.T) {
	for _, mode := range []string{"basic", "bearer", "jwt", "signature"} {
		h := startKinds(t, mode, "", nil)
		tom := h.token(t, "tenant-demo", "tom")
		_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
		if n := len(body["entries"].([]any)); n != 1 {
			t.Fatalf("%s: entries = %v, want the one public address", mode, body["entries"])
		}
		code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/dav", tom, `{}`)
		msg, _ := body["error"].(string)
		if code != http.StatusUnprocessableEntity || !strings.Contains(msg, "does not offer on a public address") ||
			!strings.Contains(msg, "authMode none or authMode app") {
			t.Errorf("%s: %d %v", mode, code, body)
		}
	}
}

// A token entry is listed as its own kind, in words that say it is no public
// address and what the platform checks, and its approval is recorded as that
// kind and reads as an approval.
func TestATokenEntryIsListedAndApprovedAsItsOwnKind(t *testing.T) {
	profile := kindsProfile("nextcloud", "app", "") +
		"    - name: mcp\n      surface: gateway\n      authMode: bearer\n      subDomain: mcp\n" +
		"      backend:\n        service: nextcloud\n        port: 8765\n" +
		"      clientRedirectURIs:\n      - http://localhost/callback\n" +
		"      - https://chat.${TENANT_DOMAIN}/oauth/clients/mcp:door/callback\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{dt.CataloguePath("nextcloud.yaml"): profile})
	})
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	if kinds, _ := body["kinds"].(map[string]any); kinds["tokenEntry"] == nil || kinds["tokenEntry"] == "" {
		t.Fatalf("kinds = %v: no words for tokenEntry", body["kinds"])
	}
	entry := entryOf(t, body, "nextcloud", "mcp")
	if entry["kind"] != "tokenEntry" || entry["publicAddress"] != false || entry["passesCredential"] != true ||
		entry["anyoneWithoutSignIn"] == true || entry["state"] != "requested" {
		t.Fatalf("mcp = %v", entry)
	}
	// Where a program may be sent back to is part of what is approved.
	if back, _ := entry["clientRedirectURIs"].([]any); len(back) != 2 || back[0] != "http://localhost/callback" ||
		back[1] != "https://chat."+strings.TrimPrefix(entry["host"].(string), "mcp.")+"/oauth/clients/mcp:door/callback" {
		t.Fatalf("the approver is not shown where a program returns to: %v", entry["clientRedirectURIs"])
	}
	access, _ := entry["access"].(string)
	for _, says := range []string{
		"not a public address",
		"issued by this tenant's sign-in service for this address",
		"that the person may use the component",
		"refused everywhere else on the platform",
		"Until approved, the address answers nobody",
	} {
		if !strings.Contains(access, says) {
			t.Errorf("the approver is not told %q: %v", says, access)
		}
	}
	// The body's kind is what the approver was shown; another one is refused.
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/mcp", tom, `{"reason":"asked for","kind":"public"}`); code == http.StatusAccepted {
		t.Fatalf("approved as a public address: %v", body)
	}
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/mcp", tom, `{"reason":"asked for","kind":"tokenEntry"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main")
	if !strings.HasPrefix(message, "Approve ") || !strings.Contains(message, "takes a token of the tenant's realm") || !strings.Contains(message, "not a public address") {
		t.Errorf("the commit reads as a publication: %q", message)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "exposureName: mcp\n      kind: tokenEntry\n      owner: tom") {
		t.Errorf("the registry lacks the token entry:\n%s", file)
	}
}

// A bridge declares no exposure and is still an approver's to decide: it is
// listed as the one entry it is served as at the tenant's door, in the words
// of a token entry, with the app it connects and the paths it serves, and its
// approval is recorded as a token entry's.
func TestEachWayOfABridgeIsListedAndApprovedOnItsOwn(t *testing.T) {
	bridge := "apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: notes\n" +
		"  labels:\n    gentianos.io/profile-name: notes\nspec:\n  classes: [bridge]\n  launch: none\n" +
		"  trustTier: certified\n  version: \"1.0.0\"\n" +
		"  bridge:\n    app: {profile: nextcloud}\n    ways:\n" +
		"    - {name: files, caller: device, callee: app, protocol: webdav, speaksAs: person, paths: [/remote.php/dav/files/]}\n" +
		"    - {name: calendars, caller: device, callee: app, protocol: caldav, speaksAs: person, paths: [/remote.php/dav/calendars/]}\n" +
		"  package:\n    api:\n      backend: {service: nextcloud, port: 8080}\n"
	tenant := dt.TenantYAML("demo") + "  - profile: notes\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{dt.CataloguePath("notes.yaml"): bridge, dt.TenantPath("demo"): tenant})
	})
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	// Each way is its own entry, with its own paths.
	entry := entryOf(t, body, "notes", "files")
	if entry["kind"] != "tokenEntry" || entry["publicAddress"] != false || entry["passesCredential"] != true ||
		entry["anyoneWithoutSignIn"] == true || entry["state"] != "requested" {
		t.Fatalf("files = %v", entry)
	}
	if host, _ := entry["host"].(string); !strings.HasPrefix(host, "sync.") {
		t.Fatalf("the way answers on %q, not at the tenant's door", host)
	}
	if paths, _ := entry["paths"].([]any); len(paths) != 1 || paths[0] != "/remote.php/dav/files" {
		t.Fatalf("the approver is shown the paths %v", entry["paths"])
	}
	if paths, _ := entryOf(t, body, "notes", "calendars")["paths"].([]any); len(paths) != 1 || paths[0] != "/remote.php/dav/calendars" {
		t.Fatalf("calendars shows the paths %v", paths)
	}
	if back, _ := entry["clientRedirectURIs"].([]any); len(back) != 2 {
		t.Fatalf("the approver is not shown where a program returns to: %v", entry["clientRedirectURIs"])
	}
	note, _ := entry["note"].(string)
	for _, says := range []string{"A way of a bridge to nextcloud, in webdav", "as that person", "the right to use nextcloud", "approved on its own"} {
		if !strings.Contains(note, says) {
			t.Errorf("the approver is not told %q: %v", says, note)
		}
	}
	// What the approval allows is the bridge's: the app gets an exchanged
	// token, and the caller is a program on the person's device.
	access, _ := entry["access"].(string)
	for _, says := range []string{"file sync, calendar or address book program", "the person may use nextcloud", "nextcloud never receives the token the program presented", "made out to nextcloud alone"} {
		if !strings.Contains(access, says) {
			t.Errorf("the approver is not told %q: %v", says, access)
		}
	}
	for _, wrong := range []string{"AI assistant", "receives the person's token"} {
		if strings.Contains(access, wrong) {
			t.Errorf("the approver is told %q: %v", wrong, access)
		}
	}

	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/notes/files", tom, `{"reason":"sync","kind":"public"}`); code == http.StatusAccepted {
		t.Fatalf("approved as a public address: %v", body)
	}
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/notes/files", tom, `{"reason":"sync","kind":"tokenEntry"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "exposureName: files\n      kind: tokenEntry\n      owner: tom") {
		t.Errorf("the registry lacks the way:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "notes", "files"); got["state"] != "approved" {
		t.Fatalf("after the approval = %v", got)
	}
	if got := entryOf(t, body, "notes", "calendars"); got["state"] != "requested" {
		t.Fatalf("another way was approved with it: %v", got)
	}
	// The route's own name is no way to approve.
	if code, _ := h.do(t, "PUT", "/v1/tenants/demo/exposures/notes/bridge", tom, `{"reason":"sync","kind":"tokenEntry"}`); code == http.StatusAccepted {
		t.Fatal("the whole bridge was approved under the name of its route")
	}
	// An app that is no bridge has no such entry.
	if code, _ := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/bridge", tom, `{"reason":"sync","kind":"tokenEntry"}`); code == http.StatusAccepted {
		t.Fatal("a bridge entry approved for an app that is none")
	}
}

// A bridge whose own pods carry the tenant's calls to the outside has each
// such way listed as an entry of its own kind, with no address and no paths,
// and with what approving it lets whom do: an app by the grant of the
// contract, the agents through the component that checks their calls. Each
// is approved on its own, by the perimeter approver, and as nothing else.
func TestABridgesWaysToTheOutsideAreListedAndApprovedOnTheirOwn(t *testing.T) {
	bridge := "apiVersion: gentianos.io/v1alpha1\nkind: ComponentProfile\nmetadata:\n  name: search\n" +
		"  labels:\n    gentianos.io/profile-name: search\nspec:\n  classes: [bridge]\n  launch: none\n" +
		"  trustTier: certified\n  version: \"1.0.0\"\n" +
		"  provides:\n  - {name: web-search, protocol: http-json, endpoint: {service: search, port: 8080, path: /search}}\n" +
		"  bridge:\n    ways:\n" +
		"    - {name: apps, caller: apps, callee: outside, protocol: http, speaksAs: tenant, contract: web-search}\n" +
		"    - {name: agents, caller: agents, callee: outside, protocol: mcp, speaksAs: tenant, endpoint: {service: search, port: 8765, path: /mcp}}\n" +
		"  package:\n    chart: {repository: \"oci://charts.example\", name: search, version: \"1.0.0\"}\n"
	tenant := dt.TenantYAML("demo") + "  - profile: search\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{dt.CataloguePath("search.yaml"): bridge, dt.TenantPath("demo"): tenant})
	})
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	apps, agents := entryOf(t, body, "search", "apps"), entryOf(t, body, "search", "agents")
	for name, entry := range map[string]map[string]any{"apps": apps, "agents": agents} {
		if entry["kind"] != "bridgeWay" || entry["publicAddress"] != false || entry["insideOnly"] != false ||
			entry["passesCredential"] == true || entry["anyoneWithoutSignIn"] == true || entry["state"] != "requested" {
			t.Fatalf("%s = %v", name, entry)
		}
		if host, _ := entry["host"].(string); host != "" {
			t.Fatalf("%s is shown an address, %q", name, host)
		}
		if note, _ := entry["note"].(string); !strings.Contains(note, "approved on its own") {
			t.Errorf("%s: the approver is not told the ways are approved one by one: %v", name, note)
		}
	}
	access, _ := apps["access"].(string)
	for _, says := range []string{"not a public address", "asks for the contract web-search and is granted it", "Each app is granted on its own", "request for outbound access"} {
		if !strings.Contains(access, says) {
			t.Errorf("apps: the approver is not told %q: %v", says, access)
		}
	}
	access, _ = agents["access"].(string)
	for _, says := range []string{"not a public address", "agents and AI assistants may call the tools of search", "checks tool calls for a person"} {
		if !strings.Contains(access, says) {
			t.Errorf("agents: the approver is not told %q: %v", says, access)
		}
	}

	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/search/agents", tom, `{"reason":"search","kind":"tokenEntry"}`); code == http.StatusAccepted {
		t.Fatalf("approved as a token entry: %v", body)
	}
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/search/agents", tom, `{"reason":"search","kind":"bridgeWay"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "exposureName: agents\n      kind: bridgeWay\n      owner: tom") {
		t.Errorf("the registry lacks the way:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "search", "agents"); got["state"] != "approved" {
		t.Fatalf("after the approval = %v", got)
	}
	if got := entryOf(t, body, "search", "apps"); got["state"] != "requested" {
		t.Fatalf("the other way was approved with it: %v", got)
	}
	if code, body := h.do(t, "DELETE", "/v1/tenants/demo/exposures/search/agents", tom, ""); code != http.StatusAccepted {
		t.Fatalf("withdraw = %d %v", code, body)
	}
}

// An inside entry is approved by the same approver through the same request,
// and is no public address: the read says it answers inside the cluster
// only, the approval records its kind, and it takes no bare name.
func TestAnInsideEntryIsApprovedAndIsNoPublicAddress(t *testing.T) {
	inside := kindsProfile("nextcloud", "app", "") +
		"    - name: api\n      surface: inside\n      authMode: app\n      subDomain: nextcloud-api\n      paths: [\"/api/\"]\n" +
		"      backend:\n        service: nextcloud\n        port: 8080\n"
	h := startKinds(t, "app", "", map[string]string{dt.CataloguePath("nextcloud.yaml"): inside})
	tom := h.token(t, "tenant-demo", "tom")
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	e := entryOf(t, body, "nextcloud", "api")
	if e["kind"] != "insideAppCredential" || e["publicAddress"] != false || e["insideOnly"] != true ||
		e["passesCredential"] != true || e["anyoneWithoutSignIn"] != false || e["mainAddress"] != false {
		t.Fatalf("an inside entry = %v", e)
	}
	if e["host"] != "nextcloud-api.demo."+dt.KernelDomain {
		t.Fatalf("host = %v", e["host"])
	}
	if paths, _ := e["paths"].([]any); len(paths) != 1 || paths[0] != "/api/" {
		t.Fatalf("paths = %v, want what the entry declares and nothing else", e["paths"])
	}
	for _, says := range []string{"This is not a public address", "Only programs running in this cluster", "the app alone checks it"} {
		if !strings.Contains(e["access"].(string), says) {
			t.Errorf("the approver is not told %q: %v", says, e["access"])
		}
	}
	if pass := entryOf(t, body, "nextcloud", "dav"); pass["insideOnly"] != false {
		t.Fatalf("a public entry reads as inside: %v", pass)
	}

	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/api", tom, `{"apex":true,"acknowledgeMainAddressRule":true}`); code == http.StatusAccepted {
		t.Fatalf("an inside entry was approved for a bare name: %v", body)
	}
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/api", tom, `{"kind":"insideAppCredential"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if !strings.Contains(registryOf(t, h, "demo"), "exposureName: api\n      kind: insideAppCredential\n") {
		t.Fatalf("the registry lacks the kind:\n%s", registryOf(t, h, "demo"))
	}
	message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main")
	if !strings.HasPrefix(message, "Approve ") || !strings.Contains(message, "not a public address") {
		t.Errorf("the commit reads as a publication: %q", message)
	}
}

// signInMode is an entry of authMode app that names the cookies of the app's
// own sign-in, as kindsProfile writes the entry's mode.
func signInMode(names string) string {
	return "app\n      signInCookies:\n        names: [" + names + "]\n        paths: [/remote.php/dav/oidc]"
}

// An entry that names the cookies of the app's own sign-in asks to be
// approved with them: the approver is told which cookies pass and where, the
// approval records them, and a catalog entry that later names more is a
// request again, with only what was approved passing meanwhile.
func TestAnApprovalOfSignInCookiesRecordsThem(t *testing.T) {
	h := startKinds(t, signInMode("oidc_session"), "", nil)
	tom := h.token(t, "tenant-demo", "tom")
	_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	got := entryOf(t, body, "nextcloud", "dav")
	if got["kind"] != "publicAppSignIn" || got["publicAddress"] != true || got["passesCredential"] != true || got["signInCookies"] == nil {
		t.Fatalf("an entry with its sign-in cookies = %v", got)
	}
	access, _ := got["access"].(string)
	for _, says := range []string{
		"On /remote.php/dav/oidc alone", "the cookies oidc_session are passed to the app",
		"No other cookie the browser holds is passed, the tenant's own sign-in session among them.",
		"The platform does not know or check who calls.",
	} {
		if !strings.Contains(access, says) {
			t.Errorf("the approver is not told %q: %v", says, access)
		}
	}
	if limit, _ := got["rateLimit"].(string); !strings.Contains(limit, "5 requests a second") {
		t.Errorf("the limit = %v", got["rateLimit"])
	}

	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/dav", tom, `{"kind":"publicAppSignIn"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main"); !strings.Contains(message, "the cookies oidc_session on /remote.php/dav/oidc") {
		t.Errorf("the commit does not say which cookies pass: %q", message)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file,
		"kind: publicAppSignIn\n      # The app's own cookies, and the paths they pass on.\n      signInCookies:\n        names: [oidc_session]\n        paths: [/remote.php/dav/oidc]\n") {
		t.Fatalf("the registry does not record the cookies:\n%s", file)
	}
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	if got := entryOf(t, body, "nextcloud", "dav"); got["state"] != "approved" || got["note"] != nil {
		t.Fatalf("after the approval = %v", got)
	}

	// The catalog entry comes to name another cookie.
	dt.Commit(t, h.remote, map[string]string{dt.CataloguePath("nextcloud.yaml"): kindsProfile("nextcloud", signInMode("oidc_session, other"), "")})
	_, body = h.do(t, "GET", exposuresPath("demo"), tom, "")
	got = entryOf(t, body, "nextcloud", "dav")
	note, _ := got["note"].(string)
	if got["state"] != "requested" || got["approval"] == nil || !strings.Contains(note, "with the sign-in cookies oidc_session on /remote.php/dav/oidc") ||
		!strings.Contains(note, "Only what was approved passes") {
		t.Fatalf("an entry that names more than was approved = %v", got)
	}
}

// guestMode is an entry for anyone that names the cookies of a guest's
// session in the app, and the redirect from the app's own host.
func guestMode() string {
	return "none\n      signInCookies:\n        names: [oc_guest, __Host-nc_sameSiteCookielax]\n        paths: [/remote.php/dav/call]\n" +
		"      redirectWithoutSession:\n        from: web\n        paths: [/remote.php/dav/call]"
}

// An entry that keeps a guest's session in the app's own cookies asks to be
// approved as such: the approver is told that no credential passes, which
// cookies do and where, and where browsers without a session are sent; the
// approval records the cookies.
func TestAnApprovalOfAGuestSessionRecordsItsCookies(t *testing.T) {
	h := startKinds(t, guestMode(), "", nil)
	tom := h.token(t, "tenant-demo", "tom")
	_, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	got := entryOf(t, body, "nextcloud", "dav")
	if got["kind"] != "publicAppSession" || got["publicAddress"] != true || got["passesCredential"] != false || got["signInCookies"] == nil {
		t.Fatalf("an entry with a guest's session = %v", got)
	}
	access, _ := got["access"].(string)
	for _, says := range []string{
		"No credential is passed to the app",
		"On /remote.php/dav/call, the cookies oc_guest, __Host-nc_sameSiteCookielax are passed to the app",
		"No other cookie the browser holds is passed, the tenant's own sign-in session among them.",
		"a browser without a sign-in session that opens /remote.php/dav/call on the app's own address is sent here",
	} {
		if !strings.Contains(access, says) {
			t.Errorf("the approver is not told %q: %v", says, access)
		}
	}
	if limit, _ := got["rateLimit"].(string); !strings.Contains(limit, "20 requests a second") {
		t.Errorf("the limit = %v", got["rateLimit"])
	}
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/dav", tom, `{"kind":"publicAppSession"}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file,
		"kind: publicAppSession\n      # The app's own cookies, and the paths they pass on.\n      signInCookies:\n        names: [__Host-nc_sameSiteCookielax, oc_guest]\n") &&
		!strings.Contains(file, "kind: publicAppSession\n      # The app's own cookies, and the paths they pass on.\n      signInCookies:\n        names: [oc_guest, __Host-nc_sameSiteCookielax]\n") {
		t.Fatalf("the registry does not record the cookies:\n%s", file)
	}
}

// The approver of a token entry may add redirect addresses of their own:
// exact https addresses, recorded with the approval, named in the commit and
// read back with it. Anything else is refused, and so is an address on an
// entry that is no token entry. An approval sent without them carries none.
func TestATokenEntrysApproverAddsRedirectAddresses(t *testing.T) {
	profile := kindsProfile("nextcloud", "app", "") +
		"    - name: mcp\n      surface: gateway\n      authMode: bearer\n      subDomain: mcp\n" +
		"      backend:\n        service: nextcloud\n        port: 8765\n" +
		"      clientRedirectURIs:\n      - http://localhost/callback\n"
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{dt.CataloguePath("nextcloud.yaml"): profile})
	})
	tom := h.token(t, "tenant-demo", "tom")
	const put = "/v1/tenants/demo/exposures/nextcloud/mcp"
	const web = "https://chat.demo.k.example/oauth/clients/mcp:door/callback"
	for _, refused := range []string{
		"https://*", "https://chat.demo.k.example/*", "http://chat.demo.k.example/callback",
		"https://chat.demo.k.example/cb?code=1", "https://chat.demo.k.example/cb#x", "http://localhost/callback", "chat.demo.k.example/cb",
	} {
		code, body := h.do(t, "PUT", put, tom, `{"kind":"tokenEntry","clientRedirectURIs":["`+refused+`"]}`)
		if msg, _ := body["error"].(string); code != http.StatusBadRequest || !strings.Contains(msg, "exact https address") {
			t.Errorf("%s: %d %v", refused, code, body)
		}
	}
	nine := `"https://a.example/1","https://a.example/2","https://a.example/3","https://a.example/4","https://a.example/5",` +
		`"https://a.example/6","https://a.example/7","https://a.example/8","https://a.example/9"`
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"tokenEntry","clientRedirectURIs":[`+nine+`]}`); code != http.StatusBadRequest {
		t.Errorf("nine addresses: %d %v", code, body)
	}
	if _, body := h.do(t, "GET", exposuresPath("demo"), tom, ""); entryOf(t, body, "nextcloud", "mcp")["state"] != "requested" {
		t.Fatalf("a refused approval was recorded: %v", body)
	}

	// Sent twice, recorded once.
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"tokenEntry","clientRedirectURIs":["`+web+`"," `+web+` "]}`); code != http.StatusAccepted {
		t.Fatalf("approve = %d %v", code, body)
	}
	if message := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%s", "main"); !strings.Contains(message, "with the further redirect addresses "+web) {
		t.Errorf("the commit does not name the address: %q", message)
	}
	if file := registryOf(t, h, "demo"); !strings.Contains(file, "      clientRedirectURIs:\n        - \""+web+"\"\n      owner: tom") {
		t.Errorf("the registry lacks the address:\n%s", file)
	}
	code, body := h.do(t, "GET", exposuresPath("demo"), tom, "")
	if code != http.StatusOK {
		t.Fatalf("GET = %d %v", code, body)
	}
	entry := entryOf(t, body, "nextcloud", "mcp")
	approval, _ := entry["approval"].(map[string]any)
	if added, _ := approval["clientRedirectURIs"].([]any); entry["state"] != "approved" || len(added) != 1 || added[0] != web {
		t.Fatalf("the approval is read back without its address: %v", entry)
	}
	// The profile's own are still shown as the profile's.
	if back, _ := entry["clientRedirectURIs"].([]any); len(back) != 1 || back[0] != "http://localhost/callback" {
		t.Fatalf("the profile's addresses changed: %v", entry["clientRedirectURIs"])
	}

	// New terms replace the old: an approval without addresses carries none.
	if code, body := h.do(t, "PUT", put, tom, `{"kind":"tokenEntry"}`); code != http.StatusAccepted {
		t.Fatalf("review = %d %v", code, body)
	}
	if file := registryOf(t, h, "demo"); strings.Contains(file, "clientRedirectURIs") {
		t.Errorf("the address outlived the approval that dropped it:\n%s", file)
	}

	// No token entry, no redirect address.
	if code, body := h.do(t, "PUT", "/v1/tenants/demo/exposures/nextcloud/shares", tom, `{"clientRedirectURIs":["`+web+`"]}`); code == http.StatusAccepted {
		t.Fatalf("a redirect address was approved on another kind of entry: %v", body)
	}
}
