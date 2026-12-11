/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// The shared Postfix's maps, which the operator writes for every tenant and the
// kernel, and the mail registry they are derived from.

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// ensurePostfixVirtualDomain adds the tenant's mail domain to the shared Postfix
// virtual-domains ConfigMap in the kernel namespace. The ConfigMap is created if it
// does not yet exist. This is idempotent — existing entries are not modified.
func (r *TenantReconciler) ensurePostfixVirtualDomain(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: mailPostfixVirtualDomainsConfigMap, Namespace: mailNamespace}, cm)
	if errors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      mailPostfixVirtualDomainsConfigMap,
				Namespace: mailNamespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: map[string]string{tenant.Name: domain},
		}
		if err := r.Create(ctx, cm); err != nil {
			return err
		}
		return r.syncPostfixVirtualMailboxMaps(ctx)
	}
	if err != nil {
		return err
	}

	// Add or update the entry for this tenant.
	if cm.Data[tenant.Name] != domain {
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		cm.Data[tenant.Name] = domain
		if err := r.Update(ctx, cm); err != nil {
			return err
		}
	}

	// Sync unconditionally rather than only when the registry changed: the map is
	// a separate object that can be absent or stale for reasons this reconcile
	// cannot see, and the sync is a no-op write when it already matches.
	if err := r.syncPostfixVirtualMailboxMaps(ctx); err != nil {
		return err
	}
	// Signing tables follow the same registry. A failure here must not fail the
	// address maps: unsigned mail is deliverable, mail refused for an unknown
	// domain is not.
	if err := r.syncPostfixDKIMTables(ctx); err != nil {
		log.FromContext(ctx).Error(err, "sync OpenDKIM tables; tenant mail will send unsigned")
	}
	return nil
}

// syncPostfixVirtualMailboxMaps rebuilds the two texthash: files kernel Postfix
// mounts from the tenant domain registry.
//
// Registering a domain and routing mail to it are otherwise two separate steps
// with only one owner. The installer seeds these files from whatever tenants
// exist at install time; a tenant provisioned afterwards registers its domain,
// so without this the files would not name it and mail to that tenant —
// including the admin address the platform derives for it — is refused. The
// registry's owner owns what is derived from it.
//
// Postfix mounts the ConfigMap as a directory and reads both files at lookup
// time, so a rewrite here takes effect without restarting Postfix.
//
// Rewritten whole rather than appended to: the files are a function of the
// registry, and a partial update is how the two drift apart.
func (r *TenantReconciler) syncPostfixVirtualMailboxMaps(ctx context.Context) error {
	registry := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{
		Name: mailPostfixVirtualDomainsConfigMap, Namespace: mailNamespace,
	}, registry); client.IgnoreNotFound(err) != nil {
		return err
	}
	// An absent registry is an empty one, and still writes both files. Postfix
	// treats a map file it cannot open as a lookup failure, not as an empty
	// result, so "no tenant domains" has to be spelled out rather than left to
	// a missing file.

	// Sorted, so an unchanged registry yields identical files and this does not
	// rewrite the object on every reconcile.
	names := make([]string, 0, len(registry.Data))
	for name := range registry.Data {
		names = append(names, name)
	}
	sort.Strings(names)

	// Deduplicated by domain, not by tenant. The registry is keyed by tenant and
	// two tenants can name the same mail domain — the kernel entry and a tenant
	// that inherited the kernel domain from a defaults component, for instance —
	// which emitted the same texthash line twice.
	// The domains this cluster accepts mail for, as a set, so the contact can be
	// checked against them before any line is written.
	hostedDomains := make(map[string]bool, len(registry.Data))
	for _, d := range registry.Data {
		if d != "" {
			hostedDomains[strings.ToLower(d)] = true
		}
	}
	if r.KernelDomain != "" {
		hostedDomains[strings.ToLower(r.KernelDomain)] = true
	}

	// The Cluster claim's, where it says, else the chart's (mail_claim.go).
	adminContact, aliases, err := r.mailRouting(ctx)
	if err != nil {
		return err
	}
	aliasTarget, reject := resolveRoleAliasTarget(adminContact, hostedDomains)
	switch {
	case reject != "":
		log.FromContext(ctx).Error(nil, reject, "contact", adminContact)
	case aliasTarget == "":
		log.FromContext(ctx).Info("no MAIL_ADMIN_CONTACT set: abuse@ and postmaster@ are accepted but unreadable. RFC 5321 and RFC 2142 require them to work, and Microsoft's JMRP/SNDS enrolment mails them")
	}
	// The cluster's domain, delivered to and sent from by its mail tenant's
	// people as well (mainAddress.mailTenant).
	mailTenant := clusterConfigValueOr(ctx, r.Client, clusterConfigMailTenantKey, "")
	mailTarget := kernelDomainMailTarget(registry.Data, mailTenant, r.KernelDomain)
	configuredAliases, refusedAliases := parseMailAliases(aliases, hostedDomains, r.hostedPeople(ctx, registry.Data, mailTarget))
	for _, why := range refusedAliases {
		log.FromContext(ctx).Error(nil, "MAIL_ALIASES entry not written", "reason", why)
	}

	var domainsFile, mapsFile, aliasFile strings.Builder
	domainList := make([]string, 0, len(names))
	emitted := make(map[string]bool, len(names))
	for _, name := range names {
		d := registry.Data[name]
		if d == "" || emitted[d] {
			continue
		}
		emitted[d] = true
		domainList = append(domainList, d)
		// "OK" is only a non-empty lookup result; Postfix reads the presence of
		// the key, not the value.
		fmt.Fprintf(&domainsFile, "%s OK\n", d)

		// Who may receive in this domain.
		//
		// The realm is the registry key: a tenant's realm is its name, and the
		// kernel entry names the kernel realm. A key with no realm behind it
		// cannot be enumerated, so it keeps the catch-all rather than being
		// narrowed on a guess.
		//
		// Fail OPEN, per domain and deliberately. Every path that does not
		// produce a list the operator is confident in falls back to the
		// catch-all: unknown policy, unknown realm, Keycloak unreachable, or a
		// realm that enumerated to nothing. The failure being avoided is a 550
		// on real mail, which is permanent and unrecoverable; the cost of
		// falling back is that junk keeps being accepted for one more cycle,
		// which is what happens today anyway.
		strict := false
		if r.MailRecipientPolicy == mailRecipientObserve || r.MailRecipientPolicy == mailRecipientStrict {
			if realm, users, err := r.mailOwnersForRegistryKey(ctx, name); realm == "" && err == nil {
				log.FromContext(ctx).Info("no realm for mail domain; keeping the catch-all",
					"domain", d, "registryKey", name)
			} else if err != nil {
				log.FromContext(ctx).Error(err, "could not enumerate mailbox owners; keeping the catch-all for this domain",
					"domain", d, "realm", realm)
			} else if lines, owners := domainRecipients(d, users); owners == 0 {
				// A domain whose realm holds no addresses in it is far more
				// likely to be a lookup that went wrong than a domain nobody
				// uses, and narrowing to the role addresses alone would bounce
				// every real recipient it has.
				log.FromContext(ctx).Info("realm returned no mailbox owners for this domain; keeping the catch-all",
					"domain", d, "realm", realm)
			} else if r.MailRecipientPolicy == mailRecipientStrict {
				mapsFile.WriteString(lines)
				strict = true
			} else {
				log.FromContext(ctx).Info("mail recipient policy is observe: this list would be enforced under strict",
					"domain", d, "owners", owners, "recipients", strings.Fields(strings.ReplaceAll(lines, " "+d+"/\n", " ")))
			}
		}
		if !strict {
			// Catch-all: every address at the domain is delivered into the
			// domain's Dovecot mailbox directory.
			fmt.Fprintf(&mapsFile, "@%s %s/\n", d, d)
		}
		// Role addresses, rewritten to a reachable inbox.
		//
		// Written here, from the domains actually accepted, rather than from
		// domainList below: that list carries the kernel domain whether or not
		// the registry holds it, and an alias for a domain Postfix refuses at
		// RCPT is a line that can never match.
		//
		// virtual_alias_maps is consulted during cleanup, before the mailbox
		// map, so a hit replaces the recipient and the catch-all never sees it.
		// A miss changes nothing, which is why only the role local parts appear
		// and the rest of the domain keeps arriving exactly as before.
		//
		// Nothing is written when no contact is configured -- deliberately, and
		// not defaulted to a local address: aliasing abuse@ to another mailbox
		// in a domain this cluster hosts moves the mail without giving it a
		// reader, so it would report success while changing nothing.
		//
		// A role address a configured forward names follows the forward:
		// what is stated for one address wins over the default for all.
		forwarded := map[string]bool{}
		for _, a := range configuredAliases[d] {
			forwarded[a.address] = true
		}
		if aliasTarget != "" {
			for _, lp := range roleAliasLocalParts {
				if !forwarded[lp+"@"+strings.ToLower(d)] {
					fmt.Fprintf(&aliasFile, "%s@%s %s\n", lp, d, aliasTarget)
				}
			}
		}
		// The configured forwards of this domain, in the order configured,
		// each to every target given for it.
		for _, a := range configuredAliases[d] {
			fmt.Fprintf(&aliasFile, "%s %s\n", a.address, strings.Join(a.to, ", "))
		}
	}
	desiredDomains, desiredMaps := domainsFile.String(), mapsFile.String()
	// The addresses of removed people, refused whatever the recipient policy
	// (mail_removed_recipients.go). Postfix asks the domains file about a
	// recipient before anything else and asks for the whole address first,
	// so the lines go there, beside the domains -- and not into the copy
	// that decides who may send, where an address would match a sender.
	recipientAccess := desiredDomains + r.removedRecipients(ctx, emitted)

	// The same domains, space-separated, for the image's ALLOWED_SENDER_DOMAINS.
	//
	// That variable is what makes OpenDKIM build a KeyTable entry for a domain,
	// so a domain missing here leaves mail unsigned however correct its key and
	// DNS record are. The kernel domain is prepended when the registry has not
	// listed it, because Postfix refuses to start with an empty list and an
	// empty registry would otherwise produce one.
	if r.KernelDomain != "" && !emitted[r.KernelDomain] {
		domainList = append([]string{r.KernelDomain}, domainList...)
	}
	desiredAllowed := strings.Join(domainList, " ")
	// The same "<domain> OK" lines drive check_sender_access, which decides who
	// may SEND. Without it, ALLOWED_SENDER_DOMAINS carries the kernel domain
	// alone, so a tenant user could receive mail but every message they sent was
	// refused with "Sender address rejected: Access denied" — outbound silently
	// limited to the kernel domain while inbound tracked every tenant.
	//
	// One derivation for both directions: a domain that may receive may send.
	kernelRealmLogin, err := r.kernelRealmSubmissionLogin(ctx)
	if err != nil {
		return err
	}
	if mailTenant != "" && mailTarget == "" {
		log.FromContext(ctx).Error(nil, "mainAddress.mailTenant names a tenant whose mail domain cannot take the cluster's: it has none here, or it is the cluster's already. Nothing is delivered to it",
			"tenant", mailTenant)
	}
	if mailTarget != "" && emitted[r.KernelDomain] {
		// The kernel realm's people keep their mailboxes. Without the list
		// the alias would deliver their mail to the tenant, so a failed
		// lookup leaves the maps as they are until the next sync.
		people, err := r.keycloakRealmAddresses(ctx, r.KernelRealm)
		if err != nil {
			return fmt.Errorf("list the kernel realm's addresses before delivering %s to %s: %w", r.KernelDomain, mailTenant, err)
		}
		taken := map[string]bool{}
		for _, line := range strings.Split(aliasFile.String(), "\n") {
			if f := strings.Fields(line); len(f) > 0 {
				taken[strings.ToLower(f[0])] = true
			}
		}
		aliasFile.WriteString(kernelDomainDelivery(r.KernelDomain, mailTarget, people, taken))
	}
	desired := map[string]string{
		postfixSenderLoginKey:           renderSenderLoginMap(senderOwners(registry.Data, r.KernelDomain, kernelRealmLogin, mailTarget)),
		postfixVirtualMailboxDomainsKey: recipientAccess,
		postfixVirtualMailboxMapsKey:    desiredMaps,
		postfixSenderAccessKey:          desiredDomains,
		postfixAllowedSenderDomainsKey:  desiredAllowed,
		postfixVirtualAliasKey:          aliasFile.String(),
		// As the claim has it; the key is always there, so a login taken
		// off the claim loses its own limit.
		postfixSendingLimitsKey: clusterConfigValueOr(ctx, r.Client, clusterConfigMailSendingLimitsKey, ""),
	}

	// Who may relay without authenticating, derived from the cluster rather than
	// configured per cluster — see mail_trustednetworks.go for why a configured
	// range is a guess about the cloud provider that eventually trusts the load
	// balancer, and with it the whole internet.
	//
	// Absent, not empty, when nothing can be derived: the key is left out so the
	// chart's configured value still applies. Writing an empty value here would
	// override it and stop every in-cluster sender relaying at once.
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return err
	}
	if nets := podNetworks(nodes); nets != "" {
		desired[postfixMyNetworksKey] = nets
	}

	// Beside Postfix, which mounts it: a pod mounts a ConfigMap from its own
	// namespace and no other. It was written to the mail DMZ, where no
	// Postfix runs, and the mount is optional -- so Postfix started with no
	// map and refused every tenant domain while each tenant reported its
	// mail as ready.
	maps := &corev1.ConfigMap{}
	err = r.Get(ctx, types.NamespacedName{
		Name: postfixVirtualMailboxMapsConfigMap, Namespace: postfixNamespace,
	}, maps)
	if errors.IsNotFound(err) {
		return r.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      postfixVirtualMailboxMapsConfigMap,
				Namespace: postfixNamespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: desired,
		})
	}
	if err != nil {
		return err
	}
	// A missing key is a change even when its value is empty: read as "", it
	// would otherwise match an empty value and never be written.
	unchanged := true
	for k, v := range desired {
		if cur, ok := maps.Data[k]; !ok || cur != v {
			unchanged = false
			break
		}
	}
	if unchanged {
		return nil
	}
	if maps.Data == nil {
		maps.Data = make(map[string]string)
	}
	for k, v := range desired {
		maps.Data[k] = v
	}
	return r.Update(ctx, maps)
}

// syncPostfixDKIMTables publishes the OpenDKIM KeyTable and SigningTable, plus
// the private keys they reference, as one Secret for Postfix to mount.
//
// The keys themselves are not created here — ensureDKIMSecret already generates
// one per tenant and never rotates it, because a rotated key silently stops
// matching the DNS record an operator published. This only tells OpenDKIM they
// exist.
//
// The kernel domain's own key is left to the image, which generates it at start
// from ALLOWED_SENDER_DOMAINS and writes it under /etc/opendkim/keys. Its
// KeyTable line is emitted here too, pointing at that path, because mounting a
// table over the image's own replaces the whole file — so a table that named
// only tenants would silently stop the kernel domain signing.
func (r *TenantReconciler) syncPostfixDKIMTables(ctx context.Context) error {
	ns := mailNamespace

	registry := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{
		Name: mailPostfixVirtualDomainsConfigMap, Namespace: ns,
	}, registry); client.IgnoreNotFound(err) != nil {
		return err
	}

	names := make([]string, 0, len(registry.Data))
	for name := range registry.Data {
		names = append(names, name)
	}
	sort.Strings(names)

	var keyTable, signTable strings.Builder
	data := map[string][]byte{}

	// The kernel domain first, on the same terms as a tenant: a key this
	// operator owns, seeded into Postfix and published from the same value.
	//
	// It used to be left to the image, which regenerates its key on every
	// restart unless the key directory is persistent. The record published for
	// a previous key stayed in DNS, so kernel-domain mail was signed with a key
	// no verifier could match — a dkim=fail that reads as a broken setup rather
	// than as the absent record it effectively was.
	//
	// Failure here is logged, not returned: unsigned mail is deliverable, and a
	// tenant reconcile must not fail over the kernel domain's signing key.
	if r.KernelDomain != "" {
		pub, priv, err := r.ensureDKIMKeyPair(ctx, kernelDKIMSecret, map[string]string{
			managedByLabel: managedByValue,
		})
		switch {
		case err != nil:
			log.FromContext(ctx).Error(err, "ensure kernel DKIM key; kernel-domain mail will send unsigned")
		default:
			data[r.KernelDomain+".private"] = priv
			fmt.Fprintf(&keyTable, "%s._domainkey.%s %s:%s:/etc/opendkim/keys/%s.private\n",
				postfixDKIMSelector, r.KernelDomain, r.KernelDomain, postfixDKIMSelector, r.KernelDomain)
			fmt.Fprintf(&signTable, "*@%s %s._domainkey.%s\n",
				r.KernelDomain, postfixDKIMSelector, r.KernelDomain)
			if dnsErr := r.syncKernelMailDNS(ctx, pub); dnsErr != nil {
				log.FromContext(ctx).Error(dnsErr, "publish kernel DKIM record")
			}
			// Alongside the records, because the label and the egress A record
			// are derived from the same node and must not disagree about which
			// node that is. Logged rather than returned: failing to label a node
			// should not fail a tenant reconcile, and the consequence is only
			// that Postfix may schedule where it already schedules today.
			if labelErr := r.syncMailEgressNodeLabel(ctx); labelErr != nil {
				log.FromContext(ctx).Error(labelErr, "label the mail egress node")
			}
		}
	}

	emitted := map[string]bool{r.KernelDomain: true}
	for _, name := range names {
		domain := registry.Data[name]
		if domain == "" || emitted[domain] {
			continue
		}

		// The key must exist before the domain is named in the table: OpenDKIM
		// refuses to load a table whose key file is missing, which would stop it
		// signing for every domain rather than just this one.
		keySecret := &corev1.Secret{}
		if err := r.Get(ctx, types.NamespacedName{
			Name: "dkim-" + name, Namespace: ns,
		}, keySecret); err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return err
		}
		priv, ok := keySecret.Data["tls.key"]
		if !ok || len(priv) == 0 {
			continue
		}

		emitted[domain] = true
		data[domain+".private"] = priv
		fmt.Fprintf(&keyTable, "%s._domainkey.%s %s:%s:/etc/opendkim/tenant-keys/%s.private\n",
			postfixDKIMSelector, domain, domain, postfixDKIMSelector, domain)
		fmt.Fprintf(&signTable, "*@%s %s._domainkey.%s\n",
			domain, postfixDKIMSelector, domain)
	}

	data[postfixDKIMKeyTableKey] = []byte(keyTable.String())
	data[postfixDKIMSignTableKey] = []byte(signTable.String())

	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: postfixDKIMSecret, Namespace: ns}, existing)
	if errors.IsNotFound(err) {
		return r.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      postfixDKIMSecret,
				Namespace: ns,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: data,
		})
	}
	if err != nil {
		return err
	}
	same := len(existing.Data) == len(data)
	if same {
		for k, v := range data {
			if string(existing.Data[k]) != string(v) {
				same = false
				break
			}
		}
	}
	if same {
		return nil
	}
	existing.Data = data
	return r.Update(ctx, existing)
}

// postfixMapsBootstrap re-derives the Postfix inbound maps once, when the
// operator starts.
//
// Tenant events are otherwise the only trigger, which leaves two states
// uncovered: a cluster with no tenants, and one whose ConfigMap was written
// before Postfix began reading a second file from it. Neither is quiet —
// Postfix fails every recipient lookup against a map file that is not there, so
// mail the cluster used to relay stops as well.
//
// Registered by SetupWithManager, so it cannot be forgotten when the operator
// gains another entry point.
type postfixMapsBootstrap struct{ reconciler *TenantReconciler }

// Start runs after the manager's caches have synced.
//
// A failure is logged rather than returned: an unwritable ConfigMap is a mail
// fault, and taking the whole operator down for it would stop every other
// reconciler from making progress. The next tenant event retries.
func (b postfixMapsBootstrap) Start(ctx context.Context) error {
	logger := log.FromContext(ctx)
	// The kernel side first, so the maps derived below already include the kernel
	// domain on a cluster that has no tenants.
	if err := b.reconciler.ensureKernelMail(ctx); err != nil {
		logger.Error(err, "provisioning kernel-realm mail at startup")
	}
	if err := b.reconciler.syncPostfixVirtualMailboxMaps(ctx); err != nil {
		logger.Error(err, "deriving Postfix inbound maps at startup")
	}
	// The DKIM tables Secret too, and for a harder reason than the maps: the
	// Postfix chart mounts postfix-dkim-tenants non-optional (a subPath over
	// a missing key would break the container in a worse way than refusing to
	// start), so on a cluster with no tenants the pod cannot even begin its
	// init until this Secret exists — and tenant events, its only other
	// trigger, never come. Empty tables are the correct content then: OpenDKIM
	// loads them fine and the kernel domain's own key is ensured inside.
	if err := b.reconciler.syncPostfixDKIMTables(ctx); err != nil {
		logger.Error(err, "deriving Postfix DKIM tables at startup")
	}
	return nil
}

// kernelMailRegistryKey is the entry in the tenant domain registry that holds the
// KERNEL domain rather than a tenant's.
//
// The underscore is deliberate: registry keys are otherwise tenant names, which
// are DNS labels and cannot contain one, so this cannot collide with a tenant or
// be mistaken for one by the per-tenant delete path.
const kernelMailRegistryKey = "_kernel"

// ensureKernelMail gives the cluster admin a working mailbox.
//
// Everything else in this file is driven by a Tenant, so on a cluster with no
// tenants none of it runs: the kernel domain was never a virtual mailbox domain,
// the kernel realm never appeared in Dovecot's auth config, and gentian-dovecot
// was only ever created in tenant realms. The cluster admin lives in the
// kernel realm with an address at the kernel domain, so all three are needed
// before that mailbox works — and none of them depend on a tenant existing.
func (r *TenantReconciler) ensureKernelMail(ctx context.Context) error {
	if r.KernelDomain == "" {
		return fmt.Errorf("KERNEL_DOMAIN is empty; cannot provision kernel-realm mail")
	}

	// 1. Accept mail for the kernel domain.
	if err := r.ensureRegistryDomain(ctx, kernelMailRegistryKey, r.KernelDomain); err != nil {
		return fmt.Errorf("register kernel mail domain: %w", err)
	}

	// 2-3. Dovecot, only where Dovecot exists — as in ensureMail.
	//
	// Step 1 above stays unconditional: accepting mail for the kernel domain is
	// Postfix's registry, and Postfix runs in both modes.
	if !r.dovecotDeployed(ctx) {
		return nil
	}

	// 2. gentian-dovecot in the kernel realm, which cluster-default
	//    composes. Not Ready yet is not an error; the next operator start or
	//    tenant event picks it up.
	if ready, err := r.kernelDovecotClientReady(ctx); err != nil {
		return fmt.Errorf("check kernel Dovecot OIDC client: %w", err)
	} else if !ready {
		return nil
	}

	// 3. Kernel realm in Dovecot's XOAUTH2 configuration, then reload if changed.
	// No app of the kernel realm is given "mailbox" (tenantHasTokenMailboxes),
	// so the realm brings its issuer and no keys.
	if err := r.ensureDovecotRealmAuth(ctx, r.KernelRealm, nil, ""); err != nil {
		return fmt.Errorf("configure kernel realm auth: %w", err)
	}
	return r.ensureDovecotAuthReload(ctx)
}

// ensureRegistryDomain upserts one key in the shared tenant domain registry.
func (r *TenantReconciler) ensureRegistryDomain(ctx context.Context, key, domain string) error {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: mailPostfixVirtualDomainsConfigMap, Namespace: mailNamespace}, cm)
	if errors.IsNotFound(err) {
		return r.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      mailPostfixVirtualDomainsConfigMap,
				Namespace: mailNamespace,
				Labels:    map[string]string{managedByLabel: managedByValue},
			},
			Data: map[string]string{key: domain},
		})
	}
	if err != nil {
		return err
	}
	if cm.Data[key] == domain {
		return nil
	}
	if cm.Data == nil {
		cm.Data = make(map[string]string)
	}
	cm.Data[key] = domain
	return r.Update(ctx, cm)
}
