---
audience: operator
type: reference
---

# Install reference

Everything about installing that is not the first-install walkthrough. For that,
see [GETTING-STARTED.md](../../GETTING-STARTED.md).

---

## 1. How the installer is put together

`install.sh` installs nothing itself. It is a driver over a directory of steps:

```text
scripts/steps/A-01-namespaces.sh
scripts/steps/A-04-crossplane.sh
scripts/steps/C-01-cluster-claim.sh
…
```

Each step is a self-contained file, readable top to bottom. It declares what it
requires and provides in a header and implements up to three verbs:

| Verb | What it does |
|---|---|
| `check()` | Read-only. Is this already done? |
| `apply()` | Do it |
| `destroy()` | Undo it |

`check()` is why re-running works: each step asks the *cluster* whether its work
is present, so there is no state file on your machine to fall out of sync. It
asks for the version too, where there is one: a pin moved in `versions.yaml`
or `crossplane/providers/providers.yaml` is applied by the next run. The
bootstrap chart is Argo CD's once a cluster is installed
([deployment.md §3](../guides/deployment.md)): what `B-01` asks then is
whether the root Application is as this run would write it and synced.

One program therefore covers three directions:

```bash
./install.sh              # install, or continue where a previous run stopped
./install.sh --update     # the same thing; converging IS updating
./install.sh --uninstall  # the same steps in reverse, calling destroy()
```

### Step numbering and phases

Steps are numbered `<phase letter>-<NN>`. The number orders steps within a
phase, so a new step only ever affects its own phase.

| | Phase | What it does |
|---|---|---|
| **A** | `control-plane` | Namespaces, cert-manager, ESO, Crossplane, Envoy Gateway, Argo CD, metrics-server, image pre-warm, cluster issuers |
| **B** | `secrets` | Kernel bootstrap Applications, transit seal and OpenBao, Crossplane providers and definitions, credential seeding, deployment signing keys |
| **C** | `platform` | The Cluster claim, ApplicationSets, wildcard certificate, credential catalog, repository hand-off |
| **D** | `applications` | Operator and director, the kernel hostnames resolving, kernel realm and platform desktop, OpenBao OIDC, kernel Gateway |
| **E** | `handover` | Recovery kit, revoke the bootstrap token; on a single-tenancy cluster, the user tenant after that |

Before phase A there is a step 0: the cluster's definition in
`gentian-deployments`. When it is absent the forward run asks for every setting
with its default, writes the files, commits them signed with the break-glass key
and pushes them, then continues. When it is present, the same step commits any
edit found in the checkout — so changing the claim and running `./install.sh`
is the whole of a reconfigure.

### Reading a `--status` verdict

| Verdict | Meaning |
|---|---|
| `satisfied` | The step's `provides:` is present on the cluster |
| `missing` | It is not; `apply()` has work to do |
| `undefined` | The step has nothing persistent to check, or does not apply to this cluster — a feature that is switched off, or no install-time artifact |

`undefined` is never a failure. `E-01-tenants` always reads that way — it acts
only on an uninstall — and `E-04-user-tenant` does on a multi-tenancy cluster,
where the install creates no tenant; `B-09` and `D-04` do on a cluster without
OIDC, `C-03` on one with no DNS provider, `B-10` until the signing keys are in
the deployments repository. After the handover `B-08`, `B-09`, `B-10` and
`D-04` read `undefined` as well: their checks ask OpenBao, and the installer's
token for it is revoked.

### What a release changes in the vault after the handover

The root token is revoked at the handover, and an upgrade needs neither it nor
the recovery kit. Who writes what:

| Change | Written by |
|---|---|
| A workload's policy or auth role, a new KV path | Crossplane, from the Cluster and Tenant compositions |
| A PKI role named `platform-*` | Crossplane, from the Cluster composition |
| The names `gentian-ca` may sign | `vault-migrator` |
| Crossplane's own policy, `crossplane-write` | `vault-migrator` |
| `vault-migrator`'s policy and role | Crossplane, from the Cluster composition |

Crossplane may read `crossplane-write` and not change it, and may not touch the
role `gentian-ca`. `vault-migrator` is a Job of the kernel chart that runs on
every sync, logs in with its own ServiceAccount, and repeats nothing that is
already right. It only adds names. A policy it does not recognize is left as it
is, and the Job fails and says so.

To add to a release, change `internal/vaultmigrate/crossplane-write.hcl`, the one
copy of the policy, or add a step to `internal/vaultmigrate/migrate.go`, and
give the policy `vault-migrator` in `crossplane/compositions/cluster-default.yaml`
any path the new work needs. To see what it did:

```bash
kubectl logs -n kernel-control job/gentian-os-vault-migrator
```

These rules stop a mistake, not an attacker: Crossplane's token can still write
a new policy and bind it to a role. Generating a root token from the recovery
kit stays the path for disaster recovery only; see
[recovery.md](../guides/recovery.md).

---

## 2. Commands that change nothing

```bash
./install.sh --explain    # every step, what it provides and what it mutates
./install.sh --status     # run every check() against the cluster
./install.sh --dry-run    # run the checks, print the plan, change nothing
./install.sh --validate   # report the configuration, run the pre-flight; changes nothing
```

`--status`, `--dry-run` and `--validate` read the cluster, so it has to be
reachable.
`--validate` checks the step contracts, prints a report of the configuration it
found — the credentials in the environment, the settings of the Cluster claim,
`install.env` — ending in a line `Result:`, and then runs the install's
pre-flight (the tools, the cluster and its Kubernetes version, the operator
image). It asks no question and runs no step's `check()`. With an error in the
report it stops there, exit status 1. A value the install asks for is not an
error: `MASTER_PASSWORD` is listed as `[PENDING]` unless it is in the
environment, the `~/.gentian` cache or the cluster's OpenBao, and so is the
kernel domain before the first install — except in an unattended run
(`GENTIAN_NONINTERACTIVE=1`), which has nobody to ask and needs
`KERNEL_DOMAIN` given.
`--dry-run` and `--validate` do not write the cluster's definition; before the
first install a dry run therefore stops at
`clusters/<cluster-id>/kernel is incomplete`, and a validation says that an
install writes it and goes on to the pre-flight.

None of the four collects a credential. `--dry-run` and `--validate` run the
same preflight as an install except for that: no step's `check()` reads a
credential, so a dry run has everything it needs to print the plan. The
install collects them; the preview does not.

"Changes nothing" is meant of everything an install touches, not only of the
cluster. Under `--dry-run` and `--validate`:

| | An install | A dry run or a validation |
|---|---|---|
| The cluster | applies, patches, deletes | only reads (`kubectl get`, `helm list`, `GET` requests to OpenBao) |
| The deployments checkout | fast-forwards it, completes the cluster's definition, commits what is uncommitted, pushes | reads it as it is. It asks the remote where its branch is (`git ls-remote`) without fetching, and says so if the checkout is behind |
| The signing keys | generates the break-glass key if this cluster records none; refuses when it records one this host does not hold | generates nothing, imports nothing, and does not start `gpg` on a host with no keyring |
| `~/.gentian` | writes `config`, the credential cache, the keyring | writes nothing |
| `~/.local/bin` | fetches the OpenBao CLI when `bao` is missing, and unpacks it only if the archive matches the release's checksum list | fetches nothing; says it would |

Wherever an install would have acted, the run prints a line beginning
`Would`: which uncommitted files it would commit and push, an edit it would
make to the claim, a file it would write. `--dry-run` also applies to
`--uninstall` and `--purge`, where it previews the teardown and asks for no
confirmation. It does not apply to `--verify-only`, `--activate-admin` or
`--export-recovery-kit`, which have no preview: combined with one of them it
is refused, rather than ignored (`… has no preview`). The same holds for
`--validate` with any of the three.

On an install, the break-glass key is found by the id the deployments
repository records for the cluster
(`clusters/<cluster-id>/kernel/signing/keys.env`), not by its name. Only a
first install, which has no record yet, looks it up by name, and only once
the kernel domain is known. A host whose keyring does not hold the recorded
key is refused — see *The recorded signing key is not on this machine* in §9.
A dry run says an install would stop, and goes on with its preview.

This is held by a test that runs the installer in both modes with stand-ins
for `git`, `gpg`, `kubectl`, `helm`, `curl` and `bao` that fail on anything
that would change something, and with a home directory that must be
byte-identical afterwards (`make test-dry-run-changes-nothing`).

`--explain` needs no cluster connection. It reads the step headers, so it cannot
drift from what will actually run.

---

## 3. Running part of the install

```bash
./install.sh --from B-03            # from there to the end
./install.sh --only A-07            # one step
./install.sh --only A-07,A-08       # a named subset
./install.sh --skip A-08            # everything but that
./install.sh --until D-01           # stop after a step
./install.sh --phase secrets        # one phase
```

A failure names the step and its file. Fix the cause and re-run — completed
steps are skipped.

A run asks for the bootstrap credentials only when one of the steps it selects
reads one. A step that reads none says `# credentials: none` in its header, and
a run of only such steps asks for nothing: `--only A-01,B-01`, which switches
the kernel's NetworkPolicies on or off, does not ask for the master password.
`./install.sh --explain` lists the steps; `grep -L '^# credentials: none'
scripts/steps/*.sh` names the ones that read a credential.

```bash
less scripts/steps/C-01-cluster-claim.sh
```

---

## 4. Configuration surfaces

Everything you supply belongs to one of three places.

| Surface | Carrier | Answers |
|---|---|---|
| Repository pointer | `install.env` on the installing machine | Where does this cluster's configuration come from? |
| Declarative configuration | YAML in `gentian-deployments` | What is this cluster, its tenants, and their apps? |
| Credentials | Prompted, written to OpenBao | What secrets does it need that cannot be derived? |

`install.env` is the only non-secret file the installer reads from local disk,
and the deployments checkout is the only place it writes: step 0 scaffolds the
cluster's definition there when it is absent, commits it signed with the
break-glass key, and pushes it.
[docs/guides/deployment.md](../guides/deployment.md) covers the layering inside
`gentian-deployments`.

The deployments repository also holds `profiles/_base.yaml` and
`profiles/<stage>.yaml`, the values every cluster, and every cluster of one
stage, share ([deployment.md](../guides/deployment.md) §1). Both must exist even when
they set nothing: Argo CD reads them as values files of the platform's own
chart and renders nothing when one is missing. Step 0 writes a missing one as
a commented template with an empty map and commits it with the cluster's
definition; it never changes one that exists.

A value exported in the environment `install.sh` is started from beats the
same variable in `install.env`, whichever variable it is, and the run says so
when the two differ (`… is set in the environment; that value is used`). An
exported empty value is not a value. Below that:

A cluster property set in `install.env` beats the claim — the file is loaded
first. The installer warns (`… is set in install.env — it overrides
claims/cluster.yaml`) rather than reversing the precedence, because an operator
who wrote it there meant something, but the claim is where it belongs. The
template lists them at its end: `TENANCY_MODE`, `SECRET_MODE`, `NETWORK_MODE`,
`NODE_IP`, `STORAGE_CLASS`, `PLATFORM`, `MAIL_SERVICE_MODE`, `MAIL_EGRESS_HOST`, `MAIL_IMAP_HOST`, `MAIL_IMAP_PORT`,
`DNS_PROVIDER`, `DNS_ZONES`, `DNS_RECORDS`,
`ACME_ENV`, `CERT_ISSUER_MODE`, `LETSENCRYPT_EMAIL`, `LLM_SUPPORT`,
`GPU_ACCELERATION`. An
unattended first run exports them for that run
([GETTING-STARTED.md](../../GETTING-STARTED.md), *Installing unattended*).

That holds for the steps the installer applies itself. The bootstrap chart is
rendered by Argo CD once a cluster is installed, from the claim and nothing
of the installer's environment
([deployment.md §3](../guides/deployment.md)). A run whose environment names
a setting the chart reads differently from the claim stops at the first step
that renders the chart (`B-01`, `C-02`, `D-01` or `D-03`), with the lines
that differ; the setting is changed in the claim.

### One run, one cluster

A run gets three things that each name a cluster: its settings (`install.env`
and the shell's exports), the deployments checkout, and the cluster `kubectl`
reaches. Before it reads anything that belongs to a cluster, caches it,
writes it, commits it or applies it, the installer checks that the three
name the same cluster (`scripts/lib/cluster-identity.sh`), in this order:

1. **The shell's exports.** At the start of every run it lists, by name only,
   the settings it takes from the environment and not from `install.env`:
   `KUBECONFIG`, `GENTIAN_DEPLOYMENTS_PATH`, `_REPO`, `_BRANCH`,
   `_CLUSTER_ID`, `_STAGE`, `GENTIAN_CREDENTIAL_CACHE`, `KERNEL_DOMAIN`,
   `DERIVATION_SALT`, `MASTER_PASSWORD`. This is a warning. The precedence
   does not change.
2. **The checkout**, before it is synced. Its `origin` has to be
   `GENTIAN_DEPLOYMENTS_REPO`. The comparison ignores a `.git` suffix, a
   trailing slash, the case of the host, a port, and `user:token@`. The scp,
   `ssh://` and `https://` forms of one address compare equal. No address is
   printed with its credential. Its branch has to be
   `GENTIAN_DEPLOYMENTS_BRANCH`.
3. **The definition**, after the sync. When the checkout already defines
   other clusters and not `clusters/<GENTIAN_DEPLOYMENTS_CLUSTER_ID>`, step 0
   does not scaffold one into it unless a person says so. At a terminal the
   question names the repository, the path and the cluster id, and defaults
   to No. An unattended run needs `GENTIAN_ADD_CLUSTER=<cluster id>`. A
   repository with no `clusters/` yet is new, and step 0 writes into it as
   before.
4. **The cluster.** When `clusters/<id>/kernel/claims/cluster.yaml` exists,
   the claim's `metadata.name` and `spec.kernelDomain` are compared with the
   Cluster objects (`cluster.gentianos.io`) in the provisioning namespace.
   That is one read-only `kubectl get`. A cluster with no Cluster object (not
   installed yet, or not answering) has nothing to compare and passes.
5. **The salt and the cache**, when credentials are collected. A derivation
   salt in the shell or the cache that differs from the cluster's is
   replaced by the cluster's, as before, but only when step 4 found the
   definition's Cluster object. On a cluster that holds a salt and no Cluster
   object to compare, the run stops. The credential cache names its cluster
   (`# cluster: <id> <kernel domain>` on its first line). A cache that names
   another cluster is neither read nor written. A cache that names none and
   whose salt turned out wrong is left alone. The cache and `~/.gentian/config`
   are written only after steps 2 to 4 have passed.

A mismatch stops the run before any credential is read, with exit 1. The
message names the kube context, the API server, the cluster the definition
describes, the cluster that answered, and the `install.env` and gentian-os
checkout the run loaded. It also says what to do: open a new terminal, or
`unset` the exports it lists, or `kubectl config use-context <context>`, or
run from the other checkout. `--dry-run`, `--validate` and `--status` report
the same errors and exit 1, and they write nothing. `--uninstall`, `--purge`,
`--activate-admin` and `--export-recovery-kit` run the same checks.

`--force` does not get past these checks: it re-applies steps whose `check()`
is satisfied. Two confirmations each name what they confirm, so a value left
exported cannot let a different cluster or repository through:

| | |
|---|---|
| `GENTIAN_ADD_CLUSTER=<cluster id>` | Write a new `clusters/<cluster id>` into a repository that defines other clusters. For an unattended run. At a terminal the installer asks. |
| `GENTIAN_ACCEPT_CLUSTER=<claim name>` | The cluster that answered, named by its Cluster object, is the one the definition describes, although their names or domains differ. An example is a cluster whose domain was changed in git. |

### What `install.env` holds

The template carries one line per setting; the reasoning is here.

| | |
|---|---|
| `GENTIAN_DEPLOYMENTS_CLUSTER_ID` | The directory name under `clusters/` — **not** the Kubernetes cluster name and not a kubeconfig context. With `_STAGE` it also names the Cluster claim on first bootstrap, so it must be right before the first run: scaffolding pushes the tree it names to a shared repository. |
| `GENTIAN_DEPLOYMENTS_STAGE` | `dev`, `staging` or `prod`. A cluster keeps one stage for life, which is why there is no `<stage>` segment inside its own tree. |
| `GENTIAN_*_AUTH` | `none`, `basic` (username + token) or `bearer` — how the installer authenticates to that repository. The credential itself is prompted for. Deployments defaults to `basic` because a private repository cannot describe its own access; set `none` for a public one. Argo CD reads the deployments repository and `gentian-os` with the same setting — see *How Argo CD gets a repository's credential* below. |
| `GENTIAN_*_REPO` / `_BRANCH` | Point them at a mirror for a forked or air-gapped install; the child ApplicationSets follow. `GENTIAN_DEPLOYMENTS_REPO` has no default: unset, the install asks for it, and an unattended run stops; under `--lite` unset means `in-cluster`. `in-cluster` keeps the deployments repository on a Git server the installer runs inside the cluster (`kernel/services/gitserver`, in the gitops namespace): no Git host account, a token the installer makes, plain HTTP inside the cluster, so not for production. The installer reaches it through a port-forward; the recovery kit carries a copy of it, and an empty server is given back the checkout on the install host or that copy. Its branch is not asked for: `GENTIAN_DEPLOYMENTS_BRANCH` unset is `main`. |
| `GENTIAN_OS_BRANCH` | The ref the first install renders, and what step 0 writes into the Cluster claim's `spec.release` — [deployment.md §4](../guides/deployment.md): a tag becomes `version`, a branch `track`, and `main` the newest release as `version`: `main` holds releases only, so a cluster installed from it runs a release, and nobody looks a version number up to install one. Once the claim names a release, the installer renders what the claim says and a run whose `install.env` names another ref stops; the cluster is moved with `kubectl gentian release set`. Unset on a first install, it is the branch of the checkout the installer is run from, everywhere it is used: the gentian-os Repository claim step 0 writes, the bootstrap Applications, the default catalog and the image tag. A release tag has to be named; with a detached checkout and no value the install stops. |
| `GENTIAN_UI_BRANCH` | The branch of `gentian-ui` written to that repository's claim when step 0 scaffolds it. `main` by default. |
| `GENTIAN_DEPLOYMENTS_PATH` | The local checkout of the deployments repository. `~/.gentian/gentian-deployments` by default. |
| `CLUSTER_ADMIN_RECOVERY_EMAIL` | Where the platform admin's activation link is mailed at the handover, and the account's recovery address afterwards. Unset, the handover asks; with no address, or while the kernel realm cannot send mail yet, the link is shown once in the terminal. |
| `GENTIAN_HANDOVER_WAIT_SECS` | How long `E-03` waits for the platform admin's sign-in. 1800 by default. |
| `GENTIAN_NONINTERACTIVE` | `1` takes the default for every question and asks for nothing. Then `GENTIAN_DEPLOYMENTS_REPO` has to be set, `KERNEL_DOMAIN` has to be given for the first run, `GENTIAN_KIT_RECIPIENT` has to be set, and the bootstrap credentials come from the environment. |
| `GENTIAN_KIT_RECIPIENT` | An age public key the recovery kit is encrypted to, in place of a passphrase typed at the terminal. |
| `GENTIAN_KIT_INCLUDE_BREAK_GLASS` | `0` keeps the break-glass signing key out of the recovery kit. Then only the install host can sign for the deployments repository when the director cannot. |
| `GENTIAN_NO_CREDENTIAL_CACHE` | `1` keeps typed credentials in the process only; a resumed run asks again. |
| `GENTIAN_MASK_SECRETS` | `1` reads secret fields without showing them. By default what is typed or pasted is shown. |
| `GENTIAN_GPG_HOME` | The keyring of the two deployment signing keys. `~/.gentian/gnupg` by default. |
| `GENTIAN_CATALOGUE_URL` | The address of the default catalog, `gentian`, written to `spec.catalogue.sources` when step 0 scaffolds a new Cluster claim. Unset, the address follows from what is installed: a cluster installed from a release tag or from `main` (`GENTIAN_OS_BRANCH`, or the checkout's branch) gets the released catalog, `https://gentian-org.github.io/gentian-apps`; one installed from any other branch gets the development catalog, `https://gentian-org.github.io/gentian-apps/develop`. Set, it is used whatever the ref. Step 0 prints the choice and writes the reason above the address in the claim. A public https address; the director fetches from nothing else ([custom-catalogs.md](../guides/custom-catalogs.md)). An existing claim is rewritten only by `kubectl gentian release set`, which moves the `gentian` source with the release; any other change to a source is made with `kubectl gentian catalogues` ([custom-catalogs.md §3](../guides/custom-catalogs.md)). |
| `GENTIAN_STORE_URL` | The base address of the App Store API, written to `spec.catalogue.storeUrl` when step 0 scaffolds a new Cluster claim. Defaults to `https://store-service.aluvian.io`. It must not be an address a cluster's own App Store app could have — `store.<a domain a cluster is installed under>` — which is why the default is `store-service.…` and not `store.…`; a cluster whose claim names its own App Store host offers no App Store (`store-address-is-own-host`). On every run, step 0 adds to the claim each catalog the named store lists in `GET /v1/meta` that the claim has no source of that name for (`addedBy: store`), and changes or removes none ([custom-catalogs.md](../guides/custom-catalogs.md) §1). |
| `GENTIAN_STORE_PARTNER_ISSUER` | The realm of the store's vendor, which step 0 writes to the Cluster claim as every tenant's partner (`spec.partners.defaults`, name `aluvian`) and allows (`spec.partners.allowedIssuers`), with the store's extra services, when the claim names no partners. Defaults to `https://id.aluvian.io/auth/realms/customers`. Without the extra services it is left out, and `--no-extra-services` takes out a section an earlier run wrote unchanged; a `partners` section somebody edited is left as it is (AD-17, [identity-brokering.md](../guides/identity-brokering.md)). |
| `TENANCY_MODE`, `SECRET_MODE` | Not for `install.env`. Step 0 asks for both; an unattended first run exports them (`multi` or `single`; `derived` or `random`). They are written to the Cluster claim (`spec.tenancyMode`, `spec.secretMode`), which owns them from then on. See *Tenancy modes* and *What the master password does* below. |
| `GENTIAN_USER_TENANT_WAIT_SECS` | How long `E-04` waits for the user tenant of a single-tenancy cluster to be Ready. 900 by default. |
| `GENTIAN_OPERATOR_OBJECTS_WAIT_SECS` | How long `E-05` waits for the catalog and every tenant declared in git to be synced -- their Argo CD Applications are asked again when a sync failed, as on a fresh install, where they first run before the operator's CRDs exist -- before it fails naming each with Argo CD's message. 600 by default. |
| `GENTIAN_REQUIRE_SECRET_ENCRYPTION` | `true` makes pre-flight refuse a cluster whose Secrets are not encrypted at rest; unset or `false`, it warns. See *Secrets at rest* below. |
| `KERNEL_NETWORK_POLICIES` | The Cluster claim's `spec.networkPolicies.kernel`, for this run in place of what the claim says. **On by default.** Step `A-01` first checks that the CNI enforces NetworkPolicy and stops if it does not, then gives every kernel namespace the NetworkPolicies of `kernel/security/network-policies` -- ingress is refused unless listed, and the namespaces whose pods need no internet reach only the cluster, DNS and the API server, whose endpoints the step reads from the `kubernetes` EndpointSlice in `default` and writes into that rule, failing when it can read none ([security/design.md §2.13](../security/design.md)) -- and `B-01` tells the operator, which then narrows what tenants and publishing proxies admit from the edge namespace. Anything but `true` removes them: §9. |
| `STORE_NETWORK_POLICIES` | The Cluster claim's `spec.networkPolicies.stores`, for this run in place of what the claim says. `true` (default) or `false`. The policies on the shared stores, the kernel's PostgreSQL, the mail servers and the model gateway ([security/design.md §2.7](../security/design.md)). |
| `GENTIAN_NO_EXTRA_SERVICES` | Whether the cluster has the store's extra services. Unset keeps what the claim records, and a claim that records nothing has them: step 0 places them among the default profiles, declares the store's vendor as every tenant's partner, and records `spec.catalogue.extraServices: true` on the Cluster claim. `1`, which `--no-extra-services` sets, takes away the ones an earlier run placed and records `false`; `0`, which `--extra-services` sets, brings them back. The operator removes the Components it placed of them once their profiles leave the catalog. |
| `GENTIAN_NO_ENTERPRISE_SERVICES` | Whether the extra services include the enterprise ones: the Operations Console, its backup scheduler, the operations sync and the alert router, and the store's monitoring chart (`spec.monitoring.chart`, named on a claim that says nothing about monitoring). Unset keeps what the claim records, and a claim that records nothing has them. `1`, which `--no-enterprise-services` and `--lite` set, takes away the ones an earlier run placed and records `spec.catalogue.enterpriseServices: false`; the App Store app and the Aluvian Center stay. `0`, which `--enterprise-services` sets, brings them back. |
| `GENTIAN_MONITORING_CHART_REPOSITORY`, `GENTIAN_MONITORING_CHART_NAME`, `GENTIAN_MONITORING_CHART_VERSION` | The monitoring chart step 0 names on the Cluster claim with the enterprise services: `ghcr.io/aluvian-hq/charts` and `monitoring`, at the current version of the store's released branch, which step 0 asks the registry for: the highest `X.Y.Z-main`. The store raises `X.Y.Z` with every change of the chart, so a version never names other content than it did; `X.Y.Z-main.<commit>` names one build. `GENTIAN_MONITORING_CHART_VERSION`, set, is named instead; a chart on another registry than ghcr.io needs it. On a later run a section step 0 wrote, which nobody changed but its `X.Y.Z-main` version, is moved to the current version, never back; a section changed otherwise or pinned to a build stays as it is. When the registry does not answer, the claim stays as it is, with a warning, and a claim without a section is given one by a later run. `--no-enterprise-services` (or `--no-extra-services`) takes out a section step 0 wrote and nobody changed. Step B-01 has the cluster's Argo CD project admit the repository the claim names. Without the enterprise services a cluster names a chart of its own on the claim, or none ([alerts.md](../guides/alerts.md)). |
| `GENTIAN_USAGE_STATISTICS_URL` | The Cluster claim's `spec.usageStatistics.url`, for this run in place of what the claim says: where the usage statistics report goes, instead of the default address in `kernel/bootstrap/chart/values.yaml`. `https` only. |
| `OPENBAO_CLI_VERSION` | Which `bao` to fetch when none is on `PATH`. Defaults to the pin in `versions.yaml`, which is where component versions are declared. The archive is fetched from the OpenBao release for Linux or macOS on x86_64 or arm64, compared with that release's checksum list, and installed to `~/.local/bin` only when it matches; on any other host install `bao` yourself. |
| `GENTIAN_DEFAULT_PROFILES` | The profiles step 0 places in `clusters/<cluster>/catalogue/`, on every install run: https addresses of profiles in a catalog (`<catalogue>/profiles/<name>.yaml`), comma separated, each optionally pinned as `<address>@sha256:<digest>`. Unset, and with the extra services asked for (`--extra-services`), it is the store's extra services from `https://catalogue.aluvian.io/profiles/`: `operations-console-ee.yaml`, `backup-scheduler-ee.yaml`, `operations-sync-ee.yaml`, `alert-router-ee.yaml`, `app-store-pe.yaml` and `aluvian-center-pe.yaml` (`GENTIAN_STORE_CATALOGUE_URL` replaces the address before `/profiles/`); one the catalog's index does not list is skipped with a warning. Each profile says where it runs: the Operations Console, its backup scheduler, the operations sync and the alert router in the platform tenant, the App Store app and the Aluvian Center in every other tenant, those made later included, while the cluster offers a store (`defaultWhereStoreOffered`). Set, the value is used as it stands, and set empty places none; `--disable-api-extensions` places none. A profile is written only when it hashes to a stated digest — see *The default profile* below. A local file or an `http` address is refused. Remove a line an earlier install left here. |
| `CROSSPLANE_ACTIVATE_ALL` | `true` installs every resource type of every Crossplane provider, as installs did before; unset, only the types `crossplane/providers/activation.yaml` names exist. The way back if a fresh install waits on a type that list lacks — see *Provider resource types* below. |
| `GENTIAN_OS_IMAGE_TAG` | Leave it unset — see *Image tags* below. |

### Secrets at rest

Kubernetes holds every Secret in etcd, and encrypts it there only when the
API server runs with an encryption provider. The platform cannot set that on
a control plane it does not run, and cannot see it either: a managed API
server shows no pod and no flags from inside the cluster. So two things
answer for it.

Where pre-flight can see the API server -- kubeadm's static pod, k3s's or
rke2's node arguments -- it reads the flags, and what they say wins. Where it
cannot, it reads the Cluster claim:

```yaml
spec:
  controlPlane:
    secretsAtRest: provider      # provider | cluster | none
    evidence: "Provider security page §3, read 2026-10-20"
```

`provider` says the provider states it, and `evidence` says where; `cluster`
says your own API server runs the provider and you set it; `none` says it is
not encrypted, or not known. Step 0 asks for the value, and the claim is
committed, so the answer is dated. Pre-flight prints a warning on every run
until the verdict is `provider`, `cluster` or a visible flag;
`GENTIAN_REQUIRE_SECRET_ENCRYPTION=true` turns the warning into a refusal.

Switching the provider on encrypts what is written from then on and nothing
else: a Secret written before stays plain in etcd until it is written again.
`scripts/tools/rewrite-secrets.sh` lists those Secrets, and with `--apply`
writes each one again unchanged, so the API server encrypts it. Run it once,
after the API server restarted with the provider. Whether etcd really holds
ciphertext is checked by whoever runs etcd, with `etcdctl get` on one key.

### How Argo CD gets a repository's credential

Every repository credential reaches Argo CD from OpenBao: the repository's
`Repository` claim composes an ExternalSecret, and External Secrets writes the
Secret `repo-<name>` beside Argo CD. Two repositories are read before that can
happen, and for those the installer bridges the gap with the credential it
collected at the prompt.

| Repository | Why it is read too early |
|---|---|
| `gentian-os` | The bootstrap Applications (`B-01`) read it before OpenBao is initialized. |
| deployments | Its own `Repository` claim is `clusters/<id>/kernel/claims/deployments-repository.yaml` — a file in the repository, delivered by the `gentian-claims-<stage>` Application, which reads that repository. So do the catalog and the tenants ApplicationSets. |

Where `GENTIAN_<repository>_AUTH` is `basic` or `bearer`:

1. `A-06-argocd` applies a Secret `argocd-repo-creds-bootstrap-<name>` in
   the gitops namespace, labeled `argocd.argoproj.io/secret-type:
   repo-creds`, for the repository's address. With `basic` it carries the
   user name (`x-access-token` when none was given, which is also what the
   vault is seeded with) and the token; with `bearer`, the token alone.
2. `B-08-seed-secrets` writes the same login to
   `gentian-os/kernel/repositories/<name>` in OpenBao.
3. `C-02-appsets` delivers the claims; the `Repository` claim composes
   `repo-<name>`. From the moment that Secret carries a login it is the one
   Argo CD uses: a `repo-creds` Secret is a template Argo CD falls back to
   only for a repository whose own Secret has no login. The two have
   different names and types and never overwrite each other.
4. `C-05-repository-handoff` waits for `repo-<name>` to carry a login and
   then deletes the bridge. If it cannot confirm that within two minutes it
   leaves the bridge in place and says so; `./install.sh --only C-05` tries
   again.

Where the setting is `none`, nothing is registered at any of these steps.

After the hand-off there is one copy of the credential in the cluster, and it
follows the vault: a rotated token is written to OpenBao through the custodian
(or by `./install.sh --only B-08` with the new token), and External Secrets
refreshes `repo-<name>` within the hour. A token rotated while the bridge
still exists — an install that has not reached `C-05` — is noticed by `A-06`,
whose check compares the bridge with the token the run was given and writes
the new one over it; it does so without reinstalling Argo CD.

The token is never printed, and is never an argument of a command: it goes
from the installer's environment into the Secret through a pipe.

### Where app profiles come from

A `ComponentProfile` reaches a cluster when a tenant installs the app: the
director fetches that one profile from a catalog, checks it against the
digest the install names, and commits it under `clusters/<cluster>/catalogue/`
in the deployments repository. The catalogs are addresses declared on the
Cluster claim and on tenants ([custom-catalogs.md](../guides/custom-catalogs.md));
a new claim names the default one.

### The default profile, and the digest it is held to

The default profiles are placed by the installer rather than by the director
-- the store's extra services, at step 0, before there is a director to ask. It is held to the same rule as
every other — a profile reaches a cluster only at a stated digest:

1. The installer reads `<catalogue>/index.yaml` and takes the digest it lists
   for the entry. A pin in `GENTIAN_DEFAULT_PROFILES`
   (`https://…/profiles/<name>.yaml@sha256:<digest>`) is used instead, and the
   index does not override it.
2. It downloads `<catalogue>/profiles/<name>.yaml` and writes nothing unless
   the bytes hash to that digest.
3. It writes what the director writes for an install of the same bundle, byte
   for byte: `<name>.yaml` as served (the profile and whatever travels with
   it), `<name>.bundle.yaml` carrying the same bytes and the catalog's
   origin (`cluster/<source>`), and both listed in `kustomization.yaml`. An
   extra service from the store's catalog records a name made of the
   catalog's address (`cluster/catalogue-aluvian-io`), so renaming or
   repointing a source in the Cluster claim does not change what it records.
   Any other profile records the name the Cluster claim gives the catalog at
   that address, else one made of the address.
4. The digest, who stated it — the index or the pin — and the address go into
   the signed commit that carries the profile.

| What happens | The install |
|---|---|
| The catalog cannot be reached (no answer, or a 5xx) | goes on without the profile, with a warning. Run the installer again later, or install the profile through the director |
| The bytes do not hash to the digest | **stops** at step 0; nothing of the profile was written |
| The index does not list the entry, or there is no index, and nothing is pinned | **stops**: there is no digest to hold the file to -- except an extra service of the unset default list that an index which answers does not list, which is skipped with a warning |
| The file is at the right digest and holds what a bundle may not (another kind, a name that is not this profile's) | **stops** |
| An entry is a local file, an `http` address, or not `<catalogue>/profiles/<name>.yaml` | **stops**, and says what to write instead |
| The cluster's definition already holds the profile at that digest | nothing changes; the profile is not fetched |
| It holds another build of an extra service the installer placed from the store's catalog, and nothing pins it | it is replaced by the build the index lists, and the run says so. The store's catalog is a recorded origin of the address's own name, the name the Cluster claim gives the store's catalog, or the name of a claim source at the store's catalog or its develop channel (`<store>/develop`) |
| It holds **another** build, otherwise | it is kept and reported with both digests; nothing is fetched or replaced. Move to the new build through the director, or remove the files and run again |
| It holds a copy an earlier installer wrote, with no record | the record is added if the copy hashes to the digest; otherwise the copy is replaced by the verified file, as earlier installers replaced it on every run, and the run says so |

`--dry-run` says which address would be read and which digest would be
required, and asks no catalog.

The operator compares a profile with its bundle at rollout. For a Component
pinned to a digest the bundle must hash to that digest. The Component the
operator creates by default for the Operations Console names no digest: the
digest it is held to is the one recorded here, that of the bundle beside the
profile. A profile, or anything its bundle brings, that is not what that
bundle says stops the rollout, and the Component says why (`DigestMismatch`,
`DigestUnverifiable`, `BundleRefused`, `CompanionMissing`,
`CompanionMismatch`); what is running is left as it is. A profile replaced
together with its bundle is not noticed: nothing outside the profile states
a digest for a default.

### Provider resource types

Crossplane's providers ship far more resource types than the platform uses:
the vault and Keycloak providers 374 between them, of which the Compositions,
the kernel charts and the operator use 25. Every installed type costs
API-server memory, which is what a managed control plane charges for. So the
installer creates only the ones in use:

- `A-04` installs Crossplane without its default policy that activates every
  type (`provider.defaultActivations: []`), and the `crossplane` Application
  of the bootstrap chart, which takes the chart over from `B-01` on, names the
  same value.
- `B-05` applies `crossplane/providers/activation.yaml` — one
  `ManagedResourceActivationPolicy` listing the 25 types — before the
  providers, and waits until each of them is an established CRD.

provider-kubernetes and provider-helm do not declare Crossplane's safe-start
capability; all of their (seven) types are installed whatever the list says.

**This takes effect on a fresh install.** Crossplane never deactivates a type
and leaves an existing default policy in place, so a cluster that was
installed with every type keeps every type; the list is applied there too and
changes nothing.

To see it:

```bash
kubectl get mrap                      # the policies: gentian-platform
kubectl get mrd | grep -c Active      # the types that exist as CRDs
kubectl get mrd | grep -v Active      # the ones that were left off
```

**If a fresh install waits on a type the list lacks** — `B-05` stops and names
it, or a composite stays unready with a composed resource of a kind the API
server does not know — the way back is one line in `install.env`, and a
second run:

```bash
CROSSPLANE_ACTIVATE_ALL=true
```

`A-04` then reinstalls Crossplane with every type activated. It cannot be
taken back on that cluster; report the missing type so the list gets it.

**Adding a resource of a new provider type** — to a Composition here, to one
an app bundle brings, to a kernel chart or to operator code — needs its
`<plural>.<group>` in `crossplane/providers/activation.yaml`.
`make lint-provider-activation` (part of `make lint`) finds every provider
type in use and fails with the exact line to add when one is missing; it
reads the gentian-apps checkout beside this one too, and
`scripts/lint/lint-provider-activation.py --tree <dir>` runs the same check
on any other tree. The plural comes from `crossplane/providers/types/`, the
providers' own type lists at the pinned versions; after moving a provider pin
in `providers.yaml`, run `make refresh-provider-types`.

### Tenancy modes, addresses, and who is in charge

A cluster has one of two tenancy modes
([multi-tenancy.md §3](../concepts/multi-tenancy.md)). The platform tenant
is in both and is never counted.

| | `multi` | `single` |
|---|---|---|
| Tenants for users | any number, created after the install by the platform admin | exactly one, named `user`, created by the install after the handover; any other is refused |
| **Platform admin** — in charge of the platform | `https://platform.<kernel-domain>/` as `admin@<kernel-domain>`, kernel realm; admin console `admin.platform.<kernel-domain>` | the same, with the admin console at `cluster-admin.<kernel-domain>` |
| In charge of a tenant and its users | a **tenant admin** per tenant: `https://desktop.<tenant>.<kernel-domain>/` as `admin@<tenant>.<kernel-domain>`, the tenant's realm | the platform admin: `https://<kernel-domain>/`, **Sign in as the administrator** (the provider `kernel` of realm `user`); the tenant has no administrator account of its own |
| A tenant's admin console and apps | `admin.<tenant>.<kernel-domain>`, `<app>.<tenant>.<kernel-domain>` | `admin.<kernel-domain>`, `<app>.<kernel-domain>` |
| `https://<kernel-domain>/`, `www.` | the page that asks for an e-mail address | the user tenant's desktop |
| `desktop.<kernel-domain>` | redirects to the bare domain | the user tenant's desktop |
| Identity provider | `id.<kernel-domain>` | the same |
| Account handed over by | platform admin: the handover's activation link, `./install.sh --activate-admin` for a new one. Tenant admin: the admin console, or `kubectl gentian tenants activate-admin <tenant>` | platform admin: the same; the only account an install hands over |

**How the user tenant of a single-tenancy cluster comes to exist.** Step 0
scaffolds `clusters/<cluster-id>/tenants/user` beside the platform tenant's
and commits both, signed. The manifest is the one the director writes for a new
tenant created with `--admins-enter`, plus `spec.admin.account: false`: no
administrator account of its own. Nothing in it admits the tenant early. The cluster refuses it
until the platform admin has signed in once (the handover gate), so through
the whole install the Argo CD Application `tenant-user` fails and, after ten
retries over about a quarter of an hour, stops retrying. `E-03` ends the
handover as on any cluster. `E-04-user-tenant` then asks Argo CD for a new
sync and waits for `Tenant/user` to be Ready. It uses the kubeconfig and
nothing the handover revoked. The install closes by telling the platform
admin to open `https://<kernel-domain>/`, choose **Sign in as the
administrator**, invite people and install apps.

Step 0 writes no user tenant when the definition already holds one, when it
holds another tenant for users (a single-tenancy cluster carries exactly one,
and which stays is yours to decide), or when `tenants/user` was there before
and was removed (a retired tenant keeps its data, and the install does not
bring it back; `kubectl gentian tenants create user` does, and that is the
one use `tenants create` has on a single-tenancy cluster. The director makes
it as step 0 does, without an administrator account and with the platform's
administrators let in, whatever the command asked for). If the tenant is
not Ready within the wait, the install warns, says how to check, and does not
fail; `--status` reports `E-04` as outstanding until it is.

On a single-tenancy cluster these names directly under the cluster's domain
are the platform's own, and a component or app of the user tenant that would
answer on one is refused (`HostReserved` on its status): `id`, `platform`,
`www`, `argocd`, `headlamp`, `llm`, `mail`, `imap`, `mail-egress`, `corp`.
Under either tenancy mode the platform's own address names in a tenant are
refused to apps the same way: `desktop`, `admin`, `store`, `console`,
`platform`, `id`, `auth`, `login`, `signin`, `sign-in`, `sso`, `account`,
`accounts` ([routing.md §3.1](../concepts/routing.md)). Both lists are
matched exactly and with everything below a name (`x.admin`); the director
refuses the install with the reason before anything is committed.

The user tenant needs no domain bound: its domain is the cluster's.
`kubectl gentian tenants domain user <domain>` is refused on a
single-tenancy cluster (`422`, nothing is changed): bound to a domain of its
own the tenant would leave the cluster's addresses and could hold no website
at the main address. `tenants domain user --remove` is not refused, for a
tenant that was bound before.

A website at the cluster's main address (`https://<kernel-domain>/` and
`www.`) is the user tenant's here without the claim saying so. A profile
declares the entry (`apex: true`), and `kubectl gentian exposures approve
<app> <entry> --tenant user --acknowledge-main-address-rule` publishes it;
the director refuses that approval for any other tenant. On a multi-tenancy
cluster the same is had by naming a tenant in `mainAddress.tenant` on the
claim ([routing.md §5](../concepts/routing.md#5-redirects-and-url-control)).

Who approves in the user tenant, its public addresses and its egress: the
platform admin, and whoever the platform admin names its perimeter approver
on the Cluster claim -- a person of the user tenant who holds Tenant
administrator, or a person of the platform tenant.
Adding catalogs is off here as everywhere. Both are the platform admin's
to change after the handover:

```bash
kubectl gentian platform-roles holders add perimeterApprover user <their address> --reason <why>
kubectl gentian tenants set user --admins-add-catalogues=true             # its administrators add catalogs
kubectl gentian tenants show user
```

On a multi-tenancy cluster the platform tenant's admin console is two labels
under the cluster's domain, so it has a wildcard certificate of its own,
`*.platform.<kernel-domain>`, issued by the DNS-01 issuer every tenant's
wildcard is issued by. On a single-tenancy cluster every address is one label
under the cluster's domain: the platform tenant's components other than its
desktop answer at `cluster-<label>.<kernel-domain>`.

### Image tags

The installer pulls published images and builds none. CI publishes a moving tag
per branch (`develop`), the version for a release tag (`v1.2.3` → `1.2.3`), and
`<branch>-<short-sha>` per commit.

`GENTIAN_OS_IMAGE_TAG` is resolved from the checkout unless set: a branch
resolves to `<branch>-<short-sha>` of the commit you are installing from, so
the manifests Argo CD syncs and the binary the kubelet pulls come from one
commit. A release tag resolves to its version. Set it only to run something
else — and a value that names a moving tag is warned about, because a
Deployment on one never rolls by itself and a pod that restarts picks up
whatever the tag meant at that second. On a `prod` stage pre-flight refuses
a moving tag outright, whichever way it was reached: install a release from
its tag. A set value is otherwise used as it
stands, so a line left in `install.env` by an earlier install pins the
cluster to that older build without a warning: remove it.

The model gateway's console is a claim setting, `spec.llm.console.enabled`,
off by default. Off, `llm.<kernel-domain>` has no route and no DNS name and
the edge is not admitted to the gateway; on, platform administrators get the
console there, behind the kernel sign-in, and a tile for it on their desktop.
A claim that does not state it reads as off, so a cluster that had the console
before the setting existed loses it on the next run; the install prints one
line naming the setting whenever the cluster serves models and the console is
off. Changing it needs no run of the install: the route and the gateway's
network rule both follow the commit to the claim ([llms.md](../concepts/llms.md)).

The models the gateway offers are the claim's, and changing them needs no run
of the install: the cluster declares the credential of a provider the claim
names, and it appears in the administration console once the claim is applied.
`spec.llm.providers` names external OpenAI-compatible
endpoints and their models, `spec.llm.instances` the models a cluster with
GPUs serves itself:

```yaml
spec:
  llm:
    enabled: true
    providers:
      - name: infomaniak
        apiBase: https://api.infomaniak.com/2/ai/<product-id>/openai/v1
        apiKeyProperty: infomaniak_api_key   # always <name>_api_key: the provider's own token
        models:
          - name: gemma-4-31b                # offered as infomaniak/gemma-4-31b
            model: google/gemma-4-31B-it     # the id the provider expects
            maxTokens: 8192
    gpuAcceleration: true                    # instances are read only with this
    instances:
      - name: qwen
        modelId: Qwen/Qwen2.5-7B-Instruct    # offered as qwen-qwen2.5-7b-instruct
```

Commit the claim: Argo CD hands it to the gateway's chart, the chart writes
the gateway's configuration file from it, and the gateway's pods are replaced
to read it. A provider's token is entered in the administration console,
under the credential `llm-provider-<name>`; the gateway restarts by itself
when it arrives or changes, and until then the provider's models are listed
and answer an authentication error. The gateway takes models from nowhere
else. An instance is offered and **not started**: nothing in the platform
runs the vLLM server behind it ([llms.md §5 and §6](../concepts/llms.md), which
also say how to check what is served).

The model gateway's image (`llm.enabled`) is not a setting. It is one chart
value, named by tag and digest, and `make lint` (`lint-image-pins`) fails on
any image under `kernel/`, `charts/` or `crossplane/` tagged `latest`.

Nothing in the cluster advances the pin. A run of the installer from a newer
checkout does: `B-01` compares the pinned build with the checkout's and moves
it, and `D-01` waits for both workloads to run it. `./install.sh --only B-01`
is the short form, and how a cluster following a branch takes a newer build; if the
commit has not been published yet, the preflight says so rather than leaving
the cluster on an older image. The tag the installer resolved is written into
the operator's Argo CD Application as an inline value, which Argo CD ranks
above `image.tag` in `clusters/<cluster>/kernel/values.yaml`; pre-flight
checks that both tags exist and says when they differ. It checks them for
every image CI builds from the operator's commit, not only the operator's:
the Keycloak event listener and the storage tools are pinned to the same tag
and published by separate jobs, so one can be missing while the operator's
exists.

The charts of the platform's own components (the desktop, the administration
console, the concierge, the home sync, the porter and the liaison) are
published under the version of their build: `X.Y.Z` for release `vX.Y.Z`,
and `X.Y.Z-dev.<n>.g<commit>` for a build of `develop`, a prerelease of the
next release whose `<n>` grows with every commit. A cluster on a release
installs the release's; a cluster that follows a branch installs the newest
build the registry lists, which step `D-03` reads and the operator's release
reconciler keeps reading ([versioning.md §2.1](../concepts/versioning.md)).

### The director's write-back

The director on the cluster is the only thing that writes to
`gentian-deployments` after the install — tenants, app installs and uninstalls
are commits it makes, signed with its own key. Its push credential is the
`deployments-repository` credential the installer asks for, projected by the
composition of `claims/deployments-repository.yaml`; without that claim every
write answers 503. Argo CD accepts commits from the director's key and the
break-glass key only, as listed in `clusters/<cluster>/kernel/signing/keys.env`.

### Checking the repository against a release

A release that takes a field or an enum value out of a `gentianos.io` kind
leaves a deployments repository that still names it unable to apply: Argo
CD's diff refuses the object, and every later change to it waits. The image
names what of a repository its schema no longer takes, file by file:

```bash
docker run --rm --entrypoint /schema-check -v "$PWD:/repo:ro" ghcr.io/gentian-org/gentian-os:<tag> /repo
```

It judges every object of the group, kustomize patches included, and exits
1 when it names anything. Run it in the repository's CI against the image
the cluster is about to be installed with, before the install.

### Which credentials the installer handles

`credentials.yaml` gives every requirement a `phase`, and the phase decides who
asks for it:

| `phase` | Asked by | Why |
|---|---|---|
| `bootstrap` | The installer, at the prompt | The cluster does not exist yet, so nothing on it can |
| `runtime` | The custodian, once the cluster runs | It can validate, record who set it, and gate the claims that need it |

The bootstrap set is deliberately small and every member is validatable with
`curl` or `openssl` alone. A credential needing an SDK or a signing algorithm is
`runtime` by that fact, and the shell never sees it — which is what stops
credential logic accumulating in the installer.

The custodian holds no OpenBao token of its own: it exchanges the caller's
Keycloak token for a short-lived one, so the write carries a human identity into
the audit device. It has no endpoint that returns a value.

### What the master password does

It depends on the cluster's `secretMode`, a field on the `Cluster` claim:

| `secretMode` | Generated credentials are | Reproducible on a rebuild? |
|---|---|---|
| `derived` (default) | Computed from the master password **and** a per-cluster salt | Yes — with **both** |
| `random` | Drawn at random once, then stored in OpenBao | **No.** The master password leads to none of them |

This covers the kernel's credentials, which the installer makes, and each
app's, which the operator makes when the app is installed. Two kernel
credentials are computed from the master password under `random` as well:
the key Keycloak's event listener signs with, and the kernel realm's own
mail login on a cluster that runs its own mail server
([security/design.md §6.3](../security/design.md)). An app's own secrets follow the
mode, and travel in the tenant's backup with the data that was written with
them ([security/design.md §6.4](../security/design.md)). The installer reads
the claim; the operator reads the same field from the `gentian-cluster-config`
ConfigMap the `Cluster` Composition writes.

Choose the mode at the first install. Changing it on a running cluster
converts nothing: every credential that exists stays as it is, and only
credentials made afterwards follow the new mode. Do not change a `random`
cluster back to `derived`: the next installer run writes derived keys for the
model gateway over the ones its database was created with.

The salt is generated at first install and stored in OpenBao beside the password.

What you have to keep, by mode:

| `secretMode` | Keep | Why |
|---|---|---|
| `derived` | The recovery kit, and its passphrase somewhere else | It holds the master password and the salt, which reproduce every generated credential; the OpenBao recovery key; the backup key; and the break-glass signing key |
| `random` | The recovery kit, **and** the OpenBao snapshots | The kit holds the same things, and none of the credentials drawn at random; only OpenBao has those, and its daily snapshot is their copy ([recovery.md §4](../guides/recovery.md)) |

> Under `derived`, reproducing a cluster's credentials needs the master password
> **and** the salt. The salt lives only in OpenBao, so a disaster that loses
> OpenBao's storage also loses it, and the master password alone reproduces
> nothing. `./install.sh --export-recovery-kit` captures both, plus the unseal
> material and the cluster's identity, in one encrypted file — see *The
> recovery kit* in [GETTING-STARTED.md](../../GETTING-STARTED.md).

Under `random` there is nothing to reproduce; recovery means restoring OpenBao.
A vault on Raft storage (`openbao.storage: raft` on the claim, what a new
claim states) is snapshotted every day, encrypted to the backup key, into the
bucket `gentian-openbao-snapshots` of the platform's object store, and the
newest 14 are kept; the transit seal that unseals it is snapshotted beside
it, and opens with the kit's `TRANSIT_UNSEAL_KEY`.
[recovery.md §4](../guides/recovery.md) restores the seal, then the vault.
An instance on file storage, on a cluster whose claim predates the setting,
is not snapshotted until it is moved to Raft
([recovery.md §5](../guides/recovery.md)).
The snapshots live on the cluster's own object store: a copy off the cluster
is yours to make. The recovery kit holds no generated credential, and a
tenant's backup holds its apps' own secrets and no other.
A tenant's backup, restore and import are the same in both modes. What
differs is the loss of OpenBao's storage on a cluster that keeps running:
`derived` writes the same values again, `random` writes new ones that the
running databases, buckets and sign-in clients were not created with.

### Where the backup key lives

Scheduled backups are encrypted to the cluster's age key. Encryption needs only
the public half, so that is all the operator ever holds — the private half is
what opens a bundle, and where it lives is a choice.

`./install.sh --export-recovery-kit` generates the pair on a cluster that has
none: the public half goes to OpenBao at `gentian-os/kernel/backup/recipients`,
and the private half into the kit. It never regenerates, because a second pair
would orphan every bundle written to the first.

`spec.backup.escrowIdentity` in the cluster claim decides whether the private
half is *also* stored in OpenBao, at `gentian-os/kernel/backup/identity`:

| | Restoring needs | The risk you are taking |
|---|---|---|
| `true` (default) | OpenBao credentials, or the kit | whoever reaches OpenBao as a cluster administrator gets the bundles *and* the key that opens them |
| `false` | the recovery kit | losing every copy of the kit loses every backup, with no recourse |

On by default, because the likelier disaster is a lost recovery kit rather than
a stolen cluster, and a backup nobody can open is not a backup.

Off is the stronger position against tampering and theft: nothing the cluster
holds can open a bundle, so an attacker who takes the cluster gets ciphertext
and a public key — which is what an attacker who already has the bucket has.
Choose it when the cluster is the likelier loss and you are certain of your kit
custody, because it makes the first kit irreplaceable.

Escrow is read by the `cluster-admin` policy and explicitly denied to `eso-read`,
so the key cannot be turned into a Kubernetes Secret by anything that can write
an `ExternalSecret`. The operator can read it too: its policy,
`operator-write`, reads and writes all of `gentian-os/*`, this path included,
so whoever takes the operator's identity at OpenBao holds the key. Escrow
therefore means "a cluster administrator and the operator can read it, and
nothing that goes through External Secrets can". A bundle holds a tenant's
data and its apps' own secrets, so the escrowed key opens both to a platform
administrator, whose policy is otherwise refused every tenant's paths.
`make test-policy-openbao` asserts against a real OpenBao that `cluster-admin`
reads the path and `eso-read` does not.

It also has a second effect worth knowing: with escrow on, a later
`--export-recovery-kit` reads the identity back and the new kit carries it. With
escrow off, the first kit is irreplaceable, and every kit written afterwards is
missing the one value that cannot be regenerated.

Only the literal `false` turns escrow off. The XRD defaults the field, so a
current cluster always states it; an empty answer means the resource could not
be read at all, and the kit export says which way it defaulted rather than
leaving it to be inferred.

To restore from an escrowed key:

```bash
bao kv get -mount=secret -field=identity gentian-os/kernel/backup/identity > identity.txt
age -d -i identity.txt manifest.json.age > manifest.json
```

Turning escrow on for a cluster whose key predates it stores nothing by itself —
the key is only ever written at generation. Supply it once from the kit:

```bash
bao kv put -mount=secret gentian-os/kernel/backup/identity identity=@identity.txt
```

### The bundle signing key and the cluster's id

The cluster signs every bundle's manifest, and a restore brings back the
rights granted in a tenant only from a bundle it signed, taken on it, of a
tenant of the same name ([security/design.md §6.4](../security/design.md)). Two values
make that work, each written once and never replaced:

- **The signing key**: 32 random bytes B-08 writes to
  `gentian-os/kernel/backup/signing` (`signing_seed`), or the recovery kit's
  under `--recover`. `--export-recovery-kit` seeds it on a cluster that has
  none and carries it. The operator reads it from the vault itself (External
  Secrets is denied the path); until it is there, bundles are written
  unsigned and the export says so.
- **The cluster's id**: `spec.clusterUID` in
  `clusters/<cluster>/kernel/claims/cluster.yaml`, 32 random hex characters.
  Step 0 writes it into a new claim, and into an existing one that has none,
  and commits it; a reinstall from the same repository keeps it. Unlike
  `GENTIAN_DEPLOYMENTS_CLUSTER_ID`, which defaults to a name many clusters
  share, no other cluster has it.

Replacing either makes every earlier bundle restore without its granted
rights ([operations.md](../concepts/operations.md)).

---

## 5. Installing on an internal domain

A domain that is not publicly resolvable cannot be reached by Let's Encrypt, and
no certificate is ever issued. The symptom is unhelpful: every Gateway sits at
`ResolvedRefs=False` complaining about a missing Secret, which says nothing
about DNS.

Use the cluster's own certificate authority instead. In
`clusters/<cluster>/kernel/claims/cluster.yaml`:

```yaml
spec:
  kernelDomain: platform.internal
  certificates:
    issuerMode: self-signed
```

Choose it at step 0's issuer question on a first install. Every later run reads
the mode back from the claim file, so it decides which credentials are asked
for (a DNS credential only under `acme-dns01`) and which issuers step `A-09`
creates before the Cluster object exists; once that object exists (`C-01`),
`A-09` reads the mode from it.

Issuance is then offline and instant. The certificates are not publicly trusted,
so anything validating a kernel hostname from outside the cluster needs the root
CA in its trust store:

```bash
kubectl get secret gentian-root-ca-tls -n kernel-edge \
  -o jsonpath='{.data.ca\.crt}' | base64 -d > gentian-root-ca.crt
```

Whatever the mode, `A-09` also gives every cluster the internal CA
`gentian-ca`, for TLS between the platform's own components: a ClusterIssuer
that asks the vault's PKI engine (`pki-internal`) to sign. `B-08` generates
the CA in the vault once, or on a self-signed cluster imports the one
cert-manager made before; its key never leaves the vault, and
`gentian-root-ca-tls` holds only its certificate. It issues nothing public on
an `acme-*` cluster; on a `self-signed` one it is the CA above; on
`private-ca` `gentian-ca` is your CA and the vault has no part in it. Until
`B-08` has made the CA and `C-01` has composed cert-manager's role at the
vault, the issuer is not Ready; while the vault is sealed it renews nothing.
See [security/design.md](../security/design.md) §12.4.

The other modes are `acme-dns01` (the default; public DNS, wildcards),
`acme-http01` (public DNS, no wildcards) and `private-ca` (you supply the CA).
Selecting a mode the cluster cannot satisfy fails with a message naming the
mode; it never falls back to a public issuer.

---

## 6. Installing from a mirror

For an air-gapped or forked install, point the platform at your own copies in
`install.env`:

```bash
GENTIAN_OS_REPO=https://git.internal/gentian-os
GENTIAN_OS_AUTH=basic                 # when the mirror asks for a login
GENTIAN_DEPLOYMENTS_REPO=https://git.internal/gentian-deployments
```

The Git origin is redirected, including for every child ApplicationSet the
platform creates. The operator's image is not: the cluster pulls
`ghcr.io/gentian-org/gentian-os` whatever `install.env` says, and the
pre-flight looks the tag up there. Nor are the infrastructure charts: there is
no setting that redirects them, and the installer asks for no chart registry
credential. The credential `infra-chart-registry` is declared all the same,
as optional: it has a form in the Credentials screen and a path in OpenBao
(`gentian-os/kernel/storage/registry`), an install without it is complete,
and no chart is pulled through it.

App profiles are not part of this: they are fetched from a catalog, which is
a public https address (`GENTIAN_CATALOGUE_URL` for the default one). A
catalog on a private network is refused, so a cluster that cannot reach a
public catalog has profiles committed into `clusters/<cluster>/catalogue/` by
hand. (Step 0's own default profile is fetched from a public https catalog
too, and is skipped with a warning when that cannot be reached — §4.)

`versions.yaml` is the inventory of everything else the install pulls —
Crossplane, cert-manager, External Secrets Operator, ArgoCD, Envoy Gateway,
the OpenBao CLI and the upstream charts of the bootstrap chart's Applications
(OpenBao, Reloader, CloudNativePG, Kyverno, external-dns, Headlamp), each with
its pinned version and source. That file is what to mirror; `make lint`
(`lint-version-pins`) fails on a chart repository or version the bootstrap
chart writes out itself, and on a literal `*_VERSION` in CI, the Makefile or
the installer's scripts.

---

## 7. Day-2 credentials

On a running cluster, credentials are supplied through the custodian — the
**Credentials** tab of the administration console — rather than the installer.
It validates a value against the system it is for before storing it, and never
displays a stored value — metadata only: whether it exists, who set it, and
when.

Lost credentials are rotated, not recovered.

The installer's bootstrap token is revoked by step `E-03` once a recovery kit
has been exported (`E-02`) and a platform administrator's sign-in has proven
that somebody else can write a credential. Until then that token is the only
way to write one, so the step refuses to revoke it and says so.

---

## 8. Uninstalling

Uninstall is the same steps in reverse:

```bash
./install.sh --uninstall --dry-run    # see the order first
./install.sh --uninstall
./install.sh --uninstall --skip E-01  # keep tenant workloads and their Git manifests
./install.sh --purge                  # the same, plus OpenBao and infra volumes and local state
./install.sh --purge --cluster-infra  # the same, plus CNPG, Reloader, external-dns, cert-manager, their CRDs,
                                      # this cluster's published DNS records and the kept wildcard certificate
```

OpenBao KV data survives an uninstall, so reinstalling onto the same cluster
recovers the credentials rather than re-prompting. A purge removes it; the
recovery kit is then the only way to rebuild the cluster as itself. Neither
touches the deployments repository or the signing keys in `~/.gentian/gnupg`.

---

## 9. When something is wrong

**Start here.** It names the step whose expectation is unmet:

```bash
./install.sh --status
```

**The recorded signing key is not on this machine.** The installer signs what
it writes to the deployments repository with the cluster's break-glass key,
and `clusters/<cluster-id>/kernel/signing/keys.env` records which key that is.
When it records one and this host's keyring (`~/.gentian/gnupg`) does not hold
it, the install stops before it writes anything — no file in the checkout, no
key, no object in a cluster — and says what is recorded and what is missing.
A first install, which records nothing yet, generates its key; other keys in the
keyring change nothing either way. The ways forward:

```bash
./install.sh --recover <kit>             # the kit carries the key (unless exported with GENTIAN_KIT_INCLUDE_BREAK_GLASS=0)
# or run the installer on the machine that holds the key, or copy its ~/.gentian/gnupg here
./install.sh --rotate-break-glass-key    # only when the key is lost for good
```

`--rotate-break-glass-key` generates a new key in place of the recorded one.
It asks a person to type the old key's id at a terminal; without a terminal,
or with `GENTIAN_NONINTERACTIVE=1`, it is refused, and no variable confirms it
on their behalf. It is also refused when the recorded key is present or when
nothing is recorded. Before it asks, it prints what follows from a new key:
the commit that names it is signed with it, and Argo CD on a running cluster
refuses the repository from that commit on until the AppProject `gentian`
(`spec.sourceIntegrity`, rendered by `B-01` from `keys.env`) and the ConfigMap
`argocd-gpg-keys-cm` (filled by `B-10` from `break-glass.asc`) name the new
id. On a cluster that is already installed `B-01` reports itself satisfied, so
apply both with `./install.sh --only B-01,B-10 --force`; then export a new
recovery kit, because the old one carries a key the cluster no longer trusts.

**A resource is not becoming Ready.** Most of the cluster is reconciled by
Crossplane and ArgoCD after the installer finishes:

```bash
kubectl get managed
kubectl get application,applicationset -n kernel-gitops
kubectl describe cluster.gentianos.io -n kernel-provisioning
```

**Something depends on a credential that is not there.** A claim waiting on a
credential says which one:

```bash
kubectl get repository.gentianos.io -A -o custom-columns=\
NAME:.metadata.name,SATISFIED:.status.credentialSatisfied,WHY:.status.credentialMessage
```

**A credential looks present but its probe says otherwise.** Check the field
names, not just the path — a value stored under the right path with the wrong
key reads as absent:

```bash
bao kv get -mount=secret gentian-os/kernel/mail/postfix
grep -A8 'name: smtp-relay' credentials.yaml
```

**Turning the kernel's network rules on, and what to do when a component
then cannot reach another.** Every kernel namespace refuses a connection
that its NetworkPolicy does not list
([security/design.md §2.13](../security/design.md)).

A caller the list lacks shows as a timeout, never as a refusal with a
reason: a pod that waits for its configuration, `context deadline exceeded`
or `i/o timeout` in a controller's log, an Application that stays
`Progressing`. To rule the rules out, remove them -- this takes effect at
once and nothing puts them back until `A-01` runs again:

```bash
kubectl delete networkpolicy -A -l gentianos.io/kernel-network-policy=true
```

To keep them off, set `spec.networkPolicies.kernel: false` in the
cluster's `claims/cluster.yaml` and run `./install.sh --only A-01,B-01`
again. If the trouble went away, the
list is missing a caller: add it to
`internal/kernel/kernelnet/inventory.yaml`, run
`make gen-kernel-network-policies`, and turn the switch back on. Where to
look first, by symptom:

| Symptom | The flow to check |
|---|---|
| Every signed-in page answers 403 or 500 | the Envoy proxies to the bouncer (`kernel-edge`, 9001), the bouncer to OpenFGA (`kernel-authorization`, 8080) |
| No page answers at all; the Envoy pods are not Ready | the Envoy proxies to Envoy Gateway (`kernel-edge`, 18000) |
| The operator's pod restarts until OpenFGA answers | the operator to OpenFGA (`kernel-authorization`, 8080) |
| ExternalSecrets stay `SecretSyncedError` | External Secrets to the vault (`kernel-secrets`, 8200) |
| The vault stays sealed after a restart | the vault to its seal (`kernel-seal`, 8200) |
| Realm or client Jobs time out; `Realm` objects not Ready | the Jobs and provider-keycloak to Keycloak (`kernel-authentication`, 8080) |
| The desktop or the administration console shows errors after sign-in | the tenant's namespace to the director, usher, custodian, registrar (`kernel-control`, 8080, 9444, 9445) |
| A tenant's apps answer 503 from the Gateway while their pods are Ready | the Envoy proxies into the tenant's namespace: the operator's `tenant-isolation` policy then admits pods labeled `app.kubernetes.io/name=envoy` in `kernel-edge` only. It follows the switch through `B-01`, not through the `kubectl delete` above |
| A published page (the bare domain's sign-in form) answers 503 | the Envoy proxies to the publishing proxy in the tenant's DMZ: its `<name>-ingress` policy, which follows the switch the same way |
| "failed calling webhook" on any apply | not these rules: every webhook port admits any source. Check the webhook's pod |
| A pod in `kernel-secrets`, `kernel-seal`, `kernel-data` or `kernel-authorization` times out reaching the API server or an outside address | that namespace's `kernel-egress` policy: the API server's endpoints it was applied with (`kubectl get endpointslice -n default -l kubernetes.io/service-name=kubernetes`), or a flow outside the cluster the inventory's `egress: cluster` does not allow |


**A tenant's app cannot reach a host outside, or an inside entry.** These
connections pass fleets that step `A-05` installs the classes for:
`gentian-envoy-out` for the outgoing gateway and `gentian-envoy-inside` for
inside entries ([edge.md](../concepts/edge.md)). Where a class is
missing, `./install.sh --only A-05` installs it.

| Symptom | What to check |
|---|---|
| The Component waits with reason `OutgoingGatewayPending` | `kubectl get gatewayclass gentian-envoy-out` and `kubectl get gateway -n kernel-edge`: the listener for the granted host is not programmed yet |
| A granted host times out | `status.outgoingHosts` on the Component, and the fleet's record: `kubectl -n kernel-edge logs <outgoing Envoy pod> -c envoy`, one JSON line per connection |
| A host the Component did not get a grant for times out | the grant: `kubectl gentian apps approve <app> --tenant <t>` lists what waits |
| An inside entry's host does not resolve from a pod | the entry's approval (`kubectl gentian exposures requests --tenant <t>`), the `inside` Gateway in `kernel-edge`, and the pod's host table (`kubectl get pod <pod> -o jsonpath='{.spec.hostAliases}'`), which names the host at the `in-inside` Service's address ([routing.md §10](../concepts/routing.md#10-public-names-inside-the-cluster)) |
