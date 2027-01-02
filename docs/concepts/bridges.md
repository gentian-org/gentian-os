---
audience: architect, app-author
type: concept
---

# Bridges

**Companion to:** [app-catalog.md §13](app-catalog.md#13-the-component-model-kinds-classes-and-axes)

---

## 1. What a bridge is

A bridge connects, for a person or for the tenant, across the boundary of the
browser's session, in either direction. A file sync program on a laptop, a
calendar program, an agent that works while the person is away: none of them
holds the session a person has in the browser, and each needs a way to an app
of the tenant, or out of it, that the platform checks.

A bridge is a component of class `bridge`. It is a class of its own: nobody
opens it, it exposes and integrates nothing of its own, it provides only the
contract of a way from the tenant's apps (§4.5), it vouches for people only
to write to the tenant's home (§4.6), and it is never placed. A tenant's administrator installs it, beside the app
it connects where it connects one. What the platform opens for it is read from
its **ways**, and nothing else is opened for it. A bridge that connects an app
needs that app: once the app is uninstalled, the bridge is uninstalled too ([app-catalog.md §14.4](app-catalog.md#144-needs-what-a-component-is-kept-for)).

## 2. Ways

A bridge declares one or more ways. A way is one direction of calls:

| Field | Values | Says |
|---|---|---|
| `caller` | `device`, `outside`, `agents`, `app`, `apps` | who opens the calls: a program on a person's device, a service outside the platform, the tenant's agents, the app the bridge connects, the tenant's other apps that are granted the way's contract |
| `callee` | `app`, `agents`, `outside`, `partner`, `platform`, `home` | who answers them: the app the bridge connects, the tenant's agents (started by the call), a service outside the platform, a partner's service, a service the platform runs for the tenant's people, the tenant's home for the way's kind of data |
| `protocol` | `mcp`, `webdav`, `caldav`, `carddav`, `http` | what the calls are made in; one protocol per way; `http` only for a way from `apps` |
| `speaksAs` | `person`, `tenant` | whom the calls are made for; `tenant` only for what every member of the tenant may see |
| `paths` | path prefixes | where a caller from outside the platform reaches the app; present exactly for a way from `device` or `outside` to `app` |
| `root` | a path under `paths` | where a calendar or contact program is sent from the discovery address; only for a way in `caldav` or `carddav`, one per protocol in a bridge |
| `contract` | a contract's name | what a way from `apps` serves; present exactly for such a way, and listed under `spec.provides` with its endpoint |
| `signIn` | `oauth` | where a person signs in at the service a way to `home` reads from; present exactly for such a way (§4.6) |

A bridge in both directions declares two ways. Each way is approved on its own.

`spec.bridge.app` names the app of the tenant a way with caller or callee `app`
means. It is present exactly when such a way is.

The fifth part of a way, its delivery, is the bridge's: `package.api` when the
app speaks the protocol itself and the platform only routes to it, a chart when
a translator runs ([app-catalog.md §13.2](app-catalog.md#132-three-axes)). All
ways of a bridge share it. A bridge that needs both is two profiles.

## 3. Names

| Name | Caller | Callee |
|---|---|---|
| Sync Bridge | `device` | `app` |
| Agent Bridge | `agents` | `app` |
| Service Bridge | `agents` | `outside` |
| Partner Bridge | `agents` | `partner` |
| Event Bridge | `outside` | `agents` |
| Search Bridge | `apps`, `agents` | `outside` |
| Home Bridge | `outside` | `home` |

The names are for prose and the user interface; the schema has the ways.

## 4. What the platform serves

Four kinds of way are served:

- a way from `device` to `app` in `webdav`, `caldav` or `carddav`, of a bridge
  packaged as `api` with a `backend`, at the tenant's **door** (§4.1);
- a way from `agents` in `mcp`, to the tenant's components that call tools for
  a person (§4.4);
- a way from `apps` to `outside` in `http`, to the apps of the tenant that are
  granted the contract the way serves (§4.5);
- a way from `outside` to `home` in `webdav`, `caldav` or `carddav`, of a
  bridge packaged as a chart: its pods copy a person's data at a service
  outside into the tenant's home (§4.6).

A bridge with none of them is held with the reason `WayUnsupported`.

```yaml
spec:
  classes: [bridge]
  launch: none
  bridge:
    app: {profile: nextcloud-base-ce}
    ways:
    - name: files
      caller: device
      callee: app
      protocol: webdav
      speaksAs: person
      paths: [/remote.php/dav/files/, /remote.php/dav/uploads/]
    - name: calendars
      caller: device
      callee: app
      protocol: caldav
      speaksAs: person
      paths: [/remote.php/dav/calendars/, /remote.php/dav/principals/]
      root: /remote.php/dav/principals/
  package:
    api:
      backend: {service: nextcloud, port: 8080}
```

### 4.1 The door

The door is `sync.<the tenant's domain>`. The label `sync` is reserved: no app
takes it ([routing.md](routing.md)).

- **Sign-in.** A program presents one of two credentials, both issued and
  ended by the tenant's realm:
  - a **token**, for a program that can sign the person in: the
    authorization code flow with PKCE through the realm client
    `token-entry-<component>`, back to a loopback address on any port. The
    token is made out to the door. The sign-in, the second factor and the
    session limits are the realm's.
  - a **device password** (§4.2), as HTTP Basic credentials, for a program
    that knows only a username and a password: most calendar and contact
    programs.
- **One client, ways approved one by one.** A bridge has one route and one
  realm client for all its ways. The tenant's perimeter approver approves each
  way as a token entry (`kubectl gentian exposures requests`), and the route
  serves the paths of the ways approved and no other. The client exists while
  at least one way is approved.
- **Every request.** The bouncer verifies the token, asks whether the person
  may use the app (`can_use` on the app, the question the app's own address
  asks), and exchanges the token at the realm for one made out to the app
  alone (scope `bridge-<app profile>`). The app is handed that token, never the
  one the program presented. A request without a credential is answered `401`
  with the address of the door's resource metadata (RFC 9728) and, where the
  realm takes device passwords, a second challenge for a username and a
  password; a path no approved way serves is answered `404`.
- **Discovery.** For a way that names a `root`, the door serves its
  protocol's discovery address (RFC 6764: `/.well-known/caldav`,
  `/.well-known/carddav`) and answers it with a `301` to the root, before
  anybody is asked who is calling. A program set up with the door's name
  alone finds the app from there.
- **No path rewriting.** A path is asked of the app as the program asked for
  it: DAV answers name paths of their own.
- **One owner per path.** A path at the door is the first bridge's that served
  it. Another bridge that asks for the same path, or one under or over it, is
  not served (condition `Bridge`, reason `PathTaken`).

The app's one obligation is to accept a bearer token of the tenant's realm made
out to its own sign-in client. Nextcloud does with `user_oidc` and
`check-bearer`.

### 4.2 Device passwords

A device password is a credential of the person in the tenant's realm, beside
their password and second factor. The person makes one in their own settings,
for one device and the ways they choose; the password is shown once.

| | |
|---|---|
| Made | by the person, through the registrar (`create-device-password`), within ten minutes of a sign-in with whatever second factor the realm asks; an older sign-in is answered with a step-up challenge (RFC 9470) |
| Form | five groups of five characters, generated; the first group names it among the person's own, the rest is a secret of about 99 bits, kept as a digest |
| Username | the person's username or email address in the realm |
| Limited to | the ways chosen when it was made; a path no such way serves is refused |
| Ends | when the person revokes it, changes or resets their password, or is signed out of every session by an administrator; when unused for longer than the realm's offline session idle timeout (30 days unless the realm says otherwise); a disabled person's is refused |
| Count | at most 25 per person |

The bouncer posts the username and the password to the realm as a password
grant of the realm client `gentian-door-devices`, whose direct grant runs one
step: the platform's device password check. That client cannot check a
person's password, and no other client can check a device password. The
realm answers with a token of the person made out to the door, carrying the
password's ways (`gentian_ways`), and the request is decided as one that
presented it. The bouncer keeps the token until shortly before it runs out,
so the realm is asked about once in five minutes per device. A wrong
password does not count towards the realm's lockout of the person; the door
counts failures per username and per source address instead and answers
`429` past its limit, without asking the realm.

### 4.3 Conditions

| Condition | Reason | Means |
|---|---|---|
| `Bridge` | `Connected` | the app is installed and the paths are the bridge's own |
| `Bridge` | `AppNotInstalled` | the app the bridge connects is not installed in the tenant |
| `Bridge` | `PathTaken` | another component serves one of the paths at the door |
| `TokenEntry` | `Approved`, `ApprovalWaived` | the ways named in the message are served |
| `TokenEntry` | `AwaitingApproval` | no way is approved |
| `Ready` | `WayUnsupported` | no way of the bridge is one the platform serves |

### 4.4 Ways from the agents

A bridge with a way from `agents` (an Agent, Service or Partner Bridge) runs a
tool server (MCP). Its callers are the tenant's components that check every
tool call made for a person: those that provide the contract `tool-calls`,
through which the tenant's agents ask for a tool to be called, and declare
`requires.services.vouching`. A component that vouches for people for
another reason, to open a person's files, say, is no caller. A bridge has at
most one such way.

```yaml
spec:
  classes: [bridge]
  launch: none
  package: {chart: {repository: oci://example/charts, name: openproject-tools, version: "1.0.0"}}
  bridge:
    app: {profile: openproject, versions: ["15.4.0"]}
    ways:
    - name: tools
      caller: agents
      callee: app
      protocol: mcp
      speaksAs: person
      endpoint: {service: openproject-tools, port: 8765, path: /mcp}
      tools:
      - {name: list-work-packages, version: 1, class: read}
      - {name: create-work-package, version: 1, class: change}
      - {name: delete-project, version: 1, class: irreversible}
    addonsValuesPath: activeModules
```

- **Network.** The bridge's pods are left out of the tenant's baseline and
  admit only the callers; the callers may reach every such bridge. A bridge
  reaches the app it connects and nothing else in the tenant, and that app
  admits it ([networking.md](networking.md)).
- **The list.** Each caller finds a ConfigMap `agent-bridges-<component>` in
  its namespace. Its one key, `AGENT_BRIDGES`, is a JSON object from a bridge's install
  name to its address inside the tenant and the app a call through it is for:
  `{"openproject-tools": {"url": "http://openproject-tools.tenant-acme.svc.cluster.local:8765/mcp", "app": "openproject"}}`.
  A bridge without an `endpoint` is installed and on no list.
- **The tools' classes.** The way lists the tool server's tools under
  `tools`, each with its `class`: `read` for a tool that changes nothing,
  `change` for one whose change can be taken back, `irreversible` for one
  whose change cannot. The server lists a tool as `<name>.v<version>` and is
  asked for its tools, their descriptions and their inputs. The class is the
  profile's: the list entry carries `tools` as written, and a caller takes
  each tool's class from there, so what a tool counts as is what was
  reviewed, not what the running server says. A tool the server offers and
  the way does not name has no class.
- **Whom a call is for.** The app the bridge connects, or, for a bridge that
  connects none, the bridge itself: the rights check asks `can_use` on it, and
  the token the bridge is handed is for it (scope `app-<app>`).
- **A bridge to a home.** A home (the provider of `file-store`,
  `calendar-store` or `contacts-store`) takes a token as its own sign-in
  makes it: its sign-in client as the audience and the claims it finds a
  person by. So the list entry of a bridge to a home names the home's scope
  (`home-<app>`) under `scopes`, and the caller asks for it beside the app's.
  While the tenant has such a bridge, the bridges' callers that vouch for
  people with the platform's trust are given that scope; any other component
  that vouches is given only the homes granted to it.
- **A bridge that works in its app's home.** An app that works on a
  person's files is granted the tenant's home as the person
  ([app-customization.md §2.3](../guides/app-customization.md)); a tool of
  its bridge fetches and saves there too. The bridge names the homes it
  works in under `homes`, by contract, each with the chart value it is told
  the home's address at:

  ```yaml
  bridge:
    app: {profile: editor}
    homes:
    - {contract: file-store, endpointKey: home.url}
  ```

  For each, while the app it connects asks for that contract `asPerson` and
  the tenant's administrator grants it: the list entry names the home's
  scope and the bridges' callers are given it, as for a bridge to a home;
  the bridge's chart is told the home's address; and the bridge's pods reach
  the home's, which admit them. The grant is the app's, and the bridge acts
  by it: withdrawn, or the app uninstalled, all three end. A bridge that
  names no home has none of them, whatever its app is granted. The token
  covers the person's files at the home, not single ones; what a tool opens
  is the bridge's to limit.
- **Callee `outside`.** The bridge may be packaged as `api` with a `baseUrl`:
  a tool server outside the cluster, reached where it is. It runs nothing in
  the tenant; the egress granted to it is given to its callers: a granted
  host through the outgoing gateway ([edge.md §3.3](edge.md)), a rule by
  address in their policy.
  The platform does not ask such a server what its tools are. The way says
  it, under `outside`, and the callers are told of the bridge only when it
  does and the address is `https`:

  ```yaml
  package: {api: {baseUrl: https://tools.example/mcp}}
  bridge:
    ways:
    - name: tools
      caller: agents
      callee: outside
      protocol: mcp
      speaksAs: person
      outside:
        tools:
        - name: list-files          # the name on the platform
          tool: list_files          # the name at the server; absent, the same
          version: 1
          class: read               # read or change
          description: Lists the person's recordings.
          inputSchema: {type: object, properties: {limit: {type: integer}}}
        - name: push-commit
          gitPush: https://git.example   # a push to the service's git host
          version: 1
          class: change
          description: Pushes one commit to a new branch.
        signIn:
          oauth: {issuer: https://tools.example, scopes: []}
  ```

  A tool the way does not name is not called. `version` is raised when a
  tool is reviewed again. A tool with `gitPush` is no tool of the server: a
  call pushes one commit to a new branch of a repository at that git host,
  with the person's credential as any call carries it, and moves or deletes
  no branch that is there. It is of class `change` and names no `tool`. The
  caller that carries the call makes the push, so the program that made the
  commit never holds the credential. The bridge asks for the way out to the
  git host under `requires.privileges.egress`, as for the server's. `signIn.oauth` names the authorization server a
  person signs in at (its metadata is read at
  `/.well-known/oauth-authorization-server`, RFC 8414); the liaison, the
  component that keeps people's connections, obtains the credential a call
  carries. The bridge declares no egress for that host: the liaison reaches
  it once the bridge's own requests are answered ([edge.md §3.3](edge.md)). The list
  entry of such a bridge carries the address, the bridge itself as `app`,
  and the whole of `outside`.

  The liaison asks the authorization server to register it as a client
  (RFC 7591). A server that registers none (its metadata names no
  `registration_endpoint`) needs a client registered at the service by
  hand, with `https://liaison.<tenant's domain>/connections/callback` as
  the address people are sent back to. The profile asks the tenant's
  administrator for that client as a supplied credential and names it at
  the sign-in:

  ```yaml
  secrets:
    supplied:
    - name: app
      displayName: Registered app
      description: The client registered at the service for this workspace.
      fields:
      - {key: client_id, valuePath: id, public: true}
      - {key: client_secret, valuePath: secret, format: password}
  bridge:
    ways:
    - name: tools
      outside:
        signIn:
          oauth: {issuer: https://tools.example, client: app}
  ```

  The field whose `valuePath` is `id` is the client's id, the one whose
  `valuePath` is `secret` its secret. The administrator sets both in the
  Admin Console under Credentials; the liaison is handed them once the
  bridge's own requests are answered, and nobody signs in at the service
  before. A bridge whose sign-in names a credential the profile does not
  ask for, or one without both fields, is not Ready (`ProfileInvalid`).
  An authorization server has one client per tenant: where two bridges
  name one for the same server, the liaison is handed that of the bridge
  first by name.

  Some servers that register no clients hand a public client a device
  code (RFC 8628; their metadata names a `device_authorization_endpoint`)
  and ask it for no secret, neither for the first credential nor when it
  is renewed. Whoever publishes a bridge to such a service registers one
  client there, once, and the profile names its id:

  ```yaml
  bridge:
    ways:
    - name: tools
      outside:
        signIn:
          oauth: {issuer: https://tools.example, deviceClient: Iv1.0123456789abcdef}
  ```

  The id is no secret, so the tenant's administrator sets nothing: the
  liaison is handed it once the bridge's own requests are answered. A
  person who connects is shown a code on the liaison's page and where to
  enter it; they confirm it at the service, and the liaison asks the
  service until they have, no more often than the service says. Nothing
  comes back by redirect, so the client needs no address of the tenant's.
  The code is asked for the person signed in at the page and is shown
  there alone: the desktop sends a person who connects such a service to
  that page, and they go back to the desktop afterwards. A sign-in names
  `client` or `deviceClient`, never both.
- **Callee `partner`.** The bridge names the partner's realm in
  `requires.services.partners.call`, and its token is exchanged for an
  assertion towards the partner.
- **Callee `platform`.** A service the platform runs for the tenant's people,
  such as the mail server, reached with what the bridge's own
  `requires.services` provide. A bridge that opens a person's mailbox declares
  `requires.services.mail.imap.tokenSignIn`. The token it is handed for a call
  then carries the scope `mailbox` as well, and the bridge signs in to the mail
  server with it ([security/design.md](../security/design.md) §2.16).
- **No client.** A bridge signs nobody in and asks the realm for nothing, so
  it declares no `requires.services.identity.oidc` and holds no secret:
  whatever token a call needs is obtained for it.
- **Add-ons.** With `addonsValuesPath`, the bridge is told at that chart value
  the IDs of the add-ons selected into the app it connects, and is rendered
  again when they change.
- **Actions.** An action names the bridges whose tools the calling component
  may call on a run's behalf in `spec.action.agentBridges`.

### 4.5 Ways to the outside through the bridge's own pods

A bridge may carry the tenant's calls to the outside itself: a search bridge
runs a metasearch engine in the tenant, and its callers ask it instead of
reaching any search engine themselves. Two ways do this, and a bridge may
declare both:

- from `apps` to `outside` in `http`, speaking as the tenant. The way names a
  `contract`, and the bridge lists that contract under `spec.provides` with the
  endpoint its pods answer at. An app that asks for the contract
  (`spec.integrations`) is bound to the bridge, granted by the tenant's
  administrator, told the address and given the network rule to it, as with
  any provider ([app-catalog.md](app-catalog.md)). A bridge provides no other
  contract.
- from `agents` to `outside` in `mcp`, with an `endpoint` inside the tenant: a
  tool server as in §4.4.

```yaml
spec:
  classes: [bridge]
  launch: none
  package: {chart: {repository: oci://example/charts, name: search, version: "1.0.0"}}
  requires:
    privileges:
      egress:
      - {name: search-engines, hosts: [search.example], reason: "Asks the search engine for results."}
  provides:
  - {name: web-search, protocol: http-json, endpoint: {service: search, port: 8080, path: /search}}
  bridge:
    ways:
    - {name: apps, caller: apps, callee: outside, protocol: http, speaksAs: tenant, contract: web-search}
    - name: agents
      caller: agents
      callee: outside
      protocol: mcp
      speaksAs: tenant
      endpoint: {service: search, port: 8765, path: /mcp}
      tools:
      - {name: search-web, version: 1, class: read}
```

- **Each way is approved on its own.** Such a bridge is the tenant's way out
  for whoever may call it, so the tenant's perimeter approver approves each of
  these ways, in the registry of the tenant's other approvals, as kind
  `bridgeWay`. The approval is never waived.
- **Until a way is approved** the platform does nothing for it. A way from
  the agents is not on its callers' list. A way from the apps binds no app:
  none is told the bridge's address and no network rule leads to it.
- **The grant stays.** An approved way from the apps opens it to no app by
  itself. Each app is granted the contract on its own.
- **Where the bridge may go** is its own request for outbound access
  (`requires.privileges.egress`), answered by the same approver
  ([edge.md](edge.md)).
- **No app is connected.** The bridge names no `spec.bridge.app`, and stays
  until the administrator uninstalls it. A person's right to call its tools
  is asked on the bridge itself.

A way to a tool server outside the platform (`outside` on the way, §4.4) is
not approved this way: nothing runs for it in the tenant, and what is decided
there is its callers' way out.

### 4.6 Ways from a service outside to the tenant's home

A bridge may keep a person's data at a service outside the platform in step
with the tenant's home: the files of a drive, the calendars and the contacts
of an account there. Its own pods read at the service and write to the home,
as the person, while the person is away. A way goes one way, from the
service into the home, or both ways, where the bridge also writes back to
the service what the person changes in the home; which, is the approver's
choice for each way. One way is one kind of data:

| Protocol | Home | Contract |
|---|---|---|
| `webdav` | the tenant's files | `file-store` |
| `caldav` | the tenant's calendars | `calendar-store` |
| `carddav` | the tenant's contacts | `contacts-store` |

```yaml
spec:
  classes: [bridge]
  launch: none
  trustTier: certified
  comesWith: [liaison]
  package: {chart: {repository: oci://example/charts, name: drive-sync, version: "1.0.0"}}
  secrets:
    supplied:
    - name: drive
      displayName: Drive client
      fields:
      - {key: client_id, valuePath: id, public: true}
      - {key: client_secret, valuePath: secret}
  requires:
    services:
      vouching: {keys: {}, consent: liaison}
    privileges:
      egress:
      - {name: drive, hosts: [api.drive.example], reason: "Reads a person's files at the drive."}
  bridge:
    homes:
    - {contract: file-store, endpointKey: homes.files.url, scopeKey: homes.files.scope}
    ways:
    - name: files
      caller: outside
      callee: home
      protocol: webdav
      speaksAs: person
      signIn:
        oauth:
          issuer: https://accounts.drive.example
          scopes: [files.read]
          scopesBothWays: [files.readwrite]
          client: drive
          parameters:
          - {name: access_type, value: offline}
```

- **The schema.** A way to `home` goes from `outside`, speaks as a person,
  and carries `signIn.oauth`. A bridge with such a way has no other kind of
  way, at most one per protocol, a chart, and names no `spec.bridge.app`. It
  lists each way's contract under `spec.bridge.homes`, with the chart values
  it reads the home's address (`endpointKey`) and the home's scope
  (`scopeKey`) at. All its ways name the same authorization server and the
  same client: a person connects one account, once.
- **Each way is approved on its own**, by the tenant's perimeter approver, as
  kind `bridgeWay`, as in §4.5. The approval is never waived, and it is also
  the grant of that home to the bridge. For an approved way, and only while
  it is approved:
  - the bridge's client at the realm may ask for the home's scope
    (`home-<app>`), and for no app's;
  - the bridge's chart is told the home's address and scope;
  - the bridge's pods reach the home's pods, which admit them, and the
    tenant's liaison;
  - people are offered the connection, and the liaison asks the service for
    that way's scopes.
  A way that is not approved has none of them, and the bridge reads its empty
  values as a kind that is switched off.
- **One way or both ways.** The profile names the scopes the person is asked
  for at the service. `scopes` are those of the way going one way: a bridge
  that asks for scopes to read there cannot change anything at the service,
  and copies into the home. `scopesBothWays` are asked for in place of
  `scopes` when the way goes both ways; a way that names none can only go
  one way. The approver chooses with the approval (`direction`: `oneWay` or
  `twoWay`), per way, and is shown both sets of scopes and what each
  direction allows. An approval that names no direction is `oneWay`, and
  like every term of an approval the direction is replaced by the next
  approval of the way. `twoWay` is refused for a way that names no
  `scopesBothWays`, and an approval recorded as `twoWay` counts as `oneWay`
  while the profile's way names none.
- **The administrator may hold a way to one way.** A bridge's profile can
  declare a setting of type `wayDirection` that names one of its ways that
  can go both ways (`spec.settings`,
  [app-customization.md §2.1](../guides/app-customization.md)). The
  tenant's administrator sets it on the installed bridge, in the Admin
  Console: `oneWay` holds the way to one way although its approval says
  `twoWay`; `twoWay`, like no value, leaves the way as approved. A way goes
  both ways only while its approval says `twoWay` and the setting is not
  `oneWay`, so the setting never widens an approval. The approver's list
  shows the way as going one way and says that a setting holds it. The
  liaison then asks for the scopes of one way, and people are asked to
  connect again as for any change of direction.
- **What goes both ways.** For a way approved `twoWay` the bridge writes
  back to the person's account at the service what the person creates,
  changes or deletes in the home. What is deleted in the home is moved to
  the trash or recycle bin at the service and is never deleted for good
  there. Two things stay one way: an event that has attendees, because
  writing it back could send updates to them, and a document the service
  converts on the way into the home. The liaison tells the bridge with every
  credential which of its ways go both ways now (`both`), from the approvals
  and the administrator's setting and not from what the credential allows: a way that goes one way again is
  written back for no longer from the bridge's next round.
- **A change of direction asks people to connect again.** A person who
  connected while the way went one way gave the scopes to read. After the
  approver has the way go both ways, the connection's row under Connections
  asks the person to connect again, and nothing of theirs is written back
  until they have: the bridge is handed the scopes each person gave beside
  the credential. Going back to one way asks the same, so that the person
  gives the service the lesser scopes again.
- **A person connects their own account.** The connection is listed in the
  desktop under Connections, named as the bridge. The person signs in at the
  service and agrees there; the liaison runs the authorization code flow
  with PKCE and keeps what the service hands back
  ([control-plane.md](control-plane.md)). `signIn.oauth` is as for a way to a
  tool server outside (§4.4), with three differences. The authorization
  server's metadata is also read from
  `<issuer>/.well-known/openid-configuration`. `parameters` are sent with the
  sign-in, for a service that hands out a lasting credential only when asked
  in its own words; the sign-in's own parameter names are refused.
  `endpointHosts` name the hosts of the server's endpoints that are not the
  issuer's, which the liaison then reaches too. The client is one registered
  at the service by hand, per workspace: the profile asks the tenant's
  administrator for it under `secrets.supplied`, with
  `https://liaison.<tenant's domain>/connections/callback` as its redirect
  address.
- **Connecting links the person to the bridge.** The bridge vouches with
  keys (`requires.services.vouching.keys`), and names the liaison as where
  consent is asked (`consent: liaison`). When a person completes the sign-in
  the liaison links them to the bridge at the registrar with the person's own
  token; without that link the realm hands the bridge no token for them
  ([custom-catalogs.md](../guides/custom-catalogs.md)). A sign-in that cannot
  be linked is not kept.
- **What the bridge holds.** The bridge asks the liaison for a short
  credential of one person's connection, with its own key
  (`rights-check-<install>`), one round at a time. The liaison hands a
  bridge the credentials of its own connection and of no other, and the
  lasting credential never leaves the liaison. For the home the bridge
  obtains a token of the person from the realm, with the home's scope.
- **What a person sees.** The bridge reports each round to the liaison, per
  kind: when, whether it went through, how many items. The connection's row
  under Connections shows it, which of its kinds go both ways, and when the
  person has to connect again because the scopes asked for are no longer
  the ones they gave: a way was approved, or its direction changed, after
  they connected.
- **Many deletions wait for the person.** A bridge may hold a round's
  deletions instead of writing them back when they are many. The
  connection's row under Connections then says how many are held, and the
  person either releases them, which moves the items to the trash at the
  service, or undoes them, which brings the items back into the home.
- **Disconnecting.** A person ends the connection under Connections: the
  liaison forgets the credential, and the bridge is told nothing more for
  them. The administrator uninstalls the bridge as any other; what was
  copied into the home stays there.
- **Where the bridge may go** is its own request for outbound access, as in
  §4.5. Vouching below trust tier `platform` is open to a bridge to the home
  of tier `certified` alone, with keys alone: no token exchange, no token
  for the director, and no home by name (`vouching.homes`).
