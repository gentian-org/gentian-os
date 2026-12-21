---
audience: operator
type: guide
---

# Hibernating and Waking a Tenant

**For:** cluster administrators
**You will need:** `kubectl gentian` or the administration console, signed in
as a cluster administrator

A hibernated tenant runs nothing and keeps everything. Its apps stop, its
data, accounts and addresses stay, and waking it starts the apps again as
they were. This guide covers hibernating a tenant, waking it for good or for
a number of days, and what a hibernated tenant still costs. The design is in
[multi-tenancy.md §1.1](../concepts/multi-tenancy.md#11-a-hibernated-tenant).

## 1. Before you hibernate a tenant

- **Nobody can use it.** Every address of the tenant answers `503` with
  "This workspace is asleep. The operator of this platform can wake it."
  A visitor who is not signed in is sent to the sign-in page first, which
  still answers: the realm is in the cluster's identity service, not in the
  tenant.
- **Mail still arrives.** Where the cluster runs its own mail, the mailboxes
  are in the cluster's mail service and keep receiving. Webmail is an app of
  the tenant and does not answer.
- **Nothing scheduled runs:** no CronJob of an app, no run of an action.
- **No backup is taken** and no update is rolled out until it wakes (§4).
  Take a backup first if you want one from the day it was hibernated.
- **The platform tenant cannot be hibernated.** The cluster is administered
  through it.

## 2. Hibernate

```bash
kubectl gentian tenants hibernate demo
```

or **Hibernate** on the tenant's row in the administration console's
**Tenants** screen, which asks for confirmation.

The director commits `spec.hibernation.asleep: true` to the tenant's entry in
the deployments repository as you; Argo CD applies it and the operator stops
the tenant. A tenant with an export or a restore under way is hibernated when
that has ended.

Check it:

```bash
kubectl gentian tenants list            # STATE: hibernated
kubectl get tenants.gentianos.io demo -o jsonpath='{.status.phase}{"\n"}'     # Hibernated
kubectl get pods -n tenant-demo         # none
```

## 3. Wake

For good:

```bash
kubectl gentian tenants wake demo
```

For a time, after which the tenant is hibernated again without anybody
asking:

```bash
kubectl gentian tenants wake demo --for 5d      # also 36h, 90m; at most 365d
```

In the console, **Wake** opens a panel; tick **Hibernate again in** and enter
a number of days to wake it for that long, or leave it unticked to wake it
for good.

Waking takes as long as the tenant's apps take to start. Each address answers
that the workspace is asleep until its app is ready, then serves the app.
A tenant that is awake for a time is listed as `awake until <time>`; waking
it again without `--for` keeps it awake for good, and `hibernate` ends the
time early.

## 4. While a tenant is hibernated

| | What happens |
|---|---|
| **Updates** | No app of the tenant is moved to a newer build, by the mover or by hand; the update report lists it as held because the tenant is asleep. It wakes on the builds it was hibernated with and is moved after that, except an app in `latest` mode whose build the newest does not upgrade from: it is moved to the build it has to pass through before the wake, and its addresses answer `503` until that move has ended ([versioning.md §4.4](../concepts/versioning.md)). The wake's answer lists such moves under `steps`. Kernel updates are not affected: they are the cluster's. |
| **Backups** | A backup asked for from the console or `kubectl gentian` is refused (`409`). A `TenantExport` created anyway ends in the phase `Skipped` with the reason `TenantAsleep`, which is not a failure. Wake the tenant to take a backup. |
| **Restores** | A restore into a hibernated tenant is refused before anything is changed: the `TenantRestore` ends as `Failed` with the reason `TenantAsleep`. A restore starts the apps it restores, and a hibernated tenant admits no pod. Wake the tenant first. A tenant whose visitors are removed every night is not put back to its saved state on a night it is hibernated. |
| **Retire and purge** | Both work on a hibernated tenant: the operator admits pods again for the Jobs that take its stores away, and starts none of its apps. |
| **Installing or changing apps** | A change to the tenant's entry is committed and is rolled out when the tenant wakes. |
| **Its bundles** | Existing backup bundles stay where they are and can be read, downloaded and imported elsewhere. |

## 5. What a hibernated tenant still costs

Hibernation frees what the tenant's pods used and reserved: CPU, memory and
the pod count on the nodes. It frees nothing the tenant *holds*:

- its volumes,
- its databases, buckets and cache users in the cluster's shared services,
- its mailboxes,
- its realm and its people,
- its certificates and DNS names,
- its backup bundles.

So storage is paid for as before, and nodes are saved only when the freed
capacity lets the cluster run on fewer of them.

The tenant's resource plan is unchanged while it is hibernated. Its usage
history records when it was hibernated and woken and by whom, and the
resource report marks each interval as slept through or not
([resource-plans.md §6.5](../concepts/resource-plans.md#65-hibernation-in-the-history-and-the-report)),
so a bill can price the two differently.

## 6. From the director's API

Both commands are calls to the director with your own token, allowed to
whoever holds `can_configure` on the cluster:

```
POST /v1/clusters/{cluster}/tenants/{tenant}/actions/hibernate
POST /v1/clusters/{cluster}/tenants/{tenant}/actions/wake          # body empty, or {"for": "5d"}
```

They answer `202` with the commit, `200` when nothing had to change, and
`422` for the platform tenant. `GET /v1/clusters/{cluster}/tenants` lists
each tenant with `asleep` and `awakeUntil`.

## 7. If it does not do what you expect

- **Still `Ready` minutes after hibernating.** Look at the tenant's
  `Hibernated` condition: `WaitingForBackup` names the export or restore it
  waits for. Otherwise check that Argo CD has synced the tenant's entry.
- **A pod is refused in a tenant namespace** with `exceeded quota:
  hibernation`. That is the mechanism: a ResourceQuota named `hibernation`
  admits no pod in each of the tenant's namespaces. Wake the tenant; do not
  delete the quota, the operator puts it back.
- **An app does not come back after waking.** The operator puts each
  workload back to the replicas it had (annotation
  `gentianos.io/pre-hibernation-replicas`). Look at the app's `Component`
  and its pods as for any app that does not start
  ([commands.md §9](../reference/commands.md)).
