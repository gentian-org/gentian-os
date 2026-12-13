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
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/envvar"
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
// submission.<kernelDomain> when the cluster has a kernel domain, rather than
// the in-cluster Service name. Apps that authenticate have to STARTTLS first
// (smtpd_tls_auth_only), and a client that verifies the certificate checks it
// against the name it dialled: the certificate is the public wildcard for the
// kernel domain, which covers submission.<domain> and cannot cover
// postfix-<env>.<ns>.svc.cluster.local, because no public CA signs that name.
//
// submission.<kernelDomain> has no record: a pod that submits mail is given
// the name in its host table, at the platform's own Service of Postfix, on
// every cluster (ways_in.go). mail.<kernelDomain> is not used, because on a cluster
// that does not host mailboxes it may be the organization's own mail server.
//
// The credential Secret and the OpenBao record follow this name: both are
// rewritten when the host they hold differs.
//
// Override with MAIL_SMTP_HOST. Without a kernel domain there is no public name
// to use, and the Service name remains the only option.
func mailSharedPostfixHost(kernelDomain string) string {
	if v := envvar.Or("MAIL_SMTP_HOST", ""); v != "" {
		return v
	}
	if kernelDomain != "" {
		return submissionHost(kernelDomain)
	}
	stage := envvar.Or("GENTIAN_STAGE", envvar.Or("ENV", "dev"))
	// Postfix runs in the mail namespace; its DMZ holds a proxy and no Postfix.
	return fmt.Sprintf("postfix-%s.%s.svc.cluster.local", stage, postfixNamespace)
}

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

// dovecotDeployed reports whether this cluster hosts mailboxes: whether the
// IMAP server that the Dovecot steps below configure runs here.
//
// Postfix runs on every cluster; Dovecot and the mail edge only where the
// Cluster claim says mail.mailboxes is hosted. Read from the claim through
// gentian-cluster-config (mail.mailboxes, or the serviceMode shorthand), with
// the MailServiceMode field as the fallback for a cluster whose ConfigMap
// cannot answer yet. Unknown means not hosted: configuring an absent Dovecot
// is silent waste, while skipping a present one fails visibly.
func (r *TenantReconciler) dovecotDeployed(ctx context.Context) bool {
	return clusterMailboxes(ctx, r.Client, r.MailServiceMode) == mailboxesHosted
}

// defaultTenantMailMode — what a tenant gets when it does not say.
//
// selfhosted means "register in the shared Postfix and Dovecot", and only a
// cluster that hosts mailboxes runs Dovecot.
//
// transport-only is what every other cluster honors: Postfix runs on every
// cluster, so the tenant's domain is registered for outbound and its apps get
// a submission login -- no mailbox, no IMAP, and no MX claiming this cluster
// accepts inbound mail for the domain.
//
// Only the DEFAULT. A tenant that asks for selfhosted on a cluster without
// mailboxes is refused with ClusterCannotHost (see ensureMail).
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
			"spec.mail.mode is selfhosted, and this cluster hosts no mailboxes "+
				"(Cluster spec.mail.mailboxes is not 'hosted'), so there is no Dovecot "+
				"to give this tenant mailboxes in. Use mode 'transport-only' for outbound "+
				"only, or ask a platform administrator to host mailboxes on this cluster.")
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
			"TransportOnly", "Tenant registered in the shared Postfix, sending only")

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

	// The realm sends mail -- invitations, the message that confirms an
	// address -- through Postfix with a login of its own, which selfhosted mail
	// mints with the app passwords. Postfix checks it against the same
	// passwd-files whether Dovecot runs here or not.
	if own, err := r.realmHasOwnMailLogin(ctx, tenant); err != nil {
		return err
	} else if own {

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
