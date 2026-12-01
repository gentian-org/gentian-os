---
audience: operator
type: guide
---

# Alerts

What each alert of the platform means and what to do about it. The rules run
in the platform's Prometheus when the Cluster claim has `monitoring.enabled`
([audit-events.md §5](../security/audit-events.md#5-monitoring)); each rule
names its section here as its `runbook_url`.

A rule carries a severity: `critical` for what loses data or locks people out
if left alone, `warning` for what needs a person within the working day,
`info` for what is only worth knowing.

## Who is told

Alertmanager is the platform's one notifier. Who it tells is declared in
`AlertmanagerConfig` objects in the observability namespace that carry the
label `gentianos.io/alert-subscriptions: "true"`; each adds routes, matched
on an alert's own labels such as `tenant` and `severity`, and receivers. With
no such object nobody is told. Beside them, the claim's
`monitoring.alerts.webhook` names one address every alert is posted to.

The registrar writes these objects, one per tenant (`alerts-tenant-<name>`)
and one for the cluster (`alerts-cluster`), from its actions:

| Request | Who may ask | Who may be put on the list |
|---|---|---|
| `POST /v1/tenants/{t}/actions/subscribe-alerts` with `{"person": "<account id>", "minSeverity": "critical\|warning\|info"}` | `can_administer` on the tenant | a person of the tenant who holds `can_administer` on it |
| `POST /v1/clusters/{c}/actions/subscribe-alerts`, the same body | `can_configure` on the cluster | a person of the platform tenant who holds `can_audit` on the cluster |
| `…/actions/unsubscribe-alerts` with `{"person": "<account id>"}` | as above | |
| `GET …/alert-subscriptions` | as above | |

A person is told of the severity named and of every more urgent one, at the
address of their account. The cluster's list is told of every tenant's
alerts as well. Whoever loses the right, or the account, is taken off within
ten minutes. Do not edit the objects by hand: the registrar renders them
from the list it keeps on each, again at every look. A tenant's list is part
of the tenant's backup
([data-lifecycle.md](../concepts/data-lifecycle.md)).

Alertmanager mails through the cluster's mail server, logged in as the
platform is. Its base configuration is the Secret `alertmanager-base` in the
observability namespace, which an ExternalSecret builds from the vault:

| Mail mode | Login | Vault path |
|---|---|---|
| `internal` | `gentian-system@<kernelDomain>`, the platform's own sender | `gentian-os/kernel/mail/system-submission`, written by the installer |
| `relay`, `external` | the relay's or the external mail server's | `gentian-os/kernel/mail/postfix`, the `smtp-relay` credential |

While the login is not in the vault there is no such Secret, and Alertmanager
runs on an empty configuration: alerts are held and shown, and nobody is
told, the webhook included. `kubectl -n kernel-observability get
externalsecret alertmanager-base` says which it is.

## Where they are shown

The alerts that fire are read from Alertmanager for the consoles: a tenant's
by whoever administers the tenant (`GET /v1/tenants/{t}/alerts` at the
usher), all of them by whoever may audit the cluster
(`GET /v1/clusters/{c}/alerts`). An alert somebody silenced is not shown as
firing, and a resolved one is gone.

## Backups

### `TenantExportFailed`

**Severity:** warning. **Labels:** `tenant`, `export`, `app`, `reason`.

The newest export of the tenant that ended, ended `Failed`, and none has
completed since. It covers exports a schedule took and exports a person
started. The alert resolves with the next export of the tenant that
completes, whoever started it.

`reason` is the reason of the export's `Complete` condition, and `app` the
app whose capture failed; `app` is empty when the export failed before or
after its apps. The apps captured before the failure are not in a bundle: a
failed export leaves none.

```bash
# what the export says, app by app
kubectl -n tenant-<tenant> get tenantexport <export> -o yaml

# the tenant's exports, newest last
kubectl -n tenant-<tenant> get tenantexports --sort-by=.metadata.creationTimestamp
```

| Reason | What to look at |
| --- | --- |
| `CaptureFailed` | The message names the app and what its capture Job said. A capture pod that could not be scheduled is a node without room. |
| `DestinationUnavailable` | The tenant's backup destination or its credential ([tenant-backup.md](tenant-backup.md)). |
| `EncryptionUnavailable`, `PolicyUnusable` | The tenant's `BackupPolicy`: its key or its settings. |
| `ManifestFailed` | The bundle's manifest could not be written to the destination. |

Once the cause is gone, take an export in the administration console (Export)
and see it complete; the alert resolves with it.

### `TenantBackupMissed`

**Severity:** critical. **Labels:** `tenant`.

A scheduled export of the tenant is more than three hours overdue. Each
export a schedule takes says when the schedule takes its next one (the
annotation `gentianos.io/next-export-due`); that time passed three hours ago
and no newer scheduled export exists. Either the schedule did not fire, or
the export before it is still under way and holds the tenant.

```bash
# the tenant's exports, newest last: is the newest still Running?
kubectl -n tenant-<tenant> get tenantexports --sort-by=.metadata.creationTimestamp
```

An export still `Running` long after it started says, app by app, where it
waits. Where the newest export has ended, look at what takes the tenant's
scheduled exports: whether it runs, and what it says of this tenant's
schedule. The alert resolves when a new scheduled export is taken. For a
schedule that was switched off on purpose, what schedules the exports takes
the due time off the tenant's last one (`gentianos.io/next-export-due`), and
the alert resolves with that.

### `OpenBaoSnapshotStale`

**Severity:** critical. **Labels:** `instance` (`openbao` or
`openbao-transit`), `state` (`Stale` or `Missing`).

The newest snapshot of the instance is older than the cluster allows, or its
bucket holds none, for 15 minutes. Without a current snapshot the vault cannot
be brought back after a loss. `status.openbaoSnapshots` and
`status.transitSnapshots` of the `Cluster` claim say what was found, and the
last Job of the instance's snapshot CronJob says why none was taken
([recovery.md](recovery.md)).

### `OpenBaoSnapshotUnknown`

**Severity:** warning. **Labels:** `instance`.

The bucket the instance's snapshots are kept in could not be read for six
hours, so nothing says whether there is a current snapshot. The `message` of
the instance's entry in the `Cluster` claim's status says why.

## The platform's own work

### `ReconcileErrorsPersist`

**Severity:** warning. **Labels:** `controller`.

Reconciles of one kind have ended in an error in every half hour of the last
hour. What git declares for that kind is not being made true. The operator's
log says which object and why:

```bash
kubectl -n kernel-control logs deploy/gentian-os --since=1h | grep -i error
```

### `PlatformObjectFailing`

**Severity:** warning. **Labels:** `kind`, `tenant`.

An object of the tenant has failed to become Ready again and again for half
an hour. Its conditions name the step that fails:

```bash
kubectl get <kind> -A | grep <tenant>
kubectl describe <kind> <name>
```

### `TenantSecretsNotSynced`

**Severity:** warning. **Labels:** `tenant`.

An ExternalSecret of the tenant has not synced for half an hour. An app of
the tenant waits for a credential, or runs on one that is no longer current.
The ExternalSecret's condition says whether the vault refused the read, the
path is empty or the vault did not answer:

```bash
kubectl -n tenant-<tenant> get externalsecrets
```

### `DNSRecordNotPublished`

**Severity:** warning. **Labels:** `namespace`, `endpoint`, `name`, `type`.

A record the platform asked for an hour ago is not served by its zone's
nameservers. The address does not resolve, or mail for the domain fails its
checks. On a cluster that publishes its own records, the DNS provider's
credential or zone is the usual cause; on one that does not, the record has
to be entered at the zone's host. `GET /v1/clusters/{c}/domains` at the
usher lists every record the cluster needs and whether the internet has it.

## Kernel services

### `KernelServiceDown`

**Severity:** critical. **Labels:** `namespace`, `workload`.

A Deployment or StatefulSet in a kernel or system namespace that should run
has had no pod ready for ten minutes: the sign-in, the rights store, the
vault, a database or another service the platform is made of is down.

```bash
kubectl -n <namespace> get pods
kubectl -n <namespace> describe pod <pod>
```

### `KernelServiceRestarting`

**Severity:** warning. **Labels:** `namespace`, `pod`, `container`.

A container of a kernel or system service restarted more than three times
within an hour. The log of the run before the last says why it ended:

```bash
kubectl -n <namespace> logs <pod> -c <container> --previous
```

## Delivery and certificates

### `ArgoApplicationDegraded`

**Severity:** warning. **Labels:** `name`.

An Argo CD application has been `Degraded` for half an hour: something it
installs does not come up. The application's resources say which:

```bash
kubectl -n kernel-gitops get application <name> -o jsonpath='{range .status.resources[?(@.health.status!="Healthy")]}{.kind}/{.name}: {.health.message}{"\n"}{end}'
```

### `ArgoApplicationOutOfSync`

**Severity:** warning. **Labels:** `name`.

An Argo CD application has been `OutOfSync` for an hour: the cluster does not
run what the deployments repository declares, and Argo CD has not been able
to make it so. The last operation's message says why -- a commit whose
signature it does not trust, a manifest the API server refuses, a hook that
does not end:

```bash
kubectl -n kernel-gitops get application <name> -o jsonpath='{.status.operationState.message}'
```

### `CertificateExpiringSoon`

**Severity:** critical. **Labels:** `namespace`, `name`.

A certificate has less than fourteen days left. cert-manager renews a
certificate a month before it ends, so a certificate this close to its end
is one whose renewal fails. The newest `CertificateRequest` and, for a public
certificate, its `Order` and `Challenge` say where:

```bash
kubectl -n <namespace> describe certificate <name>
kubectl -n <namespace> get certificaterequests,orders,challenges
```

### `CertificateNotReady`

**Severity:** warning. **Labels:** `namespace`, `name`.

A certificate has not been ready for an hour: it was never issued, or its
renewal did not finish. What serves under its names has no certificate or
one that will end. Read on as for `CertificateExpiringSoon`.

### `ManagedResourcesNotSynced`

**Severity:** warning. **Labels:** `gvk`, `pod` (the provider).

A Crossplane provider manages more resources of one kind than it has synced,
for half an hour: it cannot make what it manages match what is declared. A
provider that cannot sign in -- to the vault, to the identity provider --
shows like this for every kind it manages. The resources' `Synced` condition
carries the provider's error:

```bash
kubectl get managed | grep -v "True *True"
kubectl describe <kind> <name>
```

### `ManagedResourcesNotReady`

**Severity:** warning. **Labels:** `gvk`, `pod` (the provider).

More resources of one kind exist than are ready, for an hour: something the
platform provisions through Crossplane does not come up. Read on as for
`ManagedResourcesNotSynced`; the `Ready` condition says what is waited for.
