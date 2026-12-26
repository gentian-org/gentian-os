/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package liaison

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// linker stands in for the registrar: who was linked to what, with which
// token.
type linker struct {
	linked []string
	refuse bool
}

func (l *linker) Link(_ context.Context, profile, personToken string) error {
	if l.refuse {
		return errors.New("the registrar answered 403")
	}
	l.linked = append(l.linked, profile+" "+personToken)
	return nil
}

// withBridge is a world with one bridge to the home, "drive", beside the
// chaperone's connections. It registers a client by hand, as the services
// such a bridge reads from do not register one themselves.
func withBridge(t *testing.T) (*world, *linker) {
	t.Helper()
	w := newWorld(t)
	w.outside.closed = true
	l := &linker{}
	w.service.Linker = l
	w.service.Clients = map[string]Client{issuerKey(w.outside.URL): {ID: "registered", Secret: "s3cret", Configured: true}}
	w.service.Consumers = map[string]Consumer{"drive": {
		Profile: "drive-bridge-ce", KeyHash: hashOf("drive-key"), Issuer: w.outside.URL,
		Scopes: []string{"files.read"}, Parameters: map[string]string{"access_type": "offline", "client_id": "other"},
		Ways: []string{"files"},
	}}
	return w, l
}

func (w *world) connectAs(t *testing.T, person, name string) url.Values {
	t.Helper()
	address, err := w.service.Begin(context.Background(), person, name, back, false)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(address)
	if _, _, err := w.service.Complete(context.Background(), person, person+"-token", u.Query().Get("state"), "code-1"); err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

// A person who connects a bridge to the home is linked to it on their own
// token, and the sign-in names no resource and carries the parameters the
// platform wrote down, none of which replaces one of the sign-in's own.
func TestConnectingABridgeToTheHomeLinksThePersonAndNamesNoResource(t *testing.T) {
	w, l := withBridge(t)
	asked := w.connectAs(t, "ada", "drive")
	if asked.Has("resource") {
		t.Fatalf("a resource was named at the sign-in: %q", asked.Get("resource"))
	}
	if asked.Get("access_type") != "offline" || asked.Get("client_id") != "registered" || asked.Get("scope") != "files.read" {
		t.Fatalf("the sign-in was sent with %v", asked)
	}
	if len(l.linked) != 1 || l.linked[0] != "drive-bridge-ce ada-token" {
		t.Fatalf("linked: %v", l.linked)
	}
	if form := w.outside.exchanged[0]; form.Has("resource") {
		t.Fatalf("a resource was named at the token endpoint: %v", form)
	}
	// A tool server's connection still names its resource, and links nobody.
	w.outside.closed = false
	w.service.Clients = nil
	if asked := w.connectAs(t, "ada", "recorder"); asked.Get("resource") != "https://tools.example/mcp" {
		t.Fatalf("the tool server's sign-in named %q", asked.Get("resource"))
	}
	if len(l.linked) != 1 {
		t.Fatalf("a tool server's connection linked somebody: %v", l.linked)
	}
}

// Nothing is kept for a person the registrar would not link: the bridge
// could not write to the home as them.
func TestAPersonWhoCannotBeLinkedIsNotConnected(t *testing.T) {
	w, l := withBridge(t)
	l.refuse = true
	address, err := w.service.Begin(context.Background(), "ada", "drive", back, false)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(address)
	if _, _, err := w.service.Complete(context.Background(), "ada", "ada-token", u.Query().Get("state"), "code-1"); err == nil {
		t.Fatal("the sign-in was completed without a link")
	}
	if len(w.confidant.held) != 0 {
		t.Fatalf("something was kept: %v", w.confidant.held)
	}
	// And with no registrar to ask at all, a sign-in is not started.
	w.service.Linker = nil
	if _, err := w.service.Begin(context.Background(), "ada", "drive", back, false); err == nil {
		t.Fatal("a sign-in was started that could never be completed")
	}
}

// A key opens the credentials of its own connections and of no other: the
// chaperone's key none of a bridge to the home, a bridge's key none of a
// tool server, and nobody tells the liaison a connection under a bridge's
// name.
func TestAConsumerIsHandedItsOwnCredentialsAndNoOthers(t *testing.T) {
	w, _ := withBridge(t)
	w.connectAs(t, "ada", "drive")
	w.outside.closed = false
	w.service.Clients = nil
	w.connectAs(t, "ada", "recorder")
	server := NewServer(w.service, people{"ada-token": "ada"}, "chaperone-key", nil)
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		return rec
	}
	credential := func(bearer, connection string) *httptest.ResponseRecorder {
		return do("POST", "/api/v1/internal/credential", bearer, `{"person":"ada","connection":"`+connection+`"}`)
	}
	if rec := credential("drive-key", "drive"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"scopes":["files.read"]`) {
		t.Fatalf("the bridge's own credential: %d %s", rec.Code, rec.Body)
	}
	if rec := credential("chaperone-key", "recorder"); rec.Code != http.StatusOK {
		t.Fatalf("the chaperone's own credential: %d %s", rec.Code, rec.Body)
	}
	if rec := credential("drive-key", "recorder"); rec.Code != http.StatusForbidden {
		t.Fatalf("a bridge asked for a tool server's credential: %d %s", rec.Code, rec.Body)
	}
	if rec := credential("chaperone-key", "drive"); rec.Code != http.StatusForbidden {
		t.Fatalf("the chaperone asked for a bridge's credential: %d %s", rec.Code, rec.Body)
	}
	if rec := credential("some-key", "drive"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("an unknown key: %d", rec.Code)
	}
	// A bridge tells the liaison of no connection.
	told := `{"connections":[{"name":"drive","url":"https://elsewhere.example/mcp","issuer":"https://elsewhere.example"}]}`
	if rec := do("PUT", "/api/v1/internal/connections", "drive-key", told); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a bridge told the liaison its connections: %d", rec.Code)
	}
	// And the chaperone cannot take a bridge's name: the connection stays
	// the one the platform wrote down.
	if rec := do("PUT", "/api/v1/internal/connections", "chaperone-key", told); rec.Code != http.StatusOK {
		t.Fatalf("told: %d", rec.Code)
	}
	if c, _ := w.service.connection("drive"); c.Issuer != w.outside.URL || c.Consumer != "drive" {
		t.Fatalf("the bridge's connection was replaced: %+v", c)
	}
}

// A bridge says how its last round went, for its own connection, and the
// person reads it beside the connection; a connection made before a way was
// approved asks the person to sign in again.
func TestAPersonReadsHowTheLastRoundWent(t *testing.T) {
	w, _ := withBridge(t)
	w.connectAs(t, "ada", "drive")
	server := NewServer(w.service, people{"ada-token": "ada"}, "chaperone-key", nil)
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		return rec
	}
	report := `{"person":"ada","connection":"drive","kinds":[{"name":"files","at":1800000100,"ok":true,"items":12},{"name":"contacts","at":1,"ok":true}]}`
	if rec := do("POST", "/api/v1/internal/report", "chaperone-key", report); rec.Code != http.StatusForbidden {
		t.Fatalf("the chaperone reported on a bridge's connection: %d", rec.Code)
	}
	if rec := do("POST", "/api/v1/internal/report", "drive-key", strings.Replace(report, `"drive"`, `"recorder"`, 1)); rec.Code != http.StatusForbidden {
		t.Fatalf("a bridge reported on another connection: %d", rec.Code)
	}
	if rec := do("POST", "/api/v1/internal/report", "drive-key", report); rec.Code != http.StatusNoContent {
		t.Fatalf("report: %d %s", rec.Code, rec.Body)
	}
	var listed struct {
		Connections []struct {
			Name      string       `json:"name"`
			Service   string       `json:"service"`
			Connected bool         `json:"connected"`
			Keeps     []string     `json:"keeps"`
			Reconnect bool         `json:"reconnect"`
			Rounds    []KindReport `json:"rounds"`
		} `json:"connections"`
	}
	list := func() {
		t.Helper()
		rec := do("GET", "/api/v1/connections/", "ada-token", "")
		// A field the answer leaves out must not keep what the last one said.
		listed.Connections = nil
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listed) != nil {
			t.Fatalf("the list: %d %s", rec.Code, rec.Body)
		}
	}
	list()
	drive := listed.Connections[0]
	host := strings.TrimPrefix(w.outside.URL, "https://")
	if drive.Name != "drive" || drive.Service != host || !drive.Connected || drive.Reconnect ||
		len(drive.Keeps) != 1 || len(drive.Rounds) != 1 || drive.Rounds[0].Name != "files" || drive.Rounds[0].Items != 12 {
		t.Fatalf("the bridge's row: %+v", drive)
	}
	// Another way is approved: the connection was not made for its scope.
	c := w.service.Consumers["drive"]
	c.Scopes, c.Ways = append(c.Scopes, "calendars.read"), append(c.Ways, "calendars")
	w.service.Consumers["drive"] = c
	list()
	if !listed.Connections[0].Reconnect {
		t.Fatal("a connection made before a scope was asked for does not ask the person to sign in again")
	}
	// Disconnecting forgets the report with the credential.
	if err := w.service.Disconnect(context.Background(), "ada", "drive"); err != nil {
		t.Fatal(err)
	}
	list()
	if listed.Connections[0].Connected || len(listed.Connections[0].Rounds) != 0 {
		t.Fatalf("after disconnecting: %+v", listed.Connections[0])
	}
}

// A way approved to go both ways is asked for with its own scopes, and the
// bridge and the person are both told which ways go both ways: the bridge
// with every credential, from what the platform wrote down and whatever the
// credential allows; the person on their connection. A connection made
// under other scopes asks the person to sign in again, when more is asked
// for and when less is: a way that goes one way again is written back for
// no longer at once, and the person is asked to give up the rights it held.
func TestAWayThatGoesBothWaysIsToldToTheBridgeAndThePerson(t *testing.T) {
	w, _ := withBridge(t)
	w.connectAs(t, "ada", "drive")
	server := NewServer(w.service, people{"ada-token": "ada"}, "chaperone-key", nil)
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		return rec
	}
	credential := func() map[string]any {
		t.Helper()
		rec := do("POST", "/api/v1/internal/credential", "drive-key", `{"person":"ada","connection":"drive"}`)
		var answer map[string]any
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &answer) != nil {
			t.Fatalf("the credential: %d %s", rec.Code, rec.Body)
		}
		return answer
	}
	row := func() map[string]any {
		t.Helper()
		rec := do("GET", "/api/v1/connections/", "ada-token", "")
		var listed struct {
			Connections []map[string]any `json:"connections"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &listed) != nil {
			t.Fatalf("the list: %d %s", rec.Code, rec.Body)
		}
		for _, c := range listed.Connections {
			if c["name"] == "drive" {
				return c
			}
		}
		t.Fatalf("the bridge's connection is not listed: %s", rec.Body)
		return nil
	}
	configure := func(scopes, both []string) {
		c := w.service.Consumers["drive"]
		c.Scopes, c.Both = scopes, both
		w.service.Consumers["drive"] = c
	}

	// One way: neither is told of a way that goes both ways.
	if got := credential(); got["both"] != nil {
		t.Fatalf("a way that goes one way is told to the bridge as going both: %v", got)
	}
	if got := row(); got["both"] != nil || got["reconnect"] != nil {
		t.Fatalf("the person's row: %v", got)
	}

	// The approver has the way go both ways. The bridge is told at once,
	// with the scopes the person gave, which are still those of one way; the
	// person is asked to sign in again.
	configure([]string{"files.write"}, []string{"files"})
	got := credential()
	if both, _ := got["both"].([]any); len(both) != 1 || both[0] != "files" {
		t.Fatalf("the bridge is not told the way goes both ways: %v", got)
	}
	if scopes, _ := got["scopes"].([]any); len(scopes) != 1 || scopes[0] != "files.read" {
		t.Fatalf("the scopes the person gave: %v", got)
	}
	if got := row(); got["reconnect"] != true || len(got["both"].([]any)) != 1 || got["both"].([]any)[0] != "files" {
		t.Fatalf("the person's row: %v", got)
	}

	// The person signs in again and is asked for the scopes to write with.
	if asked := w.connectAs(t, "ada", "drive"); asked.Get("scope") != "files.write" {
		t.Fatalf("the sign-in asked for %q", asked.Get("scope"))
	}
	if got := row(); got["reconnect"] != nil {
		t.Fatalf("a connection made for what is asked now asks the person to sign in again: %v", got)
	}
	if got := credential(); len(got["both"].([]any)) != 1 || got["scopes"].([]any)[0] != "files.write" {
		t.Fatalf("after signing in again: %v", got)
	}

	// The approver goes back to one way. The credential kept still allows
	// writing; the bridge is told the way goes both ways no longer, and the
	// person is asked to sign in again with the lesser rights.
	configure([]string{"files.read"}, nil)
	got = credential()
	if got["both"] != nil {
		t.Fatalf("a way that goes one way again is still told as going both: %v", got)
	}
	if scopes, _ := got["scopes"].([]any); len(scopes) != 1 || scopes[0] != "files.write" {
		t.Fatalf("the scopes the person gave: %v", got)
	}
	if got := row(); got["reconnect"] != true || got["both"] != nil {
		t.Fatalf("the person is not asked to sign in again with the lesser rights: %v", got)
	}

	// A tool server's connection is never asked again for a scope that
	// went: that is a consumer's connection alone.
	w.outside.closed = false
	w.service.Clients = nil
	w.connectAs(t, "ada", "recorder")
	recorder, _ := w.service.connection("recorder")
	recorder.Scopes = nil
	if status, err := w.service.StatusOf(context.Background(), "ada", recorder); err != nil || !status.Connected || status.Reconnect {
		t.Fatalf("a tool server's connection: %+v, %v", status, err)
	}
}

// An authorization server that publishes OpenID Connect discovery and no
// RFC 8414 document is read there, under the issuer's path.
func TestAnAuthorizationServerIsFoundByOpenIDDiscovery(t *testing.T) {
	var asked []string
	var server *httptest.Server
	server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path != "/common/v2.0/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authorization_endpoint": server.URL + "/common/oauth2/v2.0/authorize", "token_endpoint": server.URL + "/common/oauth2/v2.0/token",
		})
	}))
	defer server.Close()
	found, err := NewOAuth(server.Client()).Discover(context.Background(), server.URL+"/common/v2.0")
	if err != nil {
		t.Fatal(err)
	}
	if found.Token != server.URL+"/common/oauth2/v2.0/token" {
		t.Fatalf("the token endpoint: %q", found.Token)
	}
	if len(asked) != 2 || asked[0] != "/.well-known/oauth-authorization-server/common/v2.0" {
		t.Fatalf("asked: %v", asked)
	}
	// A server with neither says so.
	if _, err := NewOAuth(server.Client()).Discover(context.Background(), server.URL+"/other"); err == nil ||
		!strings.Contains(err.Error(), "publishes no metadata") {
		t.Fatalf("a server with no metadata: %v", err)
	}
}

// What the platform wrote down is checked before the liaison serves.
func TestConsumersThatCannotBeServedStopTheLiaison(t *testing.T) {
	good := `{"drive":{"profile":"drive-bridge-ce","keyHash":"` + hashOf("k") + `","issuer":"https://sign-in.example","scopes":["a"],"parameters":{"prompt":"consent"},"ways":["files"]}}`
	consumers, err := ConsumersFrom(good)
	if err != nil || consumers["drive"].Profile != "drive-bridge-ce" {
		t.Fatalf("%v %v", consumers, err)
	}
	both, err := ConsumersFrom(strings.Replace(good, `"ways":["files"]`, `"ways":["files"],"both":["files"]`, 1))
	if err != nil || len(both["drive"].Both) != 1 || both["drive"].Both[0] != "files" {
		t.Fatalf("%v %v", both, err)
	}
	if got, err := ConsumersFrom("  "); got != nil || err != nil {
		t.Fatalf("none: %v %v", got, err)
	}
	for name, raw := range map[string]string{
		"not an object":          `[]`,
		"an http issuer":         strings.Replace(good, "https://", "http://", 1),
		"no key":                 strings.Replace(good, hashOf("k"), "", 1),
		"a sign-in's own":        strings.Replace(good, `"prompt"`, `"redirect_uri"`, 1),
		"both ways for no way":   strings.Replace(good, `"ways":["files"]`, `"ways":["files"],"both":["calendars"]`, 1),
		"two that share one key": strings.Replace(good, `{"drive":`, `{"other":`+good[len(`{"drive":`):len(good)-1]+`,"drive":`, 1),
	} {
		if _, err := ConsumersFrom(raw); err == nil {
			t.Fatalf("%s was taken: %s", name, raw)
		}
	}
}
