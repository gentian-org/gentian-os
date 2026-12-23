/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package secrets_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
)

// newFakeBao returns an httptest.Server that emulates the OpenBao KV v2 API
// just enough for the seeder unit tests.
func newFakeBao() *httptest.Server {
	data := map[string]map[string]string{}
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/v1/secret/data/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, prefix)
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodGet:
			v, ok := data[key]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": v}})
		case http.MethodPost:
			var body struct {
				Data    map[string]string `json:"data"`
				Options struct {
					CAS *int `json:"cas"`
				} `json:"options"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if body.Options.CAS != nil && *body.Options.CAS == 0 {
				if _, exists := data[key]; exists {
					http.Error(w, `{"errors":["check-and-set parameter did not match the current version"]}`, http.StatusBadRequest)
					return
				}
			}
			data[key] = body.Data
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	}))
}

func newClient(t *testing.T, addr string) *secrets.KVClient {
	t.Helper()
	c := secrets.NewKVClient(addr, "test-role", "")
	c.SetStaticToken("static")
	return c
}

func TestKVClientPutOnceIsIdempotent(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	c := newClient(t, srv.URL)

	ctx := context.Background()
	path := "gentian-os/tenants/t/apps/a/oidc"
	if err := c.PutOnce(ctx, path, map[string]string{"client-secret": "first"}); err != nil {
		t.Fatalf("first put: %v", err)
	}
	if err := c.PutOnce(ctx, path, map[string]string{"client-secret": "second"}); err != nil {
		t.Fatalf("second put: %v", err)
	}
	got, err := c.Get(ctx, path)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got["client-secret"] != "first" {
		t.Fatalf("PutOnce overwrote: got %q, want %q", got["client-secret"], "first")
	}
}

func TestSeederSeedOIDCUpdatesIssuerPreservesSecret(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	s := secrets.NewSeeder(newClient(t, srv.URL), secrets.NewDeriver("unit-test-master"))

	ctx := context.Background()
	first, err := s.SeedOIDC(ctx, "demo", "test-app",
		"https://id.example/realms/demo", "test-oidc-client")
	if err != nil {
		t.Fatalf("first seed: %v", err)
	}
	second, err := s.SeedOIDC(ctx, "demo", "test-app",
		"https://id.example/auth/realms/demo", "test-oidc-client")
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if second.Issuer != "https://id.example/auth/realms/demo" {
		t.Fatalf("issuer not updated: %q", second.Issuer)
	}
	if first.ClientSecret != second.ClientSecret {
		t.Fatalf("client secret changed: %q → %q", first.ClientSecret, second.ClientSecret)
	}
}

func TestSeederSeedOIDCReturnsStoredSecretOnRepeat(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	d := secrets.NewDeriver("unit-test-master")
	s := secrets.NewSeeder(newClient(t, srv.URL), d)

	ctx := context.Background()
	first, err := s.SeedOIDC(ctx, "gtn-demo", "element",
		"https://id.example/realms/gtn-demo", "gtn-demo-element")
	if err != nil {
		t.Fatalf("first seed: %v", err)
	}
	second, err := s.SeedOIDC(ctx, "gtn-demo", "element",
		"https://id.example/realms/gtn-demo", "gtn-demo-element")
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if first.ClientSecret != second.ClientSecret {
		t.Fatalf("client secret changed between reconciles: %q → %q", first.ClientSecret, second.ClientSecret)
	}
	if first.ClientSecret == "" || len(first.ClientSecret) != 40 {
		t.Fatalf("unexpected client secret %q", first.ClientSecret)
	}
}

func TestSeederSeedAppSecretWriteOnce(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	s := secrets.NewSeeder(newClient(t, srv.URL), secrets.NewDeriver("unit-test-master"))

	ctx := context.Background()
	v1, err := s.SeedAppSecret(ctx, "gtn-demo", "element", "registration_shared_secret")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	v2, err := s.SeedAppSecret(ctx, "gtn-demo", "element", "registration_shared_secret")
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if v1 != v2 || v1 == "" {
		t.Fatalf("not stable: %q vs %q", v1, v2)
	}
}

// TestDeriverDeterministicAcrossInstances verifies that two Derivers
// constructed from the same master produce identical output for the same
// (salt, info) — this is the property that lets uninstalling and
// reinstalling an app return identical credentials.
func TestDeriverDeterministicAcrossInstances(t *testing.T) {
	d1 := secrets.NewDeriver("master-X")
	d2 := secrets.NewDeriver("master-X")
	salt := secrets.CategoryPath("acme", "element", "oidc")
	a := d1.Derive(salt, "client-secret", 40)
	b := d2.Derive(salt, "client-secret", 40)
	if a != b {
		t.Fatalf("HKDF non-deterministic: %q vs %q", a, b)
	}
	if len(a) != 40 {
		t.Fatalf("wrong length: %d", len(a))
	}
}

// TestDeriverDifferentTenantsDifferentSecrets verifies that the tenant
// component of CategoryPath actually changes the derived value, so a single
// shared master is collision-free across tenants.
func TestDeriverDifferentTenantsDifferentSecrets(t *testing.T) {
	d := secrets.NewDeriver("master-X")
	a := d.Derive(secrets.CategoryPath("tenant-a", "element", "oidc"), "client-secret", 40)
	b := d.Derive(secrets.CategoryPath("tenant-b", "element", "oidc"), "client-secret", 40)
	if a == b {
		t.Fatalf("tenant salt did not diversify output")
	}
}

// TestDeriverKernelPathOmitsTenant documents that kernel-shared secrets do
// not include a tenant component.
func TestDeriverKernelPathOmitsTenant(t *testing.T) {
	got := secrets.KernelPath("internal", "master-password")
	want := "gentian-os/kernel/internal/master-password"
	if got != want {
		t.Fatalf("KernelPath mismatch: %q vs %q", got, want)
	}
}

func TestDeriverSaltDiversifiesOutput(t *testing.T) {
	d1 := secrets.NewDeriver("master-X", "salt-A")
	d2 := secrets.NewDeriver("master-X", "salt-B")
	salt := secrets.CategoryPath("acme", "element", "oidc")
	a := d1.Derive(salt, "client-secret", 40)
	b := d2.Derive(salt, "client-secret", 40)
	if a == b {
		t.Fatalf("per-cluster salt did not diversify output")
	}
}

func TestSeederSeedCacheRecordsUser(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	s := secrets.NewSeeder(newClient(t, srv.URL), secrets.NewDeriver("unit-test-master"))

	ctx := context.Background()
	first, err := s.SeedCache(ctx, "demo", "test-app", secrets.CacheCreds{
		Host: "cache.kernel.svc", Port: "6379", User: "demo-test-app",
	})
	if err != nil {
		t.Fatalf("first seed: %v", err)
	}
	if first.User != "demo-test-app" {
		t.Fatalf("user not recorded: %q", first.User)
	}
	if first.Password == "" {
		t.Fatal("password not derived")
	}

	// A reconcile that does not supply the user must not erase the stored one,
	// and must keep returning the same derived password.
	second, err := s.SeedCache(ctx, "demo", "test-app", secrets.CacheCreds{
		Host: "cache.kernel.svc", Port: "6379",
	})
	if err != nil {
		t.Fatalf("second seed: %v", err)
	}
	if second.User != "demo-test-app" {
		t.Fatalf("stored user clobbered: %q", second.User)
	}
	if second.Password != first.Password {
		t.Fatalf("password changed: %q → %q", first.Password, second.Password)
	}
}

func TestSeederSeedCacheOmitsUserWhenEngineHasNone(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	s := secrets.NewSeeder(newClient(t, srv.URL), secrets.NewDeriver("unit-test-master"))

	// memcached has no per-app ACL user; the record must not carry an empty one.
	got, err := s.SeedCache(context.Background(), "demo", "memcached-app", secrets.CacheCreds{
		Host: "memcached.kernel.svc", Port: "11211",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if got.User != "" {
		t.Fatalf("unexpected user: %q", got.User)
	}
}

// The key an app presents to the model gateway is generated like a database
// password: derived for this tenant and app, so an app installed again holds
// the key it held; write-once; and nothing a person could write down from
// the tenant's and the app's names without the master.
func TestSeederSeedModelAccessIsStablePerTenantAndApp(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	s := secrets.NewSeeder(newClient(t, srv.URL), secrets.NewDeriver("unit-test-master"))
	ctx := context.Background()

	first, err := s.SeedModelAccess(ctx, "demo", "chat", "sk-", "http://gateway:4000/v1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(first.APIKey, "sk-") || len(first.APIKey) != len("sk-")+48 {
		t.Fatalf("key = %q", first.APIKey)
	}
	if strings.Contains(first.APIKey, "demo") || strings.Contains(first.APIKey, "chat") {
		t.Fatalf("key %q carries a name", first.APIKey)
	}
	// Again, and with the gateway moved: the same key, the new address.
	second, err := s.SeedModelAccess(ctx, "demo", "chat", "sk-", "http://moved:4000/v1")
	if err != nil {
		t.Fatal(err)
	}
	if second.APIKey != first.APIKey || second.BaseURL != "http://moved:4000/v1" {
		t.Fatalf("second = %+v, first = %+v", second, first)
	}
	// Another app, and the same app of another tenant, hold other keys.
	for _, other := range [][2]string{{"demo", "wiki"}, {"other", "chat"}} {
		got, err := s.SeedModelAccess(ctx, other[0], other[1], "sk-", "http://gateway:4000/v1")
		if err != nil {
			t.Fatal(err)
		}
		if got.APIKey == first.APIKey {
			t.Errorf("%s/%s holds the key of demo/chat", other[0], other[1])
		}
	}
	// A vault emptied by a purge and seeded again by the same master gives
	// the key back, as it does a database password.
	fresh := newFakeBao()
	defer fresh.Close()
	again, err := secrets.NewSeeder(newClient(t, fresh.URL), secrets.NewDeriver("unit-test-master")).
		SeedModelAccess(ctx, "demo", "chat", "sk-", "http://gateway:4000/v1")
	if err != nil || again.APIKey != first.APIKey {
		t.Errorf("after a purge: %q, %v; want the derived key again", again.APIKey, err)
	}
	// In random mode it is random, and still write-once.
	random := secrets.NewSeeder(newClient(t, fresh.URL), nil).WithMode(fixed(secrets.ModeRandom))
	a, err := random.SeedModelAccess(ctx, "demo", "notes", "sk-", "http://gateway:4000/v1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := random.SeedModelAccess(ctx, "demo", "notes", "sk-", "http://gateway:4000/v1")
	if err != nil || a.APIKey != b.APIKey || a.APIKey == first.APIKey {
		t.Errorf("random key: %q then %q, %v", a.APIKey, b.APIKey, err)
	}
}

// The empty SMTP record a tenant without mail gets is replaced by real values,
// and real values are never replaced by empty ones.
func TestSeedSMTPReplacesOnlyTheEmptyRecord(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	ctx := context.Background()
	s := secrets.NewSeeder(newClient(t, srv.URL), nil)
	path := secrets.CategoryPath("t", "app", "smtp")

	if err := s.SeedEmptySMTP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"host", "port", "user", "password"} {
		if v, ok := got[k]; !ok || v != "" {
			t.Fatalf("empty record %s = %q (present %v), want present and empty", k, v, ok)
		}
	}

	real := secrets.SMTPCreds{Host: "smtp.example.com", Port: "587", User: "u", Password: "p"}
	creds, err := s.SeedSMTP(ctx, "t", "app", real)
	if err != nil {
		t.Fatal(err)
	}
	if creds != real {
		t.Fatalf("SeedSMTP over the empty record = %+v, want %+v", creds, real)
	}

	if err := s.SeedEmptySMTP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	creds, err = s.SeedSMTP(ctx, "t", "app", secrets.SMTPCreds{})
	if err != nil {
		t.Fatal(err)
	}
	if creds != real {
		t.Fatalf("real record became %+v after empty seeds, want %+v", creds, real)
	}
}

// Same for IMAP.
func TestSeedIMAPReplacesOnlyTheEmptyRecord(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	ctx := context.Background()
	s := secrets.NewSeeder(newClient(t, srv.URL), nil)
	path := secrets.CategoryPath("t", "app", "imap")

	if err := s.SeedEmptyIMAP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedIMAP(ctx, "t", "app", secrets.IMAPCreds{Host: "imap.example.org", Port: "993"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SeedEmptyIMAP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Read(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if got["host"] != "imap.example.org" || got["port"] != "993" {
		t.Fatalf("imap record = %v, want the real one", got)
	}
}

// SyncSMTP replaces an empty record, follows changed values and never
// writes an empty one.
func TestSyncSMTPFollowsValues(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	ctx := context.Background()
	s := secrets.NewSeeder(newClient(t, srv.URL), nil)
	path := secrets.CategoryPath("t", "app", "smtp")

	if err := s.SeedEmptySMTP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []secrets.SMTPCreds{
		{Host: "smtp.example.com", Port: "587", User: "a", Password: "1"},
		{Host: "smtp.example.com", Port: "587", User: "b", Password: "2"},
	} {
		if err := s.SyncSMTP(ctx, "t", "app", want); err != nil {
			t.Fatal(err)
		}
		got, err := s.Read(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if got["host"] != want.Host || got["port"] != want.Port || got["user"] != want.User || got["password"] != want.Password {
			t.Fatalf("record = %v, want %+v", got, want)
		}
	}
	if err := s.SyncSMTP(ctx, "t", "app", secrets.SMTPCreds{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Read(ctx, path); got["user"] != "b" {
		t.Fatalf("empty sync changed the record to %v", got)
	}
}

// A contract's user is the contract's from the moment its path is seeded: a
// provider that makes the account its consumers sign in with is installed
// before any of them is bound. A path seeded before the user was is given it,
// and what the path held besides is left as it is.
func TestSeedContractGivesTheContractItsUser(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	c := newClient(t, srv.URL)
	s := secrets.NewSeeder(c, secrets.NewDeriver("unit-test-master"))
	ctx := context.Background()

	first, err := s.SeedContract(ctx, "acme", "process-engine")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	path := secrets.ContractPath("acme", "process-engine")
	got, err := c.Get(ctx, path)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got["user"] != "gentian-contract-process-engine" || got["endpoint"] != "" || got["password"] != first.Password {
		t.Fatalf("a new path holds user %q, endpoint %q", got["user"], got["endpoint"])
	}
	// The client a program signs people in through is the binding's to fill,
	// like the endpoint: there, and empty.
	if client, ok := got["client"]; !ok || client != "" {
		t.Fatalf("a new path holds client %q (there: %v)", client, ok)
	}

	// As a cluster seeded it before, with an endpoint a binding wrote since.
	old := secrets.ContractPath("acme", "files")
	if err := c.Put(ctx, old, map[string]string{"password": "kept", "endpoint": "http://files:8080/dav", "user": ""}); err != nil {
		t.Fatalf("put: %v", err)
	}
	again, err := s.SeedContract(ctx, "acme", "files")
	if err != nil {
		t.Fatalf("seed over an older path: %v", err)
	}
	got, err = c.Get(ctx, old)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got["user"] != "gentian-contract-files" || got["password"] != "kept" || again.Password != "kept" || got["endpoint"] != "http://files:8080/dav" {
		t.Fatalf("an older path holds user %q, endpoint %q, and its password is kept: %v", got["user"], got["endpoint"], got["password"] == "kept")
	}
	if client, ok := got["client"]; !ok || client != "" {
		t.Fatalf("an older path holds client %q (there: %v)", client, ok)
	}

	// What a binding wrote is the binding's: seeding again changes neither.
	if err := c.Put(ctx, old, map[string]string{"password": "kept", "endpoint": "https://tools.example.org/mcp", "client": "token-entry-tools", "user": "gentian-contract-files"}); err != nil {
		t.Fatalf("put: %v", err)
	}
	if _, err := s.SeedContract(ctx, "acme", "files"); err != nil {
		t.Fatalf("seed over a filled path: %v", err)
	}
	if got, _ = c.Get(ctx, old); got["client"] != "token-entry-tools" || got["endpoint"] != "https://tools.example.org/mcp" {
		t.Fatalf("seeding again left client %q, endpoint %q", got["client"], got["endpoint"])
	}
	// And both are taken back together when nothing granted answers.
	if err := s.ClearContractEndpoint(ctx, "acme", "files"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got, _ = c.Get(ctx, old); got["client"] != "" || got["endpoint"] != "" || got["password"] != "kept" {
		t.Fatalf("cleared path holds client %q, endpoint %q", got["client"], got["endpoint"])
	}
}

// SyncIMAP replaces an empty record, follows a changed address and never
// writes an empty one.
func TestSyncIMAPFollowsValues(t *testing.T) {
	srv := newFakeBao()
	defer srv.Close()
	ctx := context.Background()
	s := secrets.NewSeeder(newClient(t, srv.URL), nil)
	path := secrets.CategoryPath("t", "app", "imap")

	if err := s.SeedEmptyIMAP(ctx, "t", "app"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []secrets.IMAPCreds{
		{Host: "imap.example.com", Port: "993"},
		{Host: "mail.example.net", Port: "1993"},
	} {
		if err := s.SyncIMAP(ctx, "t", "app", want); err != nil {
			t.Fatal(err)
		}
		got, err := s.Read(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if got["host"] != want.Host || got["port"] != want.Port {
			t.Fatalf("record = %v, want %+v", got, want)
		}
	}
	if err := s.SyncIMAP(ctx, "t", "app", secrets.IMAPCreds{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Read(ctx, path); got["host"] != "mail.example.net" {
		t.Fatalf("empty sync changed the record to %v", got)
	}
}
