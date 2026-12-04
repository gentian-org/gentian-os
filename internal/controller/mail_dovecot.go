/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Dovecot's view of a tenant, where mailboxes are hosted: its domain, and the
// realm keys and clients it checks mailbox tokens against.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// ensureDovecotDomainConfig adds the tenant's mail domain to the shared Dovecot
// domains ConfigMap in the kernel namespace. The ConfigMap is created if it does not
// yet exist. Dovecot uses this to map each domain to a tenant-scoped mailbox path
// (/var/mail/{domain}/{user}).
func (r *TenantReconciler) ensureDovecotDomainConfig(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: mailDovecotDomainsConfigMap, Namespace: mailNamespace}, cm)
	if errors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      mailDovecotDomainsConfigMap,
				Namespace: mailNamespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: map[string]string{tenant.Name: domain},
		}
		return r.Create(ctx, cm)
	}
	if err != nil {
		return err
	}

	if cm.Data[tenant.Name] == domain {
		return nil
	}

	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[tenant.Name] = domain
	return r.Update(ctx, cm)
}

// Dovecot checks a mailbox token itself (Dovecot 2.4, oauth2 local
// validation): the signature against the realm's published keys, the issuer
// among the realms registered here, gentian-dovecot in the audience, the scope
// "mailbox", and the expiry. The mailbox opened is the one of the token's email
// claim, and the name the mail program gave has to be that address.
//
// A realm's token opens a mailbox of that realm's mail domains and of no
// other. Dovecot's token check knows every issuer and has no such rule, so
// two lookups after it hold it (dovecotOAuth2Conf): the first looks the pair
// of the token's issuer and the address's domain up among the pairs written
// here, and marks the request where it is one; the second refuses a request
// without the mark.
//
// Dovecot 2.4 has one oauth2 configuration for the whole server, not one per
// realm, so what each realm adds is kept in entries of its own and the two
// files Dovecot reads are written from all of them:
//
//   - <realm>.issuer  the realm's issuer, as its discovery document names it;
//   - <realm>.keys    the realm's signing keys, in Dovecot's dict-file format;
//   - <realm>.domains the mail domains of the realm's tenants, one a line;
//   - oauth2.inc      the oauth2 block, every registered issuer in it, and
//     the two lookups;
//   - validation-keys every realm's keys, the dict Dovecot looks keys up in;
//   - issuer-domains  every realm's pairs of issuer and domain;
//   - unbound, unboundyes  what the second lookup reads: the entry that
//     refuses, and nothing.
//
// Dovecot looks a key up as shared/<azp>/<alg>/<kid>: under the app the token
// was issued to. So each key is written once for every app of the realm that
// may be given "mailbox" (requires.services.mail.imap.tokenSignIn). The app
// adds nothing to the check -- the audience and the scope are what only such
// an app's tokens carry -- it is only where Dovecot looks.
//
// oauth2.inc, not oauth2.conf: Dovecot 2.3 included every *.conf in this
// directory, and a 2.3 still running while the operator is already new must
// not read a 2.4 block.
//
// What is lost against introspection: Dovecot no longer asks Keycloak whether
// a token is still active, so a person disabled or signed out keeps mail access
// until the token in hand expires (minutes).
const (
	dovecotOAuth2Include   = "oauth2.inc"
	dovecotValidationKeys  = "validation-keys"
	dovecotRealmIssuerExt  = ".issuer"
	dovecotRealmKeysExt    = ".keys"
	dovecotRealmDomainsExt = ".domains"
	dovecotIssuerDomains   = "issuer-domains"
	dovecotUnbound         = "unbound"
	dovecotUnboundBound    = "unboundyes"
	dovecotLegacyRealmExt  = ".oauth2.ext"
	dovecotLegacyRealmConf = ".conf"
)

// realmSigningKey is one key of a realm's JWKS, as published.
type realmSigningKey struct {
	Kid string
	Alg string
	JWK string // the key's JSON, compact
}

// fetchRealmSigning reads a realm's issuer and signing keys from Keycloak at
// the address the operator reaches it at. A variable so that tests answer
// for Keycloak.
var fetchRealmSigning = func(ctx context.Context, keycloakURL, realm string) (string, []realmSigningKey, error) {
	base := strings.TrimSuffix(keycloakURL, "/") + "/realms/" + realm
	var doc struct {
		Issuer string `json:"issuer"`
	}
	if err := getRealmJSON(ctx, base+"/.well-known/openid-configuration", &doc); err != nil {
		return "", nil, err
	}
	if doc.Issuer == "" {
		return "", nil, fmt.Errorf("realm %s: the discovery document names no issuer", realm)
	}
	var set struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := getRealmJSON(ctx, base+"/protocol/openid-connect/certs", &set); err != nil {
		return "", nil, err
	}
	keys, err := signingKeys(set.Keys)
	return doc.Issuer, keys, err
}

func getRealmJSON(ctx context.Context, address string, into any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("read %s: %w", address, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("read %s: %d", address, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}

// signingKeys are the keys of a JWKS that sign: a key that says it is for
// encryption, or names no key id or algorithm, is left out.
func signingKeys(raw []json.RawMessage) ([]realmSigningKey, error) {
	var keys []realmSigningKey
	for _, one := range raw {
		var head struct {
			Kid string `json:"kid"`
			Alg string `json:"alg"`
			Use string `json:"use"`
		}
		if err := json.Unmarshal(one, &head); err != nil {
			return nil, fmt.Errorf("a key of the realm's set: %w", err)
		}
		if head.Kid == "" || head.Alg == "" || (head.Use != "" && head.Use != "sig") {
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, one); err != nil {
			return nil, err
		}
		keys = append(keys, realmSigningKey{Kid: head.Kid, Alg: strings.ToUpper(head.Alg), JWK: compact.String()})
	}
	return keys, nil
}

// dovecotRealmKeys is a realm's part of the validation dict: each key under
// each client that may be given "mailbox". Sorted, so that the same realm always
// writes the same bytes.
func dovecotRealmKeys(clients []string, keys []realmSigningKey) string {
	clients = slices.Clone(clients)
	slices.Sort(clients)
	clients = slices.Compact(clients)
	keys = slices.Clone(keys)
	slices.SortFunc(keys, func(a, b realmSigningKey) int { return strings.Compare(a.Kid+a.Alg, b.Kid+b.Alg) })
	var b strings.Builder
	for _, azp := range clients {
		for _, key := range keys {
			// The dict-file format: a line with the key, a line with the
			// value. Dovecot escapes a "/" in azp and kid as %2f, and "%" as
			// %25; JSON compacted has no line break to escape.
			fmt.Fprintf(&b, "shared/%s/%s/%s\n%s\n", dictPathPart(azp), key.Alg, dictPathPart(key.Kid), key.JWK)
		}
	}
	return b.String()
}

func dictPathPart(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "%", "%25"), "/", "%2f")
}

// dovecotOAuth2Conf is the oauth2 block for every registered realm.
// client_id is what the audience must name; Dovecot wants a secret beside
// it, and it is gentian-dovecot's, though local validation sends nothing.
func dovecotOAuth2Conf(issuers []string, clientSecret string) string {
	issuers = slices.Clone(issuers)
	slices.Sort(issuers)
	issuers = slices.Compact(issuers)
	return fmt.Sprintf(`# Generated by the gentian-os mail reconciler. Do not edit.
# The token mechanisms come with the block they need: listed without it,
# Dovecot's auth process does not start.
auth_mechanisms {
  xoauth2 = yes
  oauthbearer = yes
}
oauth2 {
  introspection_mode = local
  client_id = %[1]s
  client_secret = %[2]s
  username_attribute = email
  scope = %[3]s
  issuers = %[4]s
  # The token's issuer, for the lookup below.
  fields {
    issuer = %%{oauth2:iss}
  }
  oauth2_local_validation {
    dict file {
      dict_file_path = %[5]s/%[6]s
    }
  }
}
# A realm's token opens a mailbox of that realm's mail domains only. Dovecot
# runs the lookups below after it has checked a token. The first finds the
# pair of the token's issuer and the address's domain among the pairs the
# operator wrote, and marks the request "bound". The second refuses: it reads
# the file with the one entry where the request has no mark, and the empty
# file where it has one. A lookup that finds nobody refuses nothing, which is
# why it takes two.
passdb issuer-domain {
  driver = passwd-file
  mechanisms_filter = xoauth2 oauthbearer
  passwd_file_path = %[5]s/%[7]s
  auth_username_format = %%{passdb:issuer | sha256 | hexlify}/%%{user | domain | lower}
  result_success = continue
  result_failure = continue
}
passdb issuer-domain-refuse {
  driver = passwd-file
  deny = yes
  mechanisms_filter = xoauth2 oauthbearer
  passwd_file_path = %[5]s/%[8]s%%{passdb:bound}
  auth_username_format = %[8]s
}
`, dovecotOIDCClientID, clientSecret, mailboxScopeName, strings.Join(issuers, " "),
		dovecotRealmAuthMountPath, dovecotValidationKeys, dovecotIssuerDomains, dovecotUnbound)
}

// dovecotIssuerDomainPairs is the passwd-file the first lookup reads: a line
// for each pair of an issuer and a mail domain of its realm. The issuer is
// written as its SHA-256, since an address of the web holds the colons that
// separate a passwd-file's fields.
func dovecotIssuerDomainPairs(issuer string, domains []string) string {
	if issuer == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(issuer))
	var b strings.Builder
	for _, d := range domains {
		fmt.Fprintf(&b, "%s/%s:::::::bound=yes\n", hex.EncodeToString(sum[:]), d)
	}
	return b.String()
}

// realmMailDomains is a realm's mail domains with one more: lower case, no
// doubles, in order. A domain a tenant had before stays the realm's: its
// mailboxes are still there (docs/concepts/mail.md §5b).
func realmMailDomains(existing []byte, domain string) []string {
	domains := strings.Fields(string(existing))
	if d := strings.ToLower(strings.TrimSpace(domain)); d != "" {
		domains = append(domains, d)
	}
	slices.Sort(domains)
	return slices.Compact(domains)
}

// dovecotRealmAuthData is the Secret's data after one realm's entries are set:
// the realm's own entries, the two files written from every realm's, and the
// realm files of Dovecot 2.3 gone.
func dovecotRealmAuthData(existing map[string][]byte, realm, issuer, keys, domain, clientSecret string) map[string][]byte {
	data := map[string][]byte{}
	for k, v := range existing {
		if strings.HasSuffix(k, dovecotLegacyRealmExt) ||
			(strings.HasSuffix(k, dovecotLegacyRealmConf) && k != dovecotOAuth2Include) {
			continue
		}
		data[k] = v
	}
	data[realm+dovecotRealmIssuerExt] = []byte(issuer)
	data[realm+dovecotRealmKeysExt] = []byte(keys)
	data[realm+dovecotRealmDomainsExt] = []byte(strings.Join(realmMailDomains(existing[realm+dovecotRealmDomainsExt], domain), "\n"))

	var names []string
	for k := range data {
		if strings.HasSuffix(k, dovecotRealmIssuerExt) {
			names = append(names, strings.TrimSuffix(k, dovecotRealmIssuerExt))
		}
	}
	slices.Sort(names)
	var issuers []string
	var all, pairs strings.Builder
	for _, name := range names {
		issuer := string(data[name+dovecotRealmIssuerExt])
		issuers = append(issuers, issuer)
		all.Write(data[name+dovecotRealmKeysExt])
		pairs.WriteString(dovecotIssuerDomainPairs(issuer, strings.Fields(string(data[name+dovecotRealmDomainsExt]))))
	}
	data[dovecotOAuth2Include] = []byte(dovecotOAuth2Conf(issuers, clientSecret))
	data[dovecotValidationKeys] = []byte(all.String())
	data[dovecotIssuerDomains] = []byte(pairs.String())
	data[dovecotUnbound] = []byte(dovecotUnbound + ":::::::\n")
	data[dovecotUnboundBound] = []byte{}
	return data
}

// ensureDovecotRealmAuth sets one realm's entries in the shared Dovecot auth
// Secret and writes the two files Dovecot reads from all of them. clients are
// the apps of the realm that may be given "mailbox", by client id, and domain
// is the mail domain of the tenant whose realm it is; the kernel realm has no
// mailboxes and brings none.
//
// A Secret, not a ConfigMap, because oauth2.inc carries gentian-dovecot's
// secret.
//
// Keyed by realm, because the object this replaced held a single "values.yaml" and
// rewrote it on every tenant reconcile — so with two tenants the last one to
// reconcile owned the only introspection target and the other tenant's users could
// not log in. Its shape assumed one tenant.
func (r *TenantReconciler) ensureDovecotRealmAuth(ctx context.Context, realmName string, clients []string, domain string) error {
	if realmName == "" {
		return fmt.Errorf("realm name is empty")
	}

	keycloakURL, err := r.secretValue(ctx, keycloakAdminSecret, identityNamespace, "url")
	if err != nil {
		return fmt.Errorf("read Keycloak URL: %w", err)
	}
	clientSecret, err := r.secretValue(ctx, dovecotAdminSecretName, mailNamespace, "oidc_client_secret")
	if err != nil {
		return fmt.Errorf("read Dovecot OIDC client secret: %w", err)
	}
	issuer, keys, err := fetchRealmSigning(ctx, keycloakURL, realmName)
	if err != nil {
		return fmt.Errorf("read realm %s's signing keys: %w", realmName, err)
	}

	secret := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: dovecotRealmAuthSecret, Namespace: mailNamespace}, secret)
	if errors.IsNotFound(err) {
		return r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dovecotRealmAuthSecret,
				Namespace: mailNamespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: dovecotRealmAuthData(nil, realmName, issuer, dovecotRealmKeys(clients, keys), domain, clientSecret),
		})
	}
	if err != nil {
		return err
	}
	want := dovecotRealmAuthData(secret.Data, realmName, issuer, dovecotRealmKeys(clients, keys), domain, clientSecret)
	if maps.EqualFunc(secret.Data, want, bytes.Equal) {
		return nil
	}
	secret.Data = want
	return r.Update(ctx, secret)
}

// mailboxTokenClients are the ids of the tenant's clients that may be given
// "mailbox", whose tokens the mail server is to accept: the sign-in clients
// of the apps that declare it (mailboxTokenSignIn, which renders the scope
// onto them), and, while the tenant has a bridge that opens mailboxes, the
// clients of its components that vouch for people (mailboxVouchers).
func (r *TenantReconciler) mailboxTokenClients(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	if !tenantHasTokenMailboxes(tenant, clusterMailboxes(ctx, r.Client, ""), r.KernelRealm) {
		return nil, nil
	}
	var clients []string
	// By the Components, as the realm is told (projectZoneHosts): a
	// component every tenant is given may vouch as well as an installed one.
	components := &gentianov1alpha1.ComponentList{}
	if err := r.List(ctx, components, client.InNamespace(tenant.NamespaceName())); err != nil {
		return nil, fmt.Errorf("list the tenant's components: %w", err)
	}
	var running []*gentianov1alpha1.ComponentProfile
	for i := range components.Items {
		comp := &components.Items[i]
		if comp.DeletionTimestamp != nil {
			continue
		}
		profile, err := getProfileFor(ctx, r.Client, comp.Spec.ProfileRef.Name, comp.Spec.ProfileRef.Digest)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get ComponentProfile %s: %w", comp.Spec.ProfileRef.Name, err)
		}
		running = append(running, profile)
	}
	for _, name := range mailboxVouchers(running) {
		clients = append(clients, VouchingAlias(name))
	}
	for _, app := range tenant.Spec.Apps {
		profile, err := getProfileFor(ctx, r.Client, app.Profile, app.Digest)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("get ComponentProfile %s: %w", app.Profile, err)
		}
		if declaresMailboxTokenSignIn(profile) {
			clients = append(clients, profile.Services().Identity.OIDC.ClientID)
		}
	}
	return clients, nil
}

// ensureDovecotAuthReload makes Dovecot pick up a realm that was just added.
//
// Dovecot reads its passdb blocks once, at startup, so a new realm file appearing
// in the mount changes nothing until the process restarts — unlike the Postfix
// domain maps, which are texthash: files re-read per lookup and therefore
// restart-free. Stamping a hash of the realm set on the Pod template is what turns
// "the Secret changed" into "the Pod restarts", and it is a no-op once the hash
// matches, so this does not restart Dovecot on every reconcile.
//
// The Deployment is Argo CD-managed, so the 09-infra-helm ApplicationSet excludes
// this annotation from its diff; without that exclusion Argo would revert the
// stamp and the two would fight indefinitely.
func (r *TenantReconciler) ensureDovecotAuthReload(ctx context.Context) error {
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: dovecotRealmAuthSecret, Namespace: mailNamespace}, secret); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}

	// The validation keys are left out: Dovecot reads that dict again when
	// the file changes, so a new app or a new key of a realm needs no restart.
	// A key the realm stopped publishing stays in Dovecot's memory until the
	// next restart. The pairs of issuer and domain are a passwd-file, which
	// Dovecot reads again when it changes as well.
	keys := make([]string, 0, len(secret.Data))
	for k := range secret.Data {
		if k == dovecotValidationKeys || strings.HasSuffix(k, dovecotRealmKeysExt) ||
			k == dovecotIssuerDomains || strings.HasSuffix(k, dovecotRealmDomainsExt) {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write(secret.Data[k])
	}
	want := hex.EncodeToString(h.Sum(nil))[:16]

	deploy := &appsv1.Deployment{}
	name := mailServerName()
	if err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: mailNamespace}, deploy); err != nil {
		// Not an error: on a cluster where kernel mail is not deployed there is no
		// Dovecot to reload, and tenant reconcile must not block on its absence.
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if deploy.Spec.Template.Annotations[dovecotRealmAuthHashAnnotation] == want {
		return nil
	}

	// Patched, not updated. Two reasons, and either alone is sufficient.
	//
	// Argo CD owns this Deployment, so writing the whole object back from a read
	// that is already stale is how a concurrent sync gets clobbered. A merge
	// patch carries the one annotation this reconciler owns and nothing else.
	//
	// The operator is granted get/list/watch/patch on deployments and not
	// update, so the full write was refused outright:
	//
	//   reload Dovecot auth config: deployments.apps "dovecot-prod" is
	//   forbidden: User "system:serviceaccount:gentian-system:gentian-os"
	//   cannot update resource "deployments"
	//
	// which left MailReady=False on every tenant. Widening the grant would have
	// worked; not needing it is better.
	patch := client.MergeFrom(deploy.DeepCopy())
	if deploy.Spec.Template.Annotations == nil {
		deploy.Spec.Template.Annotations = map[string]string{}
	}
	deploy.Spec.Template.Annotations[dovecotRealmAuthHashAnnotation] = want
	return r.Patch(ctx, deploy, patch)
}
