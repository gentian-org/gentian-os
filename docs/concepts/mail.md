---
audience: architect, operator
type: concept
---

# Mail Kernel Extension

**Companion to:** [architecture.md](../overview/architecture.md)

---

## 0. Where the knobs are

Three layers are easy to conflate:

| Layer | Knob | What it controls |
|---|---|---|
| **Cluster** | `mail.mailboxes` on the Cluster claim (`none` \| `hosted` \| `outside`) | Where people's mailboxes are: none the platform knows of, on the cluster's own Dovecot, or on a mail server outside the cluster (§8a, which needs `mail.imap.host`). Dovecot and the mail edge run only for `hosted` |
| **Cluster** | `mail.lastHop` on the Cluster claim (`provider` \| `direct`) | How Postfix hands mail on to the rest of the world: through the provider the claim names (`mail.host`, with the `smtp-relay` credential), or straight to each recipient's mail server on port 25 |
| **Cluster** | `mail.serviceMode` on the Cluster claim (`relay` \| `external` \| `internal`) | The shorthand for the two above, where they are not stated: `relay` is no mailboxes through a provider, `external` mailboxes outside through a provider, `internal` hosted mailboxes, delivered directly unless `mail.host` names a provider. A claim that says `system` or `kernel`, the former names of `internal`, is refused, and so is one that says `external` and names no `mail.imap.host`, which is what `relay` used to be called |
| **Per tenant** | `Tenant.spec.mail.mode` | What the operator provisions: the tenant's mail domain, its entries in the Postfix maps, and its Dovecot realm auth |
| **Per app** | `ComponentProfile` `spec.requires.services.mail.smtp` / `.imap` | Whether the operator hands an app kernel or external mail endpoints |
| **Cluster** | `spec.mail.adminContact` and `spec.mail.aliases` on the Cluster claim, set through the director's cluster settings (`PATCH /v1/clusters/{c}/settings`, `mail.adminContact`, `mail.aliases` as `address=target` items) | Where `abuse@` and `postmaster@` of every hosted domain, and any other listed address, are forwarded, written into Postfix's `virtual_alias` map by the operator. The contact is an address off the cluster. A listed address goes to every target given for it (the address listed once per target), each off the cluster or the address of a person who has a mailbox on it; a target on the cluster that is no person's is not written, and the operator's log says so. `abuse@` or `postmaster@` of a domain, listed, follows its own targets and not the contact. The chart's `mailAdminContact` and `mailAliases` are read beside them while a cluster still carries them; the claim's contact and the claim's target for an address win |

Postfix runs in `system-mail` on every cluster: it is the one place the
cluster's mail leaves from, and the only holder of the provider's login. Every
app and every realm submits to it, at `submission.<kernelDomain>` port 587,
with STARTTLS and its workspace's own login. That name has no public record: the host
table of a pod that submits mail answers it with the platform's Service in
front of Postfix (`in-submission`, [routing.md §10](routing.md)), and the
kernel wildcard certificate covers it.

Where the mailboxes are hosted, Dovecot runs beside Postfix, and the operator
writes what both mount into that namespace: a Pod can only mount a ConfigMap
or a Secret from its own (§5a). Neither has a load balancer. What the internet
reaches is a proxy in `system-mail-dmz` (§9b), which exists only there.
Services are named per stage:

```
mail-edge-<stage>.system-mail-dmz                        # hosted only: the load balancer, 25, and 587, 993 per mail.listeners
postfix-<stage>.system-mail.svc.cluster.local:587        # submission, for pods of the cluster (submission.<kernelDomain>)
postfix-<stage>-edge.system-mail.svc.cluster.local       # 10025, 10587: the proxy only
dovecot-<stage>.system-mail.svc.cluster.local:24         # LMTP, Postfix -> Dovecot
dovecot-<stage>.system-mail.svc.cluster.local:143        # IMAP, for pods of the cluster
dovecot-<stage>-edge.system-mail.svc.cluster.local:10993 # the proxy only
```

**Operational checks:**

```bash
kubectl get pods -n system-mail
kubectl get pods,svc -n system-mail-dmz
kubectl get cm postfix-kernel-virtual-mailbox-maps -n system-mail -o yaml
kubectl get tenants.gentianos.io -o custom-columns='NAME:.metadata.name,MAIL:.spec.mail.mode'
```

---

## 0a. What works

A message addressed to a registered tenant
domain is accepted by Postfix, handed to Dovecot over LMTP, and written to a
maildir on persistent storage at `/var/mail/<domain>/<local-part>`. A mail
client authenticates over IMAP and reads it. Sending from a client inside the
cluster is accepted for any domain in the map.

Port 25 is published by a proxy in the mail DMZ, which passes each
connection to Postfix or Dovecot with the client's address (§9b). Ports 587
(submission) and 993 (imaps) are published only where the Cluster claim's
`mail.listeners.submission` and `mail.listeners.imaps` say `true`. A claim the
installer writes publishes 587 and not 993, and one that names neither
publishes both.

**Postfix's port 587 is where the cluster's own senders hand mail in.** Realms
and apps are given `submission.<kernelDomain>`, port 587, with STARTTLS and a
login: a name the kernel wildcard certificate covers, which the pod's host table
answers with the Service in front of Postfix on every cluster. It never passes the mail edge,
so `mail.listeners.submission` decides only whether mail clients outside the
cluster may submit. Step D-03 asks the port from a pod beside Keycloak
(STARTTLS and the certificate's name; no login, no mail) and stops the install
if nothing answers. Most providers refuse or bin outbound mail to external recipients until
the DNS records in §10 exist.

## 1. Why Mail Is an Extension, Not Core Kernel

Not every deployment of Gentian OS needs self-hosted mail. Some
tenants use Gmail or an existing on-prem mail server; others need only
outbound SMTP for notifications. Mail is therefore modeled as an
**optional kernel extension** — shared infrastructure with
tenant-scoped configuration, enabled per cluster.

Apps consume mail through the `smtp` and `imap` requirements
declared in their `ComponentProfile` (`spec.requires.services.mail`). The platform satisfies those
requirements differently depending on each tenant's chosen mode.

## 2. Tenant Mail Modes

Selected via `Tenant.spec.mail.mode`:

| Mode | Transport | Storage | Client | Use case |
|---|---|---|---|---|
| `selfhosted` | Shared kernel MTA | Shared kernel MDA (tenant-scoped path) | App → kernel mail | Full self-hosted mail, shared infrastructure |
| `external` | Tenant's own | Tenant's own | App → external IMAP/SMTP | Tenant uses Gmail / existing mail server |
| `transport-only` | Shared kernel MTA | External | App → external storage | Kernel handles SMTP relay only |
| `disabled` | — | — | App → SMTP relay (outbound only) | Outbound notifications only |

A tenant that names no mode gets `selfhosted` on a cluster whose mailboxes
are hosted, and `transport-only` on any other: Postfix runs on every cluster,
so the tenant's domain is registered and its apps and realm send, and there is
no Dovecot to hold a mailbox. The mode is set with
`kubectl gentian tenants mail-mode <name> <mode>`, one commit of the tenant's
manifest through the director ([commands.md §3](../reference/commands.md)).

A tenant that states `selfhosted` on a cluster whose mailboxes are not hosted
is refused with `ClusterCannotHost` and gets no mailbox; it is honored once
the claim hosts mailboxes and `./install.sh` has been re-run, which
converges.

## 3. Shared Infrastructure with Tenant-Scoped Configuration

When the extension is enabled, **one** Postfix and **one** Dovecot instance handle all
tenant domains (`kernel/services/postfix` and `kernel/services/dovecot`), verified
delivering on a real cluster — see §0a. Tenant isolation is enforced at the
configuration level:

- **Postfix:** `virtual_mailbox_domains` lists all tenant domains; one shared SASL
  credential per tenant authenticates SMTP submission for that tenant's apps (§6, §7).
- **Dovecot:** mailboxes stored at isolated paths
  (`/var/mail/{domain}/{user}`); IMAP authenticates against per-user,
  per-client-app credentials (§7).
- **DKIM signing** is done by OpenDKIM inside the Postfix image, from
  operator-generated, per-domain keys mounted as a Secret — see §10. Postfix
  signs only where it delivers to each recipient itself (`mail.lastHop:
  direct`). Behind a provider the keys are not mounted and the provider signs:
  a signature made here would not survive a provider that rewrites `From:`,
  as Gmail does. There is no
  Rspamd or other spam-filtering component in this stack; nothing here does
  spam scoring.

This is the same model every other shared kernel component uses:

| Component | Isolation mechanism | Pods |
|---|---|---|
| Keycloak | Realm per tenant | 2–3 (shared) |
| PostgreSQL | Database + user per tenant | 2–3 (shared) |
| SeaweedFS | Bucket + scoped identity per app | 2–3 (shared) |
| Valkey | ACL user per tenant | 2–3 (shared) |
| **Mail** | **SASL credentials + mailbox path per tenant** | **6–9 (shared)** |

## 4. Trade-Off: Blast Radius

The one genuine trade-off compared to a fully per-tenant stack is
blast radius: a shared Postfix crash affects all tenants
simultaneously. This is mitigated by standard HA practices (2+
replicas, PodDisruptionBudget) — the same approach used for every
other shared kernel component.


### Shared sending reputation

Every tenant sends from one IP, so they share one reputation. A tenant that
sends spam degrades deliverability for every other tenant on the cluster, and
there is no per-tenant remedy once an IP is listed — the block is on the
address, not the domain.

This is not fixable by DNS. PTR is a property of the IP and there is exactly one
per address, which is correct and normal: receivers check that the IP's PTR name
resolves back to the IP, never that it matches the sender's domain. Shared mail
platforms all work this way. What *is* per-tenant is SPF, DKIM and DMARC, and
DMARC alignment compares the From: domain against the DKIM signing domain and
the envelope sender — the PTR takes no part in it.

So multi-tenant sending is sound, but the reputation is collective. What
bounds the damage one sender can do is the sending limit below; beyond it the
mitigations are bounce and complaint monitoring, and a dedicated IP for any
tenant whose volume justifies one.

### Sending limit per login

Every login may send to 500 recipients in an hour and 2000 in a day. A login
is what a client signs in with at submission: a person's address, a realm's
sender, or `smtp-<tenant>`, which a tenant's apps share. The limit is on the
login and not on the client's address, because whoever holds a password sends
from wherever they like.

Postfix asks at DATA, where it knows how many recipients it accepted for the
message, on every listener. The container `sending-limit` in its pod
(`kernel/images/mail-policy`) counts recipients per login and answers:

| Case | Answer |
|---|---|
| The client did not sign in | Not counted: the mail is for a domain this cluster hosts |
| The message stays within both limits | Accepted and counted |
| The message would pass a limit | `450 4.7.1`, not counted; a client that queues tries again later |
| The container does not answer | `451 4.3.5`: Postfix defers the message, so nothing goes out uncounted |

A refusal is logged by the container with the login, its counts and the
client's address. The counts are in memory, so a restart of Postfix's pod
starts them at nothing.

A login that sends more, a newsletter for instance, is given limits of its own
on the Cluster claim; 0 is no limit for that window:

```yaml
mail:
  sendingLimit:
    logins:
      - login: news@acme.example
        hour: 5000
        day: 50000
```

The operator writes these beside Postfix's maps and the container reads them
again when they change, without a restart.

## 5. Provisioning Flow (selfhosted mode)

When a Tenant with `mail.mode: selfhosted` is reconciled, the
**operator** performs:

1. **DKIM keypair Secret**, an RSA-2048 key generated with a CSPRNG (not derived from
   the master password) and stored as a Kubernetes Secret (`dkim-{name}`) in
   `system-mail` — see §10.
2. **Virtual domain entry** in the operator's own registry of tenant domains,
   ConfigMap `mail-postfix-virtual-domains`, from which it writes the maps
   Postfix mounts (`postfix-kernel-virtual-mailbox-maps`, §5a).
3. **SASL credentials Secret** in the tenant namespace
   (`smtp-credentials-{name}`) — host `mail.<kernelDomain>:587`.
4. **Dovecot domain entry** in `mail-dovecot-domains`, and the realm's token
   settings in `dovecot-realm-auth`, when Dovecot is deployed.
5. **Status update** on the Tenant CR with the DNS records the customer
   must publish:
   - DKIM TXT record (`gtn._domainkey.<domain>`)
   - SPF record (`v=spf1 mx ~all`)
   - DMARC record (`_dmarc.<domain>`)

Postfix reads its maps again without a restart, except the list of signing
domains (§10): a Postfix process reads a map once, when it opens it, so a
watcher in the mail container (`gentian-maps-reload`) runs `postfix reload`
within 15 seconds of kubelet swapping the mounted files, and the processes
that follow read the new maps. Dovecot is restarted when its passwd-files or the set of
realms change.

`mail.serviceMode` — the cluster-level knob — is read from the Cluster claim via
`gentian-cluster-config` rather than from Helm values (see §0). Everything in
this list is plain Go rather than a Composition: the tenant is
provisioned by the operator's `internal/controller/mail_*.go`, not by Crossplane.

## 5a. Where each object lives

An object goes where its reader reads it. Everything the operator writes for
mail, and who reads it:

| Object | Namespace | Read by |
|---|---|---|
| ConfigMap `postfix-kernel-virtual-mailbox-maps` | `system-mail` | Postfix's pod mounts it: the domains it accepts, where each address is delivered, who may send, the networks of the cluster's own pods (exempt from the limits per client address; no address may relay), and the logins with a sending limit of their own, which the container beside Postfix reads. The mount is required |
| Secret `postfix-dkim-tenants` | `system-mail` | Postfix's pod mounts the signing keys and tables |
| Secret `dovecot-app-passwords` | `system-mail` | Dovecot's pod mounts the passwd-files: app passwords and every submission credential |
| Secret `dovecot-realm-auth` | `system-mail` | Dovecot's pod mounts the per-realm token settings: each realm's issuer, signing keys and mail domains. A realm's token opens mailboxes of its own domains only |
| ConfigMaps `mail-postfix-virtual-domains`, `mail-dovecot-domains`; Secrets `dkim-<tenant>`, `dkim-kernel`, `mail-apppw-seed-<tenant>` | `system-mail` | the operator alone |
| Secret `mail-submission-<tenant>` | `kernel-authentication` | the Job that configures the realm's mail, and the realm the tenant's Composition declares |
| Secrets `mail-app-passwords`, `smtp-credentials-<tenant>` | the tenant's namespace | the tenant's mail client and apps |
| DNSEndpoints | `system-mail-dmz` | external-dns |

The operator reads `keycloak-admin` and `keycloak-smtp-credentials` in
`kernel-authentication`, where they are written, and the address of the load
balancer from Service `mail-edge-<stage>` in `system-mail-dmz`.

A tenant's `MailReady` is true only once the map Postfix mounts names its
domain (`PostfixMapMissing` otherwise). On start the operator deletes the maps
and the passwd-files an earlier version wrote into `system-mail-dmz` and
`kernel-edge`, and moves each tenant's seed and submission password out of
`kernel-edge`: no credential is kept in the namespace of the Gateway.
`internal/controller/mail_objects_test.go` holds every row of the table to the
chart, Job or Composition that reads it.

## 5b. The life of a mailbox

A mailbox is a directory on Dovecot's one volume,
`/var/mail/<domain>/<local-part>`, and exists from the first message
delivered to it. Nothing else records it. What each act does with a tenant's
mailboxes ([data-lifecycle.md](data-lifecycle.md) has the whole table):

- **A backup copies them, a restore puts them back.** Each runs as a Job beside
  Dovecot in `system-mail`, with `doveadm` of the image the server runs, so a
  mailbox is copied under the server's own locks with its folders, flags and
  UIDs. A restore adds what the mailbox lacks; mail that arrived since stays.
- **Retiring a tenant keeps them.** Its routing, logins and DNS records go.
- **Deleting a tenant** (`deletionPolicy: Delete`) **destroys them,** by a Job
  that runs once the tenant's routing is gone, so that nothing is delivered
  into a mailbox being destroyed. The deletion waits for it and stops if it
  fails.
- **A mail domain the tenant shares is left alone.** The user tenant of a
  single-tenancy cluster has its addresses on the cluster's own domain, with
  the administrators' ([multi-tenancy.md](multi-tenancy.md) §3). Nothing in a
  mailbox says whose it is, so those mailboxes are neither copied nor
  destroyed, and each act says so.
- **Removing a person asks what becomes of their mailbox.** Whoever removes
  the person says, at that moment: *archive* it, or *delete* it. There is no
  default. §5c says what each does. Switching a person off asks nothing and
  leaves the mailbox theirs.
- **A mail domain that changed leaves the old domain's mailboxes behind.**
  Every act goes by the domain the tenant has now.

## 5c. A removed person's mailbox

**Who is asked, and when.** Only where the person has a mailbox here: the
cluster runs its own mail server (`mail.serviceMode: internal`), the tenant's
mail is on it (`spec.mail.mode: selfhosted`, the default there), and the
person's address is in the tenant's mail domain. The operator reports that
domain on the tenant (`status.mailboxDomain`); the registrar reports the
address on each person (`mailbox`). Elsewhere nothing is asked.

- Admin Console, *Members*: *Remove member* opens a dialog with two choices,
  neither selected, and the button stays off until one is. Deleting is
  confirmed a second time.
- Registrar: `POST /v1/tenants/{t}/actions/remove-person` takes
  `"mailbox": "archive"` or `"delete"`. A request without it, for a person
  who has a mailbox, is refused (400) and changes nothing.
- There is no command for removing a person in `kubectl gentian`.

**Archive.** The mailbox directory is moved, by one rename on the mail
volume, from `/var/mail/<domain>/<name>` to
`/var/mail/.archive/<domain>/<name>-<UTC time>`. Every folder, message and
flag is as the server left it.

- Nothing opens it there. No address maps to a directory below `.archive`,
  and no mail domain's name begins with a dot.
- Nobody signs in at the address: the person is gone from the realm, and
  their mail password is taken out of Dovecot's file and out of the tenant's
  own copy at once, not at the tenant's next reconcile.
- The same address given to somebody new starts with **no** directory, so
  with an empty mailbox.
- It is in the tenant's backups, as an archived mailbox; a restore and an
  import put it back as one, below the archive of the tenant's mail domain,
  and put it on record there.
- It is listed in the Admin Console, *Members* → *Mailboxes of removed
  people* (`GET /v1/tenants/{t}/removed-mailboxes`): address, date, who
  chose, size.
- It is deleted on purpose from that list
  (`POST /v1/tenants/{t}/actions/delete-archived-mailbox`), and with the
  tenant when the tenant is deleted with its data.

**Delete.** The mailbox directory is removed, and the Job reports success
only once the volume's own listing no longer shows it. A backup taken
earlier still holds the mail.

**Who does it.** The registrar holds no right in `system-mail` and mounts
nothing of the mail volume. It writes the decision down as a
`MailboxRemoval` object, the one kind it may write in the cluster, *before*
it removes the person; if the removal fails it takes the object back. The
operator carries the decision out with a Job in `system-mail` (the mail
server's image, its user, its node), and reports on the object: pending,
archived, deleted, no mailbox, or failed with the reason. A failed Job is
run again, later each time.

**What the operator checks, whatever the object says.**

- The address is in the tenant's mail domain and its first half is a plain
  name; the Job's script checks the names again and follows no link.
- Nobody of any realm whose people have addresses in that domain holds the
  address, switched off or not. A mailbox that has a person is never
  touched. On a single-tenancy cluster that is two realms for one domain.
- No mail password of the address is left with Dovecot, and two minutes
  have passed since, so that Dovecot has read the change.
- Of two decisions about one address only the later is carried out.

A refusal changes nothing and is final for that object.

**A shared mail domain.** On a single-tenancy cluster the user tenant's
addresses are on the cluster's own domain. One person's mailbox is one
directory there and is archived or deleted like any other. The domain's
archive, like its mailboxes, is not in the tenant's backup and is not
destroyed with the tenant.

**Mail to the address is refused.** Archived or deleted, the removed
person's address is answered at `RCPT` with `550 5.1.1 … Recipient address
rejected: User unknown`, under every recipient policy, to senders outside and
to the cluster's own pods alike. Nothing is accepted for it and no new
directory is made.

- It starts when the person is gone from the realm, before the mailbox is
  touched, and not while they are still there.
- It lasts as long as the record of the removal stands and nobody holds the
  address. The record of an archived mailbox stays as long as the archive; the
  record of a deleted mailbox, and of an archive deleted later, is removed
  after 30 days. After that the address is one nobody owns, and the recipient
  policy decides as for any other: `catchall`, the default, accepts it again.
- An address given to somebody new receives again. The operator learns that
  when it next reads the realm's people, which is also when the new person
  gets a mail password; until then mail to the address is still refused.
- `abuse@`, `dmarc@` and `postmaster@` are never refused.
- Which addresses: those of `MailboxRemoval` records the operator did not
  refuse, whose address is a plain name in the mail domain the record's
  tenant has now, and that no person of any realm on that domain holds,
  switched off or not.
- While the people of a domain cannot be listed, nothing about that domain's
  addresses changes: one refused before stays refused, none is added. A
  refusal is permanent for the sender, so none is made on a guess.
- How: the operator writes one line per address into the file Postfix asks
  about a recipient first (`virtual_mailbox_domains` in
  `postfix-kernel-virtual-mailbox-maps`), which Postfix reads again after the
  reload that follows the change (§5). No Postfix setting changed, and no
  restart is needed
  (`internal/controller/mail_removed_recipients.go`).
- Nothing else changes: mail to an address nobody was removed from is
  accepted or refused by the recipient policy as before.

Proven against the rendered Postfix in local containers (`make
test-mail-edge-lab`, part a2).

**Limits.**

- A person whose record is gone is not known: mail to that address is accepted under `catchall` as before.
- An IMAP session that was open when the person was removed is not ended.
- The platform has no shared mailboxes. The only aliases are `abuse@` and
  `postmaster@`, forwarded to the claim's `mail.adminContact`, and the
  addresses its `mail.aliases` forward, each to one or more readers: people
  with a mailbox here, or addresses off the cluster. An alias has no mailbox
  of its own.
- The record of a mailbox that is gone is removed after 30 days, and its
  address is refused for those 30 days. The record of an archived mailbox
  stays as long as the archive.
- Whether somebody holds a recorded address is found by listing every person
  of the mail domain at the identity provider, at each sync.

**Putting an archived mailbox back by hand.** Not offered. On the node, in a
pod of the mail server's image with the volume mounted, as user 1000:
`doveadm -o mail_driver=maildir -o mail_path=/var/mail/<domain>/<name>
-o mail_home=/var/mail/<domain>/<name> sync --no-userdb-lookup -1 -R
maildir:/var/mail/.archive/<domain>/<archive>` adds the archived mail to the
live mailbox of that address and removes nothing.

## 5d. A realm's mail server

Keycloak sends invitations and password resets through the mail server its
realm names (`smtpServer`), logged in:

Every realm sends through the cluster's Postfix, at
`submission.<kernelDomain>:587` with STARTTLS, as a login of its own. The
provider's login is Postfix's alone and reaches no realm.

| Realm | Login | Written by |
|---|---|---|
| kernel | `gentian-system@<kernelDomain>`, password derived by the installer | step `D-03` (`scripts/lib/portal-login-bootstrap.sh`), which also leaves it in `keycloak-smtp-credentials`, the operator registering it with Postfix's login check from there; the Cluster Composition seeds the same login into the vault (`gentian-os/kernel/mail/system-submission`, from step `B-07`), where a monitoring stack that mails takes it from ([alerts.md](../guides/alerts.md#the-mail-login)). No ExternalSecret writes the Secret; `D-03` removes one it finds, and the Secret it owned, before it writes its own |
| tenant | `noreply@<tenant domain>`, from `mail-submission-<tenant>` | the tenant's Composition, which declares every field and names the password in that Secret |

**What a tenant's realm is declared with is `spec.realmMail` of its XTenant,
which the operator states** (`tenantRealmMail`): host, port, sender, login,
the two TLS switches, and the name and key of the Secret in
`kernel-authentication` that holds the password. The Composition renders
`smtpServer` from it and nothing else: it is the realm's one writer.

- A login is minted for every tenant registered in the cluster's Postfix:
  mode `selfhosted` or `transport-only`. A tenant with mail `disabled`, or
  `external`, has a realm with no mail server.
- It is stated only once `mail-submission-<tenant>` exists and holds a
  password, and is stated on the tenant's next reconcile after it does.

The operator registers the kernel realm's login with Postfix's login check
from `keycloak-smtp-credentials`, and only the login
`gentian-system@<kernelDomain>`: a Secret that holds any other is not
registered. The Secret is step `D-03`'s, on every cluster, and the step
reports work to do while it is missing, names another host, sender or mail
mode than the step writes, or is written or owned by an ExternalSecret.

`mail-submission-<tenant>` is written **before** the tenant's realm is
declared (`ensureRealmMailCredential`), for a tenant registered in the
cluster's Postfix (§5). The Composition reads it by reference and does not
wait for it.

Three things about Keycloak and its provider that the writer is written
around. None of them is reported: the write is answered 204 and the Realm
resource is `Synced` and `Ready`. The fault shows when mail is sent, as
`failed to connect, no password specified?`.

- A realm written with authentication on, a login and **no password** is
  stored that way. The provider behind the Composition writes exactly that
  when the Secret its `passwordSecretRef` names does not exist.
- Keycloak returns a stored password as `**********` and keeps the stored one
  when the mask is written back, **only while host and login are unchanged**.
  The mask beside a changed host or login drops the password.
- The provider cannot read a password back, so it does not see that a realm
  lacks the one it holds. A realm written without its password is put right
  by the provider only if the same provider process is still running at its
  next poll (ten minutes); after a restart it never is. So the block is
  declared only once the password exists, and with host and login together,
  which makes any change of either a write that carries the password.

A mail server is therefore never left undeclared where one is to exist.
Undeclared, the field is not left alone: the provider removes a block it was
not given, then copies the live one into the resource without a reference to
the password, and its next write of the realm carries the login and no
password.

`make test-realm-smtp-lab` holds the kernel realm's write against the Keycloak
the chart pins and a mail server that demands a login, followed by Keycloak
sending.

## 6. Per-App Mail Wiring

For each app in the tenant that declares `requires.services.mail.smtp` and/or
`.imap` in its `ComponentProfile`, the operator materialises, once the tenant
is registered in the cluster's Postfix:

- **SMTP**: host (`submission.<kernelDomain>`; without a kernel domain, `postfix-<stage>.system-mail.svc.cluster.local`), port, user,
  password — copied from the tenant's own `smtp-credentials-<tenant>` Secret into
  each app's OpenBao path. This is **one SASL identity shared by every app in the
  tenant**, not one per app; see the correction in §7.
- **IMAP**: host and port only: `imap.<kernelDomain>` where the mailboxes are
  hosted, the mail server's address (`mail.imap`) where they are outside, and
  nothing where there are none. Where they are hosted, the app's pods are given
  `imap.<kernelDomain>` in their host table, at the platform's Service
  `in-imap` beside Dovecot's in the mail namespace; Dovecot presents the
  kernel wildcard certificate on 993, so the name verifies.
  `mail.listeners.imaps` decides only whether mail clients outside the cluster
  may read mail. No password travels this path — IMAP auth is
  per-*user*, per-client-app, and is issued separately; see §7.

Before the tenant is registered the same two records are written empty, so
that an app installs either way. The records follow the cluster: a changed
submission name or IMAP address reaches the records already written. No app
record ever holds the provider's login.

The chart consumes these via standard `existingSecret` references —
no app-specific mail logic in the platform.

## 7. Security

- **DKIM private keys** live in Kubernetes Secrets in `system-mail`,
  mounted into Postfix's own filesystem for OpenDKIM to sign with (§10). Nothing
  reads them over the network at runtime, and nothing but the operator writes
  them.
- **SMTP submission requires SASL.** No open relay. The identity is **one
  credential per tenant, shared across every app that tenant runs** — not one
  per app. A compromised app's stored SMTP credential is therefore usable by
  anything else that app can reach in the same tenant's traffic; it is not
  independently revocable per app. `seedPerAppMailSecrets` copies one tenant-wide credential
  into every app's OpenBao path *because* they all authenticate to the same
  submission endpoint as one user. Revoking one app's access to send mail
  means rotating the tenant's shared credential, which revokes every app.
- **A signed-in client sends only as an address its login owns.** Postfix
  refuses any other envelope sender with `553 5.7.1 <address>: Sender address
  rejected: not owned by user <login>`, permanently and while the message is
  submitted, so the sending app gets the error itself and nothing is queued.
  The owners are a table the operator writes beside the maps
  (`sender_login`, a `pcre:` map, `mail_sender_owners.go`):

  | Sender | Owned by |
  | --- | --- |
  | `<anything>@<domain>`, for every hosted domain | the login of the same name: a person signs in with their address |
  | `<anything>@<tenant domain>` | also `smtp-<tenant>`, the login the tenant's apps share |
  | `noreply@<kernelDomain>` | every realm: each tenant realm's `noreply@<tenant domain>` and the kernel realm's own login |

  An address in no hosted domain has no owner, so the cluster sends only for
  its own domains.

  With a mail tenant named for the cluster's domain
  (`mainAddress.mailTenant`), `<anything>@<kernelDomain>` is also owned by
  `<the same>@<that tenant's domain>`, and Postfix delivers it there: one
  `@<kernelDomain> @<tenant domain>` line in `virtual_alias`, after a line
  mapping each kernel-realm address to itself, so the kernel realm's people
  and the role addresses keep their mailboxes. A person of the tenant then
  receives at `ada@<kernelDomain>` in the mailbox of `ada@<tenant domain>`
  and may send from it; their login does not change. Without the kernel
  realm's addresses the alias would take their mail, so a failed lookup in
  Keycloak leaves the maps as they were until the next sync. A client that does not sign in is not asked: it
  can deliver to a hosted domain and relay nowhere, whatever address it
  connects from. A bounce (empty sender) passes.
- **IMAP authentication does not use a shared or per-tenant credential at
  all.** Each user gets a credential per client application — the pattern
  Google and Fastmail use — because Keycloak identities are OIDC and IMAP
  predates it, so a login yields no password a mail client can present. The
  password is derived (HMAC, not random) so it never needs its own storage;
  Dovecot verifies against an Argon2id hash kept in Dovecot's own namespace,
  and the plaintext is handed to the user once and kept only in the
  **tenant's own** namespace. A tenant therefore holds its own users'
  credentials and nobody else's — see `internal/controller/mail_apppassword.go`.
  Cross-tenant IMAP access is structurally impossible because each tenant's
  mailbox path and hash store are namespace-isolated.
- **An app opens a mailbox with a person's sign-in token only if its profile
  says so.** `requires.services.mail.imap.tokenSignIn: true`, which needs
  `requires.services.identity.oidc` beside it, gives the app's own sign-in
  client the optional scope `mailbox` in the tenant's realm. A token the app
  obtained by asking for that scope names the mail server in its audience, and
  Dovecot accepts it (XOAUTH2) for the mailbox of the person it was issued to
  and no other. `mail.imap: {}` alone hands the app the server's address and
  makes none of its tokens a mailbox key. It is served where the cluster runs
  its own mail server and the tenant has mailboxes in a realm of its own; the
  kernel realm, and so the platform tenant, has no such scope, and there the
  declaration grants nothing. An agent bridge that declares it has no sign-in
  and no client: the token it is handed for a call carries the scope, and it
  signs in to the mail server with that. The checks and who makes each are in
  [security/design.md](../security/design.md) §2.16.
- **Rate limits and per-user quotas are not enforced.** Postfix runs with
  `smtpd_client_message_rate_limit = 0`, its default, which is no limit, and
  Dovecot loads no quota plugin.

See [security/design.md](../security/design.md) for OpenBao path layout and key
derivation.

## 8. External-Mode Tenants

Two different settings carry the word "external", on two different objects:

| Setting | Scope | Decides |
|---|---|---|
| `mail.serviceMode` (`relay` \| `external` \| `internal`) | The cluster, from its Claim | What the cluster **deploys**, and where its mail is |
| `Tenant.spec.mail.mode` (§2) | One tenant | Where that tenant's mail **goes** |

**What the cluster setting changes.** Every cluster runs Postfix in
`system-mail` (the `gentian-mail` ApplicationSet), registers each tenant's
domain there and gives each tenant's apps and realm a login for it (§5d, §6).
Hosted mailboxes (`mail.mailboxes: hosted`, or `serviceMode: internal`) add
Dovecot, the mail edge and `system-mail-dmz`; only then does the operator
provision what a mailbox needs: a per-realm Keycloak client for Dovecot, the
Dovecot domain registration and the mail DNS records. Without them Postfix
checks logins with Dovecot's authentication service alone, run beside it in
the same pod (§9), and hands every message on by its last hop.

A cluster whose claim was stored as `system`, the former name of `internal`,
keeps its mail stack: the operator, the Composition and the ApplicationSets
read the stored word as `internal` until the claim is edited. The schema
refuses it on the next edit of `mail`, and the installer's pre-flight
(`--validate`) reports it, as it reports `external` without `mail.imap.host`
(what a relay used to be called). The installer does not rewrite the claim:
edit `system` to `internal` and a former `external` to `relay` together with
the install run that brings the release, since an operator from before the
rename reads `internal` as no mail stack.

What differs between `relay` and `external` is *mailboxes*. A `relay` cluster
has none that the platform knows of: outbound and notification mail work, and
an app that declares `mail.imap` is handed an empty record. An `external`
cluster has them on the mail server outside it (§8a).

**What the tenant setting changes.** `Tenant.spec.mail.mode: external` does not
deploy or skip anything. On a cluster with its own mail, the tenant supplies
its own SMTP credentials as a Secret in `system-mail`, named by
`spec.mail.smtpCredentialsSecret` (required for this mode — the operator
refuses the tenant with `MissingConfig` otherwise), and the operator copies it
into the tenant namespace. Apps consume it through the same `existingSecret`
reference they would use in `selfhosted` mode, so an app never knows whose
SMTP server is on the other end. That is the point of the contract in §6: apps
declare that they send mail, and nothing else.

A tenant's `MailReady` is true with `NoMailFunction` only while the cluster
has not composed `system-mail` yet.

## 8a. Mail on a server outside the cluster

`mail.serviceMode: external` (or `mail.mailboxes: outside`) is for a mail
server that already runs elsewhere and holds the mailboxes: a hosted Stalwart,
an Exchange, a provider's. The claim names two addresses, and the cluster runs
Postfix and no mailbox store:

```yaml
  mail:
    serviceMode: external
    host: smtp.example.net        # where mail is submitted; port 587, STARTTLS
    imap:
      host: imap.example.net      # where mail is read; port 993, TLS
```

`mail.port`, `mail.ssl` and `mail.starttls` say how submission is reached, as
for a relay; `mail.imap.port` is 993 unless stated. A claim that says
`external` and names no `mail.imap.host` is refused. It works behind a tunnel:
both addresses are dialed from the cluster.

**What the cluster does.**

- The realms and every app that declares `mail.smtp` submit to the cluster's
  Postfix with their workspace's login (§5d, §6). Postfix hands the mail on to
  `mail.host` with the login of the `smtp-relay` credential, supplied after
  the install, which nothing else holds. The admin console sets both in one
  form: the custodian checks the login against the relay named with it, and
  the director then writes that relay to `mail.host` and `mail.port`.
  Postfix reads `mail.host`, `mail.port`, `mail.ssl` and `mail.lastHop` from
  the claim in the deployments repository, which the mail ApplicationSet
  hands its chart as a values file, so the commit is a sync of Postfix and
  no install run.
- Every app that declares `mail.imap` is handed `mail.imap.host` and its
  port, and no login.

**What is done on the mail server, by its administrator.** The cluster holds
one login there, Postfix's, and no right to administer it.

- Each mail domain, its DKIM key, and the MX, SPF, DKIM and DMARC records.
  The operator publishes no mail DNS record in this mode.
- Each person's mailbox, and the password or app password their mail program
  and their apps open it with. The platform mints none, and a sign-in to the
  realm opens no mailbox there (`mail.imap.tokenSignIn` grants nothing).
- The login the cluster sends with, and the addresses it may send from:
  `noreply@<kernelDomain>` for every realm, and whatever sender each app is
  configured with. A server that holds a sender to the login's own address
  refuses the rest.

**What the platform does not do there.** Removing a person asks nothing about
a mailbox and touches none (§5c applies to hosted mailboxes alone), and a
tenant's backup holds no mail. One login leaves the cluster for every tenant,
but each tenant reaches Postfix with its own, so a tenant's sending is revoked
apart from the others' by taking its login away.

## 9. Operational View

```bash
# Per-tenant mail config and status
kubectl get tenants.gentianos.io -o custom-columns='NAME:.metadata.name,MAIL:.spec.mail.mode,DOMAIN:.spec.mail.domain'

# Shared infrastructure health
kubectl get pods -n system-mail -l 'app.kubernetes.io/name in (postfix,dovecot)'
kubectl logs -n system-mail postfix-<stage>-0 --tail=50

# Which domains may receive, and which may send. Both are written by the
# operator from the tenant registry; a domain missing here is a domain whose
# mail is refused.
kubectl get cm postfix-kernel-virtual-mailbox-maps -n system-mail -o yaml

# Did a message actually land? The maildir is the ground truth, not the log.
kubectl exec -n system-mail deploy/dovecot-<stage> -- find /var/mail -type f -name '*.M*'
```

**Postfix's own state.** Its queue lives on a volume of its own
(`postfix-<stage>-queue`), so a message waiting for the provider survives a
restart. While the claim names no provider for a last hop that needs one,
mail for the rest of the world waits in the queue as deferred, and is not
sent directly. A program in Postfix's pod serves the queue's numbers on port
9154, `/metrics`, to the monitoring namespace alone, through the Service
`postfix-<stage>-metrics` (port `metrics`):

| Metric | Meaning |
|---|---|
| `postfix_queue_up` | whether the queue could be read |
| `postfix_queue_messages{queue}` | messages per queue (`maildrop`, `incoming`, `active`, `deferred`, `hold`) |
| `postfix_queue_oldest_seconds{queue}` | the age of the oldest message per queue |
| `postfix_bounces_total` | bounce notices since Postfix started |

A bounce is counted, not read: Postfix's notice of a returned message goes to
an address that only counts it, so no person's mail reaches an
administrator. A double bounce, and a fault of Postfix's own, goes to
`postmaster@<kernelDomain>`, which `virtual_alias` forwards to the claim's
`mail.adminContact`.

Without hosted mailboxes, a container of Postfix's pod, `login-check`, runs
Dovecot's authentication service alone, on `127.0.0.1`, reading the same
passwd-files (`dovecot-app-passwords`) Dovecot reads where it runs. Reloader
restarts Postfix's pod when that Secret changes, so a new login is checked
from the next start.

```bash
kubectl -n system-mail exec postfix-<stage>-0 -c mail -- postqueue -j | head
kubectl -n system-mail logs postfix-<stage>-0 -c login-check --tail=20
```

**When a message is refused, read the Postfix log line rather than guessing.**
`Recipient address rejected` means the domain is missing from
`virtual_mailbox_domains`; `Sender address rejected: Access denied` means it
is missing from `sender_access`; `Sender address rejected: not owned by user`
means the client's login does not own that sender (§7); and `Server configuration error` against either means the map
file itself could not be opened — usually because it was added after Postfix
started, which needs a `postfix reload`.

---

## 9a. What a Kubernetes cluster needs to host mail

Six requirements. Five are ordinary infrastructure; the sixth is the one that
decides whether self-hosting is viable at all, and it is a property of the
network rather than of anything in this repo.

**1. Inbound on port 25.** A LoadBalancer Service, not an HTTP gateway — SMTP is
not HTTP and cannot be proxied by one. Here it is the Service of the mail edge
(§9b), with `externalTrafficPolicy: Local`, because a sender's IP is evidence
and the default policy SNATs it away. The provider must attach a health monitor
against `healthCheckNodePort`; without one it round-robins across nodes that
have no proxy and most connections are dropped. A load balancer that opens its
own connection instead of forwarding packets hides the sender whatever the
policy says, and has to name it with the PROXY protocol (§9b).

**2. An outbound address whose PTR you control.** This is the hard one. Pod
egress usually leaves through the router's shared SNAT address, which is not the
load balancer address mail arrives on, and which you cannot set reverse DNS for.
Receivers check forward-confirmed reverse DNS — the PTR of the sending address
names a host, and that host resolves back to the same address — so mail must
leave through an address you own. Where it cannot, relay through a smarthost
instead; the alternative is mail that passes SPF and DMARC and still lands in
spam.

On OpenStack that means attaching a floating IP you own to the port of the node
Postfix runs on: a port with a floating IP associated egresses through it
instead of the router's shared address.

```bash
# the node Postfix is scheduled on, and its Neutron port
kubectl -n system-mail get pod postfix-<stage>-0 -o jsonpath='{.spec.nodeName}'
kubectl get node <node> -o jsonpath='{.spec.providerID}'      # openstack://<region>/<server-id>
openstack port list --device-id <server-id> -f value -c ID

openstack floating ip set --port <port-id> <floating-ip-id>
openstack ptr record set <region>:<floating-ip-id> <egress-host>.
```

Then publish the forward record — `<egress-host>` A `<floating-ip>` — because
receivers check both halves, and name the egress on the cluster claim so the
operator emits an SPF record that matches:

```yaml
  mail:
    serviceMode: internal
    egressHost: <egress-host>
```

Confirm the address actually moved before testing delivery; this is the whole
assumption and it is one command:

```bash
kubectl -n system-mail exec postfix-<stage>-0 -c mail -- curl -s ifconfig.me
```

The rest is done for you once a node carries the address. The operator reads
the node's `ExternalIP`, which the provider reports when a floating IP is
attached to that node's port, publishes `<egress-host>` A `<floating-ip>` from
it, and labels the node `gentianos.io/mail-egress`; the Postfix chart pins the
Pod to that label whenever `egressHost` is set. Move the address to another
node and the label and the record follow. The reverse record is not the
cluster's to write and stays yours. §9c is the list of what an operator does,
in order.

**3. A HELO name that is a FQDN and agrees with the PTR.** Postfix defaults to
its own hostname, which in Kubernetes is a Service name that resolves nowhere.

**4. Persistent storage, twice over.** Mailboxes obviously. Less obviously the
DKIM keys: an image that generates them at start writes them to the container
filesystem, so without a volume every restart produces a new key and silently
invalidates the DNS record published for the old one. Here they have their own
volume, separate from the queue.

**5. Identities that can authenticate.** IMAP and SMTP predate OIDC. Either the
client speaks XOAUTH2 — Dovecot does, most webmail does not — or each user needs
a credential per client application, minted and stored somewhere the tenant can
reach and no other tenant can.

**6. The special-use mailboxes.** Drafts, Sent, Trash, Junk, Archive. A client
with nowhere to file a sent message refuses to send at all, and reports it as a
send failure rather than a missing folder.

### Provider constraints worth checking first

Whether outbound port 25 is open at all — many providers block it permanently,
which rules out direct delivery before any of the above matters.

Whether reverse DNS is self-service. On Infomaniak Public Cloud a floating IP
you own is self-service through Designate:

```bash
openstack ptr record set <region>:<floating-ip-id> mail.example.com.
```

while addresses on the shared public network are "predefined by the platform"
and need a support request — and a shared SNAT address is not one you own, so it
will not be granted. See
[docs.infomaniak.cloud/dns_service/reverse_dns](https://docs.infomaniak.cloud/dns_service/reverse_dns/).

Whether load-balancer, port and instance quotas leave room. Octavia reports
exhaustion as `ConflictException: 409` from the amphora provider, naming none of
the three.

### When to relay instead

Relay outbound through a smarthost when the sending address is shared, its
reputation is not yours, or reverse DNS is not available: `mail.lastHop:
provider` with `mail.host` on the claim, and the `smtp-relay` credential at
`gentian-os/kernel/mail/postfix`. Inbound, storage and IMAP are unaffected —
only the last hop changes. Postfix requires TLS to the provider, STARTTLS or,
with `mail.ssl`, TLS from the first byte, and may leave the cluster on the
provider's port alone; delivering directly, on port 25 alone.

---

## 9b. The mail edge

```
        internet                         system-mail-dmz                      system-mail
                                                                        (no load balancer, no
  mail servers ──25──┐                                                   node port: ClusterIP)
  mail clients ─587──┤   ┌──────────────┐    ┌───────────────┐  10025 ┌─────────────────────┐
  mail clients ─993──┼──▶│ load balancer│──▶ │ HAProxy       │──10587▶│ Postfix + DKIM      │──25──▶ internet
                     │   │ mail-edge-   │    │ TCP only      │        │ certificate, queue  │
  apps, Keycloak     │   │ <stage>      │    │ no certificate│        └────────┬────────────┘
  (public names) ────┘   └──────────────┘    │ no mail       │           24, 12345
                                             │ no users      │  10993 ┌────────▼────────────┐
                                             └───────────────┘───────▶│ Dovecot             │
  pods of a tenant, by Service name ── 587 (Postfix), 143 / 993 ─────▶│ certificate, mail   │
                                                                      └─────────────────────┘
```

**What it is.** `kernel/services/mail-edge`: HAProxy as a TCP proxy, two
replicas, behind the one LoadBalancer Service of the cluster's mail. It takes
25, 587 and 993, and opens each connection again to the one server the port
belongs to. It reads no SMTP and no IMAP, stores nothing, mounts no Secret and
has no service-account token; it runs as an ordinary user with no capability on
a read-only filesystem. `mail.<kernelDomain>` and `imap.<kernelDomain>` both
resolve to its load balancer; the operator publishes both from that Service's
address.

**A proxy, not a second mail server.** Postfix and the DKIM signer run in
`system-mail`; the DMZ holds a proxy. Postfix in the DMZ would be a mail server
with a queue — stored mail — in the namespace that faces the internet, and it
would need the tenant maps, the relay credential and a path to the signing keys
there. AD-9 asks for a stateless edge, and a TCP proxy is one: Postfix stays
the only MTA, in `system-mail`.

**HAProxy, not the platform's Envoy.** Envoy Gateway can route TCP and send a
PROXY header upstream (`BackendTrafficPolicy.proxyProtocol`), but by its API
reference its connection limit counts a listener's connections as a whole and
its rate limit counts HTTP requests -- neither is per client address on a TCP
listener. And a mail listener on the
shared fleet would put the cluster's mail and its web sign-in behind one
process in `kernel-edge`, with a path from that namespace into `system-mail`.
HAProxy is what mail operators put in this place; Postfix and Dovecot document
it by name.

**TLS ends at Postfix and Dovecot.** The proxy passes the bytes through:
STARTTLS on 25 and 587 is negotiated by the client with Postfix, and 993 is TLS
from the first byte with Dovecot. The certificate and its key are in
`system-mail` and nowhere else.

**The session's keys are agreed with the hybrid group where the peer offers
it.** Postfix prefers `X25519MLKEM768`, the hybrid of X25519 and ML-KEM-768,
on 25 and 587 and towards other mail servers, and agrees to a classical curve
with a peer that does not offer it. Step D-03 offers the hybrid group alone to
the submission port and reports whether Postfix agrees.

**The client's address survives.** In front of each connection the proxy sends
a PROXY-protocol header (version 2) naming the client. Postfix reads it on
10025 and 10587 (`smtpd_upstream_proxy_protocol = haproxy`), Dovecot on 10993
(`haproxy = yes`), so Postfix's client checks and limits, Dovecot's count of
failed logins and both logs are about the client. Without it every connection
would come from the proxy's pod — an address of the cluster's own
(`mynetworks`) — and every sender on the internet would be exempt from the
limits per client address. No address is let relay either way: that takes a
login. Two things keep the address from being lost by accident:

- the three ports that read a header **require** it: a connection without one
  gets no SMTP greeting and no TLS handshake;
- they admit the proxy's pods alone (NetworkPolicy), and the proxy can reach
  only them. The ports pods of the cluster use — 587, 143, 993 — take no
  header, so a pod cannot give itself another address.

**Limits, per client address,** at the proxy and before a server process is
spent: 20 connections at once and 60 a minute on 25 and on 587, 100 and 120 on
993 (`listeners.<name>.*` on the chart). Over that, the connection is closed
and logged with the client's address. Each replica counts on its own. Postfix's
limits apply behind them, to the same address, and answer in SMTP.

**No health check of the servers,** deliberately. HAProxy's check of a
PROXY-protocol port makes Postfix 3.10's `smtpd` exit, after which Postfix
holds that listener back for a minute. The proxy's own readiness is what the
load balancer sees.

**A load balancer that is itself a proxy** (an Octavia amphora) arrives from its
own address, so the proxy would name the load balancer as every client. Where
the platform's entry in `kernel/platforms.yaml` says its load balancers send
the PROXY protocol (`gentianos.io/proxy-protocol`, as on OpenStack and
Infomaniak), the mail edge is switched with the edge: its load balancer is
asked for the header (`loadbalancer.openstack.org/proxy-protocol: "true"`)
and every listener of the proxy requires one, so a connection without a
header gets no greeting. One switch sets both
(`loadBalancer.proxyProtocol.enabled` on the chart, which the mail
ApplicationSet passes), and no field of the Cluster claim is involved: the
installer resolves the platform, from the claim or from the nodes.

The header is then believed from whoever reaches a listener, as at the edge:
a pod of the cluster that dials the proxy's pods directly can name any client
address. The cluster's own senders and readers do not come this way. They are
given `submission.<kernelDomain>` and `imap.<kernelDomain>` at Postfix's and
Dovecot's own Services. `loadBalancer.proxyProtocol.from` narrows the header
to named addresses on a cluster that sets the chart's values itself.

**Proven** by `make test-mail-edge-lab`, which runs the rendered proxy in front
of the rendered Postfix and Dovecot in local containers: mail on 25 with
STARTTLS, authenticated submission on 587 and IMAPS on 993 through the proxy,
each logged by the server with the client's address; a relay refused to that
same client; a removed person's address refused as an unknown recipient while
the rest of its domain is accepted; the header ports refusing a connection
without a header; the pods' listeners unchanged; the sending limit per login,
across client addresses and with the policy container stopped; both limits per
client address; and the load-balancer setting.

---

## 9c. Installing a cluster with its own mail: what is yours to do

Skip this section if the cluster relays its mail (`mail.serviceMode: relay`)
or has it on a server outside it (`external`, §8a).
It applies to `mail.serviceMode: internal`, which needs `networkMode: static-ip`.

**What the install does without you.** It deploys Postfix, Dovecot and the mail
edge; takes a second load-balancer address for inbound mail and keeps it across
rebuilds; copies the kernel wildcard certificate to the mail servers; and
publishes the DNS records of §10 — `mail.` and `imap.<domain>`, MX, SPF, DKIM
and DMARC — and the A record of the egress host.

**What inbound mail needs from the network**, and you only have to confirm:

- a second load-balancer address. The mail edge is a `LoadBalancer` Service of
  its own and cannot share the HTTPS edge's. A cloud's load balancer hands one
  out; with MetalLB, the `IPAddressPool` you create needs at least two
  addresses;
- ports 25, 587 and 993 open to that address from the internet;
- a load balancer that hands on the sender's address, by forwarding packets or
  with the PROXY protocol (§9a, §9b).

**What it cannot do** is anything at the provider that hands out addresses. Four
things, all for *outbound* mail, and all before you run the install:

1. **Check that outbound port 25 is open** for your project. Many providers
   block it until asked; without it nothing is delivered whatever else is right.
2. **Reserve a floating IP for sending.** A second one: not the cluster's
   `nodeIp`, and not the address the mail load balancer was given.
3. **Attach it to one node.** A node with a floating IP on its port sends from
   that address instead of the provider's shared one. `kubectl get nodes -o
   wide` then shows the address as that node's `EXTERNAL-IP`, usually within a
   minute or two.
4. **Set its reverse DNS** to the name mail will leave from, for example
   `mail-egress.<domain>`.

[On OpenStack, step by step](#on-openstack-step-by-step) below has each of
the four with the dashboard and the command line.

Then run the install. Step 0 asks for `mail.egressHost`: give the name from 4.
Do not create an A record for it; the operator publishes it from the node's
address, and a record made by hand is one external-dns will not take over.

**The install checks 3 and 4 before it applies anything**, and stops if no
node reports an external address, if the nodes report more than one, or if the
address does not resolve back to the name. A cluster that named an egress host
and had no node to send from would otherwise install as far as the first
tenant and wait there: Postfix may only run on the node that carries the
address.

**Without a sending address of your own**, leave the question blank. The
cluster then sends from the provider's shared address, whose reverse DNS is
not yours, and most receivers treat its mail as spam; mail between people on
the cluster is unaffected. Or relay outbound through a smarthost (§9a, *When
to relay instead*).

**Afterwards.**

- To confirm what receivers will see, ask from the Pod itself:

  ```bash
  kubectl -n system-mail exec postfix-<stage>-0 -c mail -- curl -s ifconfig.me
  ```

- The reverse DNS of the *inbound* address is optional. Senders do not check
  it; set it to `mail.<domain>` if you want it tidy.
- When the node that carries the address is replaced, attach the address to
  another node (step 3). The label, the A record and Postfix follow.

### On OpenStack, step by step

The four things above and the answer at the install, for a cluster whose
machines run on OpenStack. Each step has the dashboard (Horizon) and the
`openstack` command line; use either. `<domain>` is the cluster's domain, and
`mail-egress.<domain>` the name mail will leave from.

**1. Check that outbound port 25 is open.** Ask a mail server on the internet
for its greeting, from inside the cluster:

```bash
kubectl run smtp-check --rm -i --restart=Never --image=busybox:1.36 -- \
    sh -c 'echo QUIT | nc -w 10 gmail-smtp-in.l.google.com 25'
```

A line starting with `220` means port 25 is open. No answer within ten seconds
means it is blocked. Two places can block it:

- *The project's security group.* Dashboard: **Network → Security Groups**,
  the group of the cluster's nodes, **Manage Rules**: there has to be an
  egress rule that allows TCP port 25, or all egress. Command line:
  `openstack security group rule list <group> --egress`.
- *The provider.* Many block port 25 for every new project, outside anything
  the dashboard shows. Ask the provider's support to open outbound port 25
  for the project, and run the check again.

**2. Reserve a floating IP for sending.** A new one, besides the one the
cluster answers on.

- Dashboard: **Network → Floating IPs → Allocate IP To Project**, pool: the
  external network, description: `mail egress`, then **Allocate IP**.
- Command line:

  ```bash
  openstack network list --external                 # the name of the external network
  openstack floating ip create --description "mail egress" <external network>
  ```

Note the address, and its ID for step 4:
`openstack floating ip show <address> -f value -c id`.

**3. Attach it to one node.** Pick a node that stays: `kubectl get nodes`
lists them, and a node's name is usually its server's name in OpenStack.

- Dashboard: **Network → Floating IPs**, on the new address choose
  **Associate**, and under **Port to be associated** pick the entry of that
  node (the server's name with its internal address), then **Associate**.
- Command line:

  ```bash
  kubectl get node <node> -o jsonpath='{.spec.providerID}'   # openstack://<region>/<server-id>
  openstack port list --device-id <server-id> -f value -c ID
  openstack floating ip set --port <port-id> <address>
  ```

Check: within a minute or two, `kubectl get nodes -o wide` shows the address
as that node's `EXTERNAL-IP`, and on no other node.

**4. Set its reverse DNS.** The reverse DNS (a PTR record) is set at the
provider, not where the domain's DNS is hosted.

- Dashboard: **DNS → Reverse DNS**, on the address choose **Set**, and enter
  `mail-egress.<domain>.` with the final dot. A dashboard without a **DNS**
  panel has no page for it: use the command line, or ask the provider.
- Command line, with the DNS plugin (`pip install python-designateclient`):

  ```bash
  openstack ptr record set <region>:<floating-ip-id> mail-egress.<domain>.
  ```

Check: `dig -x <address> +short` answers `mail-egress.<domain>.`. It can take
a few minutes.

**5. Answer the install.** At step 0, choose `internal` at `mail.serviceMode`
and give the name at `mail.egressHost`:

```
  mail.egressHost [blank: the shared address]: mail-egress.<domain>
```

Create no A record for the name: the cluster publishes it from the node's
address. The install checks steps 3 and 4 before it applies anything and says
which one is missing. On a cluster that is already installed with the
question left blank, set `mail.egressHost` on the Cluster claim in the
deployments checkout and run `./install.sh` again.

---

## 10. DNS for real mail

None of this is needed for mail between users of one cluster, which is why it
can be skipped while testing. All of it is needed before mail crosses the
internet.

**Prerequisite, and it is not DNS.** Inbound mail arrives on port **25** of the
mail edge's load balancer (§9b). An MX record pointing at an address that does
not answer on 25 changes nothing: the load balancer has to have its address,
and the provider has to let 25 in, before the records below mean anything. The
operator publishes the MX only once the Service reports an address.

| Record | Where | Value | Why |
|---|---|---|---|
| **MX** | `<tenant-domain>` | `0 mail.<kernel-domain>.` | Tells other servers where to deliver. Needs an A record for the target and port 25 reachable on it. Preference `0`, not `10`: external-dns's Cloudflare provider reads any preference back as `0`, so anything else never matches what it asked for and the record is deleted and recreated once a minute forever. See `mail_dnsendpoint.go`. |
| **A** | `mail.<kernel-domain>`, `imap.<kernel-domain>` | the address of the mail edge's load balancer (`mail-edge-<stage>` in `system-mail-dmz`); the operator publishes both | The MX target must resolve to an address, never to a CNAME. This is where mail ARRIVES; it is not the address mail leaves from, and the two differ on any cluster whose egress is not the load balancer. |
| **A** | `<egress-host>` | the outbound floating IP | The forward half of forward-confirmed reverse DNS. Receivers check that the PTR names a host and that the host resolves back to the same address, so this record and the PTR must agree. Nothing on the cluster publishes it: the floating IP is allocated at the provider, not by Kubernetes, so this record is manual. |
| **SPF** (TXT) | `<tenant-domain>` | `v=spf1 a:<egress-host> -all` | Declares which addresses may send as this domain. `a:` rather than an `ip4:` literal so the record follows the egress A record instead of having to be edited in two places — the one that gets forgotten fails closed and silently. Emitted only when `mail.egressHost` is set on the cluster claim; without it the operator falls back to `v=spf1 mx ~all`, which authorizes the MX host — the INBOUND load balancer, which never sends anything — and so fails by construction while looking plausible. |
| **DKIM** (TXT) | `<selector>._domainkey.<tenant-domain>` | the public half of the operator-held key | Signs outbound mail so recipients can verify it was not altered. Published from the same value that signs, so the two cannot drift. |
| **DMARC** (TXT) | `_dmarc.<tenant-domain>` | `v=DMARC1; p=quarantine; rua=mailto:postmaster@<domain>` | Tells recipients what to do when SPF or DKIM fail, and where to report. |
| **PTR** | the outbound IP | `<egress-host>` | Reverse DNS. Set at the cloud provider, not in DNS hosting. Many providers refuse mail from an IP with no PTR — Gmail rejects with `550-5.7.25 ... does not have a PTR record setup`. It must name the egress host, NOT `mail.<kernel-domain>`: that name resolves to the inbound load balancer, so using it makes the forward and reverse disagree and the check fails. |

**Every signing key belongs to the operator.** It creates an RSA-2048 key per
tenant as a `dkim-<tenant>` Secret in `system-mail`, and one for the
kernel domain as `dkim-kernel`, each generated once and never rotated
automatically — a rotated key stops matching the record already published for it.
The public halves reach DNS from the same values that sign, so the two cannot
disagree:

```bash
kubectl get tenants.gentianos.io <name> -o jsonpath='{.status.mail.dkimPublicKey}'
```

The private halves are collected into one `postfix-dkim-tenants` Secret keyed by
domain (`<domain>.private`). Postfix mounts it, and an init container copies
those keys into `/etc/opendkim/keys` — a persistent volume — before the image
starts. The image generates a key only when none is present, so it adopts the
operator's and builds its `KeyTable` and `SigningTable` around them. The operator
owns the keys, the image owns the tables, and neither needs to know about the
other. Where the two disagree the operator's copy wins, because it is the half
already published.

Two things make this work that are easy to undo by accident:

- **The key directory must be persistent.** The image writes keys to the
  container filesystem, so without a volume every restart generates new ones and
  silently invalidates the published records. The chart's own persistence covers
  the mail queue, not the keys — they have their own volume.
- **A domain signs only if it is in `ALLOWED_SENDER_DOMAINS`.** OpenDKIM builds a
  `KeyTable` entry from that variable alone, so a domain missing from it sends
  unsigned however correct its key and DNS record are. The operator writes the
  full list to the `allowed_sender_domains` key of the
  `postfix-kernel-virtual-mailbox-maps` ConfigMap, and Postfix reads it from
  there.

Unlike the `texthash:` maps beside it, that variable is read once at start.
A new tenant therefore receives mail immediately but signs only after Postfix
restarts.

To read the key a domain is actually signing with, which is the value its DNS
record must carry:

```bash
kubectl exec -n system-mail postfix-<stage>-0 -- cat /etc/opendkim/keys/<domain>.txt
```

A published record that does not match this is worse than no record at all: an
absent record is neutral, while a wrong one is a `dkim=fail` the recipient acts
on.

### Cloudflare specifics

**MX records must be DNS-only — the gray cloud, not the orange one.** Cloudflare
proxies HTTP and HTTPS; it does not proxy SMTP. An MX record left proxied, or
pointing at a proxied A record, resolves to Cloudflare's HTTP edge and mail
delivery fails silently. The same applies to the A record the MX points at: it
must be gray-clouded even though the rest of the zone is proxied.

TXT records for SPF, DKIM and DMARC are unaffected by the proxy setting.

If the cluster runs `networkMode: tunnel`, inbound mail is not possible at all —
a Cloudflare tunnel carries HTTP only. That is why `mail.serviceMode: internal` is
rejected on tunnel clusters; use `relay` or `external` there.

### Verifying

```bash
dig +short MX <tenant-domain>
dig +short TXT <tenant-domain>                      # SPF
dig +short TXT <selector>._domainkey.<tenant-domain> # DKIM
dig +short -x <outbound-ip>                          # PTR
dig +short A <egress-host>                           # must equal <outbound-ip>
dig +short A mail.<kernel-domain>                    # the MX target must resolve
```

The PTR and the egress A record are a pair: check both and check they agree.
A PTR alone passes `dig -x` and still fails at the receiver.

Compare the published DKIM key against the key that signs, rather than trusting
`opendkim-testkey`. It reports `key OK` for a record that is syntactically valid
and retrievable, which is not the same as one that matches this private key —
a tenant rebuilt with new keys leaves a stale record that passes that check and
fails every signature:

```bash
kubectl -n system-mail exec postfix-<stage>-0 -c mail -- \
  openssl rsa -in /etc/opendkim/keys/<domain>.private -pubout | grep -v -- ----- | tr -d '\n'
dig +short TXT <selector>._domainkey.<domain> | tr -d '" ' | sed 's/.*p=//'
```

Send a message to a mailbox at a major provider and read the received headers:
they will state `spf=pass`, `dkim=pass` and `dmarc=pass`, or exactly which one
failed. That check is worth more than any of the individual lookups above.

### Moving the role addresses into the claim

A cluster that still has `mailAdminContact` or `mailAliases` in
`clusters/<cluster>/kernel/values.yaml` keeps delivering them. To move them,
set the same through the director (`kubectl gentian` cluster settings or the
operations console: `mail.adminContact`, and `mail.aliases` as
`address=target` items), then take them out of the values file at the next
install run. Until then both are read and the claim's win.
