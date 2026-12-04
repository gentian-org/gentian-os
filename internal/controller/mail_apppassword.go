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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"golang.org/x/crypto/argon2"

	"github.com/gentian-org/gentian-os/internal/authz"
	dauthz "github.com/gentian-org/gentian-os/internal/director/authz"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Per-app mail passwords.
//
// Identities live in Keycloak and an OIDC login never yields a password, so a
// mail client that cannot speak XOAUTH2 has nothing to present. Each user
// therefore gets a credential per client application — the pattern Google and
// Fastmail use — rather than one credential that opens every mailbox.
//
// Two artifacts per tenant, deliberately on opposite sides of the boundary:
//
//	the hashes, in Dovecot's namespace, for Dovecot to verify against;
//	the plaintexts, in the TENANT namespace, for that tenant's mail client.
//
// A tenant therefore holds its own users' credentials and nobody else's, which
// is the property a shared master password could not offer.
const (
	mailAppPasswordApp       = "nextcloud-mail"
	mailAppPasswordSeedName  = "mail-apppw-seed"
	mailAppPasswordTenantSec = "mail-app-passwords"
	// The identity a tenant's Keycloak realm authenticates as when it submits
	// mail. It is an app like any other, so it reuses the machinery above rather
	// than introducing a second kind of credential — the realm is simply a mail
	// client that happens not to be operated by a person.
	mailSubmissionApp = "keycloak-smtp"
	// Local part of that identity. It never receives: Dovecot's static userdb
	// accepts any address in a registered domain, so a mailbox appears only if
	// something delivers to it, and nothing does.
	mailSubmissionLocalPart = "noreply"
	// Where the plaintext waits for the SMTP configuration Job, which runs in the
	// kernel namespace beside Keycloak rather than in the tenant's namespace.
	mailSubmissionSecretPrefix = "mail-submission-"
	// The tenant's apps share one submission identity, smtp-<tenant>, because
	// they share one Secret: that is what the app reconciler seeds into OpenBao
	// and injects as Helm values. Naming it as an app here only registers what
	// already exists.
	mailAppSubmissionApp = "tenant-apps"
	// The kernel realm's own identity, written by the installer rather than by
	// the operator, and registered from whatever that Secret holds.
	mailKernelRealmSubmissionApp = "kernel-realm"
)

// Derived, not random. A random password per user would have to be stored to
// survive a reconcile, and storing it is the thing to avoid; deriving it from a
// per-tenant seed means the same address always yields the same password
// without either side keeping a list.
//
// The seed is per tenant, so the derivation cannot be replayed across tenants
// even by something holding one tenant's seed.
// The app is part of the derivation, not decoration: without it a user's IMAP
// password and their realm's submission password would be the same string, so
// one credential would open both and "a credential per (user, app)" would be a
// claim the code does not keep.
func deriveMailPassword(seed []byte, app, address string) string {
	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte(app + ":" + address))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))[:32]
}

// argon2idPasswdLine renders a Dovecot passwd-file entry.
//
// A hash, never the password: the file reaches Dovecot as a Kubernetes Secret,
// and Secrets are base64 in etcd rather than encrypted unless the API server
// runs with --encryption-provider-config. lint-password-schemes fails the build
// on any scheme that stores the credential itself.
func argon2idPasswdLine(address, password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const t, m, p, keyLen = 3, 64 * 1024, 4, 32
	sum := argon2.IDKey([]byte(password), salt, t, m, p, keyLen)
	b64 := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("%s:{ARGON2ID}$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		address, m, t, p, b64(salt), b64(sum)), nil
}

// keycloakRealmUsers lists the logins of a realm's enabled users.
//
// Read from Keycloak rather than from the mail system, because Keycloak is
// where a user comes into existence — a mailbox derived from anywhere else is a
// second registry that drifts the first time someone is added or removed.
func (r *TenantReconciler) keycloakRealmUsers(ctx context.Context, realm string) ([]string, error) {
	kc, err := authz.LoadKeycloakAdminClient(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	users, err := kc.ListRealmUsers(ctx, realm)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, u := range users {
		if u.Username != "" {
			names = append(names, u.Username)
		}
	}
	sort.Strings(names)
	return names, nil
}

// keycloakTenantMembers is the tenant's people who are enabled accounts of
// its realm, by username: what keycloakRealmUsers answers, for a realm that
// also holds accounts people made themselves. The people are the holders of
// the tenant's position user, as the rights store names them.
func (r *TenantReconciler) keycloakTenantMembers(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	members, err := r.keycloakTenantAccounts(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range members {
		if m.Username != "" {
			names = append(names, m.Username)
		}
	}
	sort.Strings(names)
	return names, nil
}

// keycloakTenantAccounts is the realm accounts of the tenant's people: the
// holders of its position user.
func (r *TenantReconciler) keycloakTenantAccounts(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]authz.KeycloakUser, error) {
	if r.Rights == nil {
		return nil, errNoRightsStore
	}
	kc, err := authz.LoadKeycloakAdminClient(ctx, r.Client)
	if err != nil {
		return nil, fmt.Errorf("load keycloak-admin: %w", err)
	}
	people, err := dauthz.PositionHolders(ctx, r.Rights, tenant.Name, dauthz.PositionUser)
	if err != nil {
		return nil, err
	}
	accounts, err := kc.ListRealmUsers(ctx, keycloakRealmName(tenant))
	if err != nil {
		return nil, err
	}
	return accountsOf(accounts, people), nil
}

// tenantRealmHoldsOthers says whether the tenant's realm holds accounts that
// are not the tenant's people: accounts people made themselves on the
// registration page, or a realm the tenant shares, such as the kernel realm.
// Such a realm's users are not the tenant's people, and only the tenant's
// people get a mail identity in its domain.
func tenantRealmHoldsOthers(tenant *gentianov1alpha1.Tenant) bool {
	return tenant.SignUpEnabled() || keycloakRealmName(tenant) != tenant.Name
}

// tenantMailAddresses is the addresses the tenant's people receive at, for
// the recipient list of its domain.
func (r *TenantReconciler) tenantMailAddresses(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	if !tenantRealmHoldsOthers(tenant) {
		return r.keycloakRealmAddresses(ctx, keycloakRealmName(tenant))
	}
	members, err := r.keycloakTenantAccounts(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var addrs []string
	for _, m := range members {
		if a := mailAddress(m); a != "" {
			addrs = append(addrs, a)
		}
	}
	sort.Strings(addrs)
	return addrs, nil
}

// mailAddress is where this user receives, which is not always the login.
//
// A tenant realm creates its users with the address as the username, so the two
// are the same string and TenantAdminUsername says so deliberately. The kernel
// realm does not: its administrator is "administrator", with the address in the
// email field. Reading the login there yields something with no domain in it at
// all.
//
// Returns "" for a user with no usable address, which the caller skips rather
// than counting as an owner.
func mailAddress(u authz.KeycloakUser) string {
	if strings.Contains(u.Username, "@") {
		return u.Username
	}
	if strings.Contains(u.Email, "@") {
		return u.Email
	}
	return ""
}

// keycloakRealmAddresses returns the addresses a realm's users receive at.
//
// Separate from keycloakRealmUsers, which returns the LOGIN and must keep doing
// so: syncMailAppPasswords derives an app password per (user, address) from it,
// and changing what it returns would silently re-derive every password a tenant
// has already configured in a mail client.
func (r *TenantReconciler) keycloakRealmAddresses(ctx context.Context, realm string) ([]string, error) {
	kc, err := authz.LoadKeycloakAdminClient(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	users, err := kc.ListRealmUsers(ctx, realm)
	if err != nil {
		return nil, err
	}
	var addrs []string
	for _, u := range users {
		if a := mailAddress(u); a != "" {
			addrs = append(addrs, a)
		}
	}
	sort.Strings(addrs)
	return addrs, nil
}

// tenantMailSeed returns the tenant's derivation seed, creating it once.
//
// Never rotated automatically: rotating it changes every password the tenant's
// clients already hold, which logs everyone out of their mail at once with no
// signal as to why.
//
// Kept in the mail namespace, beside the hashes derived from it. Only the
// operator reads it, so no mount decides where it goes; what decides it is
// that every mail password of the tenant follows from this value, and the
// edge namespace is the one that faces the internet.
func (r *TenantReconciler) tenantMailSeed(ctx context.Context, tenant string) ([]byte, error) {
	ns := mailSeedNamespace
	name := mailAppPasswordSeedName + "-" + tenant
	sec := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, sec)
	if err == nil {
		if v, ok := sec.Data["seed"]; ok && len(v) > 0 {
			return v, nil
		}
	} else if !errors.IsNotFound(err) {
		return nil, err
	}
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	create := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{managedByLabel: managedByValue},
		},
		Data: map[string][]byte{"seed": seed},
	}
	if errors.IsNotFound(err) {
		return seed, r.Create(ctx, create)
	}
	sec.Data = create.Data
	return seed, r.Update(ctx, sec)
}

// syncMailAppPasswords writes both halves for one tenant.
func (r *TenantReconciler) syncMailAppPasswords(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	name := tenant.Name
	domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
	if domain == "" {
		return nil
	}
	seed, err := r.tenantMailSeed(ctx, name)
	if err != nil {
		return err
	}
	// Everyone in the tenant's realm -- unless the realm also holds accounts
	// that are not the tenant's people (tenantRealmHoldsOthers): those get
	// no mail identity here, and only the tenant's people do.
	var users []string
	if tenantRealmHoldsOthers(tenant) {
		users, err = r.keycloakTenantMembers(ctx, tenant)
	} else {
		users, err = r.keycloakRealmUsers(ctx, keycloakRealmName(tenant))
	}
	if err != nil {
		return err
	}

	// The lines already stored, so an unchanged user keeps its line instead of
	// being re-hashed with a new salt. Without this every reconcile rewrote the
	// whole file, and every rewrite scheduled the reconcile that rewrote it next.
	existing := map[string]string{}
	{
		sec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{
			Name: dovecotAppPasswordsSecret, Namespace: dovecotNamespace,
		}, sec); err == nil {
			for _, l := range strings.Split(string(sec.Data[mailAppPasswordFile(mailAppPasswordApp, name)+".users"]), "\n") {
				if addr, _, ok := strings.Cut(strings.TrimSpace(l), ":"); ok {
					existing[addr] = strings.TrimSpace(l)
				}
			}
		} else if !errors.IsNotFound(err) {
			return err
		}
	}

	var lines strings.Builder
	plain := map[string][]byte{}
	for _, u := range users {
		// A Keycloak username is frequently already an email address, and
		// appending the domain to one yields christian@corp.gtn.host@corp.gtn.host
		// — an address Dovecot will never be asked about, so the user's mail
		// client authenticates against an entry that does not match and the
		// failure reads as a wrong password.
		addr := u
		if !strings.Contains(addr, "@") {
			addr = u + "@" + domain
		}
		// A tenant's file holds addresses in the tenant's own mail domain
		// only (addressInDomain). A username is whatever the realm was
		// given, so it is checked here rather than trusted; one outside the
		// domain gets no line and no copy, and the next write of both drops
		// any that were there.
		if !addressInDomain(addr, domain) {
			log.FromContext(ctx).Info("no mail password for a login outside the tenant's mail domain",
				"tenant", name, "login", u, "domain", domain)
			continue
		}
		pw := deriveMailPassword(seed, mailAppPasswordApp, addr)
		line := existing[addr]
		if !argon2idLineMatches(line, pw) {
			var err error
			if line, err = argon2idPasswdLine(addr, pw); err != nil {
				return err
			}
		}
		lines.WriteString(line + "\n")
		// Secret keys allow only [-._a-zA-Z0-9], and a Keycloak username is
		// frequently an email address — the @ makes the whole Secret invalid and
		// rejected, so every user's password is lost, not just that one's.
		plain[secretKeySafe(u)] = []byte(pw)
	}

	// The tenant's own copy, in its own namespace, for its mail client.
	if err := r.upsertSecret(ctx, mailAppPasswordTenantSec, tenantNamespaceName(tenant), plain); err != nil {
		return err
	}
	// And nobody else's: upsertSecret merges, so the password of a person who
	// was removed or switched off stayed in the tenant's copy for as long as
	// the tenant existed -- and it is derived from the address, so it is also
	// the password the next person given that address would be handed.
	if err := r.keepOnlySecretKeys(ctx, mailAppPasswordTenantSec, tenantNamespaceName(tenant), plain); err != nil {
		return err
	}
	// The hashes, in Dovecot's namespace, for Dovecot — one pair of files per
	// tenant, NOT one pair shared by all of them.
	//
	// The shared key this replaces held only the lines of whichever tenant
	// reconciled last, because each reconcile rebuilds the value from one
	// realm's users and writes it whole. Two tenants therefore took turns: corp
	// reconciled and finnor's users could no longer authenticate, finnor
	// reconciled and corp's could not, each failing as a wrong password with
	// nothing logged beyond an auth failure. Dovecot includes the directory by
	// glob and the passdbs chain with result_failure = continue, so a file per
	// tenant needs no configuration change and cannot overwrite another's.
	if err := r.upsertSecret(ctx, dovecotAppPasswordsSecret, dovecotNamespace, map[string][]byte{
		mailAppPasswordFile(mailAppPasswordApp, name) + ".users":                []byte(lines.String()),
		mailAppPasswordFile(mailAppPasswordApp, name) + dovecotPassdbIncludeExt: passdbInclude(mailAppPasswordFile(mailAppPasswordApp, name)),
		mailAppPasswordFile(mailAppPasswordApp, name) + dovecotLegacyPassdbConf: nil,
	}); err != nil {
		return err
	}
	return r.syncMailSubmissionCredential(ctx, tenant, domain, seed)
}

// mailPasswdFileKeys lists every passdb key one tenant owns, across apps.
//
// One place to enumerate them, so that deleting a tenant cannot leave a
// credential behind because a later app was added to the writer and not to the
// remover.
func mailPasswdFileKeys(tenant string) []string {
	var keys []string
	for _, app := range []string{mailAppPasswordApp, mailSubmissionApp, mailAppSubmissionApp} {
		keys = append(keys,
			mailAppPasswordFile(app, tenant)+".users",
			mailAppPasswordFile(app, tenant)+dovecotPassdbIncludeExt,
			mailAppPasswordFile(app, tenant)+dovecotLegacyPassdbConf)
	}
	return keys
}

// mailAppPasswordFile names one tenant's passwd-file for one app.
func mailAppPasswordFile(app, tenant string) string {
	return app + "-" + tenant
}

// The extension of a passdb block Dovecot includes, and the one Dovecot 2.3
// included. A 2.3 still running while the operator is already new includes
// every *.conf, and must not read a 2.4 block; the operator removes the .conf
// it wrote before.
const (
	dovecotPassdbIncludeExt = ".inc"
	dovecotLegacyPassdbConf = ".conf"
)

// passdbInclude renders the Dovecot passdb block that reads one such file,
// named after it: in Dovecot 2.4 every passdb has a name of its own.
//
// result_failure = continue so a user present in one app's file and absent from
// another's is not rejected by the first file that lacks them; the empty
// passwd-file Dovecot includes last is still the final deny.
func passdbInclude(file string) []byte {
	return []byte(fmt.Sprintf(
		"passdb %[1]s {\n  driver = passwd-file\n  passwd_file_path = /etc/dovecot/apppw/%[1]s.users\n"+
			"  result_failure = continue\n  result_internalfail = continue\n}\n",
		file))
}

// syncMailSubmissionCredential mints the credential a tenant realm authenticates
// with, so that relaying stops depending on where the sender connects from.
//
// Both halves again, and for the same reason as the app passwords: the hash
// where Dovecot verifies it, the plaintext where the consumer reads it. The
// consumers here are the SMTP configuration Job and the realm the tenant's
// Composition declares, both of which read beside Keycloak, so the plaintext
// goes there rather than into the tenant's namespace. It was written to the
// edge namespace instead: the Job found no Secret and sent unauthenticated.
func (r *TenantReconciler) syncMailSubmissionCredential(ctx context.Context, tenant *gentianov1alpha1.Tenant, domain string, seed []byte) error {
	addr := mailSubmissionLocalPart + "@" + domain
	pw := deriveMailPassword(seed, mailSubmissionApp, addr)
	// Same verify-before-write as every other identity: a random salt makes an
	// unchanged credential render differently each time, and writing that turns
	// each reconcile into the cause of the next one.
	if err := r.registerSubmissionIdentity(ctx, mailSubmissionApp, tenant.Name, addr, pw); err != nil {
		return err
	}
	return r.upsertSecret(ctx, mailSubmissionSecretPrefix+tenant.Name, mailSubmissionNamespace, map[string][]byte{
		"smtp_user":     []byte(addr),
		"smtp_password": []byte(pw),
	})
}

// realmMail is the mail server a tenant realm sends through: what the tenant's
// Composition declares and what the SMTP Job writes. The password is named,
// never held.
type realmMail struct {
	Host, Port, From, Username string
	SSL, StartTLS              bool
	// The Secret beside Keycloak that holds the password, and its key.
	SecretName, SecretKey string
}

// realmHasOwnMailLogin reports whether the operator mints a mail login for
// this tenant's realm: a cluster that runs its own mail, and a tenant
// registered in it -- with mailboxes, or outbound only where people sign up
// to it, whose realm has to confirm their addresses. The tenant that adopts
// the kernel realm declares no realm, and the installer gives that realm its
// own login.
func (r *TenantReconciler) realmHasOwnMailLogin(ctx context.Context, tenant *gentianov1alpha1.Tenant) (bool, error) {
	if r.adoptsKernelRealm(tenant) || !r.dovecotDeployed(ctx) {
		return false, nil
	}
	if present, err := r.mailFunctionPresent(ctx); err != nil || !present {
		return false, err
	}
	if mailDomain(tenant, r.KernelDomain, r.TenancyMode) == "" {
		return false, nil
	}
	switch r.tenantMailMode(ctx, tenant) {
	case gentianov1alpha1.MailModeSelfhosted:
		return true, nil
	case gentianov1alpha1.MailModeTransportOnly:
		return tenant.SignUpEnabled(), nil
	}
	return false, nil
}

// ensureRealmMailCredential mints the login a tenant realm sends its mail
// with BEFORE the realm is declared, so that the realm's first write already
// carries the password.
//
// The credential used to be minted only by the mail stage, which runs after
// the identity stage -- so always after the realm existed. Both writers of the
// realm's mail server read it by reference and neither waits for it: the
// provider behind the Composition writes the realm with authentication on, the
// login and no password, and reports it synced. Keycloak then answers every
// invitation with "no password specified". The provider does not put that
// right on its own either: it cannot read a password back, so once it holds
// the Secret's value it sees no difference from a realm that never received it.
//
// Same derivation, same Secret, same passwd-file line as the mail stage, which
// keeps calling syncMailSubmissionCredential and finds nothing to change.
func (r *TenantReconciler) ensureRealmMailCredential(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	own, err := r.realmHasOwnMailLogin(ctx, tenant)
	if err != nil || !own {
		return err
	}
	seed, err := r.tenantMailSeed(ctx, tenant.Name)
	if err != nil {
		return err
	}
	return r.syncMailSubmissionCredential(ctx, tenant, mailDomain(tenant, r.KernelDomain, r.TenancyMode), seed)
}

// tenantRealmMail is the mail server this tenant's realm is to have, or nil
// when it is to have none.
//
// The cluster's mail mode decides. Where the cluster runs its own mail, a
// realm the operator mints a login for sends as that login, and any other
// realm has no mail server. Where the cluster relays, every realm sends as
// the relay's login, from keycloak-smtp-credentials.
//
// Nil until the Secret that holds the password exists and holds one. The
// provider does not wait for a Secret it is pointed at: a realm declared
// before it is written with the login and no password, and that realm cannot
// send. So a cluster whose relay has not been supplied yet gets its realms
// without a mail server, and the mail server on the reconcile after it has.
//
// The relay's host and login are read from the Secret because that is the one
// place they are: the relay is supplied once, into the vault, and projected
// here. They are settings, and they go onto the XTenant; the password does
// not leave the Secret.
func (r *TenantReconciler) tenantRealmMail(ctx context.Context, tenant *gentianov1alpha1.Tenant) (*realmMail, error) {
	if r.KernelRealm == "" || r.KernelDomain == "" || r.adoptsKernelRealm(tenant) {
		return nil, nil
	}
	if r.dovecotDeployed(ctx) {
		own, err := r.realmHasOwnMailLogin(ctx, tenant)
		if err != nil || !own {
			return nil, err
		}
		name := mailSubmissionSecretPrefix + tenant.Name
		sec := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: mailSubmissionNamespace}, sec); err != nil {
			if errors.IsNotFound(err) {
				return nil, nil
			}
			return nil, err
		}
		if len(sec.Data["smtp_user"]) == 0 || len(sec.Data["smtp_password"]) == 0 {
			return nil, nil
		}
		return &realmMail{
			Host: "mail." + r.KernelDomain, Port: "587", StartTLS: true,
			From:       mailSubmissionLocalPart + "@" + r.KernelDomain,
			Username:   string(sec.Data["smtp_user"]),
			SecretName: name, SecretKey: "smtp_password",
		}, nil
	}
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: keycloakSMTPCredentialsSecret, Namespace: identityNamespace}, sec); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	d := sec.Data
	if !smtpCredentialsUsable(d) || len(d["smtp_host"]) == 0 || len(d["smtp_user"]) == 0 || len(d["smtp_password"]) == 0 {
		return nil, nil
	}
	port := string(d["smtp_port"])
	if port == "" {
		port = "587"
	}
	from := string(d["smtp_from"])
	if from == "" {
		from = mailSubmissionLocalPart + "@" + r.KernelDomain
	}
	return &realmMail{
		Host: string(d["smtp_host"]), Port: port, From: from, Username: string(d["smtp_user"]),
		// As the SMTP Job reads them: only an explicit "true" turns either on.
		SSL: string(d["smtp_ssl"]) == "true", StartTLS: string(d["smtp_starttls"]) == "true",
		SecretName: keycloakSMTPCredentialsSecret, SecretKey: "smtp_password",
	}, nil
}

// xtenantRealmMail projects it onto the XTenant spec. Every key here is in
// the realmMail schema of crossplane/xrds/tenant.yaml: an XRD prunes what it
// does not declare, silently.
func xtenantRealmMail(m *realmMail) map[string]interface{} {
	return map[string]interface{}{
		"host": m.Host, "port": m.Port, "from": m.From, "username": m.Username,
		"ssl": m.SSL, "starttls": m.StartTLS,
		"passwordSecretRef": map[string]interface{}{"name": m.SecretName, "key": m.SecretKey},
	}
}

// secretKeySafe maps a username onto the charset a Secret key permits.
func secretKeySafe(s string) string {
	out := []rune(s)
	for i, r := range out {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '.', r == '_':
		default:
			out[i] = '_'
		}
	}
	return string(out)
}

// argon2idLineMatches reports whether an existing passwd-file line already
// verifies this password.
//
// Needed because the salt is random, so re-rendering a line for an unchanged
// password produces a DIFFERENT string every time. Writing that unconditionally
// makes each reconcile an Update, every Update wakes every watcher, and the
// reconcile that follows writes again — a loop that never converges and shows up
// as unrelated timeouts long before anyone suspects the mail code. Comparing the
// rendered bytes cannot work here; verifying the password is the only way to ask
// "is this already correct?".
//
// A line that cannot be parsed reports false, so a malformed or foreign entry is
// replaced rather than trusted.
func argon2idLineMatches(line, password string) bool {
	_, encoded, ok := strings.Cut(strings.TrimSpace(line), ":")
	if !ok || !strings.HasPrefix(encoded, "{ARGON2ID}$argon2id$v=19$") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(encoded, "{ARGON2ID}$argon2id$v=19$"), "$")
	if len(parts) != 3 {
		return false
	}
	var m, t uint32
	var par uint8
	if _, err := fmt.Sscanf(parts[0], "m=%d,t=%d,p=%d", &m, &t, &par); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, par, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// deleteSecretKeys removes keys that are no longer written, leaving the Secret
// and every other key in place.
//
// Needed because upsertSecret merges: a key that stops being produced is not
// overwritten by its absence, it simply stays. For a passwd-file mounted by
// glob that means the credentials in it keep working, which is the opposite of
// what removing them was for.
func (r *TenantReconciler) deleteSecretKeys(ctx context.Context, name, ns string, keys ...string) error {
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, sec); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	changed := false
	for _, k := range keys {
		if _, ok := sec.Data[k]; ok {
			delete(sec.Data, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Update(ctx, sec)
}

// keepOnlySecretKeys removes every key of a Secret that is not in keep.
func (r *TenantReconciler) keepOnlySecretKeys(ctx context.Context, name, ns string, keep map[string][]byte) error {
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, sec); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	var stale []string
	for k := range sec.Data {
		if _, ok := keep[k]; !ok {
			stale = append(stale, k)
		}
	}
	if len(stale) == 0 {
		return nil
	}
	return r.deleteSecretKeys(ctx, name, ns, stale...)
}

// mailSignInListed reports whether any passwd-file the mail server verifies
// against still holds a line for an address: whether somebody could still
// sign in to that mailbox, or send as it, with a mail password.
func (r *TenantReconciler) mailSignInListed(ctx context.Context, address string) (bool, error) {
	sec := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: dovecotAppPasswordsSecret, Namespace: dovecotNamespace}, sec); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for key, file := range sec.Data {
		if !strings.HasSuffix(key, ".users") {
			continue
		}
		for _, line := range strings.Split(string(file), "\n") {
			if who, _, ok := strings.Cut(strings.TrimSpace(line), ":"); ok && strings.EqualFold(who, address) {
				return true, nil
			}
		}
	}
	return false, nil
}

// keycloakRealmHolders lists every address a realm's people hold, as a login
// or as their address, whether or not they may sign in at the moment: a
// person who was switched off is still a person, and their mailbox is theirs.
func (r *TenantReconciler) keycloakRealmHolders(ctx context.Context, realm string) (map[string]bool, error) {
	kc, err := authz.LoadKeycloakAdminClient(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	users, err := kc.ListRealmAccounts(ctx, realm)
	if err != nil {
		return nil, fmt.Errorf("listing the people of realm %s: %w", realm, err)
	}
	held := map[string]bool{}
	for _, u := range users {
		for _, a := range []string{u.Username, u.Email} {
			if strings.Contains(a, "@") {
				held[strings.ToLower(a)] = true
			}
		}
	}
	return held, nil
}

func (r *TenantReconciler) upsertSecret(ctx context.Context, name, ns string, data map[string][]byte) error {
	created := map[string][]byte{}
	for k, v := range data {
		if v != nil {
			created[k] = v
		}
	}
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns,
			Labels: map[string]string{managedByLabel: managedByValue},
		},
		Data: created,
	}
	return ensureObject(ctx, r.Client, desired, func(sec *corev1.Secret) bool {
		if sec.Data == nil {
			sec.Data = map[string][]byte{}
		}
		// A nil value removes the key: what an older operator wrote
		// under another name.
		for k, v := range data {
			if v == nil {
				delete(sec.Data, k)
				continue
			}
			sec.Data[k] = v
		}
		return true
	})
}
