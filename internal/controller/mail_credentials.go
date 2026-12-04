/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// The mail logins of a tenant's realm and apps, and what each app is handed.

package controller

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/placement"
)

// secretValue reads one key from a Secret, treating an empty value as an error:
// an empty introspection URL or client secret produces a Dovecot config that
// parses and then fails every login.
func (r *TenantReconciler) secretValue(ctx context.Context, name, namespace, key string) (string, error) {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, secret); err != nil {
		return "", fmt.Errorf("get Secret %s/%s: %w", namespace, name, err)
	}
	v := strings.TrimSpace(string(secret.Data[key]))
	if v == "" {
		return "", fmt.Errorf("secret %s/%s has no %s", namespace, name, key)
	}
	return v, nil
}

// ensureSmtpCredentialsSecret creates a per-tenant SMTP credentials Secret in the
// tenant namespace. Apps use these to authenticate to the shared Postfix submission
// endpoint (mailSharedPostfixHost:587). The password is generated on first creation and
// never rotated automatically; the username is smtp-{tenant-name}.
func (r *TenantReconciler) ensureSmtpCredentialsSecret(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	nsName := tenantNamespaceName(tenant)
	secretName := smtpCredentialsSecretName(tenant.Name)

	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: nsName}, existing)
	if err == nil {
		// The address follows the cluster: a Secret written when apps were
		// handed another name for Postfix is given the current one.
		host := mailSharedPostfixHost(r.KernelDomain)
		if string(existing.Data["host"]) != host || string(existing.Data["port"]) != mailSharedPostfixPort {
			if existing.Data == nil {
				existing.Data = map[string][]byte{}
			}
			existing.Data["host"] = []byte(host)
			existing.Data["port"] = []byte(mailSharedPostfixPort)
			if err := r.Update(ctx, existing); err != nil {
				return fmt.Errorf("update SMTP credentials Secret %s/%s: %w", nsName, secretName, err)
			}
		}
		// The credential is not regenerated, but it IS re-registered: a tenant
		// whose Secret predates SASL has a username and password its apps already
		// send and Dovecot has never heard of, so registering only at creation
		// would authenticate new tenants and leave every existing one relaying
		// anonymously.
		return r.registerSubmissionIdentity(ctx, mailAppSubmissionApp, tenant.Name,
			string(existing.Data["username"]), string(existing.Data["password"]))
	}
	if !errors.IsNotFound(err) {
		return err
	}

	// Generate a random SMTP password.
	passBytes := make([]byte, smtpPasswordLength)
	if _, randErr := rand.Read(passBytes); randErr != nil {
		return fmt.Errorf("generate SMTP password for tenant %s: %w", tenant.Name, randErr)
	}
	password := base64.RawURLEncoding.EncodeToString(passBytes)
	username := smtpAppLogin(tenant.Name)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: nsName,
			Labels: map[string]string{
				tenantLabel:    tenant.Name,
				managedByLabel: managedByValue,
			},
		},
		StringData: map[string]string{
			"host":     mailSharedPostfixHost(r.KernelDomain),
			"port":     mailSharedPostfixPort,
			"username": username,
			"password": password,
		},
	}
	if err := r.Create(ctx, secret); err != nil {
		return err
	}
	return r.registerSubmissionIdentity(ctx, mailAppSubmissionApp, tenant.Name, username, password)
}

// registerSubmissionIdentity teaches Dovecot a credential the platform already
// hands out, so that presenting it actually proves something.
//
// Every one of these identities existed before SASL did — the per-tenant app
// user smtp-<tenant>, the kernel realm's gentian-system@<domain> — and each was
// injected into the sender's configuration complete with a password. None was
// ever registered anywhere, because relaying was granted by IP: the sender
// offered credentials, Postfix advertised no AUTH, and the mail went out
// regardless. The configuration therefore described an authentication that was
// not happening, which is the kind of gap that survives review.
//
// Empty user or password is not an error. A tenant whose Secret was written by
// an older operator may carry neither, and refusing to reconcile it would take
// the tenant down over a credential nothing has asked for yet.
func (r *TenantReconciler) registerSubmissionIdentity(ctx context.Context, app, tenant, user, password string) error {
	if user == "" || password == "" {
		return nil
	}
	file := mailAppPasswordFile(app, tenant)
	// Rewritten only when it does not already verify. The salt is random, so
	// rendering a fresh line for an unchanged password differs every time, and
	// writing it would make every reconcile an Update that wakes every watcher
	// and schedules the next one.
	sec := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Name: dovecotAppPasswordsSecret, Namespace: dovecotNamespace,
	}, sec)
	if err != nil && !errors.IsNotFound(err) {
		return err
	}
	_, legacy := sec.Data[file+dovecotLegacyPassdbConf]
	if argon2idLineMatches(string(sec.Data[file+".users"]), password) &&
		string(sec.Data[file+dovecotPassdbIncludeExt]) == string(passdbInclude(file)) && !legacy {
		return nil
	}
	line, err := argon2idPasswdLine(user, password)
	if err != nil {
		return err
	}
	return r.upsertSecret(ctx, dovecotAppPasswordsSecret, dovecotNamespace, map[string][]byte{
		file + ".users":                []byte(line + "\n"),
		file + dovecotPassdbIncludeExt: passdbInclude(file),
		file + dovecotLegacyPassdbConf: nil,
	})
}

// syncKernelRealmSubmissionIdentity registers whatever credential the installer
// gave the kernel realm.
//
// The password is not derived here and must not be: portal-login-bootstrap.sh
// derives it from the master password and writes it into
// keycloak-smtp-credentials, so deriving a second one would produce a hash that
// verifies a password nobody sends. Reading what is there and hashing THAT keeps
// one source of truth, whichever side chose it.
//
// Only the kernel realm's own login, gentian-system@<kernel domain>. A Secret
// written by an older installer may still hold a provider's login, which
// belongs to somebody else's server: registering it would create a local
// login with a third party's password.
func (r *TenantReconciler) syncKernelRealmSubmissionIdentity(ctx context.Context) error {
	if r.KernelDomain == "" {
		return nil
	}
	sec := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{
		Name: keycloakSMTPCredentialsSecret, Namespace: identityNamespace,
	}, sec)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(sec.Data["smtp_user"]) != kernelRealmSubmissionLogin(r.KernelDomain) {
		return nil
	}
	return r.registerSubmissionIdentity(ctx, mailKernelRealmSubmissionApp, "kernel",
		string(sec.Data["smtp_user"]), string(sec.Data["smtp_password"]))
}

// kernelRealmSubmissionLogin is the login the installer gives the kernel
// realm: the platform sender. Alertmanager sends as the same login.
func kernelRealmSubmissionLogin(kernelDomain string) string {
	return "gentian-system@" + kernelDomain

}

// seedPerAppMailSecrets writes each app's SMTP/IMAP KV record into OpenBao so
// the app reconciler can inject the credentials as Helm values.
// The SMTP password is *copied* from the per-tenant SMTP credentials Secret —
// it is shared across all apps of a tenant since they authenticate to the
// same Postfix submission endpoint with one user. IMAP gets only host/port
// (per-user credentials come from Keycloak/OIDC at runtime).
//
// No-op when the Seeder is nil (envtest / staged rollout). In MailModeDisabled
// the caller never invokes this function.
func (r *TenantReconciler) seedPerAppMailSecrets(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if r.Seeder == nil {
		return nil
	}
	needs, err := r.appMailNeeds(ctx, tenant)
	if err != nil || len(needs) == 0 {
		return err
	}

	// Pull the per-tenant SMTP secret so we can copy the same credentials into
	// each app's OpenBao path. Under MailModeExternal this Secret was just
	// created from the admin-provided source; under Selfhosted/TransportOnly it
	// was created by ensureSmtpCredentialsSecret.
	nsName := tenantNamespaceName(tenant)
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: smtpCredentialsSecretName(tenant.Name), Namespace: nsName}, src); err != nil {
		return fmt.Errorf("read tenant SMTP secret: %w", err)
	}
	smtp := secrets.SMTPCreds{
		Host:     string(src.Data["host"]),
		Port:     string(src.Data["port"]),
		User:     string(src.Data["username"]),
		Password: string(src.Data["password"]),
	}

	for appName, n := range needs {
		// Seed SMTP credentials into OpenBao.
		effectiveTenant := tenant.Name
		if n.smtp {
			// Synced, not seeded once: a record written before every app
			// submitted to the cluster's Postfix may still name another
			// server or another login, and follows this one.
			if err := r.Seeder.SyncSMTP(ctx, effectiveTenant, appName, smtp); err != nil {
				return fmt.Errorf("seed smtp for %s: %w", appName, err)
			}
		}
		// IMAP only where this cluster hosts the mailboxes; where they are
		// outside, seedPerAppExternalIMAP writes that server's address.
		if n.imap && r.dovecotDeployed(ctx) {
			// imap.<kernelDomain>:993, not the in-cluster Service name.
			//
			// The old value named a Service that does not exist — the Service is
			// dovecot-<env>, never plain "dovecot" — so it resolved to nothing
			// wherever anything tried to use it. Correcting it to the real
			// in-cluster name would have broken differently once TLS was on: no
			// public CA signs .svc.cluster.local, so the certificate could not
			// match and the client would refuse.
			//
			// The public name is covered by the cluster wildcard, resolves both
			// inside and outside, and is the same address a user types into a
			// mail client on their phone.
			if err := r.Seeder.SeedIMAP(ctx, effectiveTenant, appName, secrets.IMAPCreds{
				Host: "imap." + r.KernelDomain,
				Port: "993",
			}); err != nil {
				return fmt.Errorf("seed imap for %s: %w", appName, err)
			}
		}
	}
	return nil
}

// appMailNeed is what an app's profile declares of mail.
type appMailNeed struct{ smtp, imap bool }

// appMailNeeds lists the tenant's apps whose profile declares mail, by the
// name their records are kept under.
func (r *TenantReconciler) appMailNeeds(ctx context.Context, tenant *gentianov1alpha1.Tenant) (map[string]appMailNeed, error) {
	needs := map[string]appMailNeed{}
	// The installed apps: a component the platform places is given mail by
	// its own Component.
	installed, err := placement.Installed(ctx, r.Client, tenant.Spec.Apps)
	if err != nil {
		return nil, err
	}
	for _, app := range installed {
		profile, err := getProfileFor(ctx, r.Client, app.Profile, app.Digest)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("get ComponentProfile %s: %w", app.Profile, err)
		}
		if profile.Services() == nil || profile.Services().Mail == nil {
			continue
		}
		needs[app.Profile] = appMailNeed{
			smtp: profile.Services().Mail.SMTP != nil,
			imap: profile.Services().Mail.IMAP != nil,
		}
	}
	return needs, nil
}

// seedPerAppMailRecords writes the per-app mail records that need no mail
// stack of the tenant's own: an empty SMTP and IMAP record for every app that
// declares them, and, where the mailboxes are outside the cluster, that
// server's address in each IMAP record. ensureMail writes the SMTP records
// where the tenant has mail, and they replace the empty ones. No app record
// ever holds the provider's login: that is Postfix's alone.
//
// It runs before the tenant's apps are reconciled, not with the rest of the
// mail in the shared-kernel stage: an app that declares mail installs only
// once its records exist, and a stage that stops on any one app's failure
// would otherwise keep every other app from installing as well.
func (r *TenantReconciler) seedPerAppMailRecords(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	// The empty ones never replace a record that holds values.
	err := r.seedPerAppEmptyMailSecrets(ctx, tenant)
	if err == nil {
		err = r.seedPerAppExternalIMAP(ctx, tenant)
	}
	if err != nil {
		r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "SeedFailed", err.Error())
		return fmt.Errorf("seed the apps' mail records: %w", err)
	}
	return nil
}

// seedPerAppEmptyMailSecrets writes an empty SMTP and IMAP record for each
// app that declares them and has none yet, so an app installs on a tenant
// without mail and sends none. seedPerAppMailSecrets replaces them once the
// tenant has mail.
func (r *TenantReconciler) seedPerAppEmptyMailSecrets(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if r.Seeder == nil {
		return nil
	}
	needs, err := r.appMailNeeds(ctx, tenant)
	if err != nil {
		return err
	}
	for appName, n := range needs {
		if n.smtp {
			if err := r.Seeder.SeedEmptySMTP(ctx, tenant.Name, appName); err != nil {
				return fmt.Errorf("seed empty smtp for %s: %w", appName, err)
			}
		}
		if n.imap {
			if err := r.Seeder.SeedEmptyIMAP(ctx, tenant.Name, appName); err != nil {
				return fmt.Errorf("seed empty imap for %s: %w", appName, err)
			}
		}
	}
	return nil
}

// seedPerAppExternalIMAP fills the IMAP record of each app that declares one
// with the address of the mail server outside the cluster, on a cluster whose
// mailboxes are there (mail.mailboxes outside). Host and port only, as on a
// cluster with its own mail: who may open which mailbox is that server's to
// say, and the cluster holds no login of any person there.
//
// The record follows the claim: a server named anew reaches every app.
func (r *TenantReconciler) seedPerAppExternalIMAP(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if r.Seeder == nil {
		return nil
	}
	host, port := clusterExternalIMAP(ctx, r.Client)
	if host == "" {
		return nil
	}
	needs, err := r.appMailNeeds(ctx, tenant)
	if err != nil {
		return err
	}
	for appName, n := range needs {
		if !n.imap {
			continue
		}
		if err := r.Seeder.SyncIMAP(ctx, tenant.Name, appName, secrets.IMAPCreds{Host: host, Port: port}); err != nil {
			return fmt.Errorf("seed external imap for %s: %w", appName, err)
		}
	}
	return nil
}
