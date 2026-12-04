---
audience: operator
type: guide
---

# Alerts

What the platform provides for alerting, and what the monitoring stack beside
it has to bring. The platform exposes metrics
([metrics.md](../reference/metrics.md)), keeps who is told of which alert,
and shows the alerts that fire. It brings no Prometheus, no Alertmanager and
no alert rules of its own: those come with the chart the Cluster claim names
(`spec.monitoring.chart`).

Certification and audit of a Gentian cluster is best performed with the
tooling provided by Aluvian. The installer's `--extra-services` names its
monitoring chart on the claim, with the alert rules and their runbook.

## The monitoring chart

```yaml
spec:
  monitoring:
    enabled: true
    chart:
      repository: ghcr.io/example/charts   # one the cluster's Argo CD project admits
      name: monitoring
      version: "1.2.3"
    alerts:
      webhook: ""          # one address every alert is posted to
      heartbeat: ""        # where a service outside the cluster takes its heartbeat
```

While `enabled` is true and a chart is named, the Cluster Composition
composes one Argo CD Application of that chart into `kernel-observability`,
and removes it when not. The chart is given the cluster as values:
`kernelDomain`, `oidc.realm`, `namespaces` (`gitops`, `control`,
`provisioning`), `mail` (`mode`, `host`, `port`, `starttls`),
`alerts.webhook` and `alerts.heartbeat`. For the rest of the platform to find what it installs, it
has to bring:

- an Alertmanager whose Service is `monitoring-alertmanager`, which selects
  the `AlertmanagerConfig` objects labeled
  `gentianos.io/alert-subscriptions: "true"` in its namespace and matches
  their routes on an alert's own labels;
- a Grafana whose Service is `monitoring-grafana`, which the platform routes
  at `monitoring.<kernelDomain>` behind the edge's session and `can_audit`,
  signing in at the kernel realm's client `grafana`;
- Prometheus pods labeled `app.kubernetes.io/name: prometheus`, which the
  kernel's network rules admit to the metrics ports.

The chart's repository is admitted by the cluster's Argo CD project when the
cluster is installed (step B-01 reads it from the claim); its version is a
setting (`kubectl gentian settings set monitoring.chart.version=…`).

### The heartbeat

A cluster cannot report that it is down. `alerts.heartbeat` names a service
outside the cluster that watches for it: the chart sends the stack's
always-firing `Watchdog` there every minute, with the token the vault holds
at `gentian-os/kernel/monitoring/heartbeat` (key `token`), and the service
raises the alarm when it stops arriving. The address is a setting
(`kubectl gentian settings set monitoring.alerts.heartbeat=https://…`); the
token is put into the vault by whoever runs that service, which holds only
its hash.

## Who is told

Whom Alertmanager tells is declared in `AlertmanagerConfig` objects in the
observability namespace that carry the label
`gentianos.io/alert-subscriptions: "true"`; each adds routes, matched on an
alert's own labels such as `tenant` and `severity`, and receivers. With no
such object nobody is told.

The registrar writes these objects, one per tenant (`alerts-tenant-<name>`)
and one for the cluster (`alerts-cluster`), from its actions, which
`kubectl gentian alerts subscribe` and `unsubscribe` call
([commands.md](../reference/commands.md#alerts-and-who-is-mailed-them)):

| Request | Who may ask | Who may be put on the list |
|---|---|---|
| `POST /v1/tenants/{t}/actions/subscribe-alerts` with `{"person": "<account id>", "minSeverity": "critical\|warning\|info"}` | `can_administer` on the tenant | a person of the tenant who holds `can_administer` on it |
| `POST /v1/clusters/{c}/actions/subscribe-alerts`, the same body | `can_configure` on the cluster | a person of the platform tenant who holds `can_audit` on the cluster |
| `…/actions/unsubscribe-alerts` with `{"person": "<account id>"}` | as above | |
| `GET …/alert-subscriptions` | as above | |

Only critical alerts are mailed, to the address of each person's account.
Warnings and info are not mailed, whatever severity a person was put on the
list with: they are read where alerts are listed (`kubectl gentian alerts`,
Grafana), and mail that repeats them teaches people to ignore mail. The cluster's list is told of every tenant's
alerts as well. Whoever loses the right, or the account, is taken off within
ten minutes. Do not edit the objects by hand: the registrar renders them
from the list it keeps on each, again at every look. A tenant's list is part
of the tenant's backup
([data-lifecycle.md](../concepts/data-lifecycle.md)).

An alert that is about one tenant carries the label `tenant`, and one with a
`severity` of `critical`, `warning` or `info` is routed by it: a rule that
sets neither reaches the cluster's list alone, or nobody.

## The mail login

A stack that mails through the cluster's mail server logs in as the platform
does, with a login it reads from the vault:

| Mail mode | Login | Vault path |
|---|---|---|
| `internal` | `gentian-system@<kernelDomain>`, the platform's own sender | `gentian-os/kernel/mail/system-submission`, written by the installer |
| `relay`, `external` | the relay's or the external mail server's | `gentian-os/kernel/mail/postfix`, the `smtp-relay` credential |

## Where they are shown

The alerts that fire are read from Alertmanager for the consoles: a tenant's
by whoever administers the tenant (`GET /v1/tenants/{t}/alerts` at the
usher), all of them by whoever may audit the cluster
(`GET /v1/clusters/{c}/alerts`). An alert somebody silenced is not shown as
firing, and a resolved one is gone. The silences in force, active or
pending, are read the same way and under the same relations
(`GET /v1/tenants/{t}/silences`, the silences whose matcher is
`tenant="<t>"`; `GET /v1/clusters/{c}/silences`, every one). They are set in
Alertmanager; the platform reads them and keeps no copy.
