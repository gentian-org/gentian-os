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
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
)

// relaySecret is keycloak-smtp-credentials as its ExternalSecret renders it,
// with the relay credential supplied when user and password are not empty.
func relaySecret(user, password string) *corev1.Secret {
	configure := "false"
	if user != "" && password != "" {
		configure = "true"
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: keycloakSMTPCredentialsSecret, Namespace: identityNamespace},
		Data: map[string][]byte{
			"mail_service_mode": []byte("relay"),
			"smtp_host":         []byte("smtp.gmail.com"),
			"smtp_port":         []byte("587"),
			"smtp_starttls":     []byte("true"),
			"smtp_ssl":          []byte("false"),
			"smtp_user":         []byte(user),
			"smtp_password":     []byte(password),
			"smtp_configure":    []byte(configure),
		},
	}
}

func relayReconciler(t *testing.T, mode string, objs ...client.Object) (*TenantReconciler, client.Client, memVault) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(componentDatabaseScheme(t)).WithObjects(objs...).Build()
	vault := memVault{}
	return &TenantReconciler{
		Client: c, Seeder: secrets.NewSeeder(vault, nil),
		KernelDomain: "example.org", MailServiceMode: mode,
	}, c, vault
}

func wantSMTP(t *testing.T, vault memVault, want map[string]string) {
	t.Helper()
	got := vault[secrets.CategoryPath("quiet", "mailer", "smtp")]
	for _, k := range []string{"host", "port", "user", "password"} {
		if got[k] != want[k] {
			t.Errorf("smtp %s = %q, want %q", k, got[k], want[k])
		}
	}
}

var emptySMTP = map[string]string{"host": "", "port": "", "user": "", "password": ""}

// The provider's login is Postfix's alone: no app record is ever given it,
// whether the credential is supplied, changed or taken away. An app's SMTP
// record holds its workspace's login for the cluster's Postfix, and until the
// tenant is registered there it stays empty.
func TestMail_AppsNeverHoldTheProvidersLogin(t *testing.T) {
	ctx := context.Background()
	tenant := mailingTenant()
	r, c, vault := relayReconciler(t, "relay", mailingProfile(), tenant, relaySecret("", ""))

	for _, sec := range []*corev1.Secret{relaySecret("", ""), relaySecret("relay@example.com", "s3cret"), relaySecret("new@example.com", "new")} {
		if err := c.Update(ctx, sec); err != nil {
			t.Fatal(err)
		}
		if err := mailPass(ctx, r, tenant); err != nil {
			t.Fatal(err)
		}
		got := vault[secrets.CategoryPath("quiet", "mailer", "smtp")]
		if got["host"] == "smtp.gmail.com" || got["user"] == string(sec.Data["smtp_user"]) && got["user"] != "" ||
			got["password"] == string(sec.Data["smtp_password"]) && got["password"] != "" {
			t.Errorf("an app's SMTP record holds the provider's login: %v", got)
		}
	}
	imap := vault[secrets.CategoryPath("quiet", "mailer", "imap")]
	if imap == nil || imap["host"] != "" || imap["port"] != "" {
		t.Errorf("imap record = %v, want present and empty", imap)
	}
}

// A cluster that runs its own mail does not hand out the relay's login: with
// no mail function composed yet, the record stays empty as before.
func TestMail_SystemModeDoesNotUseRelay(t *testing.T) {
	ctx := context.Background()
	tenant := mailingTenant()
	r, _, vault := relayReconciler(t, mailServiceModeInternal, mailingProfile(), tenant, relaySecret("relay@example.com", "s3cret"))

	if err := mailPass(ctx, r, tenant); err != nil {
		t.Fatal(err)
	}
	wantSMTP(t, vault, emptySMTP)
}

// externalMailConfig is gentian-cluster-config as the Cluster Composition
// writes it for a claim whose mail is on a server outside the cluster.
func externalMailConfig(mode, imapHost, imapPort string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: clusterConfigName, Namespace: clusterConfigNamespace},
		Data: map[string]string{
			clusterConfigMailModeKey:     mode,
			clusterConfigMailIMAPHostKey: imapHost,
			clusterConfigMailIMAPPortKey: imapPort,
		},
	}
}

func wantIMAP(t *testing.T, vault memVault, host, port string) {
	t.Helper()
	got := vault[secrets.CategoryPath("quiet", "mailer", "imap")]
	if got == nil || got["host"] != host || got["port"] != port {
		t.Errorf("imap record = %v, want host %q port %q", got, host, port)
	}
}

// A cluster whose mailboxes are on a server outside it gives each app that
// server's IMAP address to read from, and never its login to send with.
func TestMail_ExternalServerFillsAppSMTPAndIMAPRecords(t *testing.T) {
	ctx := context.Background()
	tenant := mailingTenant()
	r, _, vault := relayReconciler(t, mailServiceModeExternal, mailingProfile(), tenant,
		relaySecret("cluster@example.com", "s3cret"),
		externalMailConfig(mailServiceModeExternal, "imap.example.com", "993"))

	if err := mailPass(ctx, r, tenant); err != nil {
		t.Fatal(err)
	}
	if got := vault[secrets.CategoryPath("quiet", "mailer", "smtp")]; got["user"] == "cluster@example.com" {
		t.Errorf("an app's SMTP record holds the provider's login: %v", got)
	}
	wantIMAP(t, vault, "imap.example.com", "993")
}

// The IMAP record follows the claim: a server named anew reaches a record
// already written, and a port the ConfigMap does not carry is 993.
func TestMail_ExternalServerChangeUpdatesIMAPRecord(t *testing.T) {
	ctx := context.Background()
	tenant := mailingTenant()
	r, c, vault := relayReconciler(t, mailServiceModeExternal, mailingProfile(), tenant,
		relaySecret("", ""), externalMailConfig(mailServiceModeExternal, "imap.example.com", ""))

	if err := mailPass(ctx, r, tenant); err != nil {
		t.Fatal(err)
	}
	wantIMAP(t, vault, "imap.example.com", "993")

	if err := c.Update(ctx, externalMailConfig(mailServiceModeExternal, "mail.example.net", "1993")); err != nil {
		t.Fatal(err)
	}
	if err := mailPass(ctx, r, tenant); err != nil {
		t.Fatal(err)
	}
	wantIMAP(t, vault, "mail.example.net", "1993")
}

// An IMAP address on the claim is read in external mode alone: a relay has no
// mailboxes, whatever else the claim carries.
func TestMail_RelayIgnoresAnIMAPAddress(t *testing.T) {
	ctx := context.Background()
	tenant := mailingTenant()
	r, _, vault := relayReconciler(t, mailServiceModeRelay, mailingProfile(), tenant,
		relaySecret("relay@example.com", "s3cret"),
		externalMailConfig(mailServiceModeRelay, "imap.example.com", "993"))

	if err := mailPass(ctx, r, tenant); err != nil {
		t.Fatal(err)
	}
	wantIMAP(t, vault, "", "")
}
