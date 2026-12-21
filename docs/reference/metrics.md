---
audience: operator, architect
type: reference
---

# Metrics

The metrics the platform's own programs expose, in Prometheus' format. The
names, types and labels on this page are a contract: a rule, a dashboard or
a monitoring stack built on them keeps working across releases, and a metric
is renamed or loses a label only with a release note that says so.
`make lint-docs` holds this page to the code.

The platform exposes the metrics and brings no Prometheus, no rules and no
Alertmanager of its own. What reads them is the chart the Cluster claim
names ([alerts.md](../guides/alerts.md)).

## 1. The operator

Port 8080 of the operator's pods in `kernel-control`, plain HTTP, path
`/metrics`. The operator's NetworkPolicy admits pods labeled
`app.kubernetes.io/name: prometheus` in `kernel-observability` to the port
and no other source.

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `gentianos_tenants_total` | gauge | | Tenants managed |
| `gentianos_tenant_apps_total` | gauge | `tenant` | Apps the tenant asks for |
| `gentianos_provisioning_duration_seconds` | histogram | `tenant` | How long a provisioning pass of the tenant took |
| `gentianos_reconcile_errors_total` | counter | `controller` | Reconciles that ended in an error, by the kind reconciled |
| `gentianos_credentials_age_seconds` | gauge | `tenant` | Age of the tenant's last-provisioned credentials |
| `gentianos_integration_bindings_status` | gauge | `contract`, `tenant` | 1 while a binding of the contract is bound, 0 while it is not |
| `gentianos_externalsecrets_sync_status` | gauge | `tenant` | 1 while the tenant's ExternalSecrets sync, 0 while one does not |
| `gentianos_operator_cr_ready_total` | counter | `kind`, `tenant` | Objects of the kind that reached Ready |
| `gentianos_operator_cr_failed_total` | counter | `kind`, `tenant` | Attempts of an object of the kind that failed to reach Ready |
| `gentianos_dns_record_published` | gauge | `namespace`, `endpoint`, `name`, `type` | 1 while the zone's nameservers serve a record the platform asked for, 0 while they do not; absent until checked |
| `gentianos_tenant_export_total` | counter | `tenant`, `phase` | Exports of the tenant that ended, by how they ended |
| `gentianos_tenant_export_quiesce_duration_seconds` | histogram | `tenant`, `app` | How long an app's writes were paused for an export |
| `gentianos_tenant_export_last_success_timestamp_seconds` | gauge | `tenant`, `scheduled` | When the tenant's newest complete export ended; `scheduled` is `true` for one a schedule took |
| `gentianos_tenant_export_last_failure_timestamp_seconds` | gauge | `tenant`, `scheduled` | When the tenant's newest failed export ended |
| `gentianos_tenant_export_last_failure_info` | gauge | `tenant`, `export`, `app`, `reason` | Always 1: the tenant's newest failed export, the app it stopped at (empty before or after its apps) and the reason |
| `gentianos_tenant_export_next_due_timestamp_seconds` | gauge | `tenant` | When the tenant's next scheduled export is due, as its newest scheduled export says (`gentianos.io/next-export-due`); absent without one |
| `gentianos_openbao_snapshot_state` | gauge | `instance`, `state` | 1 on the state that holds for the snapshots of `instance` (`openbao`, `openbao-transit`): `Current`, `Stale`, `Missing`, `NotRaft`, `Unknown`, `Disabled` |
| `gentianos_openbao_snapshot_age_seconds` | gauge | `instance` | Age of the newest snapshot of `instance`; -1 while there is none |
| `gentianos_kernel_network_policies_out_of_step` | gauge | | Kernel network policies that are not as this build renders them; absent while the claim's `spec.networkPolicies.kernel` is off |
| `gentianos_kernel_network_policy_out_of_step_info` | gauge | `namespace`, `policy`, `reason` | Always 1: a kernel network policy that is `missing`, `changed`, or `extra` (labeled as the kernel's and no longer rendered) |
| `gentianos_release_info` | gauge | `version` | Always 1: the release the Cluster claim pins (`spec.release.version`); absent on a track or without `spec.release` |
| `gentianos_release_pending_info` | gauge | `release`, `running` | Always 1: a newer release the cluster's autoUpgrade mode does not take by itself, and the release the cluster runs; absent while none waits. Kept as it was while the release index cannot be read |

## 2. The log forwarder

Where the Cluster claim names a log destination, the forwarder in
`kernel-observability` counts every audit record it reads
([audit-events.md §4](../security/audit-events.md)):

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `gentian_audit_records_total` | counter | `source`, `kind`, `outcome`, `tenant` | Audit records read, by the service that wrote them, their kind and outcome |

## 3. What the platform is made of

Argo CD, cert-manager, the Crossplane providers and External Secrets expose
their own upstream metrics. The kernel's network rules
([internal/kernel/kernelnet/inventory.yaml](../../internal/kernel/kernelnet/inventory.yaml))
say which of their metrics ports a Prometheus in `kernel-observability` is
admitted to.

## 4. What is not a metric

The alerts that fire are read from an Alertmanager at the usher
(`GET /v1/clusters/{c}/alerts`, `GET /v1/tenants/{t}/alerts`), and who is
mailed which is kept by the registrar. Both work with any monitoring stack
that keeps what [alerts.md](../guides/alerts.md#the-monitoring-chart) asks
of the chart a cluster names.
