/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// How a tenant's exports last ended, for the rules that alert on a backup
// that failed. A counter of ended exports cannot say that: a rule on its rate
// fires for as long as its window and then forgets, while the failure is
// there until an export succeeds again.
//
// The gauges are read off the export objects and not counted as exports end,
// so an operator that starts again says the same as the one before it: every
// export is reconciled once at start, and each ended one is recorded here.
var (
	tenantExportLastSuccess = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_tenant_export_last_success_timestamp_seconds",
		Help: "When a tenant's newest complete export ended, by whether a schedule took it.",
	}, []string{"tenant", "scheduled"})

	tenantExportLastFailure = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_tenant_export_last_failure_timestamp_seconds",
		Help: "When a tenant's newest failed export ended, by whether a schedule took it.",
	}, []string{"tenant", "scheduled"})

	// One series per tenant: the newest failure replaces the one before.
	tenantExportLastFailureInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_tenant_export_last_failure_info",
		Help: "A tenant's newest failed export: its name, the app it stopped at (empty when it stopped before any app) and the reason. Always 1.",
	}, []string{"tenant", "export", "app", "reason"})

	// When the tenant's schedule takes its next export, as the newest
	// scheduled export says. There is no series for a tenant whose newest
	// scheduled export does not say.
	tenantExportNextDue = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_tenant_export_next_due_timestamp_seconds",
		Help: "When a tenant's next scheduled export is due, as its newest scheduled export says.",
	}, []string{"tenant"})

	exportOutcomes = &exportOutcomeRecord{
		success: map[exportOutcomeKey]time.Time{},
		failure: map[exportOutcomeKey]time.Time{},
		info:    map[string]time.Time{},
		newest:  map[string]time.Time{},
	}
)

type exportOutcomeKey struct {
	tenant    string
	scheduled bool
}

// exportOutcomeRecord keeps the newest end of each kind, so exports may be
// recorded in any order and any number of times.
type exportOutcomeRecord struct {
	mu      sync.Mutex
	success map[exportOutcomeKey]time.Time
	failure map[exportOutcomeKey]time.Time
	info    map[string]time.Time
	// newest is when each tenant's newest scheduled export was created.
	newest map[string]time.Time
}

// recordExportDue records when the tenant's next scheduled export is due, if
// this export is the tenant's newest a schedule took. Under way or ended: an
// export that never ends leaves its successor overdue, which is the point.
func recordExportDue(export *gentianov1alpha1.TenantExport) {
	tenant := tenantNameFromNamespace(export.Namespace)
	if tenant == "" || export.Labels[gentianov1alpha1.TenantExportScheduleLabel] == "" {
		return
	}
	created := export.CreationTimestamp.Time
	exportOutcomes.mu.Lock()
	defer exportOutcomes.mu.Unlock()
	if created.Before(exportOutcomes.newest[tenant]) {
		return
	}
	exportOutcomes.newest[tenant] = created
	due, err := time.Parse(time.RFC3339, export.Annotations[gentianov1alpha1.TenantExportNextDueAnnotation])
	if err != nil {
		tenantExportNextDue.DeleteLabelValues(tenant)
		return
	}
	tenantExportNextDue.WithLabelValues(tenant).Set(float64(due.Unix()))
}

// recordTenantExportDue records the due time of the tenant's newest
// scheduled export among all the cache holds, not of the export at hand: an
// operator that started anew reconciles the exports in no particular order,
// and an older one first would report its due time, long past.
func (r *TenantExportReconciler) recordTenantExportDue(ctx context.Context, namespace string) error {
	list := &gentianov1alpha1.TenantExportList{}
	if err := r.List(ctx, list, client.InNamespace(namespace), client.HasLabels{gentianov1alpha1.TenantExportScheduleLabel}); err != nil {
		return err
	}
	var newest *gentianov1alpha1.TenantExport
	for i := range list.Items {
		e := &list.Items[i]
		if newest == nil || newest.CreationTimestamp.Before(&e.CreationTimestamp) {
			newest = e
		}
	}
	if newest != nil {
		recordExportDue(newest)
	}
	return nil
}

// recordExportOutcome records an ended export. An export still under way, or
// one skipped, says nothing about the tenant's backups and is left out.
func recordExportOutcome(export *gentianov1alpha1.TenantExport) {
	tenant := tenantNameFromNamespace(export.Namespace)
	if tenant == "" || export.Status.CompletedAt == nil {
		return
	}
	at := export.Status.CompletedAt.Time
	key := exportOutcomeKey{tenant: tenant, scheduled: export.Labels[gentianov1alpha1.TenantExportScheduleLabel] != ""}
	scheduled := strconv.FormatBool(key.scheduled)

	exportOutcomes.mu.Lock()
	defer exportOutcomes.mu.Unlock()
	switch export.Status.Phase {
	case gentianov1alpha1.TenantExportPhaseReady:
		if at.After(exportOutcomes.success[key]) {
			exportOutcomes.success[key] = at
			tenantExportLastSuccess.WithLabelValues(tenant, scheduled).Set(float64(at.Unix()))
		}
	case gentianov1alpha1.TenantExportPhaseFailed:
		if at.After(exportOutcomes.failure[key]) {
			exportOutcomes.failure[key] = at
			tenantExportLastFailure.WithLabelValues(tenant, scheduled).Set(float64(at.Unix()))
		}
		if at.After(exportOutcomes.info[tenant]) {
			exportOutcomes.info[tenant] = at
			tenantExportLastFailureInfo.DeletePartialMatch(prometheus.Labels{"tenant": tenant})
			tenantExportLastFailureInfo.WithLabelValues(tenant, export.Name, failedExportApp(export), failedExportReason(export)).Set(1)
		}
	}
}

// forgetExportOutcomes drops a tenant's series, once the tenant is gone.
func forgetExportOutcomes(tenant string) {
	exportOutcomes.mu.Lock()
	defer exportOutcomes.mu.Unlock()
	for _, scheduled := range []bool{true, false} {
		delete(exportOutcomes.success, exportOutcomeKey{tenant, scheduled})
		delete(exportOutcomes.failure, exportOutcomeKey{tenant, scheduled})
	}
	delete(exportOutcomes.info, tenant)
	delete(exportOutcomes.newest, tenant)
	tenantExportNextDue.DeleteLabelValues(tenant)
	match := prometheus.Labels{"tenant": tenant}
	tenantExportLastSuccess.DeletePartialMatch(match)
	tenantExportLastFailure.DeletePartialMatch(match)
	tenantExportLastFailureInfo.DeletePartialMatch(match)
}

// failedExportApp names the app a failed export stopped at: the first whose
// capture failed. Empty for an export that failed before or after its apps.
func failedExportApp(export *gentianov1alpha1.TenantExport) string {
	for _, app := range export.Status.Apps {
		if app.Phase == gentianov1alpha1.TenantExportPhaseFailed {
			return app.Name
		}
	}
	return ""
}

// failedExportReason is the reason the export's condition gives.
func failedExportReason(export *gentianov1alpha1.TenantExport) string {
	if c := apimeta.FindStatusCondition(export.Status.Conditions, conditionExportComplete); c != nil {
		return c.Reason
	}
	return ""
}
