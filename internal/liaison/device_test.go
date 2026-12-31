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
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// deviceOutside is an authorization server that registers no clients and
// hands a public client device codes, as far as the liaison asks.
type deviceOutside struct {
	*httptest.Server
	// asked are the requests for a device code, and polled those for its
	// grant.
	asked  []url.Values
	polled []url.Values
	// says is what the token endpoint answers a device code with until the
	// person has confirmed: an error code, or "" once they have.
	says string
	// with200 has it say "not yet" with status 200, as some servers do.
	with200 bool
	// none: the server's metadata names no endpoint for device codes.
	none bool
	// basic is whether any token request carried an Authorization header.
	basic bool
}

func newDeviceWorld(t *testing.T) (*world, *deviceOutside) {
	t.Helper()
	o := &deviceOutside{says: "authorization_pending"}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		said := map[string]any{
			"issuer": o.URL, "authorization_endpoint": o.URL + "/authorize", "token_endpoint": o.URL + "/token",
			"device_authorization_endpoint": o.URL + "/device",
		}
		if o.none {
			delete(said, "device_authorization_endpoint")
		}
		_ = json.NewEncoder(w).Encode(said)
	})
	mux.HandleFunc("POST /device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		o.asked = append(o.asked, r.PostForm)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "device-1", "user_code": "WDJB-MJHT", "verification_uri": o.URL + "/confirm",
			"expires_in": 900, "interval": 5,
		})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		o.polled = append(o.polled, r.PostForm)
		if _, _, ok := r.BasicAuth(); ok {
			o.basic = true
		}
		if r.PostForm.Get("grant_type") == "refresh_token" {
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-2", "refresh_token": "lasting-2", "expires_in": 600})
			return
		}
		if o.says != "" {
			if !o.with200 {
				w.WriteHeader(http.StatusBadRequest)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"error": o.says})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "access-1", "refresh_token": "lasting-1", "expires_in": 600})
	})
	o.Server = httptest.NewTLSServer(mux)
	t.Cleanup(o.Close)

	w := &world{confidant: &confidant{held: map[string]string{}, with: map[string]string{}}, now: time.Unix(1_800_000_000, 0)}
	client := o.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	w.service = NewService(NewOAuth(client), w.confidant, "Workspace")
	w.service.Now = func() time.Time { return w.now }
	clients, err := ClientsFrom(`{"recorder": {"issuer": "` + o.URL + `", "client_id": "public-1", "device": true}}`)
	if err != nil {
		t.Fatal(err)
	}
	w.service.Clients = clients
	w.service.Tell([]Connection{{Name: "recorder", URL: "https://tools.example/mcp", Issuer: o.URL, Scopes: []string{"read"}}})
	return w, o
}

func TestAPersonSignsInByDeviceCodeAsAPublicClient(t *testing.T) {
	w, o := newDeviceWorld(t)
	ctx := context.Background()
	if !w.service.ByCode("recorder") || w.service.ByCode("nothing") {
		t.Fatal("which connections are signed in at by code")
	}
	// Nobody is sent to the service for such a connection.
	if _, err := w.service.Begin(ctx, "ada", "recorder", back, false); err == nil {
		t.Fatal("a sign-in by redirect was started as a client made for device codes")
	}
	shown, err := w.service.BeginByCode(ctx, "ada", "recorder", false)
	if err != nil {
		t.Fatal(err)
	}
	// The code holds no longer than a sign-in is waited for.
	if shown.Code != "WDJB-MJHT" || shown.At != o.URL+"/confirm" || shown.Interval != 5 || shown.ExpiresIn != 600 || shown.State == "" {
		t.Fatalf("shown %+v", shown)
	}
	if strings.Contains(shown.State, "device-1") {
		t.Fatal("the page is told the code the token endpoint is asked with")
	}
	if got := o.asked[0]; got.Get("client_id") != "public-1" || got.Get("scope") != "read" ||
		got.Get("resource") != "https://tools.example/mcp" || got.Get("client_secret") != "" {
		t.Fatalf("asked for a code with %+v", got)
	}

	// The service is asked no more often than it said, however often the
	// liaison is.
	if _, _, wait, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); !errors.Is(err, ErrPending) || wait < 1 || len(o.polled) != 0 {
		t.Fatalf("asked at once: wait %d, %v, polled %d", wait, err, len(o.polled))
	}
	w.now = w.now.Add(5 * time.Second)
	if _, _, wait, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); !errors.Is(err, ErrPending) || wait != 5 || len(o.polled) != 1 {
		t.Fatalf("not confirmed yet: wait %d, %v, polled %d", wait, err, len(o.polled))
	}
	if got := o.polled[0]; got.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
		got.Get("device_code") != "device-1" || got.Get("client_id") != "public-1" || got.Get("client_secret") != "" {
		t.Fatalf("asked for the grant with %+v", got)
	}
	// Asked to slow down, it waits five seconds longer from then on.
	o.says = "slow_down"
	w.now = w.now.Add(5 * time.Second)
	if _, _, wait, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); !errors.Is(err, ErrPending) || wait != 10 {
		t.Fatalf("slowed down: wait %d, %v", wait, err)
	}
	w.now = w.now.Add(5 * time.Second)
	if _, _, _, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); !errors.Is(err, ErrPending) || len(o.polled) != 2 {
		t.Fatalf("asked before the longer wait was over: %v, polled %d", err, len(o.polled))
	}
	// Somebody else cannot finish it, and it stays the person's.
	o.says = ""
	w.now = w.now.Add(5 * time.Second)
	if _, _, _, err := w.service.Confirm(ctx, "grace", "grace-token", shown.State); err == nil || len(o.polled) != 2 {
		t.Fatalf("another person asked about the sign-in: %v", err)
	}
	name, desktop, _, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State)
	if err != nil || name != "recorder" || desktop {
		t.Fatalf("confirmed: %q %v %v", name, desktop, err)
	}
	if w.confidant.with["ada/recorder"] != "ada-token" {
		t.Fatal("the first entry was not kept with the person's own token")
	}
	if kept := w.confidant.held["ada/recorder"]; !strings.Contains(kept, `"device":true`) || !strings.Contains(kept, `"lasting-1"`) {
		t.Fatalf("kept %s", kept)
	}
	// A code is confirmed once.
	if _, _, _, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); err == nil || errors.Is(err, ErrPending) {
		t.Fatalf("confirmed twice: %v", err)
	}
	// The renewal while the person is away shows the id alone.
	w.now = w.now.Add(9 * time.Minute)
	if credential, _, err := w.service.Credential(ctx, "ada", "recorder"); err != nil || credential != "access-2" {
		t.Fatalf("renewed %q: %v", credential, err)
	}
	last := o.polled[len(o.polled)-1]
	if last.Get("grant_type") != "refresh_token" || last.Get("client_id") != "public-1" || last.Get("client_secret") != "" || o.basic {
		t.Fatalf("renewed with %+v, a header %v", last, o.basic)
	}
	// A client that is no longer one for device codes cannot be renewed as.
	w.service.Clients = map[string]Client{issuerKey(o.URL): {ID: "public-1", Secret: "s", Configured: true}}
	w.now = w.now.Add(9 * time.Minute)
	if _, _, err := w.service.Credential(ctx, "ada", "recorder"); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("renewed as another kind of client: %v", err)
	}
}

func TestADeviceCodeThatIsDeclinedOrRanOutEndsTheSignIn(t *testing.T) {
	ctx := context.Background()
	for says, want := range map[string]error{"access_denied": ErrDeclined, "expired_token": ErrGrantRefused, "device_flow_disabled": ErrGrantRefused} {
		for _, with200 := range []bool{false, true} {
			w, o := newDeviceWorld(t)
			o.with200 = with200
			shown, err := w.service.BeginByCode(ctx, "ada", "recorder", true)
			if err != nil {
				t.Fatal(err)
			}
			o.says = says
			w.now = w.now.Add(5 * time.Second)
			_, desktop, wait, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State)
			if !errors.Is(err, want) || wait != 0 || !desktop {
				t.Fatalf("%s (200: %v): wait %d, desktop %v, %v", says, with200, wait, desktop, err)
			}
			// It is over: the service is not asked about it again.
			w.now = w.now.Add(time.Minute)
			if _, _, _, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); err == nil || len(o.polled) != 1 {
				t.Fatalf("%s: asked about a sign-in that ended: %v", says, err)
			}
			if len(w.confidant.held) != 0 {
				t.Fatalf("%s: something was kept", says)
			}
		}
	}
	// A code nobody confirmed in time is not asked about either.
	w, o := newDeviceWorld(t)
	shown, _ := w.service.BeginByCode(ctx, "ada", "recorder", false)
	w.now = w.now.Add(pendingFor)
	if _, _, _, err := w.service.Confirm(ctx, "ada", "ada-token", shown.State); err == nil || errors.Is(err, ErrPending) || len(o.polled) != 0 {
		t.Fatalf("a code that ran out: %v", err)
	}
}

func TestDeviceCodesAreAskedOnlyOfAServerThatOffersThemAndOnlyAsAClientMadeForThem(t *testing.T) {
	ctx := context.Background()
	w, o := newDeviceWorld(t)
	o.none = true
	if _, err := w.service.BeginByCode(ctx, "ada", "recorder", false); !errors.Is(err, ErrNoDeviceCodes) {
		t.Fatalf("a server without device codes: %v", err)
	}
	// A client registered by hand with a secret is not signed in as by code.
	w = handRegistered(t)
	if w.service.ByCode("recorder") {
		t.Fatal("a client with a secret is signed in as by code")
	}
	if _, err := w.service.BeginByCode(ctx, "ada", "recorder", false); err == nil {
		t.Fatal("a device code was asked for as a client with a secret")
	}
	if _, err := ClientsFrom(`{"x": {"issuer": "https://a.example", "client_id": "a", "client_secret": "s", "device": true}}`); err == nil {
		t.Fatal("a client for device codes with a secret was taken")
	}
	// A sign-in by redirect is not finished by asking about a code, nor the
	// other way round.
	address, err := w.service.Begin(ctx, "ada", "recorder", back, false)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(address)
	if _, _, _, err := w.service.Confirm(ctx, "ada", "ada-token", u.Query().Get("state")); err == nil || errors.Is(err, ErrPending) {
		t.Fatalf("a sign-in by redirect was asked about as one by code: %v", err)
	}
	w, _ = newDeviceWorld(t)
	shown, _ := w.service.BeginByCode(ctx, "ada", "recorder", false)
	if _, _, err := w.service.Complete(ctx, "ada", "ada-token", shown.State, "code-1"); err == nil {
		t.Fatal("a sign-in by code was finished with a code from a redirect")
	}
}

// The page is shown the code and asks until the person has confirmed it. The
// desktop is never shown one: it is answered the page's address, where the
// sign-in is started for the person, who goes back to the desktop afterwards.
func TestTheRoutesOfASignInByDeviceCode(t *testing.T) {
	w, o := newDeviceWorld(t)
	server := NewServer(w.service, people{"ada-token": "ada"}, "chaperone-key", nil)
	server.Edge = people{"ada-edge": "ada"}
	server.Host, server.DesktopHost = "liaison.acme.example", "desktop.acme.example"
	do := func(target, bearer, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", target, strings.NewReader(body))
		r.Host = "liaison.acme.example"
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set(requestHeader, "1")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, r)
		return rec
	}
	rec := do("/api/v1/connections/recorder/connect", "ada-edge", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"url":"https://liaison.acme.example/connections/?connect=recorder\u0026from=desktop"`) ||
		strings.Contains(rec.Body.String(), "WDJB") || len(o.asked) != 0 {
		t.Fatalf("the desktop's connect: %d %s", rec.Code, rec.Body)
	}
	rec = do("/api/v1/connections/recorder/connect?from=desktop", "ada-token", "")
	var started struct {
		Device Shown `json:"device"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &started); err != nil || rec.Code != http.StatusOK || started.Device.Code != "WDJB-MJHT" {
		t.Fatalf("the page's connect: %d %s", rec.Code, rec.Body)
	}
	if strings.Contains(rec.Body.String(), "device-1") {
		t.Fatal("the page is told the code the token endpoint is asked with")
	}
	state := `{"state":"` + started.Device.State + `"}`
	if rec := do("/api/v1/connections/recorder/confirm", "ada-token", `{}`); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("no state: %d", rec.Code)
	}
	if rec := do("/api/v1/connections/recorder/confirm", "ada-token", state); rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"wait":`) {
		t.Fatalf("not confirmed yet: %d %s", rec.Code, rec.Body)
	}
	o.says = ""
	w.now = w.now.Add(5 * time.Second)
	rec = do("/api/v1/connections/recorder/confirm", "ada-token", state)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"connected":"recorder"`) ||
		!strings.Contains(rec.Body.String(), `"back":"https://desktop.acme.example/?account=connections\u0026connected=recorder"`) {
		t.Fatalf("confirmed: %d %s", rec.Code, rec.Body)
	}
	if rec := do("/api/v1/connections/recorder/confirm", "ada-token", state); rec.Code != http.StatusConflict {
		t.Fatalf("asked about a sign-in that is finished: %d %s", rec.Code, rec.Body)
	}
	// Declined at the service, the person is told so, at the page.
	rec = do("/api/v1/connections/recorder/connect", "ada-token", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	o.says = "access_denied"
	w.now = w.now.Add(5 * time.Second)
	rec = do("/api/v1/connections/recorder/confirm", "ada-token", `{"state":"`+started.Device.State+`"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"failed":"declined"`) || !strings.Contains(rec.Body.String(), `"back":""`) {
		t.Fatalf("declined: %d %s", rec.Code, rec.Body)
	}
}
