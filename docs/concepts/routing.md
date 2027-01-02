---
audience: architect, operator
type: concept
---

# Routing and the Edge

**Companion to:** [architecture.md](../overview/architecture.md)

---

## 1. Edge Plane Overview

Gentian OS exposes all HTTP(S) entry points through **Gateway API** backed by
**Envoy Gateway**.

The edge plane has three responsibilities:

1. Publish kernel and tenant application endpoints.
2. Enforce routing, TLS, and browser security policy at the edge.
3. Keep route intent declarative and tenant-scoped.

The control model is:

- **GatewayClass**: `gentian-envoy`
- **Gateways**: two, both the kernel's, in the edge namespace (`kernel-edge`):
  `authenticated`, for every host behind a session, and `perimeter`, for the
  hosts that take none. They terminate TLS for every external hostname —
  kernel hosts and tenant app hosts alike — and are merged into one Envoy
  deployment
- **HTTPRoute**: one route object per exposed app endpoint, living in the
  namespace that owns its backend
- **Envoy policy CRDs**: security, traffic, and header policy attached to
  Gateway/HTTPRoute resources

Two more fleets of Envoy Gateway sit in the same namespace, each of a class of
its own: the `inside` Gateway (`gentian-envoy-inside`, a cluster-internal
address only) for inside entries (§7), and the `outgoing-<n>` Gateways
(`gentian-envoy-out`) for a tenant's connections to hosts outside. The whole
edge, both directions, is mapped in [edge.md](edge.md).

---

## 2. Resource Topology

### 2.1 The cluster Gateway

The edge is two Gateways in the edge namespace, `authenticated` and
`perimeter`, programmed into one Envoy deployment that owns the cluster's
external address (`ensureEdgeGateways`). Every externally reachable hostname
is served by it. Where this document says "the Gateway" it means that one
deployment; a route names the Gateway of the two whose listener it pins to.

One deployment, rather than one per tenant, is a requirement rather than a
simplification. A Gateway maps to an Envoy deployment with its own Service, and
each such Service claims the cluster's external address; two of them contend for
one address, and a client's TLS handshake succeeds or fails depending on which
one holds it at that moment.

Its listeners are:

| Gateway | Listener | Port | Hostname | Certificate |
| --- | --- | --- | --- | --- |
| `authenticated` | `https-wildcard` | 443 | none | kernel wildcard, `wildcard-tls` |
| `authenticated` | `https-tenant-<name>-wildcard` | 443 | `*.${effectiveDomain}` | `tenant-<name>-wildcard-tls` |
| `perimeter` | `http-redirect` | 80 | none | none — the ACME HTTP-01 answer, and a redirect to `https` for everything else |
| `perimeter` | `https-id` | 443 | `id.<kernelDomain>` | kernel wildcard |
| `perimeter` | `perimeter-<host, dots as dashes>` | 443 | one published host, exactly | the tenant's wildcard; the kernel's for a host that is the cluster's domain or one label under it |

A perimeter listener exists for each host a tenant has an approved perimeter
entry on (§7), and for the bare domain. It names the host exactly: merged
Gateways may not repeat a port and hostname, and the exact name is the more
specific match, so that one host leaves the session and the rest of the
zone stays behind it.

`https-wildcard` carries no hostname. Envoy selects a certificate by SNI, so an
unset hostname means "serve whatever this certificate covers", and the
certificate alone defines the listener's reach. A hostname would instead act as a
second, narrower filter, and the two disagree whenever a browser coalesces
requests: over HTTP/2 a browser reuses one connection for every hostname the
presented certificate covers, so a request for `platform.<kernelDomain>` may arrive
on a connection opened with SNI `<kernelDomain>`. A listener scoped to a subset
of its own certificate answers such a request from the wrong route table, with a
404.

Tenant listeners must carry `*.${effectiveDomain}`: Gateway API requires
listeners sharing a port to be distinguishable, and only one listener on `:443`
can leave its hostname unset.

The tenant certificate must therefore **not** name `${effectiveDomain}` itself
(§3). While it did, a browser could coalesce a request for the tenant apex onto
a connection opened for `<subDomain>.${effectiveDomain}` and reach this listener,
whose hostname does not match the apex and which therefore holds no route for
it — `404 route_not_found`, intermittently, depending on which connection
happened to be open.

The apex carries a redirect to the tenant's desktop (§5), or to the home a
sign-up tenant names (`spec.signUp.home`, [iam.md §1.1b](iam.md)), and it is kept
reachable by keeping it out of the tenant certificate.

Two tenants are not like the others.

The **platform tenant** has a listener like any tenant's, for
`*.platform.<kernelDomain>`, with a wildcard certificate of its own issued the
way every tenant's is. On a multi-tenancy cluster its administration console
is `admin.platform.<kernelDomain>`, two labels under the cluster's domain, which
the cluster's own certificate (`<kernelDomain>` and `*.<kernelDomain>`) does
not name. On a single-tenancy cluster its components answer directly under the
cluster's domain, behind the prefix `cluster-`: the administration console is
`cluster-admin.<kernelDomain>`, on `https-wildcard` with the cluster's own
certificate, so no address of such a cluster is two labels deep. Its desktop is `platform.<kernelDomain>` itself -- the zone's own
name, not `desktop.` under it -- which that certificate does name, so the
desktop's routes attach to `https-wildcard` and there is no apex redirect.

The **user tenant of a single-tenancy cluster** is on the kernel domain itself
and gets no listener or certificate of its own: `*.<kernelDomain>` beside the
catch-all would be the more specific match for every kernel host and route
them nowhere, so its routes attach to `https-wildcard` instead.

The rule a route's listener follows is one line: a host that is the cluster's
domain or exactly one label under it is on `https-wildcard`; anything deeper is
on its tenant's listener (`edgeZone.listenerFor`).

The listener hostname also gates route attachment: a route attaches only where
its hostnames intersect the listener's. `parentRefs.sectionName` narrows that
further and is what routes rely on.

Tenant listeners are added to and removed from the Gateway as tenants are
created and deleted. `mergeGateways` is enabled on the `EnvoyProxy`, so all
listeners are programmed into one Envoy deployment.

### 2.2 Tenant scope

A tenant namespace owns its certificate and its routes, not a Gateway.

- TLS certificate: `tenant-<name>-wildcard-tls`, in the tenant namespace
- Gateway listener: `https-tenant-<name>-wildcard` on the `authenticated` Gateway
- ReferenceGrant: permits the Gateway to read that certificate across the
  namespace boundary
- HTTPRoutes: in the tenant namespace, attached to the tenant's listener

The certificate stays under tenant ownership and is never copied into the kernel
namespace; the ReferenceGrant is the only thing that crosses the boundary, and it
is granted per tenant, for one Secret, in one direction.

### 2.3 Route model

For each app endpoint, Gentian OS creates an HTTPRoute with:

- `parentRefs` naming the `authenticated` Gateway in the edge namespace (the
  `perimeter` one for a published entry), with `sectionName` pinning it to
  one listener
- `hostnames` set to `<subDomain>.<effectiveDomain>`
- one `PathPrefix` match for `/`
- one backendRef to the app Service

`sectionName` is mandatory. Without it a route attaches to every listener whose
hostname permits it, including the hostname-less `http-redirect` listener on
port 80. Gateway API ranks a route with a specific hostname above the redirect
route's absent one, so an unpinned route serves the app in the clear on `:80`
instead of redirecting to `https`.

The listener a route pins to follows its certificate: hosts under
`<subDomain>.${effectiveDomain}` pin to `https-tenant-<name>-wildcard`, and hosts
covered by the kernel wildcard — including the tenant apex under multi-tenancy —
pin to `https-wildcard`.

Additional app hosts (for example sidecar hosts such as `meet.<effectiveDomain>`)
are represented as separate HTTPRoutes.

---

## 3. Domain and TLS Model

The domain model is:

- `effectiveDomain = ` the custom domain a `TenantDomain` binds (copied to the
  Tenant's `status.domain`), when there is one
- otherwise:
  - `<tenant>.<kernelDomain>` -- `platform.<kernelDomain>` for the platform
    tenant, under either tenancy mode
  - `<kernelDomain>` for the tenant named `user` under `tenancyMode: single`,
    and for nobody else

A host is `<subDomain>.<effectiveDomain>`. The one exception is the platform
tenant's desktop, whose `desktop` entry answers on `platform.<kernelDomain>`
itself (`exposureHostIn`).

| | `multi` | `single` |
| --- | --- | --- |
| A user tenant's hosts | `<label>.<tenant>.<kernelDomain>` | `<label>.<kernelDomain>`, for the one tenant `user` |
| The platform tenant's hosts | `platform.<kernelDomain>`, `<label>.platform.<kernelDomain>` | `platform.<kernelDomain>`, `cluster-<label>.<kernelDomain>` |
| With a domain of its own | `<label>.<custom domain>` | the same |

Where an entry answers is decided in one package, `internal/addresses`, which
the operator (to write the route and the listener) and the director (to show
an approver the address before it is approved) both import.

**A domain of its own.** `kubectl gentian tenants domain <name> [<domain> |
--remove]` binds a tenant to a custom domain or puts it back, in one commit by
the director (`PUT`/`DELETE /v1/clusters/{c}/tenants/{t}/domain`,
`can_configure` on the cluster). The director refuses a name that is not a
hostname, a domain that is the cluster's or under it, and one another tenant
holds (`422`). Binding is for the user tenants of a multi-tenancy cluster:
the director refuses a bind for any tenant when the tenancy mode is `single`
(the user tenant would leave the cluster's own addresses and give up the
main address), and for the platform tenant under either mode (`422`, with
the reason; nothing is committed). Removing a binding is refused to nobody. The operator
follows a `TenantDomain` that reaches the cluster another way. Nobody checks
the DNS record or the certificate.

TLS issuance is handled by cert-manager:

- Kernel wildcard certificate for kernel hosts, issued into
  `wildcard-kernel-tls` in the edge namespace. Its readers take it as
  `wildcard-tls` in their own namespace: the edge, GitOps and, where the
  cluster runs its own mail, mail namespaces. The installer's step C-03
  makes the first copies. From then on the operator keeps every copy equal to
  the certificate, so a renewal reaches the Gateway and Postfix, which read a
  changed Secret as it comes, and Dovecot, which Reloader restarts when its
  copy changes.
- One wildcard certificate per tenant:
  - DNS names: `*.${effectiveDomain}` — the apex is **deliberately absent**
  - Secret name: `tenant-<name>-wildcard-tls`

A certificate must cover exactly what its listener can route. The tenant
listener is scoped to `*.${effectiveDomain}` (§2.1), and a listener hostname
gates route attachment, so no route for the bare apex can attach there. Naming
the apex in this certificate would advertise a name that listener cannot serve:
a browser reads the certificate, coalesces apex requests onto an open
`<sub>.${effectiveDomain}` connection, Envoy picks the filter chain by SNI, and
the request lands where no route matches — `404 route_not_found`. Leaving it out
means the apex opens its own connection with its own SNI: a zone under the
cluster's domain is served by the hostname-less kernel listener, whose
certificate covers `<tenant>.<kernelDomain>` already, and a domain of the
tenant's own by a perimeter listener for exactly its bare name, with a
certificate that names that name alone (§5).

Gateway listeners consume these certificate secrets directly, reading tenant
secrets across namespaces under the tenant's ReferenceGrant.

### 3.1 Address names an app cannot take

The label of a host is the profile's to state (`subDomain`, or the
component's name), and a catalog's profile is not written by the platform.
Two routes that claim one host are resolved by the Gateway by age, with no
error anywhere. So the names the platform depends on are refused to
everything but the platform's own component for each. One list
(`internal/hostnames`), two tiers.

**Kept in every tenant**, on every cluster, under the tenant's domain
whatever it is -- `<tenant>.<kernelDomain>`, `<kernelDomain>` for the user
tenant of a single-tenancy cluster, or a custom domain:

<!-- reserved-names:platform:begin -->
| Label | Who may hold it | Why it is kept |
| --- | --- | --- |
| `desktop` | `desktop` | the tenant's desktop |
| `admin` | `admin-console` | the tenant's administration console |
| `store` | `app-store` | the App Store app |
| `console` | nothing | the desktop's former address, which people may still type |
| `platform` | nothing | reads as the platform administrator's desktop, platform.<cluster> |
| `id` | nothing | reads as the identity provider, id.<cluster> |
| `auth` | nothing | a name a sign-in page would have |
| `login` | nothing | a name a sign-in page would have |
| `signin` | nothing | a name a sign-in page would have |
| `sign-in` | nothing | a name a sign-in page would have |
| `sso` | nothing | a name a sign-in page would have |
| `account` | nothing | a name a page for one's account and password would have |
| `accounts` | nothing | a name a page for one's account and password would have |
| `sync` | nothing | the tenant's door for programs that sync files, calendars and contacts, where its bridges answer |
<!-- reserved-names:platform:end -->

**The kernel's own hosts**, refused where a tenant's domain is the cluster's
-- the user tenant of a single-tenancy cluster -- to every component, the
platform's included:

<!-- reserved-names:kernel:begin -->
| Label | What answers there |
| --- | --- |
| `argocd` | the GitOps console |
| `headlamp` | the cluster console |
| `id` | the identity provider |
| `imap` | the cluster's mail host for reading mail |
| `llm` | the model gateway |
| `mail` | the cluster's mail host |
| `mail-egress` | the address the cluster's mail leaves from |
| `monitoring` | the platform's metrics dashboards, where monitoring is on |
| `platform` | the platform administrator's desktop, and the platform tenant's zone below it |
| `submission` | the cluster's mail host for sending, inside the cluster |
| `www` | an alias of the cluster's main address |
<!-- reserved-names:kernel:end -->

Every label that starts with `cluster-` is refused there as well, and to an
alias: on a single-tenancy cluster the platform tenant's components answer
at `cluster-<label>.<kernelDomain>` (§3).

In a tenant with a domain of its own these are not the kernel's hosts, and
`mail`, `www` or `llm` there is an app's business. The two that would help
deceive people under any domain (`id`, `platform`) are in the first table.

- **Matching.** The label itself, in any case, and anything below it
  (`x.admin`). Nothing else: there is no look-alike matching (`desktop1`,
  `desk-top`). An apex entry has no label and its own rule (§5). An add-on's
  entry served by its base has the base's host.
- **Who the platform's own component is.** The profile named in the table,
  and only when no catalog brought it: the director records an origin and
  a bundle on every profile it materializes
  (`gentianos.io/catalogue-origin`, `gentianos.io/profile-bundle`), refuses a
  catalog's profile that states either itself, and refuses to materialize
  any catalog's profile under a name the platform ships. `trustTier:
  platform` is not asked: it is a field any catalog can write. And the
  label has to be that component's own: the desktop holds `desktop`, not
  `admin`.
- **Where it is refused.** The director refuses the install, the add-on
  selection or the import with `422` and the reason, before anything is
  committed. The operator refuses again where the component would be
  published: the Component is held whole with the condition `HostReserved`
  and a warning event, before any policy, release, route or listener is
  written for it. Both ask `hostnames.Check`.
- **What is not on the list.** `operations`: the Operations Console is a
  catalog component, and reserving its label would refuse it. `www` and
  `api` in a tenant with its own domain, and every name that is an app's
  business (`mail`, `chat`, `files`, `docs`, `wiki`).

---

## 3a. The Cloudflare API token

A cluster whose `networkMode` is `tunnel` — the Cluster XRD's default — reaches
the internet through a Cloudflare Tunnel, and gentian-os asks one token to do
two unrelated jobs.

| Job | Where | Cloudflare permission |
|---|---|---|
| DNS-01 challenges and the proxied CNAMEs tenants resolve through | cert-manager, external-dns, the operator | **Zone → DNS → Edit** on the kernel domain's zone |
| Rewriting the tunnel's ingress rules so each new tenant hostname reaches the gateway | the operator, per tenant | **Account → Cloudflare One Connector: cloudflared → Edit** |

**Both are required on a tunnel cluster.** The second is easy to miss because
nothing else needs it: a token with only the DNS permission installs cleanly,
issues every certificate, and then fails the first time a tenant is deployed —
`TunnelIngressReady=False`, reason `CloudflareTunnelSyncFailed`, message
`cloudflare get tunnel config: [{1001 Not authorized}]`, retrying every few
seconds until the deploy times out. Everything else about that tenant is
healthy, which is what makes it confusing.

**The second permission is not called what the API implies.** Cloudflare lists
tunnels under Cloudflare One, so there is no "Cloudflare Tunnel"
entry in the permission list — it is **Cloudflare One Connector: cloudflared**,
and older accounts may still show *Argo Tunnel (Legacy)*, which covers the same
endpoints. Nothing under **Access** or **Zero Trust** grants them; those are the
identity layer in front of an application, not the tunnel's own configuration.

The two permissions have different shapes. DNS rights can be narrowed to a
single zone; tunnel permissions exist only at account level, with no
per-tunnel scoping. So granting both to one token necessarily widens it to the
account, and that token is held by cert-manager and external-dns as well as the
operator. **One token is the supported default** — it is one prompt, one OpenBao
path, one rotation, and the tunnel scope is needed by nearly every cluster since
`tunnel` is the default mode. Where that reach is too broad — a Cloudflare
account carrying tunnels beyond this cluster — set
`cloudflare.tunnelAPITokenSecretRef` in the operator's chart values to a second,
account-scoped token; the operator prefers it and falls back to the DNS token
when it is unset.

### Supplying it

The edge is two questions, and they have different owners:

```
what must a hostname RESOLVE to?   → external-dns.  Every provider, always.
how does traffic REACH a service?  → EdgeIngress.   Provider-specific.
```

**DNS is never provider-specific here.** external-dns writes this cluster's
records for all eight providers in `kernel/platforms.yaml`, into the kernel
domain's zone and the zones the Cluster claim lists under
`certificates.dnsZones` -- the zones of tenants served on a domain of their
own (`TenantDomain`), which the DNS credential has to cover; set with
`kubectl gentian settings set` and applied by `./install.sh --only B-01` --
from two sources it is already configured with: `gateway-httproute` for every hostname the operator
routes, and `crd` (`DNSEndpoint`) for records with no HTTP object behind them,
which is how mail publishes and how the claim's `certificates.dnsRecords`
reach a zone. There is no per-provider DNS code in the operator.

**Whether the records are there.** external-dns creates a record only at a
name where it owns every record, and says nothing at its default log level
when it does not: a mail-forwarding MX left at a tenant's bare name keeps the
cluster's MX, SPF and address off that name. So the operator asks each zone's
authoritative servers every five minutes for every record a `DNSEndpoint`
asks for, and for the address of every bare name and `www` host it routes.
It writes the answer per served domain to the ConfigMap `gentian-dns-status`
in its namespace: each record is `present`, `pending` (within ten minutes of
being asked for), `missing`, or `heldByOther`, with what is served instead.
The usher passes it on (`GET /v1/clusters/{c}/domains`, `can_audit`) to
the Operations Console and to `kubectl gentian domains`. A record held by
another is never overwritten: whoever owns the zone removes it.

What a tunnel actually lacks is not a writer but a **target**. external-dns
publishes what a Gateway resolves to, and a tunneled Gateway has no address:
traffic arrives through `cloudflared`, not a LoadBalancer. So the ingress
declares what its hostnames must point at, and the operator writes every routed
hostname -- the kernel's and each tenant's -- as a `DNSEndpoint` with that
target, which external-dns publishes. On a tunnel cluster that is external-dns's
only source (`crd`): it does not read the Gateway there, although the operator
stamps the same two values on it:

```
external-dns.alpha.kubernetes.io/target            = <uuid>.cfargotunnel.com
external-dns.alpha.kubernetes.io/cloudflare-proxied = true
```

Proxied is not a preference: `cfargotunnel.com` resolves to nothing a client
could connect to, so an unproxied record answers and then refuses. It is set
per record, on the Gateway — the chart's global `cloudflare.proxied` stays
`false`, because proxying an MX target routes mail through an HTTP edge that
does not carry SMTP.

### The two credentials

| | credential | scope | OpenBao path | env |
|---|---|---|---|---|
| **DNS** — read by external-dns and cert-manager | `acme-dns-cloudflare`, under `dnsProviders.cloudflare` | Zone → Zone → Read **and** Zone → DNS → Edit | `gentian-os/kernel/dns/cloudflare` | `CF_API_TOKEN` |
| **Ingress** — read by the operator | `edge-ingress-cf-tunnel`, under `edgeIngress.cf-tunnel` | Account → Cloudflare One Connector: cloudflared → Edit | `gentian-os/kernel/edge/cf-tunnel` | `CF_TUNNEL_TOKEN` |

**One Cloudflare token may hold both grants, and many do.** Then the same value
is entered twice, once for each. That is deliberate: they are stored and probed
separately, so a cluster that later narrows one of them does not discover the
split at the same moment as the failure. The installer asks for the ingress
token whenever this cluster's ingress is `cf-tunnel`.

`cf-tunnel`, not `tunnel`: the name says whose. Ingress rules, the
`cfargotunnel.com` target and the account-scoped permission are all
Cloudflare's shape. inlets or frp would be their own entry in `edgeIngress`,
not another value of one "tunnel" setting.

The operator does not write records. It rewrites the tunnel's ingress rules,
and **as installed it does that with the DNS token**: the installer stores the
ingress token at its own path and nothing hands it to the operator. It is given
to the operator only where the cluster's values set
`cloudflare.tunnelAPITokenSecretRef` (`name` and `openbaoPath`); unset, the
operator falls back to the DNS token, which then needs the cloudflared
permission as well.

The zone id is resolved from the DNS token. The tunnel's id is read from the
Secret `cloudflared` runs with -- `cf-tunnel` (key `token`) or
`tunnel-credentials` (key `<tunnel-id>.json`) in the namespace `default` -- and
from nowhere else. Nothing in the platform creates the tunnel or runs
`cloudflared`: the owner does, in the cluster, before the install, and the
pre-flight stops a tunnel install that finds neither Secret. The tunnel's
CNAME is seeded only together with the Cloudflare DNS credential, so a tunnel
cluster needs `dnsProvider: cloudflare` and its token.

Each token is probed against what it will actually be used for, before either
is written:

- The **DNS** token is walked up to the enclosing zone, then asked to *write* —
  a TXT record created and deleted immediately, under a name of ours that
  resolves to nothing. Reading a zone is `Zone:Read`; writing a record is
  `DNS:Edit`, and a read-scoped token passes every check short of the write
  itself and then fails when external-dns tries to publish.
- The **ingress** token is asked for the tunnel configuration the operator
  rewrites. A DNS-only token does **not** fail the tunnel *list* endpoint
  outright — it comes back `200` with an empty result — so only reading the
  running tunnel's configuration distinguishes "no permission" from "no tunnel
  yet". On a first install, where `cloudflared` is not running to be named,
  that check is inconclusive and says so rather than passing quietly.

Resolving the account for that second probe reads the zone, which is a
DNS-side grant. It is carried over from the DNS probe rather than re-derived,
and `CLOUDFLARE_ACCOUNT_ID` supplies it outright so an ingress token can carry
the account permission and nothing else.

### If a cluster has no tunnel

Set `networkMode: static-ip` on the Cluster claim. There is then no ingress to
program: the LoadBalancer routes by address, external-dns reads that address
off the Gateway and publishes it, and the Gateway carries no target annotation
because none is needed. Only the DNS credential is asked for —
`edge-ingress-cf-tunnel` does not apply to a cluster whose ingress is `none`.

This is the same DNS path a tunnel cluster uses. The difference is one
annotation, not a different mechanism.

---

## 4. Browser Security and Embedding

### 4.1 The front door: the session first, then the access check

A route behind a session carries one `SecurityPolicy` with two parts: `oidc`,
the zone's sign-in session, kept by Envoy's OAuth2 filter, and `extAuth`, the
bouncer, which asks OpenFGA whether this person may reach this host.

Envoy Gateway's own order runs `ext_authz` before the OAuth2 filter. This
platform reverses it, with `filterOrder` on the edge `EnvoyProxy`
(`kernel/manifests/gateway/chart`), and installer step A-05 does not report
the edge installed without it. The same `filterOrder` puts the per-address
rate limit ahead of both, so a client is counted before sign-in or the
bouncer does any work for it. The reason is that the bouncer must judge a
request by a token somebody has validated, and in Envoy Gateway's order there
is none yet: the session is cookies, the OAuth2 filter encrypts them, and a
bouncer that ran first could only wave through what it could not read.

With the OAuth2 filter first, per request on a session route:

| The request | What the OAuth2 filter does | What the bouncer sees |
|---|---|---|
| Valid session | Removes the client's `Authorization` header, sets it to the session's access token | The token. Verifies it, asks the relation, sets `x-gentian-*` |
| Session whose access token has run out, refresh token present | Fetches new tokens from the realm, then as above with the new token; the new cookies go out with the response | The new token |
| No session | Redirects the browser to the realm | Nothing: the request does not reach it |
| Session the realm has ended (a sign-out elsewhere, an administrator), so the refresh is refused | Passes the request on with the session's cookies and no token | No token. A page the person opened is signed in again; anything else gets `401` (below) |
| `/oauth2/callback` | Completes the code flow and redirects | Nothing |
| `/oauth2/logout` | Signs out (§4.2) | Nothing |

The bouncer refuses any request on a session route that reaches it without a
token it can verify, whatever its path. Nothing in the operator's policies
lets a request past the OAuth2 filter without a session — no
`passThroughAuthHeader`, no CORS or health path — and if something did, the
answer would be `401`. `denyRedirect` passes nothing: only a navigation is sent
to sign in, and every other request (`Sec-Fetch-Mode` other than `navigate`: a
fetch, an image, a script, a web manifest) stops at the filter with `401`. A
fetch cannot follow the redirect, and a favicon would start a login of its own
beside the person's. A login the filter starts stays valid for 30 minutes
(`csrfTokenTTL`), Keycloak's own login timeout, so a first sign-in that sets a
password or enrolls a second factor does not come back to a filter that has
dropped it. A callback the filter refuses anyway — a login page left open
longer than that — gets a page instead of the filter's bare "OAuth flow
failed.": it starts a new sign-in once, back to the page the person asked
for on the same host, and offers a link if that sign-in fails again within
two minutes (`responseOverride` on the session routes' BackendTrafficPolicy,
for Envoy-generated `401`s in `text/plain` only; the bouncer's refusals keep
their own page). A page whose session the realm has ended reaches the bouncer
with the filter's cookies and no token. The bouncer clears those cookies,
the ones of earlier policies on the host included, and sends the browser back
to the address it asked for on the same host. The filter then starts a sign-in,
which comes straight back while the realm still has a session for the person
and shows the login form otherwise. That happens only for a `GET` the browser
marks `Sec-Fetch-Mode: navigate`, and once per two minutes per host
(`gentian-edge-restart` cookie, never passed to a backend). A page that comes
back still without a session gets a page saying the session could not be
renewed, with a link that reloads the page; it never signs out, which would
end the realm's session too. The page for a person who lacks the access is
shown only for a `403`. A token whose realm's signing keys the bouncer cannot
fetch (Keycloak away) is answered `503`, not `401`: the session may well be
good, and a `503` is retried where a `401` ends it. A bouncer pod is ready only
once it holds the kernel realm's keys, so in a rollout the pods before it keep
answering while Keycloak restarts too. The one path of an app that takes no
session is not an exception written into a policy: it is a route of its own
that no policy names (below). A client cannot present a bearer of
its own on these routes: `forwardAccessToken` makes the filter drop the
incoming `Authorization` header before it writes its own. That includes an
app whose own page sends the app's API a bearer token of the app's: on an
ordinary entry the token does not arrive, and the app has to go by the
identity headers or by a session of its own. Command-line
clients do not come through the edge at all (`kubectl gentian` reaches the
director through the API server).

Two kinds of route keep the caller's own `Authorization` header. One is
Keycloak's administration console on `id.<kernelDomain>`, whose page calls the
Admin REST API with a token of its own. The other is an app's gateway entry
that declares `clientAuthorization: app` and that the tenant's perimeter
approver has approved (§7). On both, `forwardAccessToken` is off, so the
filter leaves the header as the browser sent it, and it hands the bouncer the
session's ID token in `x-gentian-id-token` (`forwardIDToken`), a header it
clears of anything the client sent before it sets it. The bouncer verifies
it as an ID token issued to the zone's client, asks the route's relation of
that person, and removes the ID-token header and the session's cookies
before the backend. It does not read the `Authorization` header and does not
remove it.

Keeping the header is not accepting it. The session is required on these
routes exactly as on every other: the filter still wants its own cookies on
every request and sends a request without them to sign in, whatever the
request carries in `Authorization`, because the one setting that would let a
bearer stand in for the session (`passThroughAuthHeader`) is set on no
policy. A request that reached the bouncer without the session's ID token
would be answered `401`. No token of the platform's reaches the app on such a
route.

A component has one policy for all its hosts. When one of them keeps the
header, the filter stops writing the edge's token into the header on all of
them; the bouncer's table then says per host whether the header is the app's
to keep (`keepClientToken`) or is still removed (`idTokenSession`). An entry
that forwards the edge's token (`forwardToken`) or asks for an exchanged one
(`exchangeToken`) and one that keeps the app's own cannot be in one profile:
the schema refuses it.

For up to about a minute after such an approval is given or withdrawn, the
policy and the bouncer's table can disagree, because they reach the Gateway
and the bouncer separately. In that window requests to that component are
refused with `401`; none is admitted that would not have been.

Identity headers (`x-gentian-subject`, `-realm`, `-session`, `-email`,
`-name`) are set by the bouncer on every request it allows, replacing
client-sent ones, and no request reaches a backend on a session route any
other way. The edge's access token goes on to a backend only where its
exposure says `forwardToken`, and then in the `Authorization` header. The
identity headers are not signed: a backend believes them because only the
Gateway's Envoy pods can reach it, which is a network rule
([security/design.md §2.13](../security/design.md)) and nothing in the request.

**What a backend receives of the session** is those headers, and that bearer
where it is forwarded. It does not receive the session's cookies. The OAuth2
filter decrypts the token cookies into the request it passes on, so without
more the backend would find the person's access token and ID token in its
`Cookie` header. On every request it allows on a session route the bouncer
therefore rewrites that header to the same cookies without the edge's, or
removes it when no other cookie is left:

- the two the zone's policy names, `gentian-<zone>-access` and
  `gentian-<zone>-id`, by exact name;
- the ones the filter names itself, by the fixed word each begins with:
  `RefreshToken-`, `OauthHMAC-`, `OauthExpires-`, `OauthNonce-`,
  `CodeVerifier-`, and `AccessToken-` and `IdToken-`, which the filter would
  use for the two token cookies if a policy did not name them. What follows
  the word is a hash of the policy's UID and, for the two that carry a sign-in
  in progress, an id of that sign-in; it changes when a policy is made again,
  so it is not stated.

The names reach the bouncer in the route table the operator writes
(`sessionCookies`, `sessionCookiePrefixes`); it guesses at none. An `ext_authz`
answer can replace a request header or remove it, not edit it, which is why
the whole header is rewritten. The app's own cookies are passed on as the
bouncer was shown them, in the same order. Two things follow from where the
bouncer stands. The OAuth2 filter has already rebuilt the header by then, one
`name=value` per cookie name, in no particular order. And the bouncer is shown
header values as UTF-8, so a cookie value that is not valid UTF-8 goes on with
the offending bytes replaced. The rewrite touches only the request to the
backend: the filter has read its cookies before the bouncer is asked, and
`Set-Cookie` on the way back is the filter's.

**A component is ready once the bouncer knows it.** The bouncer reads the
route table as a file mounted from the ConfigMap `bouncer-routes`, and refuses
a host the table it has loaded does not list. The kubelet brings a changed
ConfigMap to a pod on its next sync of that pod, which can be a minute later.
So the operator marks each of the bouncer's pods with the hash of the table
it wrote (`gentianos.io/route-table`), which has the kubelet sync the file at
once, and each replica says which table it decides by (`GET /table` on its
health port, open to the operator alone). A component with a route at the
edge is `Ready` only when every replica that answers has loaded the table
that lists its hosts; until then its condition says `EdgePending` and what is
waited for. A replica that cannot be asked holds nothing back: the rule that
opens the port is a kernel network policy, which the installer applies, so a
cluster that follows a release by itself has it only after an installer run.

**A token entry takes a token in place of the session.** A program with no
browser, such as an AI assistant on a person's computer, cannot hold the
session's cookies. A profile of `trustTier: platform` may declare one gateway
entry with `authMode: bearer` for it, on a `subDomain` of its own. That host
has a route with a `SecurityPolicy` of its own (`sp-<component>-token`) that
carries the bouncer and no sign-in filter, so nothing there redirects, reads
a cookie or replaces the `Authorization` header; every other route of the
component is as before, and `passThroughAuthHeader` is still set on no
policy. A host takes a token or has a session, never both.

The bouncer verifies the token on every request: signature, expiry, that it
is an access token of the tenant's own realm, that it is made out to the
entry's address (`aud` holds `https://<host>`) and that it names a session of
the realm, and then asks the route's relation of the person. A refusal is
`401` with `WWW-Authenticate: Bearer scope="openid", resource_metadata=...`,
never a redirect. The metadata document names the realm and the same scope
(`scopes_supported: ["openid"]`), so a program asks for that scope alone; a
program told none may ask for every scope of the realm, which the entry's
client refuses. The `Cookie` header is removed before the backend, the token is
left in `Authorization`, and the audit record names the program's client
beside the person. The session's own token is refused there, and a token
made out to the entry is refused at the director and at every app.

The realm issues such a token to one public client, `token-entry-<component>`,
which exists while the entry is served: authorization code with PKCE and the
person's consent, no other grant, no role of the person in the token, and a
sign-in through it ends after four hours (sooner where the profile's
`sessionMaxAge` is shorter). A program may ask for an offline token
(`offline_access`): it outlives the sign-in and ends after the realm's offline
idle timeout without use (30 days), or when the person removes the program's
access in their account (Applications) or an administrator revokes it. A tenant may make it last longer,
up to its own sign-in (`spec.tokenEntries.sessionMaxHours` on the Tenant),
which counts only where the Cluster claim allows tenants the choice
(`spec.tokenEntries.tenantsMayExtendSessions`, off by default). A program is sent back only to an
address the entry declares (`clientRedirectURIs`): an exact `https` address,
or a loopback address for a program on the person's computer. A program every
tenant serves on its own domain is declared with `${TENANT_DOMAIN}` as the
host or the end of it, which the platform replaces in the client and in what
the approver is shown. The perimeter
approver may approve further exact `https` addresses with the entry, for a
program that runs as a website under an address no profile can know, such as
one of the tenant's own apps: they are recorded with the approval, the client
accepts them while it is in force, and a waived approval adds none. Where to obtain
a token is published on the entry's host at
`/.well-known/oauth-protected-resource` (RFC 9728), answered by the Gateway
on a route that has no backend. The component behind the entry passes the
token on to no app. Where the entry names a component that exchanges
(`exchangedBy`, a profile that declares
`requires.services.vouching.exchange`), the entry's tokens name that
component's client, and it exchanges one at the realm for a token of the one
app it calls, by that app's scope `app-<profile>`: the realm holds one for
every app an exposure of which says `exchangeToken`, for every app an
installed bridge from the agents connects, and for every such bridge that
connects none. No other client can exchange them, and that component can
exchange no token that did not come in through such an entry.

A token entry is served once the tenant's perimeter approver approved it
(§7). A tenant may waive that approval for its token entries
(`spec.tokenEntries.approval: waived` on the Tenant), which counts only where
the Cluster claim allows tenants the choice
(`spec.tokenEntries.tenantsMayWaiveApproval`, off by default). The
component's `TokenEntry` condition says which of the two holds, or why the
entry is not served.

Routes without a session policy are unchanged and never ask the bouncer:
perimeter surfaces (a tenant's DMZ, the concierge), the identity provider's
realm endpoints on `id.<kernelDomain>`, and the redirects. Nobody checks the
caller of a perimeter surface at the edge: the proxy forwards for anyone, and
on an entry of `authMode: app` the app checks the credential it is passed
(§7). What
`id.<kernelDomain>` refuses is a route with `authorization: Deny`.

**The sign-in sidecar's answer path.** An app whose profile declares
`requires.services.identity.sidecar` has two more paths on its host
([iam.md §1.11](iam.md)):

| Path | Route | Session | Reaches |
|---|---|---|---|
| `/sso/login`, exactly | a rule of the app's own route | yes, and the bouncer's question | the sidecar, with the identity headers |
| each of the profile's `entryPaths`, exactly, GET | a rule of the app's own route | yes | nothing: a redirect to `/sso/login` |
| `/sso/acs`, exactly, POST | `<component>-<entry>-sso-acs`, on the same host and listener | **none** | the sidecar, with the identity headers removed |

`/sso/acs` has no session because the realm posts its answer there from
`id.<kernelDomain>`. For a tenant on a domain of its own that is another site,
and a browser sends `SameSite=Lax` cookies with no cross-site POST: behind the
session the OAuth2 filter would answer with a redirect to sign in and the
answer would be lost. The Gateway prefers the exact match over the app's `/`
prefix, so nothing else of the host is on that route; no `SecurityPolicy` names
it and the bouncer's table has no line for it. What guards it is the sidecar
([security/design.md §2.12](../security/design.md)). The route is written and removed by the
component reconciler with the sidecar.


**The redirect without a session.** A perimeter entry that publishes an
app's guest pages may name a gateway entry of the same profile and some of
its own paths (`redirectWithoutSession`): the app hands out links to those
pages on its own host, behind sign-in. While the entry is published, the
gateway entry's host has two more things for each such path
(`component_guest_redirect.go`):

| Request | Route | Session | Reaches |
|---|---|---|---|
| `GET` or `HEAD` of the path with a session cookie of the zone (the policy's two, or a `RefreshToken-` cookie) | a rule of the app's own route, with a `Cookie` header match | yes, and the bouncer's question | the app, as on `/` |
| `GET` or `HEAD` of the path without one | `<component>-<entry>-guests`, on the same host and listener | **none** | nothing: a `302` to the same path and query on the entry's host |

Gateway API ranks a match by its path, then its method, then its headers:
both rules name the methods so that the header decides, and both win over the
app's `/` by the longer path. Any other method of the path meets the app's
`/` and its session. The redirect leaves from an `oidc` entry only, goes only
to the entry's own host and only for paths it publishes; once the entry is
withdrawn or expires, both go.

### 4.2 Sign-in, sign-out and the session cookies

- **Cookies.** Per host, not per zone (no `cookieDomain`): `HttpOnly`,
  `Secure`, `SameSite=Lax`, token cookies encrypted by the filter. One sign-in
  at the realm covers every host of the zone; each host gets its own cookies
  on a silent round trip. They are the edge's alone: the bouncer takes them
  out of the request before the backend (§4.1).
- **Sign-out** is `GET /oauth2/logout` on any host of the zone. The filter
  deletes that host's cookies and redirects to the realm's end-session
  endpoint (read from the issuer's discovery document) with `id_token_hint`,
  `client_id` and `post_logout_redirect_uri=https://<host>/`. Keycloak ends
  the realm session without asking and returns the browser to the host's
  front page, which is behind the session and so shows the realm's sign-in.
  `https://<host>/` is registered on the zone's client for every host of the
  zone (`validPostLogoutRedirectUris`, `tenant-default.yaml`).
- `/oauth2/sign-out` is the older path. The bouncer answers it with a redirect
  to `/oauth2/logout`.
- **What ends a session.** Ending the realm session ends it everywhere: other
  hosts' cookies cannot be refreshed, so each stops within one access-token
  lifetime (five minutes in a tenant realm). A right withdrawn in OpenFGA is
  refused within about two seconds, the bouncer's poll of the change log; its
  cached allows live five minutes at most. The edge has no back-channel
  logout of its own, and no route for one: the realm tells an app of a
  sign-out inside the cluster, at the app's own Service or its sign-in
  sidecar's, where the app can be told at all ([iam.md §1.12](iam.md)). A
  session an app keeps that is not ended that way ends when the app ends it
  -- a sign-in sidecar's after an hour at most. The app is not reachable
  meanwhile, because the front door comes first.

### 4.3 Embedding

The desktop opens components in frames, so every component route carries a
frame policy, set at the edge and not by the component:

- remove upstream `X-Frame-Options`
- set `Content-Security-Policy: frame-ancestors 'self'` plus, by name, the
  desktop of the component's own tenant, the desktops of the tenants whose
  people sign in to it, and the component's own other hosts (a file store and
  the editor it embeds)

| Component of | May be framed by |
|---|---|
| A tenant, tenancy `multi` | `desktop.<tenant>.<kernelDomain>` (or `desktop.<its own domain>`) |
| The user tenant, tenancy `single` | `desktop.<kernelDomain>` |
| The platform tenant (`admin.platform.<kernelDomain>` or `cluster-admin.<kernelDomain>`, …) | `platform.<kernelDomain>` |
| The kernel's consoles (`argocd.`, `headlamp.`, Keycloak's administration) | `platform.<kernelDomain>` |

A tenant whose people sign in to another tenant
([identity-brokering.md](../guides/identity-brokering.md)) opens that tenant's
apps from its own desktop. Where both tenants declare the sign-in (the target
names the source in `spec.signInFrom`, the source names the target in
`spec.signInTo`), the source's desktop is a framer of every component of the
target too. The platform tenant is never such a source.

No wildcard, and the platform's desktop is not a framer of any tenant's
component: platform administrators do not open tenants' apps.

Framing also depends on the session cookie, which is `SameSite=Lax`: a framed
page gets its session only when the framing page is on the same site (the
same registrable domain). So:

- A desktop and its apps under one registrable domain work —
  `desktop.acme.example.org` framing `cloud.acme.example.org`, or a tenant's
  own domain throughout.
- A frame across sites does not: the framed app has no cookie, is sent to
  sign in, and the sign-in cannot complete in the frame.
- A cluster domain that is itself a public suffix makes every host a site of
  its own, and nothing can be framed. Use a domain below one.

Keycloak's realm endpoints on `id.<kernelDomain>` carry a separate policy:
they may be framed by the platform's desktop, each tenant's desktop, and the
hosts of a component that answers on more than one host, because such a
component may frame one of its hosts in another and the inner host's sign-in
then runs inside the outer one. No wildcard, and no other app host.

**A frame on a tenant's own domain.** The desktop shows an app in a frame.
The first time an app's address is opened, the frame is sent to the realm and
back for the edge's session (§4.1), and a second time when the app starts its
own sign-in. Both trips are silent only if the browser sends the realm's
cookie from inside the frame.

- Tenant under the cluster's domain: the desktop is
  `desktop.acme.example.org`, the app `files.acme.example.org`, the realm
  `id.example.org`. All three are one site. Every browser sends the cookie.
- Tenant on its own domain: the desktop is `desktop.acme.com`, the app
  `files.acme.com`, the realm still `id.example.org`. The desktop and the
  app are one site, so the edge's cookie works; but inside the frame the
  realm is a *third party*, a site other than the one in the address bar,
  and browsers restrict cookies for third parties.

What the browsers do with a third-party cookie in a frame, by default, and
what follows from each vendor's documented rule:

| Browser | Default | A framed sign-in on a tenant's own domain |
| --- | --- | --- |
| Chrome | Third-party cookies allowed, except in Incognito windows and where the person or their organization's policy blocks them | Works, except in those situations |
| Edge | Blocks third-party cookies only for sites on its list of trackers | Works, as long as the identity provider is not on such a list |
| Firefox | A separate cookie store per site in the address bar (Total Cookie Protection) | The realm's cookie from the desktop's sign-in is not visible in the frame; the realm shows its sign-in form inside the window |
| Safari | Blocks all third-party cookies | The realm cannot keep any cookie in the frame; its form appears and the sign-in cannot be completed there |
| Brave | Blocks third-party cookies and storage | As Safari |

Two mechanisms exist that could lift the restriction, and neither applies
here. The Storage Access API lets a framed page ask the browser for its
cookies; it needs a click inside the frame, in Safari also a prompt, and
Keycloak's pages do not call it. Partitioned cookies (CHIPS) are kept per site
in the address bar by design, so they cannot carry the desktop's sign-in into
the frame; Keycloak does not set them. The same trips made in a browser tab
of their own are not affected: there the realm is the page in the address
bar for a moment, which makes it a first party, and every browser sends its
cookie.

So on a tenant with its own domain, an app in a frame cannot be relied on to
sign in silently; opened in a new tab, it can. A cluster whose own domain is a
public suffix has the same problem for every tenant, which is the reason
above to use a domain below one.

A silent trip through the realm needs none of the frame policy above: the
realm answers such a trip with a redirect, not a page, and a redirect is not
subject to framing rules. The relaxation of the realm's frame headers matters
only when the realm has to show its form inside a frame, for example after
its session ran out while the desktop stayed open.

**A "continue" page in the middle.** Some apps do not start their sign-in on
a plain link: they show a page with a button first, as a protection against
other sites starting a sign-in behind the person's back. `django-allauth`
does this unless `SOCIALACCOUNT_LOGIN_ON_GET` is on, and Synapse shows a
"continue to your account" page unless the client's address is on its
`sso.client_whitelist`. Where such a page exists, a tile that points at the
sign-in address still costs a click; the profile's chart values are where the
setting that removes it belongs.

### 4.4 Versions

Envoy Gateway and its chart are pinned in `versions.yaml`. Envoy Gateway 1.9
is tested on Kubernetes 1.33 to 1.36, which makes **Kubernetes 1.33 the
minimum** for this release; pre-flight refuses an older cluster. The chart
installs the Gateway API v1.6.1 CRDs (experimental channel). A-05 applies the
chart's CRDs before the chart, because Helm does not upgrade CRDs.

The authenticated Gateway's wildcard listeners offer HTTP/2; the perimeter's
listeners offer HTTP/1.1. A published host is on the same certificate as the
wildcard listener of its tenant, or of the cluster, and Envoy Gateway offers
HTTP/1.1 alone on listeners whose certificates overlap unless a
ClientTrafficPolicy names the protocols. The operator writes that policy for
each wildcard listener and for no other.

A browser may reuse an HTTP/2 connection for any host its certificate names.
A request for a published host that arrives on a wildcard listener that way
is answered `421 Misdirected Request` (`misdirected.go`), and the browser
repeats it on a connection of its own, which reaches the perimeter's listener.
No connection to the perimeter is reused, so a host behind sign-in is never
asked for on a listener without a session.

cloudflared does not repeat a `421`, and it keeps one connection pool per
tunnel rule. On a tunnel cluster every host the perimeter publishes therefore
gets a rule of its own (`ensureKernelGatewayTunnelIngress`): its connections
are opened for that host and reach the perimeter's listener, instead of
riding a connection of the tenant's wildcard rule opened for a host behind
sign-in. cloudflared applies the first rule that matches, so the operator
keeps the tunnel's rules in order: rules for one host first, then wildcard
rules, then the catch-all (`orderTunnelIngress`).

---

## 5. Redirects and URL Control

The **kernel** apex -- the cluster's bare domain -- is the first thing anybody
typing the cluster's address meets, before any session. The concierge, a
component of the platform tenant, is published on it from that tenant's DMZ
(`tenant-platform-dmz`) on a listener of the perimeter Gateway, under either
tenancy mode. What a visitor gets there is the mode's
([iam.md §1.1a](iam.md)), and the kernel's routes are what differ
(`kernelFrontDoor` in `kernel_gateway_routes.go`):

| Host | `multi` | `single` |
|---|---|---|
| `<kernelDomain>/` | the concierge's form: asks for an e-mail address and sends the browser to its workspace's desktop | `302` to the user tenant's desktop, `https://desktop.<kernelDomain>/` (`desktop.<custom domain>` when a `TenantDomain` binds one) |
| `<kernelDomain>/branding/` | the cluster's brand, served by the concierge | the same |
| `www.<kernelDomain>` | `302` to the bare domain | `302` to the user tenant's desktop |
| `desktop.<kernelDomain>` | `302` to the bare domain (`kernel-desktop-redirect`) | the user tenant's desktop itself, routed by its component |
| `platform.<kernelDomain>` | the platform admin's desktop | the same |

**A website on the main address.** One tenant may put a public website on
the bare domain: the user tenant of a single-tenancy cluster, or the tenant
the Cluster claim names for it (`mainAddress.tenant`), under either mode. On
a single-tenancy cluster the main address then behaves like this:

| Address | no website | website approved, its proxy not up yet | website serving |
|---|---|---|---|
| `<kernelDomain>/` | `302` to the desktop | `302` to the desktop | the website |
| `<kernelDomain>/<any other path>` | the concierge (`404`) | the website's route (answers once the proxy is up) | the website |
| `<kernelDomain>/sign-in` and below | `302` to the desktop | the same | the same |
| `<kernelDomain>/branding/` | the concierge | the same | the same |
| `<kernelDomain>/.well-known/acme-challenge/`, `/.well-known/pki-validation/` | the concierge (`404`) | the same | the same |
| `www.<kernelDomain>` | `302` to the desktop | `302` to the desktop | `302` to the bare domain, path kept |
| `desktop.`, `admin.`, `platform.`, `id.<kernelDomain>` | unchanged | unchanged | unchanged |

The bare domain is the website's one name; `www` redirects to it, as `www`
redirects everywhere on this platform. Sign-in does not move: the desktop is
at `desktop.<kernelDomain>`, and `https://<kernelDomain>/sign-in` always leads
there, whatever the website does.

A multi-tenancy cluster that names no tenant is not affected: its main
address stays the sign-in form. Where it names one, the website takes the
front page the way it does above, with two differences. `/sign-in` is not
sent to a desktop, since there is no one desktop to send it to: the sign-in
form keeps that path, and `https://<kernelDomain>/sign-in` is where it is
asked who is asking. And the kernel has no redirect to fall back on while
the website's proxy comes up, so the front page does not answer for the few
seconds between the approval and the proxy's first ready pod. The named
tenant may be on a domain of its own: its website still answers on the bare
domain, with the cluster's certificate.

*Who may.* Three things must all be true (`main_address.go`):

1. The profile's entry is a perimeter one with `apex: true`. The author says
   the surface is a website for a bare domain.
2. The tenant's perimeter approver published it **and** said `apex: true` on
   the request (`can_expose`, the same relation as every published surface).
   The entry is in the exposure registry with its owner, publish date and
   review date, marked `apex: true`.
3. The tenant has the main address as its bare name: the cluster
   administrator names it (`mainAddress.tenant`), or, where nobody is named,
   it is the user tenant of a single-tenancy cluster on the cluster's own
   domain. It has been Ready since it was made or last woken (condition
   `Established`), and no other surface holds the address. A change of the
   tenant that takes it back to `Provisioning` leaves the website where it
   is. Every other
   tenant's apex entry takes the tenant's own bare name instead (below).

*The rule, and the acknowledgement.* A website goes on the main address only
if the organization itself controls every script it runs: no third-party
scripts, no pages uploaded by users. A script on the bare domain can set
cookies that the browser also sends to `desktop.`, `admin.`, `platform.` and
`id.<kernelDomain>`; it cannot read a session, but it can stop people from
signing in and can sign a person in to an account its author chose
([security/design.md §2.14](../security/design.md)). The platform cannot check what a site
loads, so the approver is told and says so: the director refuses a request
with `apex: true` (`400`, with the warning) until it also carries
`"acknowledgeMainAddressRule": true`, on the first publication and on every
review. The registry entry records who acknowledged and when
(`apexAcknowledgedBy`, `apexAcknowledgedAt`). The operator publishes by
`apex` alone, so an entry approved with no acknowledgement
keeps serving and is asked at its next review.

*What the approver sees.* The director's read of a tenant's registry
(`GET /v1/tenants/{t}/exposures`, `can_view`) also lists every perimeter
entry an installed app declares, approved or not, with the address it is
published at, its paths, its `authMode` and its kind, and with them every
entry behind sign-in that asks to keep the app's own `Authorization` header
(§7). The address is resolved by the
function the operator publishes it with (`internal/addresses`). An approval
of an app that is not installed in the tenant, or of an entry its profile
does not declare for the perimeter, is refused (`422`) and nothing is
committed. So is an approval whose `apex` is not the entry's: `apex: true`
for an entry the profile does not declare for the main address, or no `apex`
for one it does. The operator would publish nothing for either. An entry
recorded that way earlier stays, is listed without an address, can be
withdrawn, and is renewed only with the setting the entry has.

One surface holds the main address at a time, as one holds each tenant's
bare name. The director refuses a second request with `409` and names the
holder. If two entries reach the cluster
anyway, the one published first keeps the address. The component's
`MainAddress` condition says which case applies (`Published`, `NotRequested`,
`NotTheMainAddressTenant`, `NoBareName`, `Expired`, `ReservedPath`,
`TenantNotReady`, `HeldByAnother`, `NotAMainAddressEntry`).

*The platform's paths.* The website can never answer these:

| Path | Why the platform keeps it |
|---|---|
| `/branding/` | the consoles load the cluster's brand from here |
| `/sign-in` and everything below | must always lead to sign-in |
| `/.well-known/acme-challenge/` | answering it proves control of the domain to a certificate authority; a website that could answer it could get a certificate for the cluster's address |
| `/.well-known/pki-validation/` | the same, for authorities that use this path |

Everything else under `/.well-known/` is the website's (a Matrix delegation,
`security.txt`). `/oauth2/` is not on this host: no session lives here.

They are kept twice. At the Gateway each reserved path is a longer match than
the website's route, so it wins (Envoy Gateway orders Exact, then regular
expression, then prefix, longer first). And the website's own proxy answers
`404` for them, so even a moment of mixed routes cannot hand them over. A
profile that declares a path inside a reserved one is not published at all
(`ReservedPath`).

*How the routes change.* Three writers ask one function, `mainAddressHolder`,
so they agree:

- The website's component writes its route in `tenant-user-dmz`, on the
  perimeter Gateway's listener for the bare domain. No `ReferenceGrant` is
  needed: the route's backend is its own proxy in the same namespace.
- The concierge's route steps back from the whole host to the platform's
  paths (`/branding/` and the two `/.well-known/` paths). Otherwise two routes
  would match `/` equally and their age would decide.
- The kernel's redirect drops the front page and keeps `/sign-in`, once the
  website's proxy has a pod that answers. Until then the front page still
  leads to the desktop, so the main address never shows an error while a
  website is coming up.

Withdrawing the exposure (or its expiry) undoes all three on the next
reconcile after Argo CD applies the commit: usually within a minute or two.
The main address is then what it was.

On a single-tenancy cluster the redirect of the bare domain is two routes for
the two listeners the name can arrive on. `kernel-apex-perimeter-redirect`
attaches to the perimeter's listener for the bare domain and matches only `/`
and `/sign-in`: both are more specific than the concierge's whole-host route
on the same listener, so a person is sent on, and `/branding/` -- which every
desktop loads the cluster's brand from -- is still the concierge's.
`kernel-apex-redirect` is the same redirect on `https-wildcard`, for a cluster
where nothing is published on the bare domain. Both exist only once the user
tenant has been Ready; until then the bare domain shows the concierge's form. A
browser sent to a name that is not published yet remembers that it is missing.

Nothing is forwarded by the page. The `concierge-lookup` ConfigMap the
operator keeps in the platform tenant's namespace holds one file per custom
domain and nothing else; there is no `_single.json`.

A **tenant** apex -- the bare name of its zone or of a domain of its own --
is the tenant's. A website of the tenant's may take it under the same three
conditions as the main address, with the tenant's own perimeter approver
deciding and acknowledging the same rule; only the main address is the
cluster administrator's to give. The director refuses `apex: true` only where
the tenant has no bare name: the platform tenant, and a tenant on the
cluster's own domain that the cluster does not name. The website's route goes
on the perimeter's listener for the bare name, and the tenant's apex route
moves to that listener. Once the website's proxy serves, the apex route keeps
`/sign-in` alone, to the tenant's desktop; the website's proxy refuses the
platform's other paths, as on the main address. Until then, and without such
a website, the bare name redirects, path and query kept, to the first of:

1. the home the tenant set for sign-up (`spec.signUp.home`), a choice;
2. `www.<effectiveDomain>`, when the tenant publishes a public site there
   whose approval has not expired: whoever types the bare name is looking
   for the organization, not for its sign-in;
3. `https://desktop.<effectiveDomain>/`.

Two tenants have none: the platform tenant, whose apex is its desktop, and
the user tenant of a single-tenancy cluster, whose apex is the cluster's
until a domain of its own is bound to it.

The bare name of a **domain of the tenant's own** is served on the perimeter
Gateway, on a listener for exactly that name with a certificate that names it
alone (`tenant-<name>-apex`, issued like the wildcard). The cluster's
catch-all listener would answer it with the cluster's certificate, which does
not name it. A zone under the cluster's domain needs no certificate of its
own: the cluster's names `<tenant>.<kernelDomain>`. It gets a perimeter
listener for its bare name only while a website holds it.

Application-specific redirects and rewrites are expressed with Gateway API route
filters or Envoy extension policies where advanced behavior is needed.

---

## 6. Tenant Isolation at the Edge

Tenant isolation is preserved in four layers:

1. **Namespace-scoped HTTPRoutes** for ownership boundaries: a route lives with
   the backend it fronts, and a tenant may only create routes in its own
   namespace.
2. **Tenant-scoped TLS secrets** for certificate separation, exposed to the
   Gateway one Secret at a time by per-tenant ReferenceGrants.
3. **NetworkPolicies** allowing ingress to tenant workloads from the edge
   namespace -- from its Envoy pods alone where the kernel's network rules are
   on ([security/design.md §2.13](../security/design.md)) -- and egress to the edge namespace
   for an app that declared `identity`, so the identity provider's public
   name, which the pod's host table answers with the edge's address inside
   the cluster (§10), reaches the programmed edge routes
   ([security/design.md §2.6](../security/design.md)).
4. **Identity and token exchange controls** at app/service layers via
   IntegrationBindings and OIDC policy.

No tenant route may target backends in another tenant namespace unless explicitly
allowed by policy resources.

---

## 7. App Catalog Contract

A profile declares each entry point under `expose[]` (`ExposureSpec`): a
name, a `surface` (`gateway`, behind the zone's session; `perimeter`, with
none; or `inside`, with none and reachable from the cluster's own pods
alone), a mandatory `authMode` (`oidc`, or `bearer` for a token entry, on the
gateway; `none` or `app` on the perimeter; `app` inside), the host label (`subDomain`, else the
component's name; `apex` for the bare domain, §5), `paths` and `denyPaths`,
and the backend Service and port. It has no field for a timeout, a body size
or a rate: those are the platform's.

The platform renders this into HTTPRoute and policy resources, so profiles
stay controller-agnostic and do not encode implementation-specific
annotation keys.

**A perimeter entry is published only once it is approved.** Declaring it is
a request. Whoever holds `can_expose` on the tenant approves it: the
tenant's perimeter approver, an administrator of the tenant the cluster's
administrator names on the Cluster claim; the cluster's perimeter approver, a
person of the platform tenant named the same way; and the cluster's
administrator, in a tenant its cluster operates (`operated_by`;
[security/design.md §2.14](../security/design.md)). The director commits it to the tenant's registry in git with its owner, its
publish date and its review date; the operator then gives it a proxy in the
tenant's DMZ, a listener for exactly its host and a route (§2.1).

| | Command line | Director |
| --- | --- | --- |
| What the tenant's apps ask for, and what is approved | `kubectl gentian exposures requests --tenant <t>` | `GET /v1/tenants/{t}/exposures`, `entries[]`: state (`requested`, `approved`, `reviewDue`, `expired`, `unmatched`), `kind` and `kindLabel`, address, paths, `authMode`, and in the director's words what approving allows (`access`) and the limit that applies (`rateLimit`) |
| What is approved | `kubectl gentian exposures list --tenant <t>` | the same read: `live`, `reviewDue`, `expired`, each entry with its `kind`; `kinds` gives the words for each |
| Approve, or review again | `kubectl gentian exposures approve <app-instance> <entry> --tenant <t> [--expires <date>] [--reason <text>]` | `PUT /v1/tenants/{t}/exposures/{inst}/{name}` |
| Withdraw | `kubectl gentian exposures withdraw <app-instance> <entry> --tenant <t>` | `DELETE` on the same path |

The administration console shows the same list per app, with Approve, Review
and Withdraw for whoever may. An approval of an app that is not installed, of
an entry its profile does not declare for the perimeter, or with a
main-address setting that is not the entry's, is refused (`422`) and nothing
is committed (§5). The read is from git: it says where an entry will answer,
not whether it answers yet.

**Eight kinds of entry take an approval**, and the registry records which
one was approved (`kind`):

| Kind | Declared as | Once approved |
| --- | --- | --- |
| `public` | `surface: perimeter`, `authMode: none` | The declared paths are published for anyone. No credential reaches the app |
| `publicAppCredential` | `surface: perimeter`, `authMode: app` | The declared paths are published for anyone, and the caller's `Authorization` header is passed to the app as sent. The app alone checks it; the platform does not know who calls |
| `publicAppSignIn` | `surface: perimeter`, `authMode: app`, `signInCookies` | As `publicAppCredential`, and on the paths of the app's own browser sign-in the cookies it names pass to the app and its `Set-Cookie` back to the browser. The approval records the cookies and paths; the proxy passes those the entry names that were approved, so a profile narrows them on its own and widening them takes a new approval |
| `publicAppSession` | `surface: perimeter`, `authMode: none`, `signInCookies` | As `public`, and on the paths the entry names the app's own cookies of a guest's session pass to the app and its `Set-Cookie` back to the browser. No credential reaches the app. The approval records the cookies and paths, as for `publicAppSignIn` |
| `insideAppCredential` | `surface: inside`, `authMode: app` | Nothing is published on the internet. The declared paths answer pods of this cluster alone, as on `publicAppCredential` otherwise (below) |
| `signInAppAuthorization` | `surface: gateway`, `authMode: oidc`, `clientAuthorization: app` | Nothing is published. Behind sign-in, the `Authorization` header is left as the app's own page sent it (§4.1) |
| `tokenEntry` | `surface: gateway`, `authMode: bearer` | Nothing is published. On a host of its own, a program reaches the component as a person, with a token of the tenant's realm made out to that host (§4.1). The approval covers the addresses a program may be sent back to after sign-in |
| `bridgeWay` | a bridge's way to `outside` that its own pods serve: from `apps`, or from `agents` with an `endpoint` | Nothing is published and the way has no address. The apps granted the way's contract, or the tenant's agents, may call the bridge, which asks the outside for them ([bridges.md §4.5](bridges.md#45-ways-to-the-outside-through-the-bridges-own-pods)) |

An approval holds for the kind it was given for. If the app's catalog
entry later declares another kind, the platform does nothing for the entry
— a public address is taken down, a kept header is removed again — and the
read lists it as `requested` with the earlier approval beside it, until it
is approved as what it is now. An approval request may name the kind the
approver was shown (`"kind"` in the body, which the command line and the
console send); the director refuses it with `409` if the entry declares
another. Before a `signInAppAuthorization` entry is approved it is served like any
other behind sign-in, and the Component's `ClientAuthorization` condition
says that the app's own calls will fail until then.

**What a published entry is held to.** The proxy forwards the declared paths
and nothing else, lets a path through only if it has one reading, removes
every identity header and `Cookie` on the way in and `Set-Cookie` on the way
out (except the named cookies on the named paths of a `publicAppSignIn` or
`publicAppSession` entry), removes `Authorization` unless the entry was approved as
`publicAppCredential` or `publicAppSignIn`, and limits each client address: 10 MB a body,
20 requests a second with 200 more at once, 100 at a time — and 5 a second,
50 more at once, 20 at a time on an entry that passes the credential,
because every request to it may be a guess at a password. The numbers are
the cluster administrator's to change and no profile's. Sign-in posts are
limited at the Gateway, 60 a minute for each client address. The full list,
and whose address is counted: [security/design.md §2.14](../security/design.md).

**It checks no caller.** On an entry of `authMode: app` the credential in
`Authorization` reaches the app and the app checks it; the approver is told
that the platform does not know or check who calls, and that an app password
or token of a person removed from the tenant keeps working until the app
itself revokes it. A client that needs the app's cookies on a public address
does not work: cookies pass in neither direction. `jwt`, `bearer`, `basic`
and `signature` name a check at the edge that nothing makes; the schema
refuses them on a perimeter entry.

**An entry inside the cluster.** An inside entry (`surface: inside`,
`authMode: app`, a `subDomain` of its own) is a perimeter entry the internet
cannot reach. It is
declared, approved per install with an expiry, and served by the same
publishing proxy in the tenant's DMZ, forwarding only the declared paths;
the app checks the caller's `Authorization` header. Its route attaches to
the `inside` Gateway in the edge namespace, of a class of its own
(`gentian-envoy-inside`) whose Envoy Service is `ClusterIP`: it has no
public address. No public DNS record names its host: the route tells
external-dns to leave it out, and only the cluster's DNS answers it, with
that Service's address (§10). A component reaches the host only once it was
granted the host as egress: its network rule then opens that fleet's pods,
and the DMZ proxy admits that fleet and not the edge. An inside entry is
never on a bare name and has no alias. The approval read marks it
`insideOnly`, with `publicAddress` false. The `inside` Gateway exists while
at least one inside entry is approved, with one listener per inside host;
its class is installed by installer step A-05
([install-steps.md](../reference/install-steps.md)).

**An alias: a second address directly under the cluster's domain.** A
published entry answers at `<label>.<the tenant's domain>`. The cluster's
administrator may give it one more name, one label directly under the
cluster's own domain: `statistics.<kernelDomain>` for an entry that answers
at `statistics.<tenant>.<kernelDomain>`. It is for an address that other
parties are told and that should not name the tenant behind it.

| | |
| --- | --- |
| Set or change | `kubectl gentian exposures alias <app-instance> <entry> --tenant <t> --host <name>.<kernelDomain>` |
| Remove | `kubectl gentian exposures alias <app-instance> <entry> --tenant <t> --remove` |
| Routes | `PUT` and `DELETE /v1/clusters/{c}/tenants/{t}/exposures/{inst}/{name}/alias`, `can_configure` on the cluster |

A name under the cluster's domain is the cluster's to give, so the tenant's
approver cannot set one and an approval cannot carry one. It adds nothing to
what is public: the approver publishes the entry first, and the alias is the
same proxy, the same paths and the same limits at a second name. The app is
passed the name it was asked for.

The director refuses, before anything is committed:

- a host that is not one label directly under the cluster's domain, and any
  label of the two reserved lists above (`422`);
- any alias on a single-tenancy cluster, where the user tenant's addresses
  are at that level already (`422`);
- an entry on the cluster's main address (`422`);
- a label a tenant is named -- `<name>.<kernelDomain>` is that tenant's own
  address -- and one another entry holds as its alias (`409`);
- an entry the approver has not published, whose approval has expired, or
  that is behind sign-in and has no public address (`409`).

The same holds the other way: a tenant is not created under a name an alias
holds (`409`), by the form or from a bundle.

The alias is recorded on the entry's approval (`alias`, with who set it and
when). An approver's review keeps it; withdrawing the entry takes it away.
The operator asks the same rule again where it publishes
(`addresses.AliasHost`), so an alias written by hand that the director would
have refused publishes nothing, and of two entries carrying one alias only
the one given it first answers there. An honored alias gets a listener of
its own on the perimeter Gateway with the cluster's certificate, which
names every label under the cluster's domain, and is a second parent and
hostname of the entry's route. On a tunneled cluster it is added to the
tunnel's rules and to the cluster's DNS record set; elsewhere the record
follows from the route. Where the platform does not publish the cluster's
records, the record is the administrator's to make.

---

## 8. Operations and Day-2

### 8.1 Observability

Operational visibility is provided by:

- Gateway and HTTPRoute status conditions (`Accepted`, `Programmed`, `ResolvedRefs`)
- Envoy access logs and metrics
- cert-manager certificate readiness
- tenant conditions in `Tenant.status.conditions`

### 8.2 Failure domains

Edge failures are scoped by resource layer:

- Route errors are isolated to the affected HTTPRoutes.
- A listener that fails to program — most often an unissued certificate — takes
  down the hostnames on that listener only; the Gateway keeps serving the rest.
- Gateway-level failures affect every external endpoint, so Gateway changes are
  reconciled as whole-object updates and validated through
  `Gateway.status.listeners`.

### 8.3 Drift and reconciliation

All Gateway API and policy resources are continuously reconciled by Gentian OS
controllers and managed declaratively in GitOps flows.

---

## 9. Security Posture

The edge plane enforces:

- TLS everywhere for external entry points
- explicit embedding policy instead of implicit browser behavior
- per-tenant hostname and certificate ownership, with cross-namespace
  certificate access granted explicitly per tenant
- least-privilege cross-namespace references
- auditable, declarative edge policy

This makes routing and browser-facing security controls consistent across kernel
services and tenant applications.

---

## 10. Public names inside the cluster

The platform does not edit the cluster's DNS. A pod reaches what the cluster
serves in one of two ways.

**By a Service's name, where the platform configures the client.** The edge's
sign-in policy, the kernel's own programs, the model gateway's console and
Keycloak reading another realm's keys call the identity provider at its
Service; the operator hands its mail to Postfix's Service. The issuer in a
token and every address a browser is sent to stay the public name.

**By the public name, where the program must dial it.** An app that discovers
its identity provider at the issuer, or submits mail to
`submission.<kernelDomain>` and checks the certificate against that name,
dials the public name. Such a pod carries the name in its host table
(`hostAliases`), at the address of one of the platform's own Services:

| Service | Namespace | In front of | Names |
| --- | --- | --- | --- |
| `in-edge` | the edge namespace | the edge's Envoy pods | `id.<kernelDomain>`, the hosts of the tenant's token entries, and a granted host the edge serves |
| `in-inside` | the edge namespace | the inside Gateway's Envoy pods (class `gentian-envoy-inside`) | a granted host of an inside entry (§7) |
| `in-submission` | the mail namespace | Postfix | `submission.<kernelDomain>` |

Each is a ClusterIP Service labeled `gentianos.io/way-in`. The installer
creates it before anything is installed and nothing deletes it, so its
address does not change for the life of the cluster; the operator keeps its
selector and ports the same as the Service it stands in front of, which a
chart or a controller may replace.

A tenant's component gets its entries from its profile: the issuer's name
where it signs people in itself, and with it the hosts of the token entries
served in its tenant (§4.1), so that it can connect to one; the submission name where it declared
`mail.smtp`, and each granted host the cluster serves itself
([edge.md](../guides/edge.md)). While a Service it needs has no address the
Component waits with `WayInPending`. A kernel component gets them from the
values the installer renders its chart with. A pod with no entry for a name
resolves it as the rest of the internet does, and the tenant's NetworkPolicy
decides whether it may go there.

cert-manager checks a DNS-01 challenge record against the resolvers in the
Cluster claim's `certificates.dns01RecursiveNameservers`: the cluster's DNS
by default (`cluster`), or the resolvers named there, which the installer
passes with `--dns01-recursive-nameservers-only`. A-05 reconciles those flags
on an existing Helm release as well as a new one.

---

## 11. Two policy domains on one fleet

The cluster has one external address (`networkMode: static-ip`) or one
tunnel (`tunnel`), and every hostname resolves to it. §2.1 records why that
forces one Envoy deployment: two Gateway Services contend for the address and
TLS handshakes fail on whichever loses. So the two Gateways are two **policy
domains** served by one Envoy fleet, not two fleets:

| Gateway | Serves | Policy | Backends |
| --- | --- | --- | --- |
| `authenticated` | every `surface: gateway` entry | the zone's session (§4.1), then the bouncer: may this person reach this app | services in `tenant-<t>`, `tenant-platform`, and the kernel's own consoles |
| `perimeter` | the realm endpoints of the identity provider, the ACME path and the `https` redirect on port 80, and each published host on a listener of its own | no session; the entry's `authMode`; the publishing proxy's limits per client address ([security/design.md §2.14](../security/design.md)) | publishing proxies in `tenant-<t>-dmz`; the identity provider |

In Gateway API terms: two `Gateway` objects in `kernel-edge`, with Envoy
Gateway's `mergeGateways`, so they share the one deployment and address.
Listener uniqueness is then class-wide, which gives the split its shape: a
published host is a listener on the `perimeter` Gateway naming that host
exactly, and the exact name is the more specific match, so that one host
leaves the session and the rest of the zone stays behind it (§2.1). Both
Gateways are kernel resources the operator writes from the Cluster claim; a
tenant owns `HTTPRoute`s, never a `Gateway`.

The compromise this leaves -- one Envoy process serving both -- is bounded by
Envoy's own model: a policy attaches to a route, and the route to a DMZ proxy
has no session, no ext-auth and no reach beyond one backend. What does not
pass this fleet at all: mail, whose TCP proxy in `system-mail-dmz` has a load
balancer of its own ([mail.md](mail.md)), and real-time media, whose TURN edge
has one too ([networking.md §7](networking.md)). A TCP listener on the shared
fleet has no limit per client address and would open a path from the edge
namespace to those servers. Tunnel mode changes nothing above for HTTP:
cloudflared publishes hostnames to the same Envoy Service. It carries no TCP
and no UDP, so a cluster behind a tunnel has no inbound mail and no TURN.
The `inside` Gateway of inside entries (§7) is on neither: it is of a class
and a fleet of its own, with a cluster-internal address only.

### 11.1 Route classes

Nothing is routable without a class. A hostname with no entry behind it
answers 404 at the listener.

| Class | Hostname | Entry | L1 | L2 | Backend |
| --- | --- | --- | --- | --- | --- |
| Tenant app, browser | `<app>.<effectiveDomain>` | `surface: gateway`, `authMode: oidc` | tenant-realm session | `can_use` on the app: the same relation the desktop's tiles resolve, so the route cannot be more open than the tile | the app in `tenant-<t>` |
| Token entry | `<subDomain>.<effectiveDomain>` | `surface: gateway`, `authMode: bearer`, `trustTier: platform`, once approved | a tenant-realm access token made out to the host, verified by the bouncer | `can_use` on the app, or `can_enter` on the tenant for a component with `launch: none` | the component in `tenant-<t>`; `/.well-known/oauth-protected-resource` is answered by the Gateway |
| Tenant desktop | `desktop.<effectiveDomain>` | `oidc`, `forwardToken` | tenant-realm session | `can_enter` on the tenant: members and administrators both reach the desktop; which tiles they see is `can_launch` per app, answered by the director | the desktop in `tenant-<t>` |
| Tenant administration console | `admin.<effectiveDomain>` | `oidc`, `forwardToken` | tenant-realm session | as the desktop's | the console in `tenant-<t>`; a relay to the director with the person's token |
| Platform desktop and console | `platform.<kernelDomain>`, `admin.platform.<kernelDomain>` | `oidc` | **kernel**-realm session | `can_enter` on `tenant:platform` | the platform tenant's desktop and console in `tenant-platform` (AD-10), on the `*.platform.<kernelDomain>` listener with a wildcard of its own |
| The user tenant of a single-tenancy cluster | `desktop.<kernelDomain>`, `admin.<kernelDomain>`, `<app>.<kernelDomain>` | `oidc` | session in realm `user` | as a tenant's | components in `tenant-user`, on the catch-all listener and the cluster's own certificate; the kernel's own labels at that level are refused to it (`HostReserved`, §3.1) |
| Kernel console | `argocd.<kernelDomain>`, `headlamp.<kernelDomain>`, Keycloak's administration at `id.<kernelDomain>/auth/admin/*` | `oidc` | **kernel**-realm session | `can_configure`; `can_open_kernel_tools` for Headlamp | the tool in its `kernel-*` namespace. "Hidden" means behind a session with a platform role, not an internal hostname: the tool's own login is the second factor |
| Identity provider | `id.<kernelDomain>` | none: it *is* the issuer | -- | -- | Keycloak in `kernel-authentication`, on the `perimeter` Gateway: `/auth/realms/*` and `/auth/resources/*` only; `/auth/realms/master/*` refused by a route of its own; the realm's brute-force detection and the sign-in post limit at L0 |
| Published entry | `<label>.<effectiveDomain>`, the bare domain (`apex`, §5), or an alias under the cluster's domain (§7) | `surface: perimeter`, `authMode: none` or `app`, once approved | -- | -- | the publishing proxy in `tenant-<t>-dmz`, on a listener for exactly that host. `jwt`, `bearer`, `basic` and `signature` are refused on a perimeter entry by the schema |
| ACME HTTP-01 | any host, `/.well-known/acme-challenge/*`, port 80 | none | -- | -- | cert-manager's solver in `kernel-edge`; with the realm endpoints, one of exactly two kernel-owned surfaces without a session |

A gateway entry is behind the zone's session (`authMode: oidc`) or, for a
profile of platform trust, takes a token of the tenant's realm on a host of
its own (`authMode: bearer`, §4.1); the schema admits nothing else there. What needs no session is a perimeter surface. A `SecurityPolicy` attaches per `HTTPRoute`, and a
component has one policy for all its hosts (§4.1).

**Keycloak's administration console shares the issuer's hostname**, and this
is not a preference. With `KC_HOSTNAME` and `KC_HOSTNAME_ADMIN` set to
different names, the console obtains a token stamped with the issuer's
hostname and then calls the Admin REST API on the admin hostname, where
Keycloak refuses it with 401 and the console never finishes loading; a new
browser tab fails in exactly the same way as a frame. So `id.<kernelDomain>`
carries two classes of route on one hostname, the one place where that
happens, and the path allowlist is what keeps it honest: `/auth/realms/*` and
`/auth/resources/*` public on the `perimeter` Gateway, `/auth/admin/*` behind
the kernel-realm session and `can_configure`, `/auth/realms/master/*` refused.
Each is one route with one policy.

**An app being restored is held back.** While a `TenantRestore` names an app
in `status.heldBack` and has not ended, each route of the app -- its entries,
its sign-in sidecar's and its published surfaces -- keeps its host, matches,
policy and annotations, and every rule answers `503` with `Retry-After` from
the `restore-hold` `HTTPRouteFilter` in the route's namespace instead of a
backend; the rules it had are kept on the route
(`gentianos.io/restore-held-rules`). L1 and L2 still run first. No kernel
route, no other component's and no other tenant's is touched, and the ACME
solver's routes are cert-manager's own ([operations.md §9.4](operations.md)).
The same hold keeps back an app that was moved to another build while its
tenant slept, from the wake until the move has ended
([versioning.md §4.4](versioning.md)).

### 11.2 Worked example: a public website on a tenant's own domain

Tenant `acme`, bound to `acme.com` (§3), installs an app whose profile
declares a perimeter entry `website` with `subDomain: www`, `authMode: none`,
the paths a visitor may reach -- say `/`, `/shop` and `/blog` -- and the
paths nobody may, such as `/web`, `/xmlrpc` and `/jsonrpc`.

| Piece | Declared | Derived by the operator |
| --- | --- | --- |
| The site | the profile's entry; the tenant's perimeter approver publishes it (`can_expose`), with owner, publish date and review date in the registry | a listener `perimeter-www-acme-com` on the `perimeter` Gateway for exactly `www.acme.com`, with the tenant's wildcard certificate (`*.acme.com`, issued by DNS-01 with the zone listed in `certificates.dnsZones`); a proxy in `tenant-acme-dmz` forwarding the declared prefixes by whole segments, 404 for the denied paths and everything else, every identity header and cookie removed ([security/design.md §2.14](../security/design.md)); an `HTTPRoute` in the DMZ pinned to that listener |
| DNS | the zone is the tenant's; where external-dns's credential covers it the record follows from the route, otherwise the tenant creates `www.acme.com` pointing at the cluster's address | nothing further |
| Editing | nothing new: editors use the app's host behind sign-in, `erp.acme.com` (`surface: gateway`, `authMode: oidc`), and the app's editor switches to the public site | no backend path is reachable anonymously on either host |
| A customer login on the site | a second entry, if the author declares one and the approver publishes it, with the app's own sign-in paths under `authMode: none` or `app`: a declared choice, off until approved | the same proxy, a wider allowlist |

Under `www` on a tenant's own domain no reserved name is taken: `www` is the
kernel's only where the tenant's domain is the cluster's (§3.1). The whole
host `www.acme.com` leaves the session: an exact-hostname listener is
preferred over the zone's wildcard, so the app's paths behind sign-in stay on
their own host and are not declared on this one.
