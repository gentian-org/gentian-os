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
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func TestAddressInDomain(t *testing.T) {
	for _, c := range []struct {
		address, domain string
		want            bool
	}{
		{"alice@home.example", "home.example", true},
		{"Alice@Home.EXAMPLE", "home.example", true},
		{"alice@home.example", "Home.Example", true},
		{"odd@name@home.example", "home.example", true},
		{"x@other.example", "home.example", false},
		{"x@near-home.example", "home.example", false},
		{"x@nearhome.example", "home.example", false},
		{"x@sub.home.example", "home.example", false},
		{"x@home.example.other", "home.example", false},
		{"x@home.example@other.example", "home.example", false},
		{"home.example", "home.example", false},
		{"x@", "home.example", false},
		{"x@home.example", "", false},
	} {
		if got := addressInDomain(c.address, c.domain); got != c.want {
			t.Errorf("addressInDomain(%q, %q) = %v, want %v", c.address, c.domain, got, c.want)
		}
	}
}

// The recipient map keeps the same rule: a look-alike or a subdomain is not
// a recipient of the tenant's domain.
func TestDomainRecipientsTakeOnlyTheDomain(t *testing.T) {
	lines, owners := domainRecipients("home.example", []string{
		"Alice@Home.Example", "x@near-home.example", "y@sub.home.example", "z@other.example",
	})
	if owners != 1 || !strings.Contains(lines, "alice@home.example home.example/\n") {
		t.Errorf("owners %d, lines %q; want alice alone", owners, lines)
	}
	for _, out := range []string{"near-home", "sub.home", "other.example"} {
		if strings.Contains(lines, out) {
			t.Errorf("%s is a recipient: %q", out, lines)
		}
	}
}

// appPasswordWorld is the tenant demo, whose mail domain is demo.k.example,
// with people whose usernames are in its domain, bare, and elsewhere.
func appPasswordWorld(t *testing.T, objects ...corev1.Secret) (*mailboxWorld, *gentianov1alpha1.Tenant) {
	t.Helper()
	tenant := selfhosted("demo")
	objs := []client.Object{tenant}
	for i := range objects {
		objs = append(objs, &objects[i])
	}
	w := newMailboxWorld(t, objs...)
	if d := mailDomain(tenant, w.tr.KernelDomain, w.tr.TenancyMode); d != "demo.k.example" {
		t.Fatalf("the tenant's mail domain is %q, the test expects demo.k.example", d)
	}
	w.people.set("demo",
		person("alice@demo.k.example", true),
		realmPerson{Username: "bob", Enabled: true},
		person("Carol@Demo.K.Example", true),
		person("eve@other.example", true),
		person("mallory@near-demo.k.example", true),
		person("trent@sub.demo.k.example", true),
	)
	return w, tenant
}

func (w *mailboxWorld) secretData(name, ns string) map[string][]byte {
	w.t.Helper()
	sec := &corev1.Secret{}
	if err := w.c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: ns}, sec); err != nil {
		w.t.Fatal(err)
	}
	return sec.Data
}

func passwdLogins(file []byte) []string {
	var logins []string
	for _, l := range strings.Split(string(file), "\n") {
		if who, _, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
			logins = append(logins, who)
		}
	}
	sort.Strings(logins)
	return logins
}

func TestAppPasswordsOnlyInTheTenantsMailDomain(t *testing.T) {
	w, tenant := appPasswordWorld(t)
	if err := w.tr.syncMailAppPasswords(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}

	file := mailAppPasswordFile(mailAppPasswordApp, "demo") + ".users"
	got := strings.Join(passwdLogins(w.secretData(dovecotAppPasswordsSecret, dovecotNamespace)[file]), " ")
	want := "Carol@Demo.K.Example alice@demo.k.example bob@demo.k.example"
	if got != want {
		t.Errorf("mail server logins %q, want %q", got, want)
	}

	plain := w.secretData(mailAppPasswordTenantSec, tenantNamespaceName(tenant))
	var keys []string
	for k := range plain {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if got, want := strings.Join(keys, " "), "Carol_Demo.K.Example alice_demo.k.example bob"; got != want {
		t.Errorf("tenant copy holds %q, want %q", got, want)
	}
}

// A line already written for an address outside the domain, and its
// plaintext in the tenant's copy, are gone after the next reconcile. The
// other logins in the same Secret -- the kernel realm's, and the tenant's
// apps' smtp-<tenant>, which has no domain -- are not this writer's and stay
// as they are.
func TestAppPasswordsDropALineOutsideTheDomain(t *testing.T) {
	ctx := context.Background()
	appsFile := mailAppPasswordFile(mailAppSubmissionApp, "demo")
	kernelFile := mailAppPasswordFile(mailKernelRealmSubmissionApp, "kernel")
	appsLine, err := argon2idPasswdLine(smtpAppLogin("demo"), "apps-password")
	if err != nil {
		t.Fatal(err)
	}
	kernelLine, err := argon2idPasswdLine("gentian-system@k.example", "kernel-password")
	if err != nil {
		t.Fatal(err)
	}
	badLine, err := argon2idPasswdLine("eve@other.example", "whatever")
	if err != nil {
		t.Fatal(err)
	}
	others := map[string][]byte{
		appsFile + ".users":                   []byte(appsLine + "\n"),
		appsFile + dovecotPassdbIncludeExt:    passdbInclude(appsFile),
		kernelFile + ".users":                 []byte(kernelLine + "\n"),
		kernelFile + dovecotPassdbIncludeExt:  passdbInclude(kernelFile),
		"unrelated-key-with-no-meaning.users": []byte("someone@else.example:x\n"),
	}
	dovecot := map[string][]byte{
		mailAppPasswordFile(mailAppPasswordApp, "demo") + ".users": []byte(badLine + "\n"),
	}
	for k, v := range others {
		dovecot[k] = v
	}
	w, tenant := appPasswordWorld(t,
		corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: dovecotAppPasswordsSecret, Namespace: dovecotNamespace}, Data: dovecot},
		corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: mailAppPasswordTenantSec, Namespace: tenantNamespaceName(selfhosted("demo"))},
			Data: map[string][]byte{"eve_other.example": []byte("whatever")}},
	)
	if err := w.tr.syncMailAppPasswords(ctx, tenant); err != nil {
		t.Fatal(err)
	}

	data := w.secretData(dovecotAppPasswordsSecret, dovecotNamespace)
	if strings.Contains(string(data[mailAppPasswordFile(mailAppPasswordApp, "demo")+".users"]), "eve@other.example") {
		t.Error("the line for an address outside the domain is still with the mail server")
	}
	if listed, err := w.tr.mailSignInListed(ctx, "eve@other.example"); err != nil || listed {
		t.Errorf("eve@other.example can still sign in: %v, %v", listed, err)
	}
	for k, v := range others {
		if string(data[k]) != string(v) {
			t.Errorf("%s changed:\n got %q\nwant %q", k, data[k], v)
		}
	}
	if !argon2idLineMatches(string(data[appsFile+".users"]), "apps-password") {
		t.Error("smtp-demo no longer verifies")
	}
	if !argon2idLineMatches(string(data[kernelFile+".users"]), "kernel-password") {
		t.Error("the kernel realm's login no longer verifies")
	}
	// The realm's own submission login is minted beside it, in the domain.
	if got := passwdLogins(data[mailAppPasswordFile(mailSubmissionApp, "demo")+".users"]); len(got) != 1 || got[0] != "noreply@demo.k.example" {
		t.Errorf("realm submission login %v, want noreply@demo.k.example", got)
	}

	if _, ok := w.secretData(mailAppPasswordTenantSec, tenantNamespaceName(tenant))["eve_other.example"]; ok {
		t.Error("the tenant's copy still holds a password for an address outside the domain")
	}
}
