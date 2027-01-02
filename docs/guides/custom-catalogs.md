---
audience: app-author, operator
type: guide
---

# Custom catalogs

How to publish your own apps to a Gentian OS cluster: what a catalog is, how to build one from an
empty git repository, how to add it to a cluster or to one tenant, and what the platform checks.

## 1. What a catalog is

A catalog is an **https address that serves static files**: an index, and one file per app.

```
https://<host>/<path>/index.yaml              what is in the catalog
https://<host>/<path>/profiles/<name>.yaml    one app's bundle per file: its ComponentProfile,
                                              and what travels with it
https://<host>/<path>/profiles/<name>/<hex>.yaml
                                              an earlier build kept as a step (§2, `steps`)
```

A catalog whose profiles must not be public is instead **an OCI artifact** holding the same files,
pushed to a registry and read with the credential of a repository its owner declared (§4.4).
Everything else on this page holds for both. A catalog is never kept in the cluster's deployments
repository, which holds the cluster's state only.

Nothing is copied from a catalog into a cluster ahead of time. A profile reaches a cluster when a
tenant installs it: the install names the entry and the digest of the build it means, the director
fetches that one file, checks it, and commits it to the deployments repository under
`clusters/<cluster>/catalogue/`. Argo CD applies it from there — the profile, and with it whatever
else the file holds (§2).

**One profile is fetched by the installer rather than the director.** Step 0 of an install places
the Operations Console's profile — `https://catalogue.aluvian.io/profiles/operations-console-ee.yaml`,
or what `GENTIAN_STORE_CATALOGUE_URL` or `GENTIAN_DEFAULT_PROFILES` name — into the same directory,
before there is a director to ask. It is held to a digest like any other: the one the catalog's
`index.yaml` lists for the entry, or one pinned in `GENTIAN_DEFAULT_PROFILES` (`…@sha256:<digest>`).
Bytes that do not hash to it stop the install; a catalog that cannot be reached is a warning;
`--disable-api-extensions` places none. What is written is what the director writes — the file, and
its bundle and origin on the profile — so everything below about a materialized profile holds for it.
Placed so from the store's catalog and not pinned, it follows that catalog: each run replaces it
with the build the index lists. One recorded from another catalog, or pinned, is kept and reported.
Of the checks of §2 the installer runs those on kinds, names and metadata. At rollout the operator
holds the profile and what its bundle brings to that recorded bundle, for the Component it creates
by default as for a pinned install ([reference/install.md §4](../reference/install.md)).

A catalog exists on a cluster in one of four ways:

| Who sees it | Who adds it | Where it is declared |
|---|---|---|
| every tenant | the cluster's administrator | `spec.catalogue.sources` on the Cluster claim |
| one tenant | the cluster's administrator | `spec.catalogue.sources` on that tenant's manifest, `addedBy: cluster` |
| one tenant | that tenant's administrator, **only if the cluster's administrator delegated it** | the same list, `addedBy: tenant` |
| every tenant | the installer, because the store the claim names lists it | `spec.catalogue.sources` on the Cluster claim, `addedBy: store` |

Each entry of those lists states where the catalog is read from, once: `url`, an https address,
or `oci`, an artifact and the repository it is read with. An entry that names `path` (a directory of
the deployments repository) is refused: that repository holds the cluster's state only.

**The store's catalogs.** A store lists in `GET /v1/meta` the catalogs its entries come from
(store API 1.5). On every run, step 0 of the installer reads that list from the store the claim
names (`spec.catalogue.storeUrl`) and adds each catalog the claim has no source of that name for,
in the commit step 0 makes, so an app bought in the App Store installs without a `catalogues add`
first. It adds and does nothing else:

- a source the claim has is never changed or removed. A name it has at another address is kept, and
  the installer warns with both addresses;
- a name a tenant uses for a catalog of its own is not added: the director would refuse it;
- only an https address is added;
- a store that cannot be reached, or lists no catalogs, is a warning; the install goes on;
- a catalog the store stops listing stays until you remove it (`kubectl gentian catalogues
  remove`). One the store still lists is added again by the next run;
- on a cluster that offers no App Store, the store is not asked.

This trusts the store's word for where its catalogs are: the store decides which addresses the
cluster may fetch profiles from. Every bundle fetched from one is still held to the digest of its
install (§7), and the source is a commit on the claim you can read and remove.

The first three are written by the director as commits, through the commands in §5. A tenant never sees
another tenant's catalog: it is not listed, and a coordinate that names it is refused in the same
words as a catalog that does not exist.

## 2. The format

### `profiles/<name>.yaml`: the bundle

**One profile, one file, one fingerprint.** The file is the app's *bundle*: a YAML stream whose first
document is the `ComponentProfile`. Most bundles are that one document and nothing else. A profile
that needs other objects on the cluster brings them in the same file, after it, as its *companions*,
and the digest in the index is taken over the whole file — so an install pinned to a digest is pinned
to the profile and to every companion with it.

```yaml
apiVersion: gentianos.io/v1alpha1
kind: ComponentProfile
metadata:
  name: acme-notes
  labels:
    gentianos.io/profile-name: acme-notes
spec:
  package:
    composition: app-acme-notes
    chart: {repository: oci://registry.example.com/acme/charts, name: notes, version: "1.0.0"}
  # …
---
apiVersion: apiextensions.crossplane.io/v1
kind: Composition
metadata:
  name: app-acme-notes
  labels:
    gentianos.io/profile-name: acme-notes
spec:
  compositeTypeRef: {apiVersion: gentianos.io/v1alpha1, kind: XApp}
  # …
```

The profile:

- **Exactly one `ComponentProfile`, and it is first.**
- **`metadata.name` equals the file name** without `.yaml`. `profiles/acme-notes.yaml` holds the
  profile named `acme-notes`. The name is a DNS label: lower-case letters, digits and hyphens.
- **It carries the label `gentianos.io/profile-name: <name>`**, its own name: a profile's own
  Composition selects the profile by that label, and a bundle whose profile lacks it is refused.
- It must not carry the annotations `gentianos.io/profile-bundle` or `gentianos.io/catalogue-origin`
  (the platform writes those), any label or annotation beginning `argocd.argoproj.io/`, or the label
  `gentianos.io/profile-name` with another profile's name.

What goes into a profile is described in [app-catalog.md](../concepts/app-catalog.md) §3 and, for
customizing an app, in [app-customization.md](app-customization.md).

**The file is at most 180 KiB**, companions included. The director carries the file's bytes beside
the profile so the operator can check them at rollout, and that is what fits.

#### What a bundle may hold beside its profile

Everything in the file is applied to the cluster, so what may be in it is a short list. Anything not
on it — another kind, a second profile, a field or a label the table does not name — and the whole
bundle is refused: by the director when it is fetched, before anything is written, and again by the
operator before anything is rolled out.

| Kind | Its name | What else is checked | Applied | Read by |
|---|---|---|---|---|
| `Composition` (`apiextensions.crossplane.io/v1`) | `app-<profile>`; at most one | composes `XApp` (`gentianos.io/v1alpha1`) and nothing else; is the one the profile names in `spec.package.composition`; never `app-default`, the platform's own on clusters installed by earlier releases | cluster-wide | Crossplane, to render the app |
| `OIDCPackCatalog` (`gentianos.io/v1alpha1`) | `<profile>-oidc`; at most one | every pack is for a `clientId` (or `oidcPackRef`) the profile itself states; no `serviceClient` pack | cluster-wide | the operator, to configure the app's client in a tenant's realm |
| `ConfigMap` (`v1`) | `<profile>.<asset>` | carries the label `gentianos.io/asset: <asset>`; `data` only, text only | the catalog's namespace | the profile's own Composition, which finds it by its two labels; a sign-in handler (§4.1a) is read by the operator, from the bundle itself |
| `Customization` (`gentianos.io/v1alpha1`) | `<profile>.<record>` | `spec.target.profile` is this profile; `spec.scope` is `profile` | the catalog's namespace | the operator, for the customization-debt report |

For every companion:

- **It is owned by its profile, by name.** The names above can only be produced from the profile's
  own name, so two bundles cannot both claim one object, and a bundle cannot name an object of the
  platform or of another profile.
- **It carries the label `gentianos.io/profile-name: <profile>`** and no label beside those the table
  names. Platform configuration is found by label; a companion cannot say it is some.
- **It states `apiVersion`, `kind`, `metadata.name`, `metadata.labels` and its `spec` (a ConfigMap:
  its `data`), and nothing else.** No namespace: a companion that has one is applied where the
  cluster applies its catalog (the provisioning namespace), not where it says. No annotations, no
  owner, no finalizer, no status.
- **It comes from a catalog of the whole cluster.** A bundle from a tenant's own catalog is its
  profile alone; one that holds a companion is refused, saying so. Each companion is an object of
  the whole cluster or lives in a namespace of the platform, where a tenant decides nothing.

Secrets, Namespaces, RBAC objects, resource definitions, webhooks, workloads, Compositions of any
other kind and `AppPackage` presets are not on the list. A preset is presentation: it is published
under `packages/` for the App Store, and nothing on a cluster reads one.

**A Composition is trusted as the platform's own.** A Composition decides which objects are created
for an app, and Crossplane creates them with the providers' rights, which reach the whole cluster.
The checks above settle which Composition a bundle may bring and for which app; they do not, and
cannot, settle what it does. **A cluster administrator who adds a catalog for the whole cluster
trusts every Composition it publishes, now and later, exactly as they trust the platform's.** That
is why only such a catalog may bring one, and why delegating catalogs to a tenant's
administrators (§5) never extends to this.

A profile's Composition renders the app only when it arrived this way: the install is pinned to a
digest and the bundle of that digest brings `app-<profile>`. `spec.package.composition` by itself
selects nothing — an app whose bundle brings no Composition is rendered by the operator. And only a
profile of `trustTier: platform` may bring one: any other profile whose pinned bundle brings a
Composition is held, its Component `Ready=False` with reason `CompositionRefused`.

**A Composition composes only resource types the cluster has.** A cluster creates the Crossplane
provider types listed in gentian-os's `crossplane/providers/activation.yaml` and no others, so a
resource of a vault or Keycloak provider kind outside that list never appears and its app waits. The
check that says so is `scripts/lint/lint-provider-activation.py --tree <your catalog's sources>`
from a gentian-os checkout; a type that is missing is added to that list, in gentian-os, before the
bundle that needs it is published ([reference/install.md §4](../reference/install.md)).

### `index.yaml`

```yaml
entries:
- name: acme-notes          # the profile's metadata.name, and the file name
  version: 1.0.0            # optional; shown in listings
  edition: ie               # ce, me, ie, pe or ee; absent means ce
  digest: sha256:75b75bc45c9d3266a4ffd4eb78d286662bd3bfd870d50d9a9636c0f6b09d74be
  trustTier: experimental   # optional; repeats the profile's spec.trustTier
  architectures: [amd64, arm64]  # optional; the CPU architectures every image has a build for
  upgradeFrom: ">=0.9.0"    # optional; repeats the profile's spec.upgrade.from
  steps:                    # optional; earlier builds an install has to pass through
  - version: 0.9.0
    digest: sha256:9c56bac9819811b9835c69a2d154f3e3677a4f8c46ceb4f2dea4cfb02d4b6c6a
    upgradeFrom: ""         # optional, as above; platform and architectures as above too
```

- **`digest` is the sha256 of the bytes of `profiles/<name>.yaml` exactly as served** — the whole
  bundle, the profile and its companions — written `sha256:<64 lower-case hex characters>`.
  `sha256sum profiles/acme-notes.yaml` gives the number.
- A cluster lists the **`ce`**, **`me`** and **`ie`** entries. `ie` (internal edition) is the one
  for your own apps; `pe` and `ee` (proprietary) entries are counted and left to the App Store.
- An entry without a valid digest is listed and cannot be installed from the listing: there is
  nothing to pin the install to.
- **`architectures`** are the CPU architectures (`amd64`, `arm64`) that every image the app runs
  has a build for. A cluster whose nodes include an architecture the entry lacks lists it as not
  installable ("has no build for arm64") and refuses to install or update to it; on nodes of
  several architectures an entry needs all of them. An entry without `architectures` is not held to
  any: say it only when you have read it from the images' manifests.
- **`upgradeFrom`** repeats `spec.upgrade.from` of the build: the oldest version of the profile an
  install must have run before this build may run, for an app that upgrades its data one step at a
  time. **`steps`** are the earlier builds such an install has to pass through, each served at
  `profiles/<name>/<hex>.yaml`, where `<hex>` is its digest without `sha256:`, and fetched and
  checked like the current build. A cluster moves an install behind `upgradeFrom` to the newest
  step that upgrades from what it runs, and on from there by the next move
  ([versioning.md §4.4](../concepts/versioning.md)). Keep a build as a step while an install may
  still run a version below the `upgradeFrom` of a later one. A step without a valid digest is
  dropped.
- The index is at most 1 MiB. The director keeps a fetched index for five minutes
  (`director.catalogueCache` in the chart, a Go duration such as `30s`).
- A catalog without an `index.yaml` works, but cannot be browsed: an entry is then installed by
  naming the catalog and the digest by hand (`--from` and `--digest`, §5).

Other files beside these (`listings/`, `packages/`, an `index.html`) are ignored by the cluster.

## 3. The worked example: how the default catalog is produced

The default catalog, `gentian`, is built from the
[gentian-apps](https://github.com/gentian-org/gentian-apps) repository, which publishes it at two
addresses:

| Address | Built from | Named on the claim of a cluster installed from |
|---|---|---|
| `https://gentian-org.github.io/gentian-apps` | its `main`: the released catalog | a gentian-os release tag (`GENTIAN_OS_BRANCH=v0.5.0`), or `main` |
| `https://gentian-org.github.io/gentian-apps/develop` | its `develop`: the catalog under development | any other gentian-os branch |

The installer chooses when step 0 writes a new Cluster claim, prints the choice, and writes the
reason above the address. `GENTIAN_CATALOGUE_URL` in `install.env` names an address outright. A
claim that exists is not rewritten, so a cluster keeps the catalog it was installed with until
somebody changes it:

```bash
kubectl gentian catalogues remove gentian
kubectl gentian catalogues add gentian https://gentian-org.github.io/gentian-apps
```

or by editing `spec.catalogue.sources` in `clusters/<cluster>/kernel/claims/cluster.yaml` and
committing. What is installed stays installed, at the digest it was installed at.

How a catalog is produced, with gentian-apps as the example:

1. The repository keeps each app as a directory, `profiles/[<family>/]<name>/`, holding
   `profile.yaml`, optionally `listing.yaml`, and the sources of its companions: `composition.yaml`,
   `oidc-catalog.yaml`, `customizations/<record>.yaml`, files under `assets/`. The directory's
   `kustomization.yaml` says which of them go into the bundle.
2. `scripts/build-catalogue-source.py` turns that into the served shape. For every <!-- not in this repository -->
   `profiles/**/profile.yaml` it assembles `dist/catalogue/profiles/<metadata.name>.yaml`: the bytes
   of `profile.yaml` unchanged, then one document for each companion the `kustomization.yaml` lists
   — each file under `resources`, unchanged, and one `ConfigMap` for each `configMapGenerator` entry,
   holding the listed files — ordered by kind and then by name. The same tree therefore always
   gives the same bytes. A profile with no companions is published byte for byte as its
   `profile.yaml`. The script then takes the sha256 of the assembled file and writes
   `dist/catalogue/index.yaml`. The edition is the profile's `gentianos.io/profile-edition` label,
   else the suffix of the name (`-ce`, `-me`, `-ie`, `-pe`, `-ee`), else `ce`.
   It holds every bundle to the rules of §2 and exits non-zero when one breaks them: a profile
   without a name, two profiles with the same name, a kind other than `ComponentProfile`, a
   companion of a kind that is not allowed or not named after its profile, a pack or an object
   two bundles both hold, a bundle over 180 KiB.
3. The workflow `.github/workflows/apps-ci.yaml` runs the script with `--check` on every push. On <!-- not in this repository -->
   a push to `main` or to `develop` it builds both catalogs into one site — `main`'s at the root,
   `develop`'s under `develop/` — and the job `publish-catalogue` publishes that site to GitHub
   Pages (`actions/configure-pages`, `actions/upload-pages-artifact`, `actions/deploy-pages`). A
   repository has one Pages site, so every publication carries both. A push to `develop` is stopped
   if the released catalog it built differs from the one being served. The repository's Pages
   source is set to "GitHub Actions", and its `github-pages` environment must let both branches
   deploy.

So each address follows its branch of that repository, and each published file has a digest in
the published index.

## 4. Your own catalog, from an empty repository

The steps below build a catalog with one app, `acme-notes`. They need `git`, `python3` with
PyYAML (`pip install pyyaml`), and `curl`.

### 4.1 Write a profile

```bash
mkdir acme-catalogue && cd acme-catalogue && git init
mkdir -p profiles/acme-notes scripts
```

`profiles/acme-notes/profile.yaml`:

```yaml
apiVersion: gentianos.io/v1alpha1
kind: ComponentProfile
metadata:
  name: acme-notes
  labels:
    gentianos.io/profile-name: acme-notes
    gentianos.io/profile-edition: ie   # your own: an internal edition
spec:
  classes: [app]
  launch: tile
  trustTier: experimental
  version: "1.0.0"
  package:
    chart:
      repository: oci://registry.example.com/acme/charts
      name: notes
      version: "1.0.0"
  roles:                               # app-customization.md §1.2
    admin: {inApp: [notes-admin]}
    declared:
      - {name: editor, title: Editor, inApp: [notes-editor]}
  expose:
    - name: web
      surface: gateway
      authMode: oidc
      subDomain: notes
      backend: {service: acme-notes, port: 8080}
      tile:
        displayName: Notes
        logo: data:image/png;base64,iVBORw0KGgo…   # a 128x128 PNG; see app-customization.md
        path: /
        relation: can_launch
```

**Name your profiles `<tenant>-<name>` or `<organization>-<name>`.** ComponentProfiles are
cluster-scoped: one name is one profile for every tenant of a cluster. A profile from a tenant's own
catalog is refused when its name is already taken by a profile from anywhere else (§7), so a name
like `notes` will collide sooner or later and `acme-notes` will not.

**Some address names cannot be taken.** An app answers at `<subDomain>.<the tenant's domain>`, or at
its own name where an entry states no `subDomain`. These names are the platform's in every tenant,
and no entry of an app or an add-on may use one, or anything below one (`x.admin`): `desktop`,
`admin`, `store`, `console`, `platform`, `id`, `auth`, `login`, `signin`, `sign-in`, `sso`,
`account`, `accounts`, `sync`. On a single-tenancy cluster, where the tenant's hosts are directly under the
cluster's domain, the kernel's own are refused as well: `argocd`, `corp`, `headlamp`, `imap`, `llm`,
`mail`, `mail-egress`, `www`. The install is refused with `422`:

```text
app acme-notes cannot be installed: exposure "web" would answer on admin.<the tenant's domain>,
and admin is an address name the platform keeps in every tenant (the tenant's administration
console): only the platform's own component for it, admin-console, may take it. Give the exposure
another subDomain. ...
```

A Component that reaches a cluster some other way is held with the condition `HostReserved` and the
same sentence, and nothing of it is installed or routed. Stating `trustTier: platform` changes
nothing. The list and the reasons: [routing.md §3.1](../concepts/routing.md).

**An entry behind sign-in gets no token of the page's, unless it asks and is approved.** On a
`surface: gateway`, `authMode: oidc` entry the front door tells the app who is asking in headers.
It replaces the `Authorization` header a page sent with its own token and removes that again
before the app, with the session's cookies, so an app whose pages send its API a bearer token of
their own does not receive it. Such an app declares `clientAuthorization: app` on the entry. That
is a request to the tenant's perimeter approver, listed and approved like a public address
although it is none; until it is approved nothing changes and the app's own calls fail. Approved,
the header is left as the page sent it, sign-in and the right to use the app stay required, and
no platform token reaches the app. It cannot be combined with `forwardToken` or `exchangeToken` in one profile.
Signing out at the front door ends no session an app keeps itself unless the app is told. An app
with its own OIDC client says where, as a path on one of its own entries
(`requires.services.identity.oidc.backchannelLogout: {exposure, path}`); the platform builds the
address — that entry's Service inside the cluster — and the realm posts its logout token there.
A profile names no address: the older `backchannelLogoutUrl` is refused. The app must check the
token before it ends a session ([app-customization.md §2.10](app-customization.md)). An app that
declares nothing keeps its session until the app ends it.

**An entry on the internet is a request, and the proxy checks no caller.** A `surface: perimeter`
entry publishes nothing until the tenant's perimeter approver approves it (`kubectl gentian
exposures requests|approve|list|withdraw --tenant <tenant>`). It declares `authMode: none` (the
paths are for anyone; `Authorization`, `Cookie` and the identity headers are removed) or
`authMode: app` (the same, but the caller's `Authorization` header is passed to the app, which
alone checks it: for sync clients, API keys and webhooks holding a credential the app issued).
The approver of an `app` entry is told that the platform does not know who calls and that a
removed person's app password works until the app revokes it; cookies pass in neither direction
and the rate per client address is lower. `basic`, `bearer`, `jwt` and `signature` are refused on
a perimeter entry: the platform verifies none of them. An approval is for the kind of entry
it was given for; a profile that changes an approved entry's kind is a request again. An entry
that only the cluster's own pods reach is `surface: inside` (§4.1c).
`apex: true` asks for the cluster's main address, for the user tenant of a single-tenancy cluster
only, with the approver's acknowledgement. Limits, reserved paths and the rule for such a website:
[app-customization.md §2.10](app-customization.md).

**A contract with another app carries traffic only once it is granted.** `spec.integrations`
(the consumer) and `spec.provides` (the provider) naming one contract ask for a relation; the
network path between the two apps exists while the tenant's administrator has granted it to the
consumer, and not before ([app-customization.md §2.3](app-customization.md)).

**An app that needs other apps beside it names them.** `spec.comesWith` lists the profiles of the
apps an app is installed together with. Installing the app also installs each of them the tenant
does not have yet, from the app's own catalog or another one the tenant sees, and marks the entry
(`cameWith` in the tenant's `spec.apps`); uninstalling the app removes the entries so marked, unless
another installed app comes with them too. An app the tenant installed itself is left as it is both
times. A build that drops a name from the list has the same effect for that one app: once the tenant
runs the build, the app that came with the earlier one is uninstalled. The install is refused as a whole when one of them is offered nowhere or cannot be installed
on the cluster. Each of them is otherwise an app of its own: it asks for its own privileges and
approvals, moves to newer builds by itself, is not uninstalled by hand while the app it came with
is installed, and keeps its data when removed until it is purged by name. What an app that came
along comes with itself is not followed.

**An app that creates databases of its own** (`spec.requires.services.database.allowDynamicDatabaseCreation`)
has to name them the platform's way on MariaDB, where every tenant's databases are on one server:
the name of the database it was given, an underscore, then anything — `<database>_reports`. It can
create no database of another name, and holds no privilege on the server as a whole. If the app
chooses the names itself, the profile must configure it to prefix them with `<database>_`; an app
that cannot be configured so cannot use the field on MariaDB. Databases so named are exported,
restored and purged with the app. On PostgreSQL the app's role owns what it creates and the names
are free.

**An app with a workload that is to reach only its own state** declares a schema role on its
PostgreSQL database: a further account that owns one schema there and has no right on anything
else in it.

```yaml
spec:
  requires:
    services:
      database:
        engine: postgresql
        schemaRoles:
          - name: worker            # the schema; the account is <tenant>_<profile>_worker
  package:
    valueMapping:
      database:
        hostKey: database.host
        nameKey: database.name
        schemaRoles:
          - name: worker
            userKey: worker.database.user
            passwordKey: worker.database.password
            schemaKey: worker.database.schema
```

Host, port and database name are the database's own. The account's `search_path` is its schema
alone. The app's own account has no right on the schema either: what the workload keeps there is
reached through the workload. The schema is exported, restored and purged with the database. A
schema role taken out of the profile loses its login; its schema stays until the app is purged.

**An app that calls language models** declares the model gateway
(`spec.requires.services.llm: {}`) and receives its address and a key of its own, in the Secret
`llm-credentials-<profile>` and, for a chart that takes them as values, through
`spec.package.valueMapping.llm` (`baseUrlKey`, `apiKeyKey`). Without the declaration an app gets no
key, no Secret and no network path to the gateway, whatever the cluster runs. With it, on a cluster
that serves no models, the app is held and its Component says why
([app-customization.md §1.1](app-customization.md)).

**An app that needs a credential only a person can provide** — a payment provider's keys, a token
of a service outside the cluster — declares it under `spec.secrets.supplied`: a name, a display
name, a description saying where it is obtained, and its fields, each with the Helm value that
receives it. The platform asks for it rather than makes it: once the app is installed, the
tenant's Admin Console lists it under Credentials, grouped under the app, and the app waits until
it is set there. A credential the app can go without says `optional: true`: the app is installed
without it, its fields reach the chart as values it may go without, and the release takes them
on its next reconcile once a person sets them. An action's credentials are never optional. A field that is not secret (`public: true`, a publishable key) is shown as typed, and for an action
the components that start its runs are told its value, to offer it as a default;
every other is never shown again. The value is purged with the app and is not in a tenant's
bundle: a restore asks for it again, as it does for every credential a person typed in. An app
that waits for one names it in its state (`awaitingCredentials`), and so does an import that waits
for the app.

**An app whose data remembers where it ran** — its own address, a database's name, a credential it
copied into a file — rewrites that in `spec.backup.restore.post`, the commands run in the app's pod
after its data is put back. An app paused by its maintenance command (`quiesce.mode: command`) runs
them before it is resumed. One paused by scaling down is resumed first, since a command needs a pod,
and its pods are started again once the commands have run, so that what it serves is read from the
rewritten data; until they have, it may answer on what was put back. Where the maintenance command
could not run and the app was scaled down instead, its `quiesce.post` command is run after the
`restore.post` commands all the same, since the data put back may have been taken in maintenance
mode. A restore may come from another cluster or
domain, and every credential the platform makes (database, bucket, sign-in client) is made new
there, so each command is run with what it needs to know, and no secret: `GENTIAN_RESTORE_APP`;
`GENTIAN_RESTORE_SOURCE_*` and `GENTIAN_RESTORE_TARGET_*` for `TENANT` (always the same tenant: a
restore does not rename), `DOMAIN`, `KERNEL_DOMAIN`
(the cluster's own domain, whose sign-in issuer is `id.<kernel domain>`), `PLATFORM_VERSION`,
`CLUSTER` and the app's `CHART_VERSION` (a source value the bundle does not record is empty); and `GENTIAN_RESTORE_DATABASES`, `GENTIAN_RESTORE_BUCKETS`,
`GENTIAN_RESTORE_VOLUMES`, each a space-separated list of `<name in the bundle>=<name here>`, which
differ where the tenant's database or bucket prefix differs between the two clusters — the
databases include those the app made itself, as far as the 4 KiB a restore Job reports holds their
names — and `GENTIAN_RESTORE_ROLES`, the app's database login the same way, whether or not it made
databases of its own (left out of a bundle that records neither its tenant nor the role). A name that is not a
plain one is passed as empty. The database's host is a Service name of the platform's, the same on every cluster of a version line, and is not passed. A new
credential the command reads from the app's own Secrets, as the app does. The container needs
`env(1)`, which the platform runs the command through. Each command, as each `quiesce` command, has
15 minutes; one that has not finished by then has failed, and a restore fails the app on it.

**An app whose data cannot move to another domain** — one that writes the tenant's domain into
every id it stores and refuses to start under another, as a Matrix server does with its server
name — sets `spec.backup.restore.domainBound: true`. Restored onto the domain the bundle was taken
on, its data is put back as any app's. Onto another, it is not: the app is left as it is installed
there (empty, in an import), and the restore names it in `status.notRestored` with the reason,
which the `OutsideGuarantee` condition repeats. A bundle that does not record its domain is
restored as onto the same one, and the result says it could not tell.

**An app that verifies who is asking, and does not take the front door's headers on trust**, sets
`exchangeToken: true` on its gateway entry (`authMode: oidc`). Every request then reaches it with
`Authorization: Bearer <token>`: a token of the signed-in person from the tenant's realm, good for a
few minutes, whose audience (`aud`) is the app's profile name and nothing else. The app, or a
sidecar in front of it, checks the signature against the realm's keys, the issuer, the audience and
the expiry. Besides the person's id (`sub`) it carries the roles they hold on the app (`gentian_app_roles`:
`user`, `admin`, the roles the profile declares, an add-on's as `<add-on>/<role>`), their `email` and their `name`: what an app learns of a person signing in to it
directly. The identity headers are not set on such an entry, and any a client sent are removed: the
token is all the app is told. Any profile may ask for this, since the token is worth nothing anywhere else. It is not
`forwardToken`, which hands on the session's own token and is for a component of platform trust; a
profile sets one or the other.

**A component that acts for a person who is not at a browser** has no session the edge could
check, and must still not act for somebody who may no longer use an app. It declares the rights
check (`spec.requires.services.rights: {}`) and receives, in the Secret `rights-check-<profile>`,
an address (`RIGHTS_CHECK_URL`) and a key of its own (`RIGHTS_CHECK_KEY`). With them it can ask one
question, `POST` with `{"person": "<subject>", "app": "<profile name>"}` and the key as bearer:
may this person use that app of this tenant. The answer is `{"allowed": true|false}`. The key
cannot write, cannot list, and cannot name another tenant's app, and the component holds no
credential of the authorization store. The answer says who in the tenant may use what, so the
declaration needs `trustTier: platform`.

A component of the platform tenant that keeps or shows audit evidence declares
`spec.requires.services.rights: {audit: true}`, and its key asks three questions more about a person
of the platform tenant: `{"person": "<subject>", "relation": "can_audit"}`, may they audit the
cluster; `{"person": "<subject>", "relation": "can_configure"}`, may they configure it, which keeps
the evidence's own settings away from its readers; and `{"person": "<subject>", "relation":
"can_read_evidence", "tenant": "<t>"}`, may they read that tenant's evidence -- which the cluster's
auditors hold for every tenant and a `tenantAuditor` ([commands.md](../reference/commands.md)) for one. In any other tenant `audit` is ignored, and a key without it is
refused (`403`) when it names a relation.

A component of the platform tenant that hands a break-glass holder a short-lived credential declares
`spec.requires.services.rights: {breakGlass: true}`, and its key asks one question more: `{"person":
"<subject>", "relation": "break_glass"}`, does this person of the platform tenant hold `break_glass`
on the cluster now: held by name on the Cluster claim, until their entry's
`expiresAt`. It is declared on its own: `audit` does not include it, and it does not include the
audit questions. In any other tenant it is ignored, and a key without it is refused (`403`) when it
asks.

**A component of the platform tenant that receives the platform's log forwarder** inside the cluster
declares `spec.requires.services.logDestination: {service, port}`: its Service, and the port that
Service and its pods serve HTTPS on (the same number on both). It needs `trustTier: platform`. The
platform issues the Service's names a certificate from the internal CA, delivered as the Secret
`log-destination-tls-<profile>` (`tls.crt`, `tls.key`, `ca.crt`) and renewed in place, which the
forwarder trusts; and it admits the forwarder's pods to that port and nothing else of the kernel. The
cluster's `logForwarding.destination.endpoint` is then `https://<service>.tenant-platform.svc:<port>/…`.
A cluster has one log destination: a second component that declares it is given nothing, and its
`LogDestination` condition names the first. In any other tenant the declaration does nothing.

**A component that keeps a secret of a person** declares
`spec.requires.services.personSecrets: {}`, at `trustTier: platform`. Such a secret is the lasting
credential of a sign-in the person gave the component at a service outside the cluster. The component
does not keep it in its own database: it asks the confidant
([control-plane.md §4.10](../concepts/control-plane.md)), with the key in the Secret
`rights-check-<component>` (`RIGHTS_CHECK_KEY`) at the address in the same Secret (`CONFIDANT_URL`).

- **The first secret for a person needs the person.** `PUT /v1/people/<person>/secrets/<name>` with
  `{"value": "..."}` takes the component key as the bearer credential and, for the first entry the
  component keeps for that person, the person's token in `Gentian-Person-Token`: the one the front
  door hands the component's own page (an exposure with `exchangeToken: true`).
- **Renewing needs the key alone.** While the component holds an entry for the person, a `PUT`
  without the person's token replaces one or adds another.
- **Reading and removing.** `GET` and `DELETE` on the same path; `DELETE /v1/people/<person>` removes
  everything the component keeps for that person, and is what a component calls when the person
  disconnects.
- A value is at most 16 KiB, and one version is kept.

**A component that obtains a person's token while the person is away** declares vouching
(`spec.requires.services.vouching`, with `keys: {}`: the component signs statements, with a key
the platform issues it). It needs `trustTier: platform`, or
`trustTier: certified` for a component that only calls the tenant's homes as the person
(`integrations[].asPerson`, [app-customization.md §2.3](app-customization.md)): such a component
names no `director`, and its client is given the scopes of the homes granted to it and no app
scope. A bridge to the tenant's home ([bridges.md §4.6](../concepts/bridges.md)) of
`trustTier: certified` vouches the same way, with keys alone: its client is given the scopes of
the homes of its approved ways, and the liaison is its consent page. With keys it does not exchange; with no keys it only exchanges, the token of a person who
is present at its own address. `homes: true` gives a component of the platform's trust the scopes of
all the tenant's homes, and has the people who sign in to an app that declares `homeSync` linked to
it: what the tenant's home sync acts with. The
platform enters it in the tenant's realm as a trusted issuer under the alias `vouch-<profile>`,
gives it a client of the same name to ask with, and tells it what it has to know in the Secret
`vouching-<profile>` (`VOUCHING_ISSUER`, `VOUCHING_CLIENT_ID`, `VOUCHING_CLIENT_SECRET`,
`VOUCHING_TOKEN_URL`). The signing key is the platform's to issue: one per component and tenant,
ECDSA on P-256, its private half in a Secret of its own, `vouching-key-<profile>`
(`VOUCHING_SIGNING_KEY` as PKCS #8 in PEM, `VOUCHING_KEY_ID`), and its public half given to the
realm. A component mounts both Secrets into one directory (a projected volume, the key's source
`optional`, so the pod starts before the key is there). The component makes no key and publishes
none, and the realm fetches nothing from it. A statement is signed with ES256 and names the key by
`VOUCHING_KEY_ID` (`kid`). The platform keeps both Secrets current: the issuer and the key follow
the profile's `keys`, a key whose Secret is deleted is issued again and the realm told, and a
client Secret made again carries a new client secret, which the realm's client follows. So
the component mounts the Secrets as files (without `subPath`) and reads them each time it asks for a
token; read once from the environment, a change reaches it only at its next start. The component signs a statement of at most a few minutes that names the
issuer, the person's subject (their id in the realm), an id of its own, and as its audience the
realm's issuer as the realm's discovery document names it, and posts it to the token address with the grant `urn:ietf:params:oauth:grant-type:jwt-bearer` and one scope,
`app-<profile of the app>`. The realm answers with a token of that person for that app and nothing
else.

It answers only for a person who is linked to that issuer, and who is linked is not the
component's to decide:

- **Linking needs the person's own token.** `POST /v1/tenants/<t>/vouching/<profile>/link` at the
  registrar, with the person's token as the bearer, links that person and nobody else. A component
  that shows a person a page asking for their consent holds that token while they are on it.
- **A consent page of another component.** A vouching profile whose consent is asked at another
  component's address names that component (`spec.requires.services.vouching.consent: <profile>`).
  The link route for the vouching component then also takes the token the front door hands that
  page (`exchangeToken`): made out to the named profile, issued to the front door's exchange
  client, of the tenant's realm. It links the person the token names and opens no other route, so
  the page is never handed a token that is good for more than giving consent. The name counts while
  that component is installed in the same tenant at `trustTier: platform` with an `exchangeToken`
  entry; it reaches the registrar by naming `valueMapping.platform.registrarUrlKey`.
- **The consent page asks whether a person is linked.**
  `GET /v1/tenants/<t>/vouching/<profile>/people/<id>` also takes the key of the named consent
  page's component (its `RIGHTS_CHECK_KEY`, where its profile declares `requires.services.rights`)
  as the bearer, and answers `{"linked": true|false}`. The page can then tell a person to link
  before the vouching component needs it. That key opens this one question for this one component:
  it lists nobody, links nobody and unlinks nobody.
- **Unlinking only takes away.** `DELETE /v1/tenants/<t>/vouching/<profile>/people/<id>` is the
  person's, an administrator's of the tenant's people, and the component's own, presenting its key
  (`RIGHTS_CHECK_KEY`, which a vouching component is given as well) as the bearer. A component
  removes the links to its own issuer and no other.

- **A service identity is linked by whoever manages the tenant's people.** A service identity is
  an account of the tenant's realm that is nobody's: an agent that acts for the tenant itself, with
  nobody present, acts as it. `POST /v1/tenants/<t>/vouching/<profile>/service-identities` with
  `{"name": "<label>", "displayName": "...", "positions": [...]}` makes the account
  (`service-<label>`), gives it `user` and the positions named, and links it to the component, in
  one call; `201` answers `{"serviceIdentity", "positions", "linked"}`. It takes the token of
  someone who may manage the tenant's people, or the token the front door hands the component's
  named consent page, when that token's person manages them. A component that vouches for nobody
  here gets `404`, and the account and its positions are taken away again. A person is never
  linked this way. `GET /v1/tenants/<t>/service-identities` lists them for whoever manages the
  tenant's people; one is removed, and unlinked, like anybody's account. Under the same two
  tokens, `GET .../vouching/<profile>/service-identities` lists them, each with whether it is
  linked to the component, and `GET .../vouching/<profile>/service-identities/<id>` answers one,
  or `404` for an id that is a person's: the consent page asks it before it takes an
  administrator's yes on a service identity's behalf.
- **A service identity cannot sign in.** It carries the realm attribute `gentianAccount: service`,
  which the registrar writes when it makes the account and never afterwards. It has no password,
  address, second factor or device password, and the registrar refuses every write that would
  give it one: a credential, an activation or mailed link, an address, a link to an identity
  provider people sign in with. The registrar also refuses any write that marks a person's
  account, or takes the mark off a service identity. The tenant realm's browser, password grant and
  device door flows deny access to an account with the mark besides, even one that somehow holds a
  password or a device password. Its tokens come
  only from the components it is linked to.

So the people a component can speak for are the people who said so, for as long as nobody took it
back.

**A person who is present.** A component that also declares
`spec.requires.services.vouching.exchange: true` may exchange a person's own
token for one valid at a single app, with the same client and for the same
scopes. The realm exchanges a token only for a client the token names, and
only a token entry that lists the component's profile under `exchangedBy`
makes its tokens out to it ([routing.md §4.1](../concepts/routing.md)). The
person need not be linked: the token is theirs. A component that only
exchanges leaves `keys` out. It signs no statements, so the platform gives it
the client and the Secret, without `VOUCHING_ISSUER`, and does not enter it in
the realm as an issuer: there is nobody to link to it and nothing it says
about a person is believed.

**A component of the platform tenant may also obtain a token for the director** — a cluster
administrator's, for the platform's own API — by naming what it may do there in
`spec.requires.services.vouching.director`: `plans-read` (the cluster's plans, every tenant's plan
and ceiling, their billed intervals) and `plans-apply` (also moving a tenant to another plan). It
asks with the scope `director-plans-read` or `director-plans-apply` and gets a token whose audience
is `gentian-director`. The director and the usher answer such a token only on the routes its scope
names, never `force` a plan for it, and still ask the person's own relations, so the component does
no more than the person may. The commit names the component beside the person
(`Gentian-Authz: … allowed via vouch-<profile>`), and a reason the component sends in
`X-Gentian-Reason`, such as an order reference, as `Gentian-Reason`. In any other tenant the scopes
are not made and the field does nothing.

**A component that links other clusters' people to a tenant** declares
`spec.requires.services.partners.commission: true`. It asks the director to add a realm of another
cluster to a tenant's realm as a receiving partner, or to take one away (`PUT`, `DELETE`, `GET` on
`/v1/tenants/<t>/partners[/<name>]`, at `DIRECTOR_URL` with `RIGHTS_CHECK_KEY` as the bearer, both
in its Secret `rights-check-<profile>`); it writes `accept` entries only. The declaration alone
opens nothing: the target tenant has to name the component in `spec.partnerCommissioners`, which
an administrator writes in git. The director commits, the composition makes the identity
provider, and the component holds no credential of the realm (docs/guides/identity-brokering.md).

**A component that gives people positions** -- a checkout that makes a buyer a customer, a course
catalog that makes a participant a student -- gives and takes them at the registrar
(`POST /v1/tenants/<t>/actions/give-position` and `.../take-position`, body
`{"person": "<id>", "position": "<name>"}`, with `RIGHTS_CHECK_KEY` as the bearer). The key is the
one any component that holds a key has in its Secret `rights-check-<profile>`, and the registrar's
address is `spec.package.valueMapping.platform.registrarUrlKey`. The key alone opens nothing: the
tenant `<t>` names the component, by its tenant and profile, and the positions in
`spec.positionGivers`, which an administrator writes in git: the tenant whose positions are given is
the one that consents. The registrar admits it for exactly those positions of that tenant, never one
that holds `admin` on the tenant or an app (itself or through an inclusion) and no role; the person is
one of `<t>`'s, and the operator records the component as who acted. The tenant's side:

```yaml
# Tenant <t>
spec:
  positions:
    - {name: customer, title: Customer, roles: [{app: acme-shop, role: user}]}
  positionGivers:
    - {tenant: shop, component: acme-checkout, positions: [customer]}
```

A position that administers is refused when the tenant is written: `app-administrator` or
`tenant-administrator` by the schema (`422`), a position of the tenant's own that holds `admin`,
itself or through one it includes, by the admission webhook (`403`). At the registrar, a key that is
no position giver's, a position the tenant does not name for the component, and one that
administers are each `403`; a person who is not `<t>`'s is `404`. A take ends the person's sessions
in the realm ([iam.md §1.2](../concepts/iam.md)); a give takes effect at their next sign-in. The
routes and their answers: [iam.md §1.2a](../concepts/iam.md#12a-the-registrars-rights-routes).

**A component that makes accounts in a sign-up tenant** for an address it vouches for declares
`spec.requires.services.accounts.commission: true`, and the tenant names it in
`spec.accountCommissioners` (`[{tenant, profile}]`, written in git). Its Secret
`rights-check-<profile>` then carries `RIGHTS_CHECK_KEY` and `REGISTRAR_URL`:

```bash
curl -s -X POST "$REGISTRAR_URL/v1/tenants/customers/accounts" \
  -H "Authorization: Bearer $RIGHTS_CHECK_KEY" -H 'Content-Type: application/json' \
  -d '{"email": "ada@example.com"}'
```

`201 {"account": {"id", "username", "email"}, "positions", "link", "expiresAt"}` for a new address:
hand `link` to the person at once; it works once and for fifteen minutes, and ends signed in. `409
{"exists": true}` for an address that has an account: send the person to the ordinary sign-in.
`403` for a tenant that does not name the component or takes no sign-ups
([iam.md §1.1b](../concepts/iam.md)).

**A component that calls apps of other clusters for the person**, or takes such calls, declares
`spec.requires.services.partners` with `call` and `accept` (docs/guides/app-customization.md §1.1).

**A bridge called by the tenant's agents** turns one app's abilities, or a service elsewhere,
into tools for a program that acts for a person. It is an entry of its own, never part of the
app's, with `classes: [bridge]` (exclusive) and a way from `agents` in `spec.bridge`:

```yaml
spec:
  classes: [bridge]
  launch: none                      # nobody opens a bridge
  trustTier: certified
  package: {chart: {repository: oci://example/charts, name: openproject-tools, version: "1.0.0"}}
  bridge:
    app: {profile: openproject, versions: ["15.4.0"]}   # the app it uses, in the same tenant
    ways:
    - {name: tools, caller: agents, callee: app, protocol: mcp, speaksAs: person,
       endpoint: {service: openproject-tools, port: 8765, path: /mcp}}
```

Installing it opens the way from its pods to the pods of the app it connects and nowhere else in
the tenant. Admission refuses a bridge that anybody opens, that exposes anything, that provides a
contract or declares integrations, that vouches for people, that is an addon, or that is placed by
default.

What the platform does with it, and nothing needs granting for:

- The bridge's pods are left out of the tenant's baseline and admit only their callers: the tenant's
  components that provide the contract `tool-calls` and speak as a person (declare vouching,
  above). Those may reach every such bridge.
  Such a component is admitted whether a tenant installed it or the platform placed it.
- It keeps no credential of its app: the credential for a call arrives with the call. Egress beyond
  the tenant is a privilege like any other (`requires.privileges.egress`) and opens only once the
  tenant's approver granted it. Data it keeps about a person is its own and carries the duties of an
  app's.
- A way to `outside` may be packaged as an `api` with a `baseUrl`: a tool server outside the
  cluster. It connects no app of the tenant and runs nothing in it, so the egress granted to it is
  given to the components that call it.
- A way to `partner` runs in the tenant and names the partner's realm in
  `requires.services.partners.call`. A call through it is for the bridge itself: the rights check
  asks `can_use` on the bridge, and the token it is handed (scope `app-<bridge>`) names its partner
  client, which exchanges it for an assertion towards the partner. Its pods reach the tenant's realm
  for that exchange; the service itself is granted egress.

A bridge whose way names an `endpoint` is made known to the components that may call it: each finds
a ConfigMap `agent-bridges-<component>` in its namespace, whose one key `AGENT_BRIDGES` lists the agent bridges by
install name with their address and the app a call is for
([bridges.md §4.4](../concepts/bridges.md#44-ways-from-the-agents)). The list grants nothing: the
way to a bridge is the network policy above.

A bridge whose tools depend on the app's add-ons names a chart value in
`spec.bridge.addonsValuesPath` (for example `activeModules`). The platform writes there the IDs
(`package.addon.id`) of the add-ons selected into the app it connects in its tenant, as a list, and
an empty list while there are none or the app is not installed. When that selection changes, the
bridge is rendered again. It learns the IDs and nothing else of the tenant's configuration.

A bridge to an app that works on a person's files names the homes it works in under
`spec.bridge.homes` (`{contract: file-store, endpointKey: home.url}`). While the app it connects is
granted that contract as the person, a call to the bridge carries a token the home accepts, the
chart value holds the home's address, and the bridge's pods reach the home
([bridges.md §4.4](../concepts/bridges.md#44-ways-from-the-agents)). The value is absent without
the grant: the bridge then answers that no access to the files was granted.

An install is a bridge when its profile says so. One made before its profile was on the cluster is
made as an app; once the profile arrives and says bridge, that instance is replaced, and it has
rolled out nothing in the meantime.

**An app that opens mailboxes with the person's sign-in token** (IMAP XOAUTH2) declares
`spec.requires.services.mail.imap.tokenSignIn: true`, beside the sign-in client it needs
(`spec.requires.services.identity.oidc`). Its client is given the optional scope `mailbox`; a token
the app obtained by asking for that scope opens the mailbox of the person it was issued to, and
nothing else of the app's does. Without the declaration no token of the app is accepted by the mail
server. On a cluster that does not run its own mail server, or for a tenant without mailboxes
there, the declaration is accepted and grants nothing
([app-customization.md §1.1](app-customization.md)).

**An action** is a step another component runs: one image at one build, started for one call. It
is an entry of its own with `classes: [action]` (exclusive), a package of exactly one pinned image,
and a block `spec.action`:

```yaml
spec:
  classes: [action]
  launch: none
  trustTier: certified
  package:
    images:
    - repository: registry.example/steps/ocr
      digest: sha256:…                  # the one build a run starts
  action:
    command: ["/ocr"]                   # reads the inputs on stdin, writes the outputs to stdout
    deadlineSeconds: 120                # the longest one attempt may take
    resources: {cpu: 500m, memory: 256Mi}
    inputs: {type: object, properties: {file: {type: string}}}
    outputs: {type: object}
    agentBridges: [nextcloud-files]     # what the caller may call on its behalf
```

Installing it deploys nothing. A component that declares `requires.services.runs` starts a run of
it through the dispatcher; the run's pod reaches that component and, where the action's
`requires.privileges.egress` was granted, what that names. The command's contract and what a run is
told are in [reference/dispatcher-api.md](../reference/dispatcher-api.md).

An action that calls a service outside the cluster declares the credential it needs under
`spec.secrets.supplied`, as an app does, with one difference: a field's `valuePath` is the name
the value has in the credential's file.

```yaml
  secrets:
    supplied:
    - name: cloud                       # the file /run/credentials/cloud.env
      displayName: Cloud account
      description: A token of the account the step works in.
      fields:
      - key: token
        valuePath: CLOUD_TOKEN          # a line CLOUD_TOKEN='…' in that file
        format: token
```

The tenant's Admin Console lists it under Credentials once the action is installed. Until it is
set the action is not Ready (`CredentialsPending`) and no run of it starts. A run of that action,
and of no other, reads the files; a value changed in the console reaches the next runs within the
hour. Removing the action removes what was asked for.

**A profile may say where its app comes from upstream** (`spec.upstream`), so that a catalog's
tools can tell when upstream has released something newer
([versioning.md §4.3](../concepts/versioning.md)). One entry per source:

```yaml
spec:
  upstream:
    - name: notes-web
      source: github-releases            # github-releases | github-tags | oci | helm
      repository: acme/notes
      asset: notes-web-{version}.zip     # github-releases; for helm, the chart's name
      versionFile: images/notes/versions.env
      key: NOTES_VERSION
      series: 2.x                        # optional: follow 2.x, report 3
      scheme: semver                     # or semver-0: a new 0.x minor breaks
      checksum: upstream-checksum-file   # sha256-of-asset, cosign, digest, commit
      checksumKey: NOTES_WEB_SHA256      # where the asset's SHA-256 is pinned
      maintainer: acme-apps
      # hold: {reason: "3.0 drops the export the import relies on"}
```

The platform does not read it, so it changes nothing on a cluster.

### 4.1a An app with no single sign-on: declare the sign-in sidecar

For an app that, in the edition you publish, can do neither OIDC nor SAML. Only in a catalog of
the whole cluster: the handler is a companion (§2), and a tenant's own catalog brings none.

1. **Declare it** in the profile, under `requires.services.identity.sidecar`
   ([app-customization.md §2.3a](app-customization.md) has every field): the app's front page and
   its own sign-in page as `entryPaths`, and what the handler needs of the app — `database`,
   `secrets`, `appPort` — and no more. Put the app's own sign-in calls under the entry's
   `denyPaths`, above all a first-run or setup call.
2. **Write the handler**, one file, and add it to the bundle as the ConfigMap
   `<profile>.sign-in-handler` with the key `handler.js` and the labels
   `gentianos.io/profile-name: <profile>` and `gentianos.io/asset: sign-in-handler`:

   ```js
   module.exports = {
     // person: { email, name }; ctx: { sessionSeconds, origin, log }
     async onLogin(person, ctx) {
       // find or make the person's account in the app, as an ordinary member;
       // make a session that ends after ctx.sessionSeconds
       return { redirect: '/home', cookies: [{ name: 'session', value: token }] };
     },
   };
   ```

   It may use `pg`, `mysql2` and `jsonwebtoken`, which the sidecar's image carries, and what the
   profile declared (`DB_*`, `SECRET_<NAME>`, `APP_URL`). It cannot reach anything else, it never
   writes to the browser, and it must not give anybody a password, administrator's rights or a
   shared account. The full contract and two worked handlers are in gentian-apps
   (`images/gentian-sidecar-sso-saml/README.md`).
3. **Test it against the app itself**, at the version the chart pins, before publishing: a handler
   depends on how the app keeps a session, which no vendor promises to keep.

The digest of the bundle covers the handler. A changed handler is a new digest, and reaches a
cluster only when an install is moved to it.

### 4.1b A component the platform places

A profile is *installable* — a tenant's administrator installs it — unless it says where the
platform places it:

```yaml
spec:
  classes: [app]
  placement:
    tenants: users        # every (the platform tenant too), platform (it alone), users (all but it)
    while: storeOffered   # optional: storeOffered, or llm (the cluster serves models)
```

The director writes a placed profile into each tenant it names, as an entry of the tenant's apps
marked `placed: true`, and takes it out when the condition stops holding; nobody installs,
uninstalls, moves or changes it by hand, and an export leaves it out. A profile placed under a
condition must own no data. Only a cluster's own catalogs place.

A placed component that declares a database (`requires.services.database`) has one of its own,
named after it like an installed app's, and is told of it as a Secret
(`valueMapping.database.secretNameKey`). When the placement ends only the component is removed:
the database stays, shows as an uninstalled app's data and is destroyed by a purge of that name,
which is refused while the component is placed. The desktop is the exception: its database is the
tenant's own and lives as long as the tenant.

A profile placed `while: llm` is found through the index (`placedWith: llm`) before it is on the
cluster, and is installed into every user tenant at the build the index lists, as an
ordinary entry: it is uninstalled when the cluster stops serving models, and refused to anyone who
asks to uninstall it.

The operator renders every chart. The tenant's network policies select an app's pods by the labels
`gentianos.io/app: <app>` and `gentianos.io/tenant: <tenant>`. The operator sets both on the pod
template of every Deployment, StatefulSet and Job after the chart is rendered, replacing what the
chart wrote under either key, so a chart needs no value for them. Into the values of a chart it
does not place it also writes them as `podLabels`, for the Job of a Helm hook, which is not
rendered with the rest. A placed chart is told only what it declares: no `podLabels`, no trust
anchor, and pull secrets only where the tenant declared a repository; its pods are selected by
their Helm release.

A profile of platform trust whose chart and images are private is placed in the platform tenant
once that tenant holds a set credential for it, and stays when the credential goes, so it may own
data:

```yaml
spec:
  trustTier: platform
  placement:
    tenants: platform
    while: credentialSet
  package:
    images:
      - repository: registry.example/acme/gentian-thing-api
        digest: sha256:…
```

The credential belongs to a repository declared for that profile alone (`app` on
`PUT /v1/tenants/{t}/repositories/{name}`): only that component is told of it, and it is told of no
other. `package.images` is required. Admission refuses a pod in the namespace that names one of
those repositories at another digest (a Kyverno `Policy`, `image-pins-<component>`, in Enforce). The
chart stays pinned by its version: the Helm provider has no digest to pull one by, so publish
versions that are never reused.

`defaultForTenants`, `defaultForPlatform`, `defaultWhereStoreOffered` and the
`gentianos.io/requires-capability` annotation are what catalogs said before `placement`; they are
read as the placement they meant for one more release, and are then removed.

### 4.1c Reaching the app and letting it reach out

A profile states every way into the app (`spec.expose[]`) and every way out of the tenant
(`spec.requires.privileges.egress[]`). Nothing else is open: a pod of a tenant reaches the
cluster's DNS, the API server and what its declarations open, and nothing outside
([edge.md](../concepts/edge.md)).

| The app needs | The profile declares | Who decides |
|---|---|---|
| People use it in the browser, signed in | `expose[]`: `surface: gateway`, `authMode: oidc` | nobody: always on |
| Pages for anyone on the internet | `surface: perimeter`, `authMode: none` | the tenant's perimeter approver |
| Clients on the internet with a credential the app issued (sync, API keys, webhooks) | `surface: perimeter`, `authMode: app` | the tenant's perimeter approver |
| Other components of the cluster call it with a credential the app issued; nothing outside | `surface: inside`, `authMode: app`, a `subDomain` | the tenant's perimeter approver |
| A program acts as a person with a token of the tenant's realm (`trustTier: platform`, class `app`, at most one) | `surface: gateway`, `authMode: bearer`, a `subDomain` | the tenant's perimeter approver |
| Hosts outside whose names the profile knows | `egress[]` with `hosts` | the tenant's perimeter approver, or a trusted domain |
| Hosts outside that each installation chooses | `egress[]` with `hostsAtApproval: true` | the tenant's perimeter approver, who names the hosts |
| A protocol that names no host, or an address chosen at run time | `egress[]` with `rule` | the tenant's perimeter approver, shown the addresses |

One example per row:

```yaml
expose:
  - {name: web, surface: gateway, authMode: oidc, backend: {service: notes, port: 8080}}
  - {name: site, surface: perimeter, authMode: none, subDomain: notes-public, paths: ["/public/"], backend: {service: notes, port: 8080}}
  - {name: dav, surface: perimeter, authMode: app, subDomain: dav, paths: ["/dav/"], backend: {service: notes, port: 8080}}
  - {name: api, surface: inside, authMode: app, subDomain: notes-api, paths: ["/api/"], backend: {service: notes, port: 8080}}
  # trustTier: platform only:
  - {name: tokens, surface: gateway, authMode: bearer, subDomain: notes-mcp, backend: {service: notes, port: 8080}}
requires:
  privileges:
    egress:
      - name: graph
        hosts: [graph.microsoft.com, login.microsoftonline.com]
        reason: "Reads the calendars of people who connected their Microsoft account."
      - name: erp
        hostsAtApproval: true
        reason: "Sends approved invoices to the ERP this installation names."
      - name: smtp
        rule:
          to: [{ipBlock: {cidr: 203.0.113.25/32}}]
          ports: [{protocol: TCP, port: 587}]
        reason: "Submits mail to the relay at 203.0.113.25, which has no name the app could use."
```

Choosing the form of an egress request:

- **The names are known: `hosts`.** One name each, lower case, `:port` where it is not 443; a
  pattern is not a host. All of a profile's hosts are one request, answered once. The connection is
  TLS that opens with the host's name, and passes the outgoing gateway, which records it.
- **The installation chooses: `hostsAtApproval: true`.** The approver names the hosts
  (`kubectl gentian apps approve <app> egress/<name> --tenant <t> --host <host>`), and the grant
  opens those alone. No trusted domain answers such a request, and an install does not approve it.
- **Chosen at run time, or no host name: `rule`.** A `NetworkPolicyEgressRule` by address. The
  approver sees addresses and ports, nothing passes the gateway, and nothing records it. Never a
  rule when the names are known.
- **Exactly one form per request**, and a `reason` (ten characters at least) that tells the
  approver what is reached and why, in words they can judge.
- **A host the cluster serves itself** (another tenant's app, an inside entry) is declared under
  `hosts` like any other. It is not carried by the gateway: the cluster's DNS gives the edge's or
  the inside Gateway's address, and the grant opens that fleet's pods. An inside entry is reached
  only this way.
- **An agent bridge to a tool server outside** (packaged as `api` with a `baseUrl`) declares the
  egress its callers use: once its requests are answered, the components that call agent bridges
  reach those hosts.
- **Sign-ins at outside services** (`bridge.ways[].outside.signIn.oauth.issuer`) go through the
  liaison, which reaches those hosts once the bridge's own requests are answered. The bridge
  declares no egress for them.

The tenant's perimeter approver then answers each request in the Admin Console or with
`kubectl gentian apps approve <app> egress/<name> --tenant <t>`, and each entry with
`kubectl gentian exposures approve <app instance> <entry> --tenant <t>`. Operating both:
[edge.md](edge.md).

### 4.2 Generate the index

Take the build script from gentian-apps and run it. It is on that repository's `develop` branch:

```bash
curl -fsSLo scripts/build-catalogue-source.py \
  https://raw.githubusercontent.com/gentian-org/gentian-apps/develop/scripts/build-catalogue-source.py
python3 scripts/build-catalogue-source.py --out dist/catalogue
```

```
Catalogue source at dist/catalogue: 1 entries (1 ie)
  a cluster browsing this source lists 1; the other 0 are the App Store's to present.
```

`dist/catalogue` now holds `index.yaml`, `profiles/acme-notes.yaml` and `listings/acme-notes.yaml`.
This profile has no companions, so the published file is `profile.yaml` byte for byte. A catalog
that is added for a whole cluster may give a profile companions: put their sources in the profile's
directory and list them in a `kustomization.yaml` beside `profile.yaml`, as §3 describes.
Check the digest yourself:

```bash
grep digest dist/catalogue/index.yaml
echo "sha256:$(sha256sum dist/catalogue/profiles/acme-notes.yaml | cut -d' ' -f1)"
```

The two lines show the same number. Add `dist/` to `.gitignore`: it is built, not kept.

If you would rather keep the served layout in git directly — `profiles/<name>.yaml`, flat — write the
files there and generate only the index with the tool gentian-os ships:

```bash
python3 scripts/tools/build-catalogue-index.py <directory-holding-profiles/>
```

Each file there is then the bundle as served: write the companions into it yourself, after the
profile, separated by `---`. The tool takes the digest of the whole file.

### 4.3 Publish it as static files

Any web server that serves the directory over **https, on port 443, at a public address, without a
login and without a redirect** will do.

**GitHub Pages.** In the repository's settings set Pages → Source to "GitHub Actions", and add
`.github/workflows/catalogue.yaml`: <!-- not in this repository -->

```yaml
name: Catalogue
on:
  push:
    branches: [main]
jobs:
  publish:
    runs-on: ubuntu-latest
    permissions:
      contents: read
      pages: write
      id-token: write
    environment:
      name: github-pages
      url: ${{ steps.deploy.outputs.page_url }}
    steps:
      - uses: actions/checkout@v4
      - run: pip install pyyaml
      - run: python3 scripts/build-catalogue-source.py --out dist/catalogue --with-landing-page
      - uses: actions/configure-pages@v5
      - uses: actions/upload-pages-artifact@v3
        with:
          path: dist/catalogue
      - id: deploy
        uses: actions/deploy-pages@v4
```

The catalog's address is then `https://<owner>.github.io/<repository>`.

**GitLab Pages.** `.gitlab-ci.yml`:

```yaml
pages:
  image: python:3.12
  script:
    - pip install pyyaml
    - python3 scripts/build-catalogue-source.py --out public
  artifacts:
    paths: [public]
  rules:
    - if: $CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH
```

The project's Pages must be visible to everyone; the address is the one GitLab shows under
Deploy → Pages.

**Any web server.** Copy `dist/catalogue/` to the document root and serve it with a certificate a
public authority issued.

Check from outside that both files are there and that neither answer is a redirect:

```bash
curl -sI https://<host>/<path>/index.yaml | head -1
curl -sI https://<host>/<path>/profiles/acme-notes.yaml | head -1
```

Both must answer `200`.

### 4.4 Or publish it as an OCI artifact

For profiles that must not be public, on a registry that asks for a credential. The catalog is
the directory of §4.2 — `index.yaml`, `profiles/<name>.yaml`, optionally `packages/<name>.yaml` —
packed into one gzip'd tar and pushed as an artifact of its own type, with [oras](https://oras.land):

```bash
python3 scripts/build-catalogue-source.py --out dist/catalogue
tar -C dist/catalogue -czf catalogue.tar.gz index.yaml profiles
oras login ghcr.io -u <user>            # a token that may push to the package
oras push ghcr.io/acme/catalogues/acme:1.0.0 \
  --artifact-type application/vnd.gentianos.catalogue.v1 \
  catalogue.tar.gz:application/vnd.gentianos.catalogue.v1.tar+gzip
```

What the cluster reads:

- **One manifest, one layer.** An OCI image manifest whose `artifactType` is
  `application/vnd.gentianos.catalogue.v1` (on a registry that keeps no artifact type, its config's
  media type), with exactly one layer of media type `application/vnd.gentianos.catalogue.v1.tar+gzip`.
  An image index, another type or a second layer is refused. The manifest is at most 256 KiB, the
  layer at most 10 MiB.
- **The tar holds plain files below plain directories.** Paths are relative and stay inside the
  catalog (`./index.yaml` is `index.yaml`); an absolute path, `..`, a symbolic or hard link, a
  device, or a name written twice refuses the whole artifact. It unpacks to at most 32 MiB, in at
  most 4096 entries, each file at most 1 MiB. What is not `index.yaml`, `profiles/<name>.yaml` or a
  step, `profiles/<name>/<hex>.yaml`, is ignored, as beside an address.
- **The tag is resolved to a digest** each time the artifact is pulled. The manifest is held to the
  digest the reference names (`…@sha256:<digest>`) or the registry states, the layer to the digest
  the manifest names. A pulled artifact is kept for five minutes, like an index.

**It is read with the credential of a repository declared for its owner.** Declare the registry
first, as for private charts (§8), and set its credential under Credentials in the Admin Console:

```bash
kubectl gentian repositories declare acme --tenant demo --url oci://ghcr.io/acme
kubectl gentian catalogues add acme --oci ghcr.io/acme/catalogues/acme:1.0.0 --repository acme --tenant demo
```

A repository of the cluster, for a catalog of the whole cluster, is declared by the cluster's
administrator at the director (`PUT /v1/clusters/<cluster>/repositories/<name>` with
`{"role": "apps", "type": "oci", "url": "oci://…"}`) or as a `Repository` in
`clusters/<cluster>/kernel/claims/`; its credential is `repository-<name>` under the cluster's
Credentials. The command above declares a tenant's only.

- **A tenant's catalog is read with a repository of that tenant's, and a catalog of the whole
  cluster with one of the cluster's.** The repository named must be declared for the same owner the
  catalog is: a repository of another tenant, of the cluster for a tenant, or of a tenant for the
  cluster is refused with `422`, in the words a repository nobody declared is refused in. The
  credential is read from the vault, at the one path that owner's repository credentials are kept at,
  when the artifact is pulled; it is not asked for when the catalog is added.
- **The credential goes to that repository and nowhere else.** The artifact must lie inside the
  repository's address (`ghcr.io/acme/…` inside `oci://ghcr.io/acme`). A login is sent to the
  registry, or to the token realm the registry names when that realm is of the registry's own
  registrable domain (`ghcr.io`'s is `ghcr.io`, `registry-1.docker.io`'s `auth.docker.io`), and is
  traded there for a token to pull this one repository. A credential that is a single token is sent
  to the registry as it is and never traded. A repository that declares no credential is read
  anonymously.
- **The registry is held to the rules of an address (§7).** The reference has no scheme: it is
  pulled over https, on port 443, from a host name that resolves to public addresses only, checked
  again when the connection is made; no proxy. A manifest that redirects is refused. A layer may be
  redirected to where the registry keeps its blobs — `ghcr.io` always does — to an https host on 443
  that passes the same checks, without the credential; what arrives there is held to the layer's
  digest.
- **Who adds one** is who adds an address: the cluster's administrator, for the cluster or a tenant,
  and a tenant's administrator for their own tenant where catalogs are delegated (§5).

From there it is a catalog like any other: the index lists, an install is pinned to the digest of
its bundle, the bundle is checked (§2), the profile is committed with the catalog as its origin,
and a tenant's catalog brings profiles only and installs in that tenant only.

## 5. Add it, list it, install from it

Sign in first: `kubectl gentian login`.

**For every tenant of the cluster** (the cluster's administrator):

```bash
kubectl gentian catalogues add acme https://acme.github.io/acme-catalogue
```

**For one tenant** (the cluster's administrator):

```bash
kubectl gentian catalogues add acme https://acme.github.io/acme-catalogue --tenant demo
```

**For one tenant, by that tenant's own administrator.** The cluster's administrator delegates it
once, and the tenant's administrator then runs the same command:

```bash
kubectl gentian tenants delegate-catalogues demo on        # the cluster's administrator; or: tenants set demo --admins-add-catalogues=true
kubectl gentian catalogues add acme https://acme.github.io/acme-catalogue --tenant demo
```

Delegation is off for every tenant until it is turned on, and `off` turns it off again. A tenant's
administrator removes only catalogs the tenant added.

**A catalog kept as an OCI artifact** (§4.4) is added by naming the artifact and the repository
it is read with, by whoever may add an address — for the cluster with a repository of the cluster's,
for a tenant with one of that tenant's:

```bash
kubectl gentian catalogues add acme --oci ghcr.io/acme/catalogues/acme:1.0.0 --repository acme --tenant demo
kubectl gentian catalogues add ours --oci registry.example.com/ours/catalogue@sha256:<digest> --repository ours
```

A tenant's catalog cannot take the name of a catalog of the whole cluster, and the other way
round. Two tenants may each have a catalog called `acme`; each sees its own.

**List** what a tenant installs from, or everything the cluster declares:

```bash
kubectl gentian catalogues list --tenant demo
kubectl gentian catalogues list
```

```
CATALOGUE  FOR           ADDED BY     ADDRESS
gentian    every tenant  the cluster  https://gentian-org.github.io/gentian-apps
acme       tenant demo   the tenant   https://acme.github.io/acme-catalogue
private    tenant demo   the tenant   oci: ghcr.io/acme/catalogues/acme:1.0.0 (repository acme)
Tenants whose administrators may add catalogues of their own: demo.
```

**See what is on offer and install:**

```bash
kubectl gentian apps list --tenant demo --available
kubectl gentian apps install acme-notes --tenant demo
```

`apps install` looks the entry up in the catalogs the tenant sees and sends its coordinate,
`acme/acme-notes`, and the digest the index lists. When two catalogs serve the same name, say which
with `--from <catalogue>`. A catalog without an index is installed from with both stated:
`--from acme --digest sha256:<hex>`.

**Remove** a catalog:

```bash
kubectl gentian catalogues remove acme --tenant demo
```

What was installed from it stays installed.

**Rename** a catalog in place rather than removing and re-adding it (the cluster's administrator,
with `--tenant` as without):

```bash
kubectl gentian catalogues rename acme acme-apps --tenant demo
```

One commit renames the source entry, the `catalogue:` of every app entry and add-on pin installed
from it, and the origin of every profile materialized from it; no digest changes, so nothing is
rolled out, and the next install from the new name is the same profile again. Removed and re-added
under another name, the profiles would keep the old origin and an install from the new name would be
refused as another origin's (§7).

## 6. Updates

A changed profile is a new build with a new digest, and so is a changed companion: the digest is of
the whole file. Publishing it changes nothing on any cluster:
every install is pinned to the digest it was made at.

To move a tenant to the new build, publish, and install again:

```bash
kubectl gentian apps list --tenant demo --available     # INSTALLED shows "other build"
kubectl gentian apps install acme-notes --tenant demo   # "Moving acme-notes in demo to this build"
```

The index is cached for five minutes, so a build published a moment ago may not be listed yet.
The index repeats each build's `platform` floor beside its digest and version, so a cluster can say
which entries it cannot install without fetching them.

A profile is one object for the whole cluster, and it is the newest build any tenant installed.
Every build a tenant installed is kept beside it as a `ProfileBuild` (`builds/<profile>-<12 hex of
the digest>.yaml` in the catalog directory): a tenant pinned to another build than the profile's
current one is rendered from its build, so two tenants on two builds of one app do not touch each
other, and a tenant moved back to a build it ran finds it on the cluster without a fetch. What holds
such an install is a companion the build brings that differs from the one on the cluster
(`CompanionMismatch`): companions are one object per name, like the profile.

A move is one guarded operation, whoever asks for it ([versioning.md](../concepts/versioning.md) §5):
the app's data is exported first, to the platform's own storage; the new build rolls out; once its
release is ready the profile's `restore.verify` command runs; a build that does not come up within
fifteen minutes or does not verify is rolled back, and the instance runs the build it ran. The
Component's `status.rollout` records the build it runs, the move's target, its phase and why it
ended as it did; `kubectl gentian apps outdated` reads it for every tenant. A move that ended badly
is tried again only when somebody asks: installing the pinned build again, or `kubectl gentian apps
move-outdated`.

Who may move an app is its update mode's to say: the cluster's policy on the claim
(`spec.catalogue.updates`), an override per tenant and app (`kubectl gentian apps update-mode`),
and a customization at L3 or above that carries upgrade risk, which puts the app on a manual move.
Under `latest`, the default, the platform moves apps to the newest build their floor admits inside
the cluster's window, one tenant first; under `manual` the cluster's administrator does
(`kubectl gentian apps move-outdated`); under `tenant` the tenant's administrator may. A profile's
floor is `spec.requires.platform`: a build whose floor is above this platform's version line is
listed with the reason and not installed. A build whose profile has a field or a value this
platform's schema does not have is not installed or moved to either, whatever its floor says: it was
written for a newer platform, and the refusal names the fields. The app stays at the build it runs
until the platform it needs runs here.

### What a newer build leaves behind

**Nothing a bundle brought is removed automatically.** The Application that applies the catalog
directory does not prune, for companions as for profiles. A companion a new build no longer brings
stays on the cluster, and so does a profile after its last uninstall. That is deliberate: a tenant
moved back to the older build finds its pieces, and the data of an uninstalled app is purged with
its profile. What stays is no longer checked and no bundle owns it — and an `OIDCPackCatalog` left
this way is still read.

**One exception: what the platform's schema no longer takes.** A profile or a build that an earlier
release wrote in a shape this one does not have (a class or a field it removed) can never be applied
again, and while the catalog directory lists it, Argo CD's diff of the whole directory fails. The
director takes such files out of git at start and every 30 minutes, as one commit by
`platform:catalogue` that names each file. The objects stay on the cluster, so an installed app keeps
running and retained data stays where its purge finds it; removing the profile from the cluster is
the residue removal below, as for any profile. A build whose bundle carries a profile of such a
shape stays in git; the operator refuses it (`Verified=False`, reason `BundleRefused`) and renders
no tenant from it.

A shape this release does not have is also what a profile written for a newer one looks like. If
such a profile reached the catalog directory while an older platform ran, and the pass took it
out, the director writes it back once the platform's schema takes it, from the build a tenant
pins and under the same `platform:catalogue`: the build written last that the schema takes, byte
for byte. A profile no tenant pins is not written back.

The cluster's administrator sees what is left, and removes one piece at a time:

```bash
kubectl gentian catalogues residue
kubectl gentian catalogues residue remove OIDCPackCatalog/xwiki-ce-oidc
```

The list holds four classes, each object with the profile it names, why it is listed and when it was
created (the cluster does not record when a piece stopped being owned):

| `WHY` | What it is |
|---|---|
| `dropped` | An object of a companion kind that names a profile on the cluster — by its label `gentianos.io/profile-name`, or by a name only that profile's companion has — and that the bundle now materialized for the profile does not bring. |
| `orphaned` | One that carries the label of a profile that is not on the cluster. |
| `unowned` | One that no bundle owns and that names no profile with a bundle: what installations from before bundles left. A `Composition` that composes an app and is not `app-default` (the platform's own on clusters installed by earlier releases), any `OIDCPackCatalog`, and a `ConfigMap` or `Customization` carrying the asset or the profile label. |
| `unused profile` | A materialized profile that no tenant has installed or switched on as an add-on, and for which no tenant retains data. |

Never listed: `app-default`; anything a chart ships (the platform's profiles, its own pack catalog);
anything a bundle on the cluster brings; a pack catalog that declares a service client; a
`Composition` that composes anything but an app; and anything in a namespace other than the one the
catalog is applied in — no object of a tenant's namespace is ever looked at. A profile whose bundle
cannot be read owns nobody knows what, so nothing that names it is listed; and when what a tenant
retains could not be read, no profile is listed as unused. The list says which of the two it could
not establish.

**`IN EFFECT` is the one column that says a leftover still changes behavior.** An app's clients are
configured from the one `OIDCPackCatalog` that carries its profile's label (an extension's, from its
parent profile's), and from no other. A leftover pack catalog is `YES` when it is the only one
labeled for an installed profile; `contested` when another catalog carries the same label, and the
profile's clients are then refused (the tenant's `IdentityReady` is `False`, `OIDCClientRefused`)
until one of the two is removed; `no` otherwise. Removing one that is in effect changes what the
next sign-in client is given.

Removing asks for the name typed again, and removes exactly the one object named:

- **A companion** is deleted from the cluster by the operator. It works the list out again at that
  moment and deletes only an object that is on it, so a companion a bundle brings, `app-default`, or
  a ConfigMap that is nobody's companion is refused with the reason, and so is an object a new
  install adopted a moment ago. It is also refused while a bundle file in the deployments repository
  declares the object, or Argo CD still finds it declared: what is declared would be applied again.
- **An unused profile** is first removed from the deployments repository: its bundle, the carrier
  beside it and its kustomization entries, as one commit in the person's name. That is refused while
  any tenant's manifest names the profile, or a tenant retains data for it. The object is then
  deleted from the cluster by the operator, once Argo CD reports that the directory no longer
  declares it — a few minutes at most; the list shows the profile until then, and the command can
  be repeated. Pruning is not switched on for this: it would remove everything else that is left
  over in the same sync. The companions the profile's bundle brought stay, and are then listed as
  `orphaned`.

The answer says what was deleted, or why nothing was. From the console's side these are
`GET /v1/clusters/<cluster>/catalogue/residue` at the usher (whoever may audit the cluster) and
`POST /v1/clusters/<cluster>/actions/remove-catalogue-residue` at the director (whoever may
configure it).

**A tenant's administrator sees the leftovers of the apps the tenant has, and removes them only on a
cluster with one user tenant.** A profile is on a cluster once, under one name, for every tenant
that installed the app, and so is what its bundle brought.

- *The read* is `GET /v1/tenants/<tenant>/apps/<profile>/residue` at the usher, for whoever may
  view the tenant. It answers only for a profile the tenant has, as an app or as an add-on that is
  switched on, and is not found for any other — it is no way to read the cluster's catalog. It
  holds the `dropped` and `orphaned` objects that name the profile or, for an app, one of its
  add-ons, in the shape of the cluster's list; never an `unowned` object or an unused profile, and
  nothing about another tenant or another profile. `removableBy` says who may remove them:
  `tenant` when the cluster's tenancy mode is `single` and this is its one user tenant, `platform`
  everywhere else.
- *The removal* is `POST /v1/tenants/<tenant>/apps/<profile>/actions/remove-residue` at the
  director, for whoever may install apps in the tenant, with the name typed again. On a cluster
  with more than one user tenant it answers 403: "These pieces are shared by every tenant that
  uses this app. Ask the platform admin to remove them." Otherwise it is the removal of a
  companion described above, with one more condition the operator checks when it works the list
  out again: the object is `dropped` or `orphaned`, names this profile, and the tenant has the
  profile. Anything else is refused and nothing is deleted.

The operator may delete a `Composition` for this, a right it did not have. It uses it only for one
that composes an app, is named `app-<profile>`, is not `app-default` and is on the list when asked.

## 7. What is checked, and what is not

**The catalog is not trusted.** It is a web server, possibly yours, possibly compromised — or a
registry, which is held to the same checks. That an
artifact was read with a credential earns its bytes nothing.

- **The digest pins the profile and its companions.** The director refuses bytes that do not hash to
  the digest the install named, and commits nothing. The operator checks again before every rollout:
  the profile in the cluster must be what the committed bytes say, and so must every companion — a
  missing one holds the rollout (`CompanionMissing`), and so does one that differs
  (`CompanionMismatch`, naming it and the field).
- **How closely a companion is compared.** A ConfigMap's data, an OIDCPackCatalog and a
  Customization have to be exactly what the bundle says. A Composition is Crossplane's kind and the
  operator has no schema for it: everything the bundle states has to be in the cluster unchanged,
  no pipeline step may be added or removed, and what each step is given (`input`, where the
  templates are) has to be exact; a field added beside those the bundle states, outside an `input`,
  is not noticed.
- **What a bundle holds is checked** (§2), at the fetch and again at rollout. A bundle that is the
  pinned build and holds what it may not is not rolled out (`BundleRefused`).
- **The digest does not pin the chart or the images the profile names.** A profile says
  `chart: {repository, name, version}`; what that registry serves under that version is the
  registry's to decide. Use immutable chart versions and image digests in your chart if you need the
  same guarantee further down.
- **What a chart contains is not inspected, and it is installed with the rights of the whole
  cluster.** Nothing reads the templates of the chart a profile names; the pods it starts are held
  to the admission policies, its other objects to nothing. Two things follow for secrets. An
  `ExternalSecret` a chart puts in the tenant's namespace can name only that tenant's store,
  `openbao-tenant-<tenant>`: it reads that tenant's app, repository and contract credentials, no
  path of the kernel and none of another tenant
  ([security/design.md §5](../security/design.md)). That holds for the stores that exist. A chart can still
  create objects of its own anywhere in the cluster, a secret store included, and can read a
  Kubernetes Secret directly, so a chart is trusted like the platform itself, and so is whoever can
  add the catalog it comes from. A Composition of your own that writes an `ExternalSecret` into
  the tenant's namespace names the tenant's store, as the operator's own do; one that names
  `openbao` there gets no Secret.
- **The address is checked**, when the catalog is added and again on every fetch: https only,
  port 443, no user name or password, and a host that resolves to public addresses only. Loopback,
  private and link-local ranges, carrier-grade NAT, metadata addresses, and names inside a cluster
  (`*.svc`, `*.cluster.local`, single-label names) are refused. Redirects are not followed.
- **An artifact is checked** (§4.4), when it is added and on every pull: its registry is a public host
  on 443 as an address is; it lies inside a repository declared for the catalog's owner, whose
  credential is the only one it is read with; its token realm is of the registry's registrable
  domain; a layer's redirect is followed to a public https host only and without the credential;
  the manifest and the layer are held to their digests, and the tar to plain relative files within
  the limits. One that stops passing is not read, and the listing or the install answers `502` with
  the reason.
- **A name is one profile.** A profile from a tenant's catalog is refused when a profile of that
  name already exists from another origin — a catalog of the cluster, another tenant's catalog,
  or a component the platform ships (`desktop`, `concierge`, `admin-console`). The refusal says the
  name is taken and to publish it as `<tenant>-<name>`. A cluster catalog's entry is refused the
  same way when a tenant's catalog already holds the name.
- **An address name the platform depends on is not an app's to take** (§4.1). The director refuses
  the install or the add-on (`422`); the operator holds the Component (`HostReserved`).
- **A tenant's own profile is installable only in that tenant.** The director refuses anybody else,
  and the operator refuses to roll out a Component in another tenant from it
  (`ProfileOfAnotherTenant`).
- **A sign-in handler runs only from a cluster catalog's pinned bundle.** A profile that declares
  `requires.services.identity.sidecar` brings code that is handed its app's signing key and
  database (§4.1a). The operator runs it only for an install pinned to a digest whose bundle, from
  a catalog of the whole cluster, carries it, and holds every other such install
  (`SignInSidecarRefused`). A tenant's own catalog cannot bring one.
- **A profile asks for a cluster role by name and cannot write one.** An entry under
  `requires.privileges.clusterRoles` names one of the roles the platform defines, and the
  ServiceAccount its chart runs under. The role is bound only where the platform has it, the
  cluster's `PlatformSecurityPolicy` permits it for the profile, and it was granted on the
  install; otherwise nothing is bound and the Component says why (`ClusterRolesBound`).
  Rules stated on an entry are ignored and make it bind nothing, so a catalog cannot obtain any
  access to the Kubernetes API for an app beyond a role of the platform's
  ([security/design.md §3.4](../security/design.md)).
- **A profile's own types are installed only once break-glass granted them.** An entry under
  `requires.privileges.apiExtensions` writes out the definitions; the chart's own are never
  installed. They must be new, namespaced types of the profile's own group, without a conversion
  webhook ([security/design.md §3.4](../security/design.md#3b-api-extensions--a-components-own-types-approved-by-break-glass), step 3b).
- **Nothing here is a license check.** Whether an app arrives is decided where its chart and images
  are pulled.

An app or an add-on named without a build — `{"profile": …}` with no coordinate and digest — is
installed only when its profile is already on the cluster. Otherwise the director refuses and says to
give the coordinate and the digest. The profile the installer placed (§1) is on the cluster with
no digest ever stated for it, so an install that names it without one meets none of the checks
above that start from a digest.

## 8. Private charts and images

A catalog at an address is public; the chart and the images need not be, and neither need the
catalog when it is an artifact (§4.4), which may be in the same registry. Declare the registry for the tenant,
then set its token:

```bash
kubectl gentian repositories declare acme --tenant demo --url oci://registry.example.com/acme
```

The token is set in the Admin Console of the tenant, under Credentials, as the name the command prints
(`repository-acme`); it is kept in the vault, as every repository's is, and becomes a pull Secret in that
tenant's namespace and its namespace for runs only. A chart whose address lies inside the declared registry
is pulled with it. The App Store app does both steps itself for what it sells; for your own registry
they are done once by the tenant's administrator.

## 9. Current limits

- **Public https addresses and public registries.** A catalog or a registry inside the cluster, on
  a private network, on another port, or behind a redirect (beyond a layer's, §4.4) is not fetched
  from, and no git repository is read for a catalog. What is private reaches a cluster through a
  credential (§4.4), never through a private address.
- **A tenant's own catalog serves profiles only.** Companions (§2) come from a catalog of the
  whole cluster. A tenant's own app that needs an OIDC pack, a Composition of its own or a sign-in
  handler has to be published in one.
- **Four kinds of companion, and no others.** A profile that needs anything else on the cluster does
  not bring it.
- **Two profiles that declare the same OIDC `clientId` are not told apart.** Each may bring a pack
  for it, and which one is used is not defined. gentian-apps' build refuses this inside one
  catalog; across catalogs nothing does.
- **Nothing a bundle brought is removed automatically.** It is listed, and removed one object at a
  time by the cluster's administrator (§6).
- **The installer's default profile has no pin of its own.** It is placed at a stated digest and
  compared with its recorded bundle at rollout (§1), but no second place states that digest: a
  profile replaced together with its bundle is not noticed.
- **A credential is sent to a catalog only as an OCI artifact.** An https address is public, and no
  credential is sent to one. A private catalog is an artifact read with the credential of a
  repository its owner declared (§4.4), for a tenant's administrator as for the cluster's.
- **A cluster-wide catalog artifact is read with a repository of the cluster's**, which only the
  cluster's administrator declares; a tenant's repository is never used for it.
- **No proxy.** The director connects to the catalog and the registry directly.
- **No console screen.** Catalogs are managed with the commands above.
- **Profiles are not removed automatically.** A profile stays in `clusters/<cluster>/catalogue/`
  after the last uninstall, because the data of an uninstalled app is purged with its profile. Once
  no tenant has it installed or retains data for it, it is listed as an unused profile (§6).
- **Removing a catalog does not remove what was installed from it**, and does not free the profile
  names it used.
