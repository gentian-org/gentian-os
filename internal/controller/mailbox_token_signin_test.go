/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/oidc"
)

func mailboxProfile(tokenSignIn, oidcClient bool) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{}
	p.Name = "webmail"
	s := &gentianov1alpha1.ServiceRequirements{
		Mail: &gentianov1alpha1.MailRequirement{IMAP: &gentianov1alpha1.IMAPRequirement{TokenSignIn: tokenSignIn}},
	}
	if oidcClient {
		s.Identity = &gentianov1alpha1.IdentityRequirement{OIDC: &gentianov1alpha1.OIDCClientSpec{ClientID: "webmail"}}
	}
	p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: s}
	return p
}

// Token sign-in is said, never implied: reading mail (imap) and sending it
// (smtp) do not declare it, and it is nothing without the sign-in client the
// scope is given to.
func TestMailboxTokenSignInIsDeclaredExplicitly(t *testing.T) {
	if !declaresMailboxTokenSignIn(mailboxProfile(true, true)) {
		t.Fatal("a profile that declares mail.imap.tokenSignIn beside its sign-in client is not counted")
	}
	if declaresMailboxTokenSignIn(mailboxProfile(false, true)) {
		t.Fatal("mail.imap alone was read as token sign-in: an app that reads mail with app passwords would be given the scope")
	}
	if declaresMailboxTokenSignIn(mailboxProfile(true, false)) {
		t.Fatal("declared without a sign-in client, and counted: there is no client to give the scope to")
	}
	smtpOnly := mailboxProfile(false, true)
	smtpOnly.Spec.Requires.Services.Mail = &gentianov1alpha1.MailRequirement{SMTP: &gentianov1alpha1.SMTPRequirement{}}
	if declaresMailboxTokenSignIn(smtpOnly) {
		t.Fatal("an app that only sends mail was counted")
	}
	if declaresMailboxTokenSignIn(&gentianov1alpha1.ComponentProfile{}) {
		t.Fatal("a profile with no requirements was counted")
	}
}

// Served where the scope exists: a cluster with its own mail server, a tenant
// registered in it, a realm of the tenant's own.
func TestMailboxTokenSignInIsServedWhereTheTenantHasMailboxes(t *testing.T) {
	withMode := func(mode gentianov1alpha1.MailMode) *gentianov1alpha1.Tenant {
		tn := acmeTenantFixture()
		if mode != "" {
			tn.Spec.Mail = &gentianov1alpha1.TenantMail{Mode: mode}
		}
		return tn
	}
	for _, c := range []struct {
		name    string
		tenant  *gentianov1alpha1.Tenant
		cluster string
		want    bool
	}{
		{"hosted mailboxes, tenant does not say", withMode(""), "hosted", true},
		{"hosted mailboxes, tenant says selfhosted", withMode(gentianov1alpha1.MailModeSelfhosted), "hosted", true},
		{"hosted mailboxes, tenant sends only", withMode(gentianov1alpha1.MailModeTransportOnly), "hosted", false},
		{"hosted mailboxes, tenant's mail is elsewhere", withMode(gentianov1alpha1.MailModeExternal), "hosted", false},
		{"hosted mailboxes, tenant has no mail", withMode(gentianov1alpha1.MailModeDisabled), "hosted", false},
		{"mailboxes on a server outside the cluster", withMode(""), "outside", false},
		{"no mailboxes", withMode(""), "none", false},
		{"a cluster that cannot answer yet", withMode(""), "", false},
		{"the tenant that adopts the kernel realm", platformTenantFixture(), "hosted", false},
	} {
		if got := tenantHasTokenMailboxes(c.tenant, c.cluster, "kernel"); got != c.want {
			t.Errorf("%s: served = %v, want %v", c.name, got, c.want)
		}
	}
}

// The reconciler puts the fact on the App claim for a declaring app on a
// cluster that serves it, and takes it off again when the profile stops
// declaring -- which is what takes the scope off the app's client.
func TestTheClaimCarriesMailboxTokenSignIn(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()

	clusterConfig := func(mode string) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{}
		cm.Name, cm.Namespace = clusterConfigName, clusterConfigNamespace
		cm.Data = map[string]string{clusterConfigMailModeKey: mode}
		return cm
	}
	comp := &gentianov1alpha1.Component{}
	comp.Name, comp.Namespace, comp.UID = "webmail", tenantNamespaceName(tenant), "uid-webmail"
	comp.Spec.ProfileRef.Name = "webmail"
	zone := edgeZone{zoneNames: zoneNames{domain: "acme.k.example"}}

	claimed := func(r *ComponentReconciler) (bool, bool) {
		t.Helper()
		claim := &unstructured.Unstructured{}
		claim.SetGroupVersionKind(appClaimGVK)
		if err := r.Get(ctx, types.NamespacedName{Name: comp.Name, Namespace: comp.Namespace}, claim); err != nil {
			t.Fatal(err)
		}
		v, has, _ := unstructured.NestedBool(claim.Object, "spec", "mailboxTokenSignIn")
		return v, has
	}
	write := func(r *ComponentReconciler, profile *gentianov1alpha1.ComponentProfile) {
		t.Helper()
		if _, _, err := r.ensureAppClaim(ctx, comp, tenant, zone, pullSecrets{}, "", "", r.mailboxTokenSignIn(ctx, tenant, profile), nil, nil); err != nil {
			t.Fatal(err)
		}
	}

	system := &ComponentReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(clusterConfig("internal")).Build(),
		Scheme: scheme, KernelDomain: "k.example", KernelRealm: "kernel",
	}
	write(system, mailboxProfile(true, true))
	if v, has := claimed(system); !has || !v {
		t.Fatalf("a declaring app on a cluster with its own mail server: claim says %v (present %v)", v, has)
	}
	// The profile stops declaring: the field goes, it is not left at true.
	write(system, mailboxProfile(false, true))
	if _, has := claimed(system); has {
		t.Fatal("the profile stopped declaring and the claim still carries mailboxTokenSignIn")
	}
	// And comes back.
	write(system, mailboxProfile(true, true))
	if v, _ := claimed(system); !v {
		t.Fatal("declared again, and the claim does not say so")
	}

	// A cluster whose mail is at a provider accepts the declaration and
	// grants nothing.
	external := &ComponentReconciler{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(clusterConfig("relay")).Build(),
		Scheme: scheme, KernelDomain: "k.example", KernelRealm: "kernel",
	}
	write(external, mailboxProfile(true, true))
	if _, has := claimed(external); has {
		t.Fatal("a cluster without its own mail server put mailboxTokenSignIn on the claim")
	}
}

// renderedObjects are the objects a render fixture renders: a tenant's as
// the tenant Composition's fixture expects them, an app's as apprender
// renders them from its fixture, which is what the reconciler applies.
func renderedObjects(t *testing.T, fixture string) []map[string]interface{} {
	t.Helper()
	if strings.HasPrefix(fixture, "app-") {
		var out []map[string]interface{}
		for _, obj := range renderFixture(t, fixture) {
			out = append(out, obj.Object)
		}
		if len(out) == 0 {
			t.Fatalf("%s renders nothing", fixture)
		}
		return out
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "crossplane", "tests", "unit", "render", fixture, "expected.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]interface{}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		obj := map[string]interface{}{}
		if err := dec.Decode(&obj); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("%s: %v", fixture, err)
		}
		if len(obj) > 0 {
			out = append(out, obj)
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s renders nothing", fixture)
	}
	return out
}

func ofKind(objs []map[string]interface{}, kind string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, o := range objs {
		if o["kind"] == kind {
			out = append(out, o)
		}
	}
	return out
}

// What a tenant's realm is given on a cluster with its own mail server: the
// scope, and on it the one mapper that names the mail server in an access
// token's audience -- pinned key by key, because each key is part of the
// grant. Nothing else in the realm names gentian-dovecot as an audience.
func TestTheMailboxScopeAsRendered(t *testing.T) {
	objs := renderedObjects(t, "tenant-default")

	var scope map[string]interface{}
	for _, o := range ofKind(objs, "ClientScope") {
		if name, _, _ := unstructured.NestedString(o, "spec", "forProvider", "name"); name == mailboxScopeName {
			scope = o
		}
	}
	if scope == nil {
		t.Fatal("a tenant on a cluster with its own mail server renders no client scope \"mailbox\"")
	}
	if in, _, _ := unstructured.NestedBool(scope, "spec", "forProvider", "includeInTokenScope"); !in {
		t.Fatal("the scope is not included in the token's scope claim, which is what the mail server reads")
	}

	var audiences []map[string]interface{}
	for _, o := range ofKind(objs, "ProtocolMapper") {
		cfg, _, _ := unstructured.NestedStringMap(o, "spec", "forProvider", "config")
		for k, v := range cfg {
			if strings.HasPrefix(k, "included.") && v == dovecotOIDCClientID {
				audiences = append(audiences, o)
			}
		}
	}
	if len(audiences) != 1 {
		t.Fatalf("%d mappers put %s in an audience, want exactly the one on the mailbox scope", len(audiences), dovecotOIDCClientID)
	}
	mapper := audiences[0]
	cfg, _, _ := unstructured.NestedStringMap(mapper, "spec", "forProvider", "config")
	want := map[string]string{
		// A client audience: Keycloak leaves it out when gentian-dovecot is
		// disabled or gone. A custom audience would name it regardless.
		"included.client.audience":  dovecotOIDCClientID,
		"access.token.claim":        "true",
		"id.token.claim":            "false",
		"userinfo.token.claim":      "false",
		"introspection.token.claim": "true",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("the audience mapper's config is\n  %v\nwant\n  %v", cfg, want)
	}
	if pm, _, _ := unstructured.NestedString(mapper, "spec", "forProvider", "protocolMapper"); pm != "oidc-audience-mapper" {
		t.Fatalf("the mapper is a %q", pm)
	}
	// On the scope, not on a client: a mapper on a client is in every token
	// of that client.
	if id, _, _ := unstructured.NestedString(mapper, "spec", "forProvider", "clientScopeId"); id == "" {
		t.Fatal("the audience mapper is not on a client scope")
	}
	for _, f := range []string{"clientId", "clientIdRef", "clientIdSelector"} {
		if _, has, _ := unstructured.NestedFieldNoCopy(mapper, "spec", "forProvider", f); has {
			t.Fatalf("the audience mapper is on a client (%s)", f)
		}
	}

	// The tenant that adopts the kernel realm composes none of it.
	for _, o := range renderedObjects(t, "tenant-platform") {
		if name, _, _ := unstructured.NestedString(o, "spec", "forProvider", "name"); name == mailboxScopeName || name == "mailbox-audience" {
			t.Fatalf("the platform tenant renders %v %q in a realm that is not its own", o["kind"], name)
		}
	}
}

// Which app's client is given the scope: the one whose profile declares it,
// on a claim that says the tenant is served. An app that stops declaring
// keeps the object and loses "mailbox"; one that never declared has no such
// object at all.
func TestTheMailboxScopeIsGivenToDeclaringAppsOnly(t *testing.T) {
	keycloaksOwn := []interface{}{"address", "microprofile-jwt", "offline_access", "organization", "phone"}
	for _, c := range []struct {
		fixture string
		want    []interface{}
	}{
		{"app-mailbox-token", append(append([]interface{}{}, keycloaksOwn...), mailboxScopeName)},
		{"app-mailbox-token-withdrawn", keycloaksOwn},
		{"app-mailbox-token-not-served", nil},
		{"app-mailbox-token-undeclared", nil},
		{"app-default", nil},
		{"app-model-gateway", nil},
	} {
		objs := renderedObjects(t, c.fixture)
		lists := ofKind(objs, "ClientOptionalScopes")
		if c.want == nil {
			if len(lists) != 0 {
				t.Errorf("%s: renders optional scopes for a client that was never given the mailbox scope", c.fixture)
			}
		} else {
			if len(lists) != 1 {
				t.Errorf("%s: %d ClientOptionalScopes, want 1", c.fixture, len(lists))
				continue
			}
			got, _, _ := unstructured.NestedSlice(lists[0], "spec", "forProvider", "optionalScopes")
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%s: optional scopes %v, want %v", c.fixture, got, c.want)
			}
			// Orphan: see the Composition. Delete would have an uninstall
			// detach scopes from a client that is already gone.
			if p, _, _ := unstructured.NestedString(lists[0], "spec", "deletionPolicy"); p != "Orphan" {
				t.Errorf("%s: deletionPolicy %q", c.fixture, p)
			}
		}
		// No app is given the audience directly: a mapper on the app's own
		// client would be in every token it gets.
		for _, m := range ofKind(objs, "ProtocolMapper") {
			cfg, _, _ := unstructured.NestedStringMap(m, "spec", "forProvider", "config")
			for _, v := range cfg {
				if v == dovecotOIDCClientID {
					t.Errorf("%s: a mapper of the app names %s", c.fixture, dovecotOIDCClientID)
				}
			}
		}
	}
}

// A bridge has no client of its own, whatever its entry declares: the token
// that opens a mailbox is obtained by the component that vouches for the
// person, and the bridge passes it on.
func TestABridgeIsRenderedNoClient(t *testing.T) {
	in := apprenderFixtureInput(t, "app-mailbox-token")
	if len(renderedOfKind(renderApp(t, in), "Client")) != 1 {
		t.Fatal("the app's own client is not rendered: the fixture no longer declares one")
	}
	in = apprenderFixtureInput(t, "app-mailbox-token")
	in.Profile.Bridge = &gentianov1alpha1.BridgeSpec{}
	objs := renderApp(t, in)
	for _, kind := range []string{"Client", "ClientOptionalScopes"} {
		if got := renderedOfKind(objs, kind); len(got) != 0 {
			t.Errorf("a bridge is rendered %d %s", len(got), kind)
		}
	}
}

// Who may ask for "mailbox" while a tenant has a bridge that opens
// mailboxes: the callers of its agent bridges that vouch with the platform's
// trust, and nobody while it has no such bridge.
func TestTheMailboxScopeIsForVouchersWhileABridgeOpensMailboxes(t *testing.T) {
	profile := func(name string, change func(*gentianov1alpha1.ComponentProfile)) *gentianov1alpha1.ComponentProfile {
		p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
		p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{}}
		change(p)
		return p
	}
	vouches := func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Requires.Services.Vouching = &gentianov1alpha1.VouchingRequirement{Exchange: true}
	}
	calls := func(p *gentianov1alpha1.ComponentProfile) {
		vouches(p)
		p.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: netpolicy.ContractToolCalls}}
	}
	chaperone := profile("chaperone", calls)
	// Vouches with the platform's trust and calls no bridge: a component
	// that opens a person's files, say.
	editor := profile("editor", vouches)
	certified := profile("helper", func(p *gentianov1alpha1.ComponentProfile) {
		calls(p)
		p.Spec.TrustTier = gentianov1alpha1.TrustTierCertified
	})
	mail := profile("mail-bridge", func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{}
		p.Spec.Requires.Services.Mail = &gentianov1alpha1.MailRequirement{IMAP: &gentianov1alpha1.IMAPRequirement{TokenSignIn: true}}
	})
	other := profile("odoo-bridge", func(p *gentianov1alpha1.ComponentProfile) { p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{} })

	if got := mailboxVouchers([]*gentianov1alpha1.ComponentProfile{chaperone, certified, other}); got != nil {
		t.Errorf("without a bridge that opens mailboxes, %v may ask for the scope", got)
	}
	got := mailboxVouchers([]*gentianov1alpha1.ComponentProfile{mail, chaperone, certified, editor, other})
	if !reflect.DeepEqual(got, []string{"chaperone"}) {
		t.Errorf("mailboxVouchers = %v, want the one caller of the platform's trust", got)
	}
	if declaresMailboxTokenSignIn(mail) {
		t.Error("a bridge counts as an app with a sign-in client")
	}

	line := vouchingLine(chaperone, "demo", nil)
	if got := withVouchingWord(line, vouchingMailboxWord); got != "chaperone - 0 - exchange,mailbox" {
		t.Errorf("line = %q", got)
	}
	if got := withVouchingWord("scribe keys 0 abc", vouchingMailboxWord); got != "scribe keys 0 abc mailbox" {
		t.Errorf("line = %q", got)
	}

	// The bridge's entry on its callers' list names the scope, where the
	// tenant's realm has it.
	mail.Spec.Bridge.Ways = []gentianov1alpha1.BridgeWay{{
		Name: "tools", Caller: gentianov1alpha1.BridgeCallerAgents, Callee: gentianov1alpha1.BridgeCalleePlatform,
		Protocol: "mcp", SpeaksAs: "person",
		Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "mail-bridge", Port: 8765, Path: "/mcp"},
	}}
	mail.Spec.Classes = []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{"mail-bridge": mail}
	for _, served := range []bool{true, false} {
		raw, err := agentBridgeList("tenant-demo", []string{"mail-bridge"}, profiles, served, nil)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw, `"scopes":["mailbox"]`) != served {
			t.Errorf("served %v: list %s", served, raw)
		}
	}
}

// In the realm, the scope is an optional scope of the vouching client whose
// line says "mailbox", and of no other vouching client.
func TestTheRealmGivesTheMailboxScopeToTheVouchersNamed(t *testing.T) {
	seen := map[string]bool{}
	for _, o := range ofKind(renderedObjects(t, "tenant-mailbox-bridge"), "ClientOptionalScopes") {
		name, _, _ := unstructured.NestedString(o, "metadata", "name")
		if !strings.Contains(name, "-vouching-") {
			continue
		}
		scopes, _, _ := unstructured.NestedStringSlice(o, "spec", "forProvider", "optionalScopes")
		seen[name] = slices.Contains(scopes, mailboxScopeName)
	}
	want := map[string]bool{
		"render-fixture-vouching-scribe-optional-scopes":  false,
		"render-fixture-vouching-steward-optional-scopes": true,
		"render-fixture-vouching-warden-optional-scopes":  false,
	}
	if !reflect.DeepEqual(seen, want) {
		t.Errorf("vouching clients with the mailbox scope: %v, want %v", seen, want)
	}
}

// The mail server's check of a realm, whole. The user is the token's email
// claim, the answer has to say active and the scope mailbox, and the
// introspection is asked as gentian-dovecot: in the address, which is the
// only credential Dovecot 2.3 sends with one.
func TestDovecotRequiresTheMailboxScope(t *testing.T) {
	conf := dovecotOAuth2Conf([]string{"https://id.k.example/realms/b", "https://id.k.example/realms/a"}, "s3cret")
	for _, want := range []string{
		"introspection_mode = local\n",
		"client_id = gentian-dovecot\n",
		"scope = mailbox\n",
		"username_attribute = email\n",
		"issuers = https://id.k.example/realms/a https://id.k.example/realms/b\n",
		"dict_file_path = /etc/dovecot/realms/validation-keys\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the oauth2 block lacks %q:\n%s", want, conf)
		}
	}
}

// A realm's keys are filed under every app that may be given "mailbox", as
// Dovecot looks them up: shared/<azp>/<alg>/<kid>, the key's JSON below.
func TestARealmsKeysAreFiledUnderEachAppThatOpensMailboxes(t *testing.T) {
	keys, err := signingKeys([]json.RawMessage{
		json.RawMessage(`{"kid": "k1", "alg": "RS256", "use": "sig", "kty": "RSA", "n": "abc", "e": "AQAB"}`),
		json.RawMessage(`{"kid": "k2", "alg": "RSA-OAEP", "use": "enc", "kty": "RSA", "n": "def", "e": "AQAB"}`),
		json.RawMessage(`{"alg": "RS256", "kty": "RSA", "n": "ghi", "e": "AQAB"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	got := dovecotRealmKeys([]string{"nextcloud-ce", "mail-agent-bridge-ee", "nextcloud-ce"}, keys)
	want := `shared/mail-agent-bridge-ee/RS256/k1
{"kid":"k1","alg":"RS256","use":"sig","kty":"RSA","n":"abc","e":"AQAB"}
shared/nextcloud-ce/RS256/k1
{"kid":"k1","alg":"RS256","use":"sig","kty":"RSA","n":"abc","e":"AQAB"}
`
	if got != want {
		t.Fatalf("the realm's keys are\n%s\nwant\n%s", got, want)
	}
	if dovecotRealmKeys(nil, keys) != "" {
		t.Fatal("a realm with no app that opens mailboxes brought keys")
	}
}

// Every realm adds its own entries; the two files Dovecot reads are written
// from all of them, and what Dovecot 2.3 read is gone.
func TestTheRealmsShareOneOAuth2BlockAndOneKeyDict(t *testing.T) {
	existing := map[string][]byte{
		"old.conf":        []byte("passdb { driver = oauth2 }"),
		"old.oauth2.ext":  []byte("introspection_mode = post"),
		"a.issuer":        []byte("https://id.k.example/realms/a"),
		"a.keys":          []byte("shared/x/RS256/ka\n{}\n"),
		"oauth2.inc":      []byte("stale"),
		"validation-keys": []byte("stale"),
	}
	data := dovecotRealmAuthData(existing, "b", "https://id.k.example/realms/b", "shared/y/RS256/kb\n{}\n", "b.example", "s3cret")
	for _, gone := range []string{"old.conf", "old.oauth2.ext"} {
		if _, ok := data[gone]; ok {
			t.Errorf("%s was kept", gone)
		}
	}
	if got := string(data["validation-keys"]); got != "shared/x/RS256/ka\n{}\nshared/y/RS256/kb\n{}\n" {
		t.Errorf("validation-keys:\n%s", got)
	}
	if !strings.Contains(string(data["oauth2.inc"]), "issuers = https://id.k.example/realms/a https://id.k.example/realms/b\n") {
		t.Errorf("oauth2.inc:\n%s", data["oauth2.inc"])
	}
	// The same realm again writes the same bytes.
	if again := dovecotRealmAuthData(data, "b", "https://id.k.example/realms/b", "shared/y/RS256/kb\n{}\n", "b.example", "s3cret"); !maps.EqualFunc(again, data, bytes.Equal) {
		t.Error("a second write of the same realm changed the Secret")
	}
}

// A realm's token opens mailboxes of the realm's own mail domains: the pairs
// of issuer and domain the first lookup reads are each realm's own, a domain
// of one realm is not paired with another's issuer, and the lookups that
// hold it are in the block Dovecot reads.
func TestARealmsTokenOpensItsOwnDomainsOnly(t *testing.T) {
	pair := func(issuer, domain string) string {
		sum := sha256.Sum256([]byte(issuer))
		return hex.EncodeToString(sum[:]) + "/" + domain + ":::::::bound=yes\n"
	}
	a, b := "https://id.k.example/realms/a", "https://id.k.example/realms/b"
	data := dovecotRealmAuthData(nil, "a", a, "", "A.example", "s3cret")
	data = dovecotRealmAuthData(data, "b", b, "", "b.example", "s3cret")
	if got, want := string(data["issuer-domains"]), pair(a, "a.example")+pair(b, "b.example"); got != want {
		t.Errorf("issuer-domains:\n%s\nwant\n%s", got, want)
	}
	// A tenant's domain changed: the old one stays the realm's, as its
	// mailboxes do. The kernel realm brings an issuer and no domain.
	data = dovecotRealmAuthData(data, "b", b, "", "new.example", "s3cret")
	data = dovecotRealmAuthData(data, "kernel", "https://id.k.example/realms/kernel", "", "", "s3cret")
	if got, want := string(data["issuer-domains"]), pair(a, "a.example")+pair(b, "b.example")+pair(b, "new.example"); got != want {
		t.Errorf("issuer-domains after a change and the kernel realm:\n%s\nwant\n%s", got, want)
	}
	if got := string(data["unbound"]); got != "unbound:::::::\n" {
		t.Errorf("unbound: %q", got)
	}
	if got, ok := data["unboundyes"]; !ok || len(got) != 0 {
		t.Errorf("unboundyes: %q, there %v; want an empty file", got, ok)
	}
	conf := string(data["oauth2.inc"])
	for _, want := range []string{
		"issuer = %{oauth2:iss}\n",
		"passwd_file_path = /etc/dovecot/realms/issuer-domains\n",
		"auth_username_format = %{passdb:issuer | sha256 | hexlify}/%{user | domain | lower}\n",
		"deny = yes\n",
		"passwd_file_path = /etc/dovecot/realms/unbound%{passdb:bound}\n",
		"auth_username_format = unbound\n",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("oauth2.inc lacks %q:\n%s", want, conf)
		}
	}
	if strings.Count(conf, "mechanisms_filter = xoauth2 oauthbearer\n") != 2 {
		t.Errorf("both lookups are for token sign-ins only:\n%s", conf)
	}
}

// Dovecot stops at the first passdb that finds the person, so the lookups
// that keep a token to its realm's domains are read before the app passwords.
func TestTheTokenLookupsAreReadBeforeTheAppPasswords(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "kernel", "services", "dovecot", "manifests", "templates", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	conf := string(raw)
	token := strings.Index(conf, "\n    !include_try /etc/dovecot/realms/oauth2.inc\n")
	passwords := strings.Index(conf, "\n    !include_try /etc/dovecot/apppw/*.inc\n")
	if token < 0 || passwords < 0 {
		t.Fatalf("the two includes are not both in the mail server's configuration (token %d, app passwords %d)", token, passwords)
	}
	if token > passwords {
		t.Error("the app passwords are read before the token lookups: a token of another realm opens the mailbox of a person who has an app password")
	}
}

// One name in three places: what Dovecot requires, what the tenant's realm
// is given, and what the app's client is given.
func TestMailboxScopeHasOneName(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "crossplane", "compositions", "tenant-default.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "                name: "+mailboxScopeName+"\n") {
		t.Errorf("tenant-default.yaml does not name the scope %q that the mail server requires", mailboxScopeName)
	}
	lists := renderedOfKind(renderFixture(t, "app-mailbox-token"), "ClientOptionalScopes")
	if len(lists) != 1 {
		t.Fatalf("%d ClientOptionalScopes rendered for an app that declares the scope, want 1", len(lists))
	}
	scopes, _, _ := unstructured.NestedStringSlice(lists[0].Object, "spec", "forProvider", "optionalScopes")
	if !slices.Contains(scopes, mailboxScopeName) {
		t.Errorf("the app's client is given %v, not the scope %q that the mail server requires", scopes, mailboxScopeName)
	}
}

// gentian-dovecot is told to check the audience like any other client.
//
// Keycloak has a client attribute that switches the check off for one client,
// and with it the mail server would accept every token of the realm again,
// whichever app it was issued to. Nothing the platform ships sets it: not a
// Composition, not a chart, not a script, not the operator -- and not the
// script that makes the client in the kernel realm, or anything rendered.
func TestNothingSwitchesTheIntrospectionAudienceCheckOff(t *testing.T) {
	attribute := strings.Join([]string{"allow", "token", "introspection", "without", "audience", "check"}, ".")

	script := buildOIDCPackScript("kernel", dovecotOIDCClientID, oidc.Pack{ServiceClient: true}, nil, nil, false)
	if strings.Contains(script, attribute) {
		t.Fatal("the script that makes gentian-dovecot in the kernel realm sets " + attribute)
	}

	root := filepath.Join("..", "..")
	for _, dir := range []string{"crossplane", "charts", "kernel", "scripts", "internal", "cmd", "api", "config", "install"} {
		base := filepath.Join(root, dir)
		if _, err := os.Stat(base); err != nil {
			continue
		}
		err := filepath.WalkDir(base, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" || d.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, "_test.go") || !d.Type().IsRegular() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(raw, []byte(attribute)) {
				t.Errorf("%s sets or names %s", strings.TrimPrefix(path, root+string(filepath.Separator)), attribute)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// What the director is answered before it installs an agent bridge that
// opens mailboxes: a tenant on a cluster that keeps them has some, one on a
// cluster that keeps none has none, and a tenant the cluster lacks is said.
func TestTheDirectorIsToldWhetherATenantHasTokenMailboxes(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	_ = gentianov1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	tenant := acmeTenantFixture()
	ask := func(mailboxes string) applifecycle.TokenMailboxesFunc {
		c := fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(tenant, clusterConfig(map[string]string{clusterConfigMailMailboxesKey: mailboxes})).Build()
		return TenantTokenMailboxes(c, "")
	}
	if has, err := ask(mailboxesHosted)(ctx, tenant.Name); err != nil || !has {
		t.Fatalf("hosted: %v, %v", has, err)
	}
	if has, err := ask(mailboxesNone)(ctx, tenant.Name); err != nil || has {
		t.Fatalf("none: %v, %v", has, err)
	}
	if _, err := ask(mailboxesHosted)(ctx, "nobody"); !errors.Is(err, applifecycle.ErrNoSuchTenant) {
		t.Fatalf("a tenant the cluster lacks: %v", err)
	}
}
