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
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/placement"
)

const (
	conditionMailReady = "MailReady"
	mailRequeueAfter   = 2 * time.Second
	dkimKeySize        = 2048

	// ConfigMaps in the kernel namespace that hold the shared mail infrastructure
	// tenant registry. The mail reconciler adds/removes entries as tenants are
	// provisioned or deleted.
	mailPostfixVirtualDomainsConfigMap = "mail-postfix-virtual-domains"
	mailDovecotDomainsConfigMap        = "mail-dovecot-domains"

	// dovecotRealmAuthSecret holds Dovecot's token check: each Keycloak realm
	// whose users have mailboxes, and the oauth2 block and validation keys
	// written from them (ensureDovecotRealmAuth). A Secret rather than a
	// ConfigMap because the block carries gentian-dovecot's secret.
	//
	// It replaces dovecot-tenant-oidc-values, which held a single values.yaml key
	// rewritten by every tenant reconcile — so the last tenant to reconcile owned
	// the only introspection target and every other tenant's IMAP logins failed.
	dovecotRealmAuthSecret = "dovecot-realm-auth"

	// Where the Dovecot Pod mounts the above. Referenced from the generated passdb
	// args, so it has to agree with the volumeMount in
	// kernel/services/dovecot/manifests/templates/deployment.yaml.
	dovecotRealmAuthMountPath = "/etc/dovecot/realms"

	// Stamped on the Dovecot Pod template to restart it when the realm set changes.
	// Excluded from the Argo CD diff by the 09-infra-helm ApplicationSet.
	dovecotRealmAuthHashAnnotation = "gentianos.io/realm-auth-hash"

	// The two texthash: files kernel Postfix mounts, in the mail namespace. Both
	// are derived from the registry above: the registry says which tenant domains
	// exist, these say which of them Postfix accepts mail for and where each
	// address is delivered. A domain present in one but not the other is either
	// bounced or refused outright, so they are always written together.
	postfixVirtualMailboxMapsConfigMap = "postfix-kernel-virtual-mailbox-maps"
	postfixVirtualMailboxDomainsKey    = "virtual_mailbox_domains"
	postfixSenderAccessKey             = "sender_access"
	// The domain list OpenDKIM signs for, space-separated, for the image's
	// ALLOWED_SENDER_DOMAINS. Unlike the maps beside it this is read once at
	// start, not per lookup, so a new tenant signs only after Postfix restarts.
	postfixAllowedSenderDomainsKey = "allowed_sender_domains"
	postfixVirtualMailboxMapsKey   = "virtual_mailbox_maps"

	// The role addresses RFC 2142 reserves, rewritten to a real inbox.
	//
	// Both already ARRIVE: the mailbox map is a catch-all, so every address in a
	// registered domain is accepted and written to /var/mail/<domain>/<local>.
	// What none of them have is a reader. Dovecot authenticates against Keycloak,
	// so a mailbox is only reachable when its local part is a Keycloak user, and
	// "abuse" and "postmaster" never are. Mail to them is accepted, stored, and
	// unreadable -- which is worse than refusing it, because the sender is told
	// it was delivered.
	//
	// postmaster is required by RFC 5321 §4.5.1 and abuse by RFC 2142 §4, and
	// both are checked rather than assumed: Microsoft's JMRP and SNDS
	// enrolments mail these addresses and enrol nobody who does not answer.
	//
	// dmarc is deliberately NOT here even though mailDMARCRecord publishes
	// rua=mailto:dmarc@<domain> and that mailbox is equally unreadable. Those
	// are high-volume machine-readable XML, and forwarding them to a person
	// buries the two addresses a person must actually read. It needs a parser,
	// not an alias.
	postfixVirtualAliasKey = "virtual_alias"
	// The logins with a sending limit of their own, for the container beside
	// Postfix that counts what a login sends (kernel/images/mail-policy). It
	// mounts this ConfigMap and reads the file again when it changes.
	postfixSendingLimitsKey = "sending_limits"
)

// roleAliasLocalParts are the local parts rewritten to the cluster's admin
// contact, in every domain this cluster accepts mail for.
var roleAliasLocalParts = []string{"abuse", "postmaster"}

// Recipient policy: whether an address that belongs to nobody is accepted.
//
// The mailbox map has always been "@<domain> <domain>/", a catch-all, so every
// address in a registered domain is accepted whether or not anyone owns it. On
// ifk-w4h that is 352 maildirs and 16MB written by dictionary attacks, and it
// grows without bound. It is also a reputation signal in its own right: a
// domain that accepts mail for addresses that do not exist is how a spam trap
// behaves, and Microsoft weighs that against a sender.
//
// The fix is a real recipient list, and the danger is the same list. A
// catch-all that is too permissive stores junk; a recipient map that is too
// narrow answers 550, which is PERMANENT — the sender does not retry and the
// mail is gone. So this is staged rather than switched:
//
//	catchall  what every cluster does today, and the default. No Keycloak call.
//	observe   build the list and log it, keep the catch-all. Nothing rejected.
//	strict    write the list. Unknown addresses are refused at RCPT.
//
// observe exists because the only honest way to check a recipient list is
// against real traffic, and the alternative is finding out in production which
// address nobody remembered.
const (
	mailRecipientCatchall = "catchall"
	mailRecipientObserve  = "observe"
	mailRecipientStrict   = "strict"
)

// mailboxLocalParts are accepted in every domain regardless of who exists.
//
// postmaster is not optional: RFC 5321 §4.5.1 requires every domain to accept
// it, so refusing it to tidy a recipient list breaks the spec and the first
// thing a large provider checks. abuse is required by RFC 2142 §4 on the same
// terms. dmarc is here because mailDMARCRecord publishes rua=mailto:dmarc@ for
// this domain — rejecting reports this cluster asked for would be its own kind
// of absurd.
//
// Listed even when roleAliasLocalParts already rewrites two of them. An alias
// is resolved before the mailbox map, so those never reach it — but an alias
// exists only when a contact is configured, and the spec obligation does not
// wait for that.
var mailboxLocalParts = []string{"abuse", "dmarc", "postmaster"}

// resolveRoleAliasTarget decides whether a configured contact may be aliased to.
//
// Returns the address to write, and a message naming why it was refused when it
// may not be. An empty contact is neither: nothing to write and nothing wrong,
// which is the state every cluster starts in.
//
// The rule worth the function is the second one. An address inside a domain this
// cluster hosts would alias into another /var/mail/<domain>/<local-part>, and
// Dovecot opens a mailbox only for a Keycloak user — so the message would be
// accepted, reported delivered, and be exactly as unreadable as it is today,
// one hop further along. Writing that line would make the problem look solved
// while changing nothing, so it is refused instead.
// mailOwnersForRegistryKey names the Keycloak realm holding a registry key's
// mailbox owners and the addresses they receive at.
//
// The registry is keyed by tenant name, with one reserved key for the kernel
// domain. A tenant's realm is the one it names (spec.isolation.keycloakRealm,
// else its name), and where that realm also holds accounts that are not the
// tenant's people, only its people own mailboxes in its domain. A key with no
// Tenant behind it is read as a realm of that name. Returns an empty realm
// when none can be named, which the caller treats as "do not narrow this
// domain".
func (r *TenantReconciler) mailOwnersForRegistryKey(ctx context.Context, key string) (string, []string, error) {
	if key == kernelMailRegistryKey {
		if r.KernelRealm == "" {
			return "", nil, nil
		}
		addrs, err := r.keycloakRealmAddresses(ctx, r.KernelRealm)
		return r.KernelRealm, addrs, err
	}
	tenant := &gentianov1alpha1.Tenant{}
	if err := r.Get(ctx, types.NamespacedName{Name: key}, tenant); errors.IsNotFound(err) {
		addrs, err := r.keycloakRealmAddresses(ctx, key)
		return key, addrs, err
	} else if err != nil {
		return key, nil, err
	}
	addrs, err := r.tenantMailAddresses(ctx, tenant)
	return keycloakRealmName(tenant), addrs, err
}

// domainRecipients renders the mailbox-map lines for one domain.
//
// users are the addresses that exist; the role local parts are added whether or
// not anyone owns them. Returns the lines and how many owners were counted, so
// the caller can log a list it is not yet enforcing.
//
// The right-hand side is the domain directory, the same value the catch-all
// used. Delivery does not read it — virtual_transport hands the message to
// Dovecot over LMTP and mail_location decides the path — so it is the presence
// of the key that makes an address valid, not the value.
func domainRecipients(domain string, users []string) (lines string, owners int) {
	seen := make(map[string]bool, len(users)+len(mailboxLocalParts))
	var b strings.Builder
	emit := func(addr string) {
		addr = strings.ToLower(addr)
		if seen[addr] {
			return
		}
		seen[addr] = true
		fmt.Fprintf(&b, "%s %s/\n", addr, domain)
	}
	suffix := "@" + strings.ToLower(domain)
	for _, u := range users {
		// A realm holds its own users, whose usernames are full addresses, but
		// a realm is not required to keep them all in one domain. Anything
		// outside this domain belongs to a different map and is skipped rather
		// than written here, where it would widen the wrong domain.
		if addressInDomain(u, domain) {
			emit(u)
			owners++
		}
	}
	for _, lp := range mailboxLocalParts {
		emit(lp + suffix)
	}
	return b.String(), owners
}

// addressInDomain says whether an address belongs to a mail domain: the part
// after its last @ is that domain, in any case. Exact, never a suffix: a
// subdomain is a domain of its own, with a map entry of its own, and a domain
// that merely ends in the same letters is somebody else's.
//
// The one rule for which addresses a tenant's domain holds, both for who may
// receive in it (domainRecipients) and for who is given a mail password in it
// (syncMailAppPasswords).
func addressInDomain(address, domain string) bool {
	at := strings.LastIndex(address, "@")
	return at >= 0 && domain != "" && strings.EqualFold(address[at+1:], domain)
}

func resolveRoleAliasTarget(contact string, hosted map[string]bool) (target, reject string) {
	contact = strings.TrimSpace(contact)
	if contact == "" {
		return "", ""
	}
	if problem := aliasTargetProblem(contact, hosted, nil); problem != "" {
		return "", "MAIL_ADMIN_CONTACT " + problem + "; abuse@ and postmaster@ stay unreadable"
	}
	return contact, ""
}

// hostedPerson says whether an address inside a hosted domain is a person's,
// who has a mailbox for it here, and whether that could be found out at all:
// checked is false when the people of its domain could not be listed.
type hostedPerson func(address string) (person, checked bool)

// aliasTargetProblem says why target may not be aliased to, or "" when it may.
// It is not an address; or it is inside a domain this cluster hosts and is no
// person's address there, so it would alias into a mailbox nobody can open.
// A person who has a mailbox here reads what is forwarded to them, so their
// address is a target like one off the cluster. person nil knows of nobody:
// every hosted target is refused, which is the rule for the admin contact.
//
// A target whose domain's people could not be listed is let through: the
// forward was accepted when they could be, and taking it away for one failed
// lookup would deliver the mail to the unread mailbox it was set up to avoid.
func aliasTargetProblem(target string, hosted map[string]bool, person hostedPerson) string {
	at := strings.LastIndex(target, "@")
	if at < 1 || at == len(target)-1 {
		return "is not an e-mail address"
	}
	if !hosted[strings.ToLower(target[at+1:])] {
		return ""
	}
	if person == nil {
		return "is inside a domain this cluster hosts, so it would alias into a mailbox nobody can open; set it to an address off this cluster"
	}
	if is, checked := person(strings.ToLower(target)); !is && checked {
		return "is inside a domain this cluster hosts and is no person's address there, so it would alias into a mailbox nobody can open; set it to a person's address or to one off this cluster"
	}
	return ""
}

// mailAlias is one configured forward: an address of a hosted domain and the
// addresses it is delivered to, each off this cluster or a person's here.
type mailAlias struct {
	address string
	to      []string
}

// parseMailAliases reads MAIL_ALIASES, "address=target" pairs separated by
// commas, into the aliases to write per hosted domain, and the entries it
// refused with the reason. An address is lower-cased, as Postfix compares
// it; a target is kept as written. An entry whose domain this cluster does
// not host is refused rather than written, because Postfix never asks the
// alias map about a domain it does not accept, so the line could never
// match. An address given more than once is delivered to every target given
// for it, in the order given; the same target twice counts once.
func parseMailAliases(raw string, hosted map[string]bool, person hostedPerson) (byDomain map[string][]mailAlias, refused []string) {
	byDomain = map[string][]mailAlias{}
	at := map[string]int{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		address, to, ok := strings.Cut(entry, "=")
		address, to = strings.ToLower(strings.TrimSpace(address)), strings.TrimSpace(to)
		sign := strings.LastIndex(address, "@")
		switch {
		case !ok || address == "" || to == "":
			refused = append(refused, fmt.Sprintf("%q is not address=target", entry))
			continue
		case sign < 1 || sign == len(address)-1:
			refused = append(refused, fmt.Sprintf("%q: the address is not an e-mail address", entry))
			continue
		case !hosted[address[sign+1:]]:
			refused = append(refused, fmt.Sprintf("%q: this cluster does not accept mail for %s", entry, address[sign+1:]))
			continue
		case strings.EqualFold(address, to):
			refused = append(refused, fmt.Sprintf("%q: an address is not forwarded to itself", entry))
			continue
		}
		if problem := aliasTargetProblem(to, hosted, person); problem != "" {
			refused = append(refused, fmt.Sprintf("%q: the target %s", entry, problem))
			continue
		}
		domain := address[sign+1:]
		i, known := at[address]
		if !known {
			at[address] = len(byDomain[domain])
			byDomain[domain] = append(byDomain[domain], mailAlias{address: address, to: []string{to}})
			continue
		}
		alias := &byDomain[domain][i]
		again := false
		for _, have := range alias.to {
			again = again || strings.EqualFold(have, to)
		}
		if !again {
			alias.to = append(alias.to, to)
		}
	}
	return byDomain, refused
}

// hostedPeople answers hostedPerson from the realms behind the registry: an
// address is a person's when the people of a registry key that hosts its
// domain receive at it. The cluster's own domain is the kernel realm's
// people's and, where the cluster names a mail tenant for it, that tenant's
// people's under the same local part (mailTarget is the tenant's domain).
// Each key's people are listed once, and only when a target asks.
func (r *TenantReconciler) hostedPeople(ctx context.Context, registry map[string]string, mailTarget string) hostedPerson {
	type listed struct {
		addresses map[string]bool
		ok        bool
	}
	cache := map[string]listed{}
	people := func(key string) listed {
		if l, done := cache[key]; done {
			return l
		}
		l := listed{addresses: map[string]bool{}}
		realm, addrs, err := r.mailOwnersForRegistryKey(ctx, key)
		if err != nil {
			log.FromContext(ctx).Error(err, "could not list the people of a mail domain; a forward to an address in it is not checked", "registryKey", key)
		} else if realm != "" {
			l.ok = true
			for _, a := range addrs {
				l.addresses[strings.ToLower(a)] = true
			}
		}
		cache[key] = l
		return l
	}
	kernel := strings.ToLower(r.KernelDomain)
	return func(address string) (bool, bool) {
		address = strings.ToLower(address)
		local, domain, _ := strings.Cut(address, "@")
		candidates := []string{address}
		if domain == kernel && mailTarget != "" {
			candidates = append(candidates, local+"@"+strings.ToLower(mailTarget))
		}
		checked := true
		for _, candidate := range candidates {
			_, d, _ := strings.Cut(candidate, "@")
			keys := []string{}
			if d == kernel {
				keys = append(keys, kernelMailRegistryKey)
			}
			for key, hosted := range registry {
				if key != kernelMailRegistryKey && strings.ToLower(hosted) == d {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			for _, key := range keys {
				l := people(key)
				if l.addresses[candidate] {
					return true, true
				}
				checked = checked && l.ok
			}
		}
		return false, checked
	}
}

const (

	// OpenDKIM decides which key signs which domain from these two tables. The
	// operator generates a key per tenant already; without the tables OpenDKIM
	// never learns of it, so tenant mail leaves unsigned while its DNS record
	// sits published and unused.
	postfixDKIMSecret = "postfix-dkim-tenants"
	// The kernel domain's own DKIM key, held on the same terms as a tenant's.
	kernelDKIMSecret        = "dkim-kernel"
	postfixDKIMKeyTableKey  = "KeyTable"
	postfixDKIMSignTableKey = "SigningTable"
	// The selector the Postfix image uses for its own key. Tenants reuse it so
	// one published record shape covers every domain.
	postfixDKIMSelector = "mail"

	// mailSharedPostfixPort is the cluster-internal submission port for shared Postfix.
	mailSharedPostfixPort = "587"

	// smtpPasswordLength is the number of random bytes used to generate per-tenant
	// SMTP passwords, producing a 32-character base64url-encoded string.
	smtpPasswordLength = 24
)

// mailSharedPostfixHost returns the submission hostname handed to tenant apps.
//
// mail.<kernelDomain> when the cluster has a kernel domain, rather than the
// in-cluster Service name. Apps that authenticate have to STARTTLS first
// (smtpd_tls_auth_only), and a client that verifies the certificate checks it
// against the name it dialled: the certificate is the public wildcard for the
// kernel domain, which covers mail.<domain> and cannot cover
// postfix-<env>.<ns>.svc.cluster.local, because no public CA signs that name.
// Nextcloud and Docmost both verify by default, so the Service name made
// authenticated submission fail its TLS handshake before AUTH was ever offered.
//
// Written once per tenant — the credential Secret and the OpenBao record are not
// rewritten — so this reaches tenants created from here on; existing ones keep
// the host they were given until migrated.
//
// Override with MAIL_SMTP_HOST. Without a kernel domain there is no public name
// to use, and the Service name remains the only option.
func mailSharedPostfixHost(kernelDomain string) string {
	if v := envvar.Or("MAIL_SMTP_HOST", ""); v != "" {
		return v
	}
	if kernelDomain != "" {
		return "mail." + kernelDomain
	}
	stage := envvar.Or("GENTIAN_STAGE", envvar.Or("ENV", "dev"))
	// Postfix runs in the mail namespace; its DMZ holds a proxy and no Postfix.
	return fmt.Sprintf("postfix-%s.%s.svc.cluster.local", stage, postfixNamespace)
}

// dovecotDeployed reports whether this cluster runs the IMAP server that the
// Dovecot steps below configure.
//
// The operator configured it unconditionally: a Keycloak client per realm, a
// Job per reconcile, a realm-auth Secret and a domains ConfigMap — all for an
// IMAP server that, unless mail.serviceMode is internal, is not deployed at all.
// Nothing failed, which is why it went unnoticed; it simply provisioned into
// a void and left Keycloak clients behind for a service that never existed.
//
// Empty means not internal, the safer default: configuring an absent Dovecot is
// silent waste, while skipping a present one breaks IMAP authentication
// visibly and is fixed by setting the value.
//
// Read from the claim through gentian-cluster-config rather than from the
// MailServiceMode field, which is a Helm value and was answering relay on a
// cluster whose claim said internal — so Dovecot ran, unprovisioned, and the
// ApplicationSet that would have managed it was never rendered. The field
// remains as the fallback for a cluster whose ConfigMap cannot answer yet.
// mailFunctionPresent reports whether the mail function's namespace exists.
func (r *TenantReconciler) mailFunctionPresent(ctx context.Context) (bool, error) {
	ns := &corev1.Namespace{}
	err := r.Get(ctx, types.NamespacedName{Name: mailNamespace}, ns)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ns.DeletionTimestamp == nil, nil
}

func (r *TenantReconciler) dovecotDeployed(ctx context.Context) bool {
	return clusterMailServiceMode(ctx, r.Client, r.MailServiceMode) == mailServiceModeInternal
}

// defaultTenantMailMode — what a tenant gets when it does not say.
//
// selfhosted unconditionally, before: it means "register in the shared kernel
// Postfix and Dovecot", and a cluster running mail.serviceMode relay or
// external has no Dovecot to register in. The default therefore named a stack that did not
// exist on every cluster that relays through a provider, which is the common
// deployment rather than an edge case.
//
// transport-only is what such a cluster can actually honour: the shared Postfix
// relay IS deployed in external mode, so the tenant's domain is registered for
// outbound and its apps get SMTP credentials -- no mailbox, no IMAP, and no MX
// claiming this cluster accepts inbound mail for the domain.
//
// Only the DEFAULT. A tenant that asks for selfhosted still gets it, because a
// cluster administrator may be about to deploy the kernel stack and a silently
// overridden spec is worse than one that does nothing yet. What it will not do
// any more is publish DNS for it -- see syncTenantMailDNS.
func (r *TenantReconciler) defaultTenantMailMode(ctx context.Context) gentianov1alpha1.MailMode {
	if r.dovecotDeployed(ctx) {
		return gentianov1alpha1.MailModeSelfhosted
	}
	return gentianov1alpha1.MailModeTransportOnly
}

// tenantMailMode is the mode a tenant's mail is provisioned in: what it
// states, or the cluster's default when it states nothing.
func (r *TenantReconciler) tenantMailMode(ctx context.Context, tenant *gentianov1alpha1.Tenant) gentianov1alpha1.MailMode {
	if tenant.Spec.Mail != nil && tenant.Spec.Mail.Mode != "" {
		return tenant.Spec.Mail.Mode
	}
	return r.defaultTenantMailMode(ctx)
}

// ensureMail provisions the mail stack for the tenant according to spec.mail.mode.
// It dispatches to one of four mode-specific handlers and sets the MailReady condition.
func (r *TenantReconciler) ensureMail(ctx context.Context, tenant *gentianov1alpha1.Tenant) (ctrl.Result, error) {
	// Mail is a function the Cluster claim composes (system-mail and its
	// DMZ, kernel.md §6.1). A cluster that has not composed it has
	// no relay to register a tenant in and no store to give it a mailbox in;
	// the tenant is not held for a function the cluster does not run.
	if present, err := r.mailFunctionPresent(ctx); err != nil {
		return ctrl.Result{}, err
	} else if !present {
		tenant.Status.MailboxDomain = ""
		r.setCondition(tenant, conditionMailReady, metav1.ConditionTrue,
			"NoMailFunction", "This cluster composes no mail function; nothing to register")
		return ctrl.Result{}, nil
	}
	mode := r.tenantMailMode(ctx, tenant)
	// Whether this tenant's people have mailboxes here, for whoever removes
	// one of them and has to say what becomes of the mailbox.
	tenant.Status.MailboxDomain = r.mailboxDomainOf(ctx, tenant)

	// An opt-in this cluster cannot honor is refused, not attempted.
	//
	// selfhosted means "register in the shared kernel Postfix and Dovecot".
	// A cluster relaying through a provider has neither, and v5 has no step
	// that deploys them at all. Registering anyway produced a tenant whose
	// mail was silently undeliverable: the condition said Provisioning, the
	// Keycloak client it waits for is Dovecot's and Dovecot is not there, and
	// nothing in the message said the cluster was the reason.
	//
	// Only an EXPLICIT selfhosted reaches this. defaultTenantMailMode already
	// answers transport-only on such a cluster, so a tenant that did not ask
	// is unaffected -- what is refused is a statement the cluster cannot
	// satisfy, and the refusal names who has to change what.
	if mode == gentianov1alpha1.MailModeSelfhosted && !r.dovecotDeployed(ctx) {
		r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse,
			"ClusterCannotHost",
			"spec.mail.mode is selfhosted, and this cluster runs no kernel mail stack "+
				"(Cluster spec.mail.serviceMode is not 'internal'), so there is no Postfix or "+
				"Dovecot to register this tenant in. Use mode 'transport-only' for outbound "+
				"only, 'external' with an SMTP relay secret, or ask a platform administrator "+
				"to run the cluster's mail function.")
		return ctrl.Result{}, nil
	}

	switch mode {
	case gentianov1alpha1.MailModeSelfhosted:
		done, err := r.ensureMailSelfhosted(ctx, tenant)
		if err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "EnsureFailed", err.Error())
			return ctrl.Result{}, err
		}
		if !done {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse,
				"Provisioning", "Waiting for Dovecot tenant OIDC client in Keycloak")
			return ctrl.Result{RequeueAfter: mailRequeueAfter}, nil
		}
		if err := r.seedPerAppMailSecrets(ctx, tenant); err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "SeedFailed", err.Error())
			return ctrl.Result{}, err
		}
		if held, err := r.holdUntilPostfixAcceptsDomain(ctx, tenant); held || err != nil {
			return resultUnlessError(ctrl.Result{RequeueAfter: mailRequeueAfter}, err)
		}
		r.setCondition(tenant, conditionMailReady, metav1.ConditionTrue,
			"Selfhosted", "Tenant registered in shared Postfix and Dovecot infrastructure")
		return ctrl.Result{}, nil

	case gentianov1alpha1.MailModeExternal:
		// Guard first: the SmtpCredentialsSecret reference is mandatory for this mode.
		if tenant.Spec.Mail == nil || tenant.Spec.Mail.SmtpCredentialsSecret == "" {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse,
				"MissingConfig", "spec.mail.smtpCredentialsSecret is required for mode=external")
			return ctrl.Result{}, nil
		}
		done, err := r.ensureMailExternal(ctx, tenant)
		if err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "EnsureFailed", err.Error())
			return ctrl.Result{}, err
		}
		if !done {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse,
				"Provisioning", "Waiting for SMTP credentials to be available")
			return ctrl.Result{RequeueAfter: mailRequeueAfter}, nil
		}
		if err := r.seedPerAppMailSecrets(ctx, tenant); err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "SeedFailed", err.Error())
			return ctrl.Result{}, err
		}
		r.setCondition(tenant, conditionMailReady, metav1.ConditionTrue,
			"External", "SMTP credentials have been propagated to the tenant namespace")
		return ctrl.Result{}, nil

	case gentianov1alpha1.MailModeTransportOnly:
		err := r.ensureMailTransportOnly(ctx, tenant)
		if err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "EnsureFailed", err.Error())
			return ctrl.Result{}, err
		}
		if err := r.seedPerAppMailSecrets(ctx, tenant); err != nil {
			r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "SeedFailed", err.Error())
			return ctrl.Result{}, err
		}
		if held, err := r.holdUntilPostfixAcceptsDomain(ctx, tenant); held || err != nil {
			return resultUnlessError(ctrl.Result{RequeueAfter: mailRequeueAfter}, err)
		}
		r.setCondition(tenant, conditionMailReady, metav1.ConditionTrue,
			"TransportOnly", "Tenant registered in shared Postfix relay")
		return ctrl.Result{}, nil

	case gentianov1alpha1.MailModeDisabled:
		r.setCondition(tenant, conditionMailReady, metav1.ConditionTrue,
			"MailDisabled", "Mail stack is disabled for this tenant")
		return ctrl.Result{}, nil

	default:
		r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse,
			"UnknownMode", fmt.Sprintf("unknown mail mode %q", mode))
		return ctrl.Result{}, nil
	}
}

// holdUntilPostfixAcceptsDomain keeps a tenant's mail from reporting ready
// while the map Postfix mounts does not name its domain.
//
// Registering the domain and writing that map are one call, so this holds
// only when something is wrong -- and that is the case it is for. A tenant
// reported ready for as long as the map was written to a namespace Postfix
// does not run in: registered, with credentials, and every message to it
// refused. The condition now says what Postfix would.
func (r *TenantReconciler) holdUntilPostfixAcceptsDomain(ctx context.Context, tenant *gentianov1alpha1.Tenant) (bool, error) {
	domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
	if domain == "" {
		// No domain, no line to look for: the registry skips it as well.
		return false, nil
	}
	accepted, err := r.postfixAcceptsDomain(ctx, domain)
	if err != nil {
		r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "EnsureFailed", err.Error())
		return true, err
	}
	if accepted {
		return false, nil
	}
	r.setCondition(tenant, conditionMailReady, metav1.ConditionFalse, "PostfixMapMissing",
		fmt.Sprintf("ConfigMap %s/%s, which Postfix mounts, does not name the domain %q: mail to it would be refused",
			postfixNamespace, postfixVirtualMailboxMapsConfigMap, domain))
	return true, nil
}

// ensureMailSelfhosted provisions full mail capability for the tenant by registering
// tenant-scoped configuration within the shared kernel mail infrastructure:
//  1. A DKIM RSA-2048 private key Secret in the kernel namespace (created once; never
//     auto-rotated). The public key and suggested DNS records are written to TenantStatus.
//  2. An entry in the shared Postfix virtual-domains ConfigMap (kernel namespace).
//  3. A per-tenant SMTP credentials Secret in the tenant namespace, allowing the
//     tenant's apps to authenticate to the shared Postfix submission endpoint.
//  4. An entry in the shared Dovecot domains ConfigMap (kernel namespace), enabling
//     IMAP storage at the tenant-scoped path /var/mail/{domain}/{user}.
func (r *TenantReconciler) ensureMailSelfhosted(ctx context.Context, tenant *gentianov1alpha1.Tenant) (bool, error) {
	// 1. DKIM key Secret in kernel namespace (idempotent — generate once, never rotate automatically).
	pubKey, err := r.ensureDKIMSecret(ctx, tenant)
	if err != nil {
		return false, fmt.Errorf("ensure DKIM key Secret: %w", err)
	}
	domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
	if tenant.Status.Mail == nil {
		tenant.Status.Mail = &gentianov1alpha1.TenantMailStatus{}
	}
	if pubKey != "" {
		tenant.Status.Mail.DKIMPublicKey = pubKey
	}
	// SPF names the address mail LEAVES from. "mx" names the MX host, which is
	// the inbound load balancer and never sends anything — so on any cluster
	// whose inbound and outbound addresses differ, that record fails by
	// construction while looking plausible.
	//
	// a:<egressHost> rather than an ip4: literal, so the record follows the
	// egress A record instead of having to be edited in two places whenever the
	// address changes; the one that gets forgotten fails closed and silently.
	tenant.Status.Mail.SPFRecord = mailSPFRecord(
		clusterMailEgressHost(ctx, r.Client, envvar.Or("MAIL_EGRESS_HOST", "")))
	tenant.Status.Mail.DMARCRecord = mailDMARCRecord(domain)

	// 2. Register the tenant domain in the shared Postfix virtual-domains ConfigMap.
	if err := r.ensurePostfixVirtualDomain(ctx, tenant); err != nil {
		return false, fmt.Errorf("register Postfix virtual domain: %w", err)
	}

	// 3. Provision per-tenant SMTP credentials in the tenant namespace.
	if err := r.ensureSmtpCredentialsSecret(ctx, tenant); err != nil {
		return false, fmt.Errorf("ensure SMTP credentials Secret: %w", err)
	}

	// 3b. A mail password per user, per client app, so a webmail client can
	// reach IMAP without anyone holding a password an OIDC login never issued.
	//
	// Logged rather than returned: Keycloak being briefly unreachable should not
	// fail the whole tenant reconcile, and a user without a password yet sees a
	// mail client that cannot sign in — not a tenant that fails to provision.
	// The kernel realm is not a tenant and has no reconcile of its own, so its
	// identity is registered alongside the tenants'. Idempotent and cheap: it
	// reads one Secret and rewrites a passwd-file only when the hash changes.
	if err := r.syncKernelRealmSubmissionIdentity(ctx); err != nil {
		log.FromContext(ctx).Error(err, "sync kernel realm submission identity")
	}
	if err := r.syncMailAppPasswords(ctx, tenant); err != nil {
		log.FromContext(ctx).Error(err, "sync mail app passwords", "tenant", tenant.Name)
	}

	// 3c. The tenant's mail DNS — MX, SPF, DKIM, DMARC — for external-dns to
	// reconcile into the zone. Logged rather than returned: a cluster without
	// external-dns keeps these records manual, which is a missing convenience
	// rather than a broken tenant.
	if err := r.syncTenantMailDNS(ctx, tenant); err != nil {
		log.FromContext(ctx).Error(err, "publish mail DNS records", "tenant", tenant.Name)
	}

	// 4-6. Dovecot, only where Dovecot exists.
	//
	// Steps 4 to 6 register the tenant's domain, create gentian-dovecot in its
	// realm and add that realm to Dovecot's XOAUTH2 configuration. All three
	// configure an IMAP server, and a cluster in external mail mode does not
	// run one — its mailboxes are at the provider. Running them anyway left a
	// Keycloak client per realm and a Job per reconcile behind, addressed to
	// nothing.
	if r.dovecotDeployed(ctx) {
		// 4. Register the tenant domain in the shared Dovecot domains ConfigMap.
		if err := r.ensureDovecotDomainConfig(ctx, tenant); err != nil {
			return false, fmt.Errorf("register Dovecot domain config: %w", err)
		}

		// 5. Wait for gentian-dovecot in the tenant realm, the audience Dovecot
		//    requires of a token. tenant-default composes the client; this only
		//    waits for it, because the mapper that adds it to a token's audience
		//    leaves it out while the client does not exist.
		if ready, err := r.dovecotTenantClientReady(ctx, tenant); err != nil {
			return false, fmt.Errorf("check Dovecot tenant OIDC client: %w", err)
		} else if !ready {
			return false, nil
		}

		// 6. Add this tenant's realm to Dovecot's XOAUTH2 configuration. Additive, so a
		//    second tenant does not displace the first — see ensureDovecotRealmAuth.
		clients, err := r.mailboxTokenClients(ctx, tenant)
		if err != nil {
			return false, fmt.Errorf("list the apps that open mailboxes with a token: %w", err)
		}
		if err := r.ensureDovecotRealmAuth(ctx, keycloakRealmName(tenant), clients, mailDomain(tenant, r.KernelDomain, r.TenancyMode)); err != nil {
			return false, fmt.Errorf("configure Dovecot realm auth: %w", err)
		}
	}

	// 7. Restart Dovecot if the realm set changed. A no-op when it did not, so this
	//    does not bounce mail on every reconcile.
	if err := r.ensureDovecotAuthReload(ctx); err != nil {
		return false, fmt.Errorf("reload Dovecot auth config: %w", err)
	}

	return true, nil
}

// ensureMailExternal propagates SMTP relay credentials from the kernel namespace into
// the tenant namespace as a plain Kubernetes Secret. The source secret is identified by
// spec.mail.smtpCredentialsSecret (name in the kernel namespace).
//
// The caller (ensureMail) is responsible for validating that SmtpCredentialsSecret is
// non-empty before invoking this function.
//
// Returns false (with a requeue) while the source secret is not yet present.
func (r *TenantReconciler) ensureMailExternal(ctx context.Context, tenant *gentianov1alpha1.Tenant) (bool, error) {
	nsName := tenantNamespaceName(tenant)
	srcName := tenant.Spec.Mail.SmtpCredentialsSecret

	// Fetch the source Secret from the kernel namespace.
	src := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: srcName, Namespace: mailNamespace}, src); err != nil {
		if errors.IsNotFound(err) {
			return false, nil // source not yet available — requeue
		}
		return false, fmt.Errorf("get SMTP credentials secret %s/%s: %w", mailNamespace, srcName, err)
	}

	// Create the Secret in the tenant namespace if it does not already exist.
	dstName := smtpCredentialsSecretName(tenant.Name)
	dst := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: dstName, Namespace: nsName}, dst)
	if errors.IsNotFound(err) {
		desired := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dstName,
				Namespace: nsName,
				Labels: map[string]string{
					tenantLabel:    tenant.Name,
					managedByLabel: managedByValue,
				},
			},
			Data: src.Data,
			Type: src.Type,
		}
		if createErr := r.Create(ctx, desired); createErr != nil {
			return false, createErr
		}
		return true, nil // Secret was just created; credentials are now available.
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// ensureMailTransportOnly registers the tenant domain in the shared Postfix virtual-
// domains ConfigMap and provisions SMTP credentials in the tenant namespace.
// No Dovecot IMAP storage is configured — outbound relay only.
func (r *TenantReconciler) ensureMailTransportOnly(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	// Register domain in shared Postfix for outbound relay.
	if err := r.ensurePostfixVirtualDomain(ctx, tenant); err != nil {
		return fmt.Errorf("register Postfix virtual domain: %w", err)
	}

	// Provision SMTP credentials so apps can authenticate to the shared relay.
	if err := r.ensureSmtpCredentialsSecret(ctx, tenant); err != nil {
		return fmt.Errorf("ensure SMTP credentials Secret: %w", err)
	}

	// A tenant people sign up to has a realm that sends mail -- the message
	// that confirms an address -- and the realm's Composition names the
	// submission credential this mints, which selfhosted mail mints with the
	// app passwords and transport-only mail did not. Only where the cluster
	// runs its own mail: that credential is verified by Dovecot, and a
	// cluster that relays configures the realm from the relay's instead.
	if tenant.SignUpEnabled() && r.dovecotDeployed(ctx) {
		domain := mailDomain(tenant, r.KernelDomain, r.TenancyMode)
		seed, err := r.tenantMailSeed(ctx, tenant.Name)
		if err != nil {
			return fmt.Errorf("mail seed for the realm's submission credential: %w", err)
		}
		if err := r.syncMailSubmissionCredential(ctx, tenant, domain, seed); err != nil {
			return fmt.Errorf("ensure the realm's submission credential: %w", err)
		}
	}

	return nil
}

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
	if !tenantHasTokenMailboxes(tenant, clusterMailServiceMode(ctx, r.Client, ""), r.KernelRealm) {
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
// Kernel mode only. In external mode that Secret holds the upstream relay's
// credentials, which belong to somebody else's server — registering them here
// would create a local login with a third party's password.
func (r *TenantReconciler) syncKernelRealmSubmissionIdentity(ctx context.Context) error {
	if !r.dovecotDeployed(ctx) {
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
	return r.registerSubmissionIdentity(ctx, mailKernelRealmSubmissionApp, "kernel",
		string(sec.Data["smtp_user"]), string(sec.Data["smtp_password"]))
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
			if _, err := r.Seeder.SeedSMTP(ctx, effectiveTenant, appName, smtp); err != nil {
				return fmt.Errorf("seed smtp for %s: %w", appName, err)
			}
		}
		if n.imap {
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
// declares them, and, on a cluster that composes no mail function, the
// login of the relay or of the mail server outside the cluster in each SMTP
// record and that server's address in each IMAP record. ensureMail writes the real ones
// where the tenant has mail, and they replace the empty ones.
//
// It runs before the tenant's apps are reconciled, not with the rest of the
// mail in the shared-kernel stage: an app that declares mail installs only
// once its records exist, and a stage that stops on any one app's failure
// would otherwise keep every other app from installing as well.
func (r *TenantReconciler) seedPerAppMailRecords(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	// The empty ones never replace a record that holds values.
	err := r.seedPerAppEmptyMailSecrets(ctx, tenant)
	if err == nil {
		var present bool
		if present, err = r.mailFunctionPresent(ctx); err == nil && !present {
			if err = r.seedPerAppRelaySMTP(ctx, tenant); err == nil {
				err = r.seedPerAppExternalIMAP(ctx, tenant)
			}
		}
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

// seedPerAppRelaySMTP fills the SMTP record of each app that declares one
// with the address and login the cluster sends through, on a cluster that
// composes no mail function: a relay (mail.serviceMode relay) or a mail
// server outside the cluster (external). There is no per-tenant login to
// give the app, so every app sends as that one login.
//
// The relay is read from keycloak-smtp-credentials, which the operator already
// reads for the tenant realms' mail: the ExternalSecret that writes it is the
// projection of the smtp-relay credential (gentian-os/kernel/mail/postfix,
// relay_username and relay_password) with the claim's host, port and TLS
// settings beside it. Until the credential is supplied, smtp_configure is not
// true and the records stay as they are: empty, or the values they hold.
// Once it is, the records follow it, a changed login included.
func (r *TenantReconciler) seedPerAppRelaySMTP(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if r.Seeder == nil || r.dovecotDeployed(ctx) {
		return nil
	}
	relay, err := r.clusterRelaySMTP(ctx)
	if err != nil || relay == nil {
		return err
	}
	needs, err := r.appMailNeeds(ctx, tenant)
	if err != nil {
		return err
	}
	for appName, n := range needs {
		if !n.smtp {
			continue
		}
		if err := r.Seeder.SyncSMTP(ctx, tenant.Name, appName, *relay); err != nil {
			return fmt.Errorf("seed relay smtp for %s: %w", appName, err)
		}
	}
	return nil
}

// seedPerAppExternalIMAP fills the IMAP record of each app that declares one
// with the address of the mail server outside the cluster, on a cluster whose
// mail is there (mail.serviceMode external). Host and port only, as on a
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

// clusterRelaySMTP is the address and login the cluster sends through, a
// relay's or an external mail server's, or nil while the credential has not
// been supplied.
func (r *TenantReconciler) clusterRelaySMTP(ctx context.Context) (*secrets.SMTPCreds, error) {
	sec := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: keycloakSMTPCredentialsSecret, Namespace: identityNamespace}, sec)
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", identityNamespace, keycloakSMTPCredentialsSecret, err)
	}
	d := sec.Data
	if !smtpCredentialsUsable(d) || len(d["smtp_host"]) == 0 || len(d["smtp_user"]) == 0 || len(d["smtp_password"]) == 0 {
		return nil, nil
	}
	port := string(d["smtp_port"])
	if port == "" {
		port = "587"
	}
	return &secrets.SMTPCreds{
		Host: string(d["smtp_host"]), Port: port,
		User: string(d["smtp_user"]), Password: string(d["smtp_password"]),
	}, nil
}

// deleteMail removes the tenant's registration from the shared mail infrastructure.
//
// The tenant domain is always removed from the shared Postfix and Dovecot ConfigMaps so
// that those instances stop accepting mail for the domain. Under DeletionPolicy=Delete
// the DKIM key Secret (kernel namespace) and SMTP credentials Secret (tenant namespace)
// are also removed; under Retain they are preserved.
func (r *TenantReconciler) deleteMail(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	mode := gentianov1alpha1.MailModeSelfhosted
	if tenant.Spec.Mail != nil && tenant.Spec.Mail.Mode != "" {
		mode = tenant.Spec.Mail.Mode
	}

	// A cluster that composes no mail function registered nothing (ensureMail),
	// and has no namespace to rewrite the shared maps in: writing them there
	// fails on every pass, and the tenant's deletion never ends.
	present, err := r.mailFunctionPresent(ctx)
	if err != nil {
		return err
	}

	// Remove domain entries from shared ConfigMaps (always — these affect live routing).
	if present && (mode == gentianov1alpha1.MailModeSelfhosted || mode == gentianov1alpha1.MailModeTransportOnly) {
		if err := r.removeFromMailConfigMap(ctx, mailPostfixVirtualDomainsConfigMap, tenant.Name); err != nil {
			return fmt.Errorf("remove Postfix virtual domain for tenant %s: %w", tenant.Name, err)
		}
		// The LMTP map is derived from that registry, so it has to follow the
		// removal — otherwise Postfix keeps delivering to a domain it no longer
		// accepts mail for.
		if err := r.syncPostfixVirtualMailboxMaps(ctx); err != nil {
			return fmt.Errorf("sync Postfix virtual mailbox maps for tenant %s: %w", tenant.Name, err)
		}
	}
	if present && mode == gentianov1alpha1.MailModeSelfhosted {
		if err := r.removeFromMailConfigMap(ctx, mailDovecotDomainsConfigMap, tenant.Name); err != nil {
			return fmt.Errorf("remove Dovecot domain config for tenant %s: %w", tenant.Name, err)
		}
	}

	// The tenant's mail records, removed whatever the deletion policy says,
	// for the reason the routing above is. The DNSEndpoint is in the mail
	// perimeter's namespace, not the tenant's, and carries no tenant label, so
	// neither the namespace's deletion nor the sweep of labeled objects took
	// it: the domain of a deleted tenant went on publishing an MX for this
	// cluster, an SPF record authorizing it and a DKIM key, for a domain
	// Postfix had stopped accepting.
	if err := r.deleteTenantMailDNS(ctx, tenant, mailEdgeNamespace); err != nil {
		return fmt.Errorf("remove the mail DNS records of tenant %s: %w", tenant.Name, err)
	}

	// The tenant's SASL credentials, removed whatever the deletion policy says.
	//
	// DeletionPolicy governs whether the tenant's DATA is kept — a mailbox one
	// might still want to read is a different question from a login that should
	// still work. Leaving the passwd-files behind means the deleted tenant's users
	// and its apps can go on authenticating to submission and IMAP, which is the
	// one thing deleting a tenant has to stop.
	//
	// Domain routing above is already gone by this point, so what is left is
	// exactly a credential with nothing to reach.
	if err := r.deleteSecretKeys(ctx, dovecotAppPasswordsSecret, dovecotNamespace,
		mailPasswdFileKeys(tenant.Name)...); err != nil {
		return fmt.Errorf("remove mail passdb entries for tenant %s: %w", tenant.Name, err)
	}

	if tenant.Spec.DeletionPolicy != gentianov1alpha1.DeletionPolicyDelete {
		return nil
	}

	// DeletionPolicy=Delete: also remove Secrets.
	nsName := tenantNamespaceName(tenant)
	if mode == gentianov1alpha1.MailModeSelfhosted || mode == gentianov1alpha1.MailModeTransportOnly {
		// SMTP credentials Secret in tenant namespace.
		smtpSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: smtpCredentialsSecretName(tenant.Name), Namespace: nsName,
		}}
		if err := r.Delete(ctx, smtpSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete SMTP credentials secret for tenant %s: %w", tenant.Name, err)
		}
	}
	if mode == gentianov1alpha1.MailModeSelfhosted {
		// DKIM key Secret in kernel namespace.
		dkimSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: dkimSecretName(tenant.Name), Namespace: mailNamespace,
		}}
		if err := r.Delete(ctx, dkimSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete DKIM secret for tenant %s: %w", tenant.Name, err)
		}
	}
	if mode == gentianov1alpha1.MailModeExternal {
		smtpSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: smtpCredentialsSecretName(tenant.Name), Namespace: nsName,
		}}
		if err := r.Delete(ctx, smtpSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete SMTP credentials secret for tenant %s: %w", tenant.Name, err)
		}
	}
	return nil
}

// removeFromMailConfigMap removes the tenant key from a shared mail ConfigMap.
// It is a no-op when the ConfigMap or key does not exist.
func (r *TenantReconciler) removeFromMailConfigMap(ctx context.Context, cmName, tenantName string) error {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: cmName, Namespace: mailNamespace}, cm)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := cm.Data[tenantName]; !ok {
		return nil // key not present — nothing to do
	}
	delete(cm.Data, tenantName)
	return r.Update(ctx, cm)
}

// ensureDKIMSecret creates a DKIM RSA-2048 private key Secret in the kernel namespace
// if one does not already exist. The kernel namespace is used so that the shared Rspamd
// instance can read the key directly.
//
// Returns the base64-encoded PKIX DER public key suitable for publishing in a DKIM TXT
// record, or "" when the secret was just created (will be derived on the next pass).
func (r *TenantReconciler) ensureDKIMSecret(ctx context.Context, tenant *gentianov1alpha1.Tenant) (string, error) {
	pub, _, err := r.ensureDKIMKeyPair(ctx, dkimSecretName(tenant.Name), map[string]string{
		tenantLabel:    tenant.Name,
		managedByLabel: managedByValue,
	})
	return pub, err
}

// ensureDKIMKeyPair creates or reads a DKIM key Secret by name, returning the
// base64 PKIX public key for the DNS record and the PEM private key for Postfix.
//
// Named rather than tenant-scoped because the kernel domain needs a key on the
// same terms as a tenant: generated once, never rotated, and published from the
// same value that signs. Leaving the kernel domain's key to the image instead
// meant the image generated a new one whenever it restarted, so the record
// published for the old key stayed in DNS and every kernel-domain signature
// failed verification — a state strictly worse than not signing at all.
func (r *TenantReconciler) ensureDKIMKeyPair(ctx context.Context, secretName string, labels map[string]string) (string, []byte, error) {
	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: mailNamespace}, existing)
	if err == nil {
		// Secret already exists — derive the public key from the stored private key.
		privPEM, ok := existing.Data["tls.key"]
		if !ok {
			return "", nil, fmt.Errorf("DKIM secret %s/%s is missing key tls.key", mailNamespace, secretName)
		}
		block, _ := pem.Decode(privPEM)
		if block == nil {
			return "", nil, fmt.Errorf("DKIM secret %s/%s: tls.key is not valid PEM", mailNamespace, secretName)
		}
		priv, parseErr := x509.ParsePKCS1PrivateKey(block.Bytes)
		if parseErr != nil {
			return "", nil, fmt.Errorf("parse DKIM private key in %s/%s: %w", mailNamespace, secretName, parseErr)
		}
		pubDER, marshalErr := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		if marshalErr != nil {
			return "", nil, fmt.Errorf("marshal DKIM public key for %s/%s: %w", mailNamespace, secretName, marshalErr)
		}
		return base64.StdEncoding.EncodeToString(pubDER), privPEM, nil
	}
	if !errors.IsNotFound(err) {
		return "", nil, err
	}

	// Generate a fresh RSA-2048 key pair.
	priv, err := rsa.GenerateKey(rand.Reader, dkimKeySize)
	if err != nil {
		return "", nil, fmt.Errorf("generate DKIM RSA key for %s: %w", secretName, err)
	}
	privDER := x509.MarshalPKCS1PrivateKey(priv)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: privDER})
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return "", nil, fmt.Errorf("marshal DKIM public key for %s: %w", secretName, err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: mailNamespace,
			Labels:    labels,
		},
		Data: map[string][]byte{
			"tls.key": privPEM,
		},
	}
	if err := r.Create(ctx, secret); err != nil {
		return "", nil, fmt.Errorf("create DKIM secret %s/%s: %w", mailNamespace, secretName, err)
	}
	return base64.StdEncoding.EncodeToString(pubDER), privPEM, nil
}

// --- Name helpers ------------------------------------------------------------

// mailDomain returns the mail domain for a tenant, which is its effective
// ingress domain: a tenant's mail lives where the tenant does. See
// architecture §2.5.
func mailDomain(tenant *gentianov1alpha1.Tenant, kernelDomain, tenancyMode string) string {
	return tenant.EffectiveDomain(kernelDomain, tenancyMode)
}

// mailSPFRecord is the SPF policy for a domain this cluster sends as.
//
// Shared by tenants and by the kernel domain, which had none at all: every
// tenant domain published one while gentian.cloud itself did not, so the one
// domain the platform signs its own mail as was also the one no receiver could
// check. That is the domain the relay spam forged its senders in.
//
// a:<egressHost> rather than an ip4: literal, so the record follows the egress A
// record instead of having to be edited in two places whenever the address
// changes; the one that gets forgotten fails closed and silently.
func mailSPFRecord(egressHost string) string {
	if egressHost != "" {
		return "v=spf1 a:" + egressHost + " -all"
	}
	// No dedicated egress: the cluster sends from a shared address or relays
	// through a smarthost, and mx is the best guess available here. ~all rather
	// than -all, because a guess should not tell receivers to reject.
	return "v=spf1 mx ~all"
}

// mailDMARCRecord is the DMARC policy for a domain this cluster sends as.
//
// p=none: report, do not reject. The reports are what say whether a stricter
// policy would bounce legitimate mail, and publishing quarantine or reject
// before reading any is how a domain silences its own invites. Tighten it once
// rua has been arriving for a while and shows only sources you recognize.
//
// rua needs a mailbox that can actually receive, which is why the kernel
// domain's MX is published alongside this rather than left to chance.
func mailDMARCRecord(domain string) string {
	return fmt.Sprintf("v=DMARC1; p=none; rua=mailto:dmarc@%s", domain)
}

func dkimSecretName(tenantName string) string {
	return fmt.Sprintf("dkim-%s", tenantName)
}

func smtpCredentialsSecretName(tenantName string) string {
	return fmt.Sprintf("smtp-credentials-%s", tenantName)
}
