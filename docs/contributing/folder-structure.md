---
audience: contributor
type: contributing
---

# Repository Folder Structure

What lives where in `gentian-os`, and why each directory exists. For the system
model behind it see [architecture.md](../overview/architecture.md); for repo rules see
[../AGENTS.md](../../AGENTS.md).

The repo holds **four kinds of artifact**, and almost every directory is one of
them:

| Kind | Directories | Consumed by |
|---|---|---|
| Platform source (Go) | `api/`, `cmd/`, `internal/`, `hack/` | `go build` → one image holding sixteen programs (`cmd/`, built by the `Dockerfile`) |
| Declarative kernel state (YAML) | `kernel/`, `crossplane/`, `charts/` | Argo CD / Crossplane / Helm |
| Bootstrap tooling (Bash/Python) | `install.sh`, `scripts/` | a human running an install |
| Contracts & docs | `authz/`, `config/crd/`, `docs/`, `site/` | tests, envtest, readers |

---

## 1. Platform source

### `api/`

A Go module of its own (`api/go.mod`), licensed separately (`api/LICENSE`):
the resource types and the bundle index (`api/bundle`). The root module reaches it through a `replace`,
and `go.work` joins the two for commands run from the root. `./...` does not
cross into it, which is why the Makefile and CI name `./api/...` as well.

### `api/v1alpha1/`
The **syscall API**. One `*_types.go` per kind — `Tenant`, `TenantDomain`,
`ComponentProfile`, `Component`, `AppPackage`, `AppGrant`, `Customization`,
`IntegrationBinding`, `Branding`, `ResourcePlan`, `PlanOrdering`, `BackupPolicy`,
`TenantExport`, `TenantRestore`, `MailboxRemoval`,
`CredentialRequirement`, `OIDCPackCatalog`, `PlatformSecurityPolicy`,
`BundleSource`, `ProfileBuild` — plus
shared types (`types.go`, `profile_parts.go`, `catalogue_types.go`,
`customization_surface_types.go`, `security_types.go`, `tenancy.go`,
`catalogue_helpers.go`) and the controller-gen output
`zz_generated.deepcopy.go`.

This package is the only input to `make manifests`; CRD YAML and the chart's
`crds/` are generated from it and must never be hand-edited.

### `cmd/`
One directory per program. The `Dockerfile` builds sixteen of them into one
image, and a Deployment or Job picks its program by its command; `director-dev/`
is the only one not shipped.

| Path | Process |
|---|---|
| `main.go` | The operator. Wires every reconciler, the optional webhook server, the listener the other processes read from, and the OpenBao seeder onto one controller-runtime manager. Settings are environment variables supplied by the Helm chart — read this file first to learn what the operator runs. `pprof.go` is its profiling listener. |
| `director/` | The director: the only writer to the deployments repository. |
| `usher/` | Answers a signed-in person's reads: what is here, what they may open. |
| `custodian/` | Puts a credential a person supplies into the vault. |
| `confidant/` | Keeps secrets of a person for the components that act for them. |
| `registrar/` | Manages people at Keycloak, and asks the operator to give and take positions and roles. |
| `bouncer/` | The edge's access check, called by the Gateway per request. |
| `arbiter/` | The one way into the app instance of OpenFGA; the operator deploys it on demand in `system-authorization`. |
| `dispatcher/` | Starts a run for a component that asks, as one pod in the tenant's namespace for runs, and carries out the director's acts on a backup. |
| `run/` | The run program: the first process of a run's pod, between the action's command and the component that started the run (built as `run-program`). |
| `vault-migrator/` | What a release changes in the vault, run once per release as a Job of the chart. |
| `schema-check/` | Names what of a deployments repository the schema in this image no longer takes; a deployments repository runs it in its CI. |
| `homesync/` | Keeps the calendars and contacts the tenant's apps keep of their own equal to the tenant's home. One per tenant. |
| `porter/` | The platform's file dialog. One per tenant. |
| `liaison/` | Keeps a person's sign-ins at services outside the cluster. |
| `gitserver/` | Serves the deployments repository from inside a cluster that keeps it there (`--lite`). |
| `director-dev/` | The director on a laptop with stand-ins for its dependencies, for UI development. Not shipped in any image. |

### `internal/`
Implementation, split by concern rather than by kind:

| Package | Responsibility |
|---|---|
| `controller/` | The operator's reconcilers. `tenant_controller.go` and `tenant_reconcile_stages.go` are the tenant loop; `component_reconciler.go` installs each app; the rest are per-concern (identity, gateway and edge, database, storage, cache, mail, customization, backup and restore, authorization projection, tiles, …). |
| `controller/provisioner/` | Service-requirement provisioning helpers shared across reconcilers. |
| `apprender/` | What a tenant component's chart is installed with — the Helm `Release`, the Secrets and requirements its values read, its client at the tenant's realm, its post-install Job, its extensions — rendered from the profile; `controller/component_render.go` applies it. |
| `director/` | The director's API (`api/`), token verification (`authn/`), the questions it asks OpenFGA (`authz/`), catalog fetching and materializing (`catalogue/`), its git writes (`gitops/`), its client of the operator's listener (`lifecycle/`), and its contract-test fixtures (`directortest/`). |
| `usher/`, `custodian/`, `confidant/`, `registrar/`, `bouncer/`, `arbiter/`, `dispatcher/` | The other control-plane programs of `cmd/`, one package each. `dispatcher/` also holds what the operator and the dispatcher agree on: the table of who may start what, a run's labels and its environment. |
| `homesync/`, `porter/`, `liaison/`, `gitserver/` | The programs placed per tenant (home sync, file dialog, sign-ins at outside services) and the in-cluster deployments repository. |
| `vaultmigrate/` | What a release changes in the vault, run by `cmd/vault-migrator`. |
| `guard/` | The steps every user-callable route of the director, the registrar and the usher takes first: the request's id, the caller, and whether they may do the route's relation to its object. |
| `componentkeys/`, `vouchingkey/`, `tokenreview/` | The list of keys components hold, as the operator writes it for the services that recognize a component by its key; the key a component signs its statements about people with; identifying the caller behind a projected ServiceAccount token. |
| `openfga/` | OpenFGA's HTTP API and nothing more, for the kernel's client and the arbiter's. |
| `audit/` | One audit record per decision, change or identity event, in one envelope, on the service's own logger. |
| `placement/`, `composed/` | Which placeable components go in which tenants; removing what a composite left behind. |
| `credentialprobe/`, `perimetertraffic/` | Which credentials a person still has to supply for an app; what each tenant's public entries carry. |
| `platformversion/` | The platform's version line, and the floor a profile build declares against it. |
| `releaseindex/` | Reading the platform's release index (`docs/releases/index.yaml` as published on `main`). |
| `applifecycle/` | The operator's listener: the live state and the actions the director and the usher ask it for. |
| `authz/`, `membership/` | The Keycloak admin client; the realm's signed events: a person arriving or registering, or removed. |
| `catalogue/`, `profilebundle/`, `bundlestore/` | Resolving a tenant's app to a profile; checking that a profile is the build an install was pinned to; reaching a bundle in object storage. |
| `addresses/`, `hostnames/` | Where a component's entries answer; the address names an app may not take. |
| `issuerpattern/` | Matching an issuer against the Cluster claim's `spec.partners.allowedIssuers`, for the operator and the director. |
| `egress/`, `liaison/` | What carries a component's connections to hosts outside the cluster: the outgoing Gateways, a listener and Services per granted host, and the rules between callers and the fleet ([edge.md](../concepts/edge.md)); the liaison, which keeps people's sign-ins at outside services. |
| `tiles/`, `tilecatalogue/` | The tiles a desktop shows, and the format the operator writes them in. |
| `customization/` | Generic customization-ladder ordering and policy (L0–L6). App-neutral by rule — see [app-customization.md](../guides/app-customization.md). |
| `backup/` | What a tenant is made of, and capturing it. |
| `branding/`, `locales/` | The cluster's brand as pages read it; the platform's language set. |
| `resourceplan/`, `usage/`, `usagestatistics/` | Resource plans, usage records, and the usage statistics report. |
| `modelgateway/` | The model gateway as the operator administers it: per-app keys and the tenant's team. |
| `mailer/` | The platform's own plain-text mail to the cluster's administrators, through the SMTP settings kept for Keycloak. |
| `internal/kernel/secrets/` | OpenBao KV client, HKDF-SHA256 derivation, write-once seeding. |
| `internal/kernel/netpolicy/`, `internal/kernel/kernelnet/` | NetworkPolicy construction for tenant and kernel namespaces. |
| `internal/kernel/trustanchor/`, `internal/kernel/tenantshell/`, `internal/kernel/images.go` | Trust-anchor bundle, tenant namespace scaffolding, pinned kernel image refs. |
| `keycloak/`, `oidc/` | Keycloak realm names and shell helpers; OIDC pack resolution from `OIDCPackCatalog`. |
| `provisioning/privilege/` | Privilege-escalation Jobs and their fingerprinting. |
| `security/` | MAC waivers, privileges and `PlatformSecurityPolicy` evaluation. |
| `layout/`, `meta/` | The namespace layout as Go reads it (the same facts as `kernel/namespaces.yaml`); shared label keys. |
| `envvar/`, `httpbody/` | Reading a process's settings from its environment; answering a sender whose streamed request body was refused part-way. |
| `schemacheck/` | Comparing the resource definitions a binary was built with against the ones a cluster serves. |
| `handover/`, `tenancy/` | Whether the cluster's human write path has been proven; how many tenants a cluster may carry. |
| `webhook/` | The `Tenant` validating webhook. |

Tests live beside the code. `internal/controller` runs under **envtest** and is
excluded from `-race` (see `Makefile`/CI).

### `hack/`
License-header templates used by `controller-gen` and `golangci-lint`
(goheader).

---

## 2. Declarative kernel state

### `kernel/` — everything Argo CD applies that is *not* an XR

| Path | Purpose |
|---|---|
| `namespaces.yaml` | The cluster's namespace layout: the one list the installer creates from, the operator selects on and the lints check against. |
| `platforms.yaml` | Where a cluster runs and who hosts its DNS: one table, passed as a values file to the charts that need to know. |
| `sizes.yaml` | What each component asks the scheduler to set aside, by the size a Cluster claim names. |
| `bootstrap/chart/` | Helm chart of the Argo CD bootstrap objects — the `gentian` AppProject, the kernel Applications (Reloader, CNPG, Kyverno, Headlamp, OpenBao and its seal, the vault's TLS, the kernel Postgres, external-dns, kube-oidc-proxy, the node AppArmor fix, the namespace-tier guard), the `gentian-os` Application and its CRDs (`gentian-os-crds`), and the root of the ApplicationSets — rendered by the install steps with cluster, stage and ref values. |
| `appsets/` | A Helm chart whose only job is to pass `raw/*.yaml` through while substituting stage, git ref, repositories and namespaces. `raw/NN-*.yaml` are the child ApplicationSets: definitions, data plane, identity, mail, model gateway, claims, catalog, resource plans, tenants, the Keycloak provider. |
| `services/<name>/` | One chart or manifest set per kernel or system service (Keycloak, OpenFGA, the data stores, Postfix, Dovecot, the mail edge, the model gateway, the in-cluster git server, …); `_globals/` holds what they share. |
| `data/` | The two CloudNativePG clusters: `kernel-postgres` and `tenant-postgres`. |
| `values/` | Helm values for charts installed outside the service pattern (`cnpg.yaml`, `reloader.yaml`, `external-dns.yaml`) plus `env/*.yaml` baselines. |
| `openbao/`, `eso/` | Values for the components that must exist before any secret can flow. |
| `manifests/` | cert-manager issuers, the internal CA and the kernel wildcard certificate; the kernel's DNS records; the GatewayClass, EnvoyProxy and Gateways. |
| `security/kyverno/policies/` | Admission policies. |
| `security/network-policies/` | The NetworkPolicies of the kernel namespaces (generated). |
| `security/node-apparmor/` | A DaemonSet that lets processes in one container signal each other again on nodes whose kernel stacks container AppArmor labels. |
| `images/` | Images the kernel builds of its own beside the operator: `mail-policy` (Postfix's per-login send limits) and `storage-tools` (the tools of the Jobs that move a tenant's objects). |
| `credentials/` | The `CredentialRequirement` catalog, generated from `credentials.yaml` at the root. |
| `extensions/keycloak-event-listener/` | The Keycloak extension that sends signed arrival and removal events to the operator, and writes a person's roles into tokens from the rights store. |

### `crossplane/` — the provisioning plane
| Path | Purpose |
|---|---|
| `xrds/` | Composite definitions: `Cluster`, `Tenant`, `App`, `Repository`. These generate the `apps.gentianos.io` / `xtenants.gentianos.io` CRDs on-cluster — which is exactly why the chart must *not* ship them. |
| `compositions/` | The pipelines: `cluster-default`, `tenant-default`, `repository-default`. Apps are rendered by the operator (`internal/apprender`); a catalog entry of `trustTier: platform` may bring a Composition of its own in its bundle and name it in `spec.package.composition`. |
| `providers/` | `Provider` and `Function` packages, their `ProviderConfig`s, the RBAC they need, and `activation.yaml` — the provider resource types a cluster creates. |
| `tests/unit/render/` | Golden-file tests: each case is `xr.yaml` + a `composition.yaml` **symlink** to the deployed Composition + `functions.yaml` + `expected.yaml`, run by `make test-unit-render`. A link, not a copy, so the test renders what the cluster runs; `scripts/lint/check-render-fixtures.sh` fails a case whose link is missing, dangling or a copy. |
| `tests/unit/schema/` | `valid/` fixtures that must pass and `invalid/` fixtures that must be rejected by `crossplane beta validate` against `xrds/`. |
| `tests/e2e/scripts/` | The kernel-service smoke check (`make verify-kernel-services`); `tests/e2e/fixtures/` is empty. |
| `functions/` | Reserved for in-repo composition functions; empty (only pipeline functions from upstream packages are used). |

### `charts/`
| Path | Purpose |
|---|---|
| `gentian-os/` | The platform's chart: the operator, director, usher, custodian, confidant, registrar, bouncer and dispatcher, the vault-migrator Job and the arbiter's permission, with their RBAC and network policies, the webhook and its certificate, the `ComponentProfile`s of the desktop, the administration console, the concierge (the page on the cluster's bare domain) and the per-tenant home sync, porter and liaison, the default `ResourcePlan`s and `PlatformSecurityPolicy`. |
| `gentian-os/crds/` | Generated CRDs the chart owns. Crossplane XRD-generated kinds are deliberately excluded — see the README there. |
| `homesync/`, `porter/`, `liaison/` | The charts of the components the platform places in a tenant from its own image, published with each build of that image. |
| `infra/<name>/` | Vendored upstream data-store charts (`cache`, `mariadb`, `seaweedfs`), each with an `UPSTREAM.md` recording provenance and local deltas. |
| `infra/packages/` | A classic Helm repo (`index.yaml` + `.tgz`) served straight from raw.githubusercontent, regenerated by `scripts/tools/publish-infra-charts.sh`; its chart URLs are relative. `make lint-infra-packages` fails when a source differs from its package, so a changed chart needs a new version. provider-helm `Release`s pull from here at the tree's own ref (`develop`, or the release tag), which `make gen-platform-version` writes into the Cluster composition. |

---

## 3. Bootstrap tooling

`install.sh` is the operator-facing entrypoint — a driver over `scripts/steps/`, run
forward to install or converge and backward (`--uninstall`) to tear down. It is
**dev-cluster / documented-bootstrap only**; shared clusters change via GitOps.


`scripts/` is grouped by **who runs it**, which is the only distinction that
predicts where a file belongs:

| | Contents | Run by |
|---|---|---|
| `steps/` | One file per install step, `check`/`apply`/`destroy` | The driver |
| `lib/` | Everything sourced. `load.sh` is the single entrypoint | Sourced, never executed |
| `bootstrap/` | One-shot helpers a step shells out to during an install | Steps |
| `gen/` | Code generators | `make gen-all` |
| `lint/` | Repository checks | `make lint-shell` and CI |
| `tests/` | Checks with a fixture rather than a repository to scan — a stubbed CLI, asserted return codes, no cluster | `make lint-shell` and CI |
| `tools/` | Maintainer utilities on no install path | A human, occasionally |
| `dev/` | Running the director on a laptop (`director-dev.sh`) | A developer |

`lint/` and `tests/` differ by what they are pointed at, not by how they run:
a lint scans the repository and reports on what it finds there, a test builds
the situation it wants and asserts an answer. Both are shell, both run under
`make lint-shell`, and a check that needs a fixture belongs in the second.

Three files stay at the top because their path is part of their interface:
`kubectl-gentian`, which kubectl discovers by name on `PATH`,
`check-credentials.sh`, which operators run directly, and `recovery.sh`, which
is run from a rescue shell against a cluster that may have nothing else left.

The rule that keeps this from decaying: **anything sourced lives in `lib/`.**

Configuration surfaces at the repo root:

| File | Scope |
|---|---|
| `install.env.template` | Non-secret installer inputs: how to run the install. What the cluster is lives on the Cluster claim in the deployments repository. |
| `versions.yaml` | The version of every external component the installer pulls, pinned once per release. |
| `credentials.yaml` | The catalog of credentials that must be supplied from outside the cluster. |

---

## 4. Contracts, generated schemas, docs

| Path | Purpose |
|---|---|
| `authz/model/v1/` | The OpenFGA authorization model (`model.fga`, `model.json`) and its tests, one directory per version. `v1` is what the director asks against (`make gen-authz-model` copies it to `internal/director/authz/model.json`). |
| `config/crd/` | Two different things: controller-gen output for `gentianos.io_*`, **and** hand-maintained fixtures that only exist so envtest can start — third-party CRDs (Argo CD, cert-manager, Gateway API, CNPG, provider-helm, provider-keycloak) and stubs for the Crossplane-owned `apps`/`xtenants` kinds. |
| `config/rbac/` | Gitignored controller-gen intermediate; the committed artifact is the chart's `clusterrole.yaml`. |
| `docs/` | The documentation, indexed page by page in `docs/index.md`: `overview/` (what Gentian OS is), `guides/` (how to do one thing), `reference/` (every flag, command and field, partly generated by `make gen-docs`, with `store-api/` for the store API, the usage statistics report and the store's schema), `concepts/` (how each part is designed), `decisions/` (the architectural decisions), `security/` (principles, design, secrets, audit events, controls), `releases/` (the release pages and `index.yaml`, the release index) and `contributing/`. `llms.txt` is generated for language models. |
| `site/` | The Docusaurus build of the documentation site; it holds no page of its own and copies the pages from `docs/` and the sibling repositories. |

Root docs: `README.md` (scope and what this repo is *not*), `AGENTS.md` (rules
for coding agents), `LICENSING.md`, `CONTRIBUTING.md` and `SECURITY.md`, `GETTING-STARTED.md` (the steps to a running cluster; flags,
troubleshooting and non-default installs are in `docs/reference/install.md`).

---

## 5. Where a change belongs

| Change | Goes in |
|---|---|
| New CRD field | `api/v1alpha1/`, then `make gen-all` |
| New reconciler behavior | `internal/controller/` (generic — never `case "myapp"`) |
| New kernel service | `kernel/services/<name>/` + an element in the matching `kernel/appsets/raw/NN-*.yaml` |
| New tenant/app provisioning graph | `crossplane/compositions/` + a golden test under `crossplane/tests/unit/render/` |
| App-specific anything | **`gentian-apps`**, not here |
| Per-cluster values | the **deployments repository**, not here |
| A tenant, an app install | through the director, which commits it to the deployments repository |
| A user interface (desktop, consoles) | **`gentian-ui`**, not here |
