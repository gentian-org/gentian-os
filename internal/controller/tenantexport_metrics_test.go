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
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func endedExport(tenant, name string, phase gentianov1alpha1.TenantExportPhase, at time.Time, schedule string) *gentianov1alpha1.TenantExport {
	e := &gentianov1alpha1.TenantExport{}
	e.Namespace = "tenant-" + tenant
	e.Name = name
	if schedule != "" {
		e.Labels = map[string]string{gentianov1alpha1.TenantExportScheduleLabel: schedule}
	}
	e.Status.Phase = phase
	done := metav1.NewTime(at)
	e.Status.CompletedAt = &done
	return e
}

// The gauges say how a tenant's exports last ended, whatever order the
// exports are recorded in: an operator that starts again reconciles them in
// no order at all.
func TestRecordExportOutcome(t *testing.T) {
	const tenant = "outcome"
	t.Cleanup(func() { forgetExportOutcomes(tenant) })
	night := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)

	failed := endedExport(tenant, "tx-night-2", gentianov1alpha1.TenantExportPhaseFailed, night.Add(24*time.Hour), "nightly")
	failed.Status.Apps = []gentianov1alpha1.AppExportStatus{
		{Name: "wiki", Phase: gentianov1alpha1.TenantExportPhaseReady},
		{Name: "files", Phase: gentianov1alpha1.TenantExportPhaseFailed},
	}
	failed.Status.Conditions = []metav1.Condition{{Type: conditionExportComplete, Status: metav1.ConditionFalse, Reason: "CaptureFailed"}}

	// The newer failure first, then what came before it.
	recordExportOutcome(failed)
	recordExportOutcome(endedExport(tenant, "tx-night-1", gentianov1alpha1.TenantExportPhaseReady, night, "nightly"))
	recordExportOutcome(endedExport(tenant, "tx-night-0", gentianov1alpha1.TenantExportPhaseFailed, night.Add(-24*time.Hour), "nightly"))
	recordExportOutcome(endedExport(tenant, "tx-hand", gentianov1alpha1.TenantExportPhaseReady, night.Add(time.Hour), ""))
	// Neither says anything about the tenant's backups.
	recordExportOutcome(endedExport(tenant, "tx-asleep", gentianov1alpha1.TenantExportPhaseSkipped, night.Add(48*time.Hour), "nightly"))
	running := endedExport(tenant, "tx-running", gentianov1alpha1.TenantExportPhaseRunning, night, "nightly")
	running.Status.CompletedAt = nil
	recordExportOutcome(running)

	if got, want := testutil.ToFloat64(tenantExportLastSuccess.WithLabelValues(tenant, "true")), float64(night.Unix()); got != want {
		t.Errorf("last scheduled success = %v, want %v", got, want)
	}
	if got, want := testutil.ToFloat64(tenantExportLastSuccess.WithLabelValues(tenant, "false")), float64(night.Add(time.Hour).Unix()); got != want {
		t.Errorf("last success by hand = %v, want %v", got, want)
	}
	if got, want := testutil.ToFloat64(tenantExportLastFailure.WithLabelValues(tenant, "true")), float64(night.Add(24*time.Hour).Unix()); got != want {
		t.Errorf("last scheduled failure = %v, want %v", got, want)
	}
	if got := testutil.ToFloat64(tenantExportLastFailureInfo.WithLabelValues(tenant, "tx-night-2", "files", "CaptureFailed")); got != 1 {
		t.Errorf("the newest failure is not described: %v", got)
	}
	if n := seriesOfTenant(t, tenantExportLastFailureInfo, tenant); n != 1 {
		t.Errorf("%d failures described, want the newest alone", n)
	}

	forgetExportOutcomes(tenant)
	for _, c := range []prometheus.Collector{tenantExportLastFailureInfo, tenantExportLastSuccess, tenantExportLastFailure} {
		if n := seriesOfTenant(t, c, tenant); n != 0 {
			t.Errorf("%d series left of a tenant that is gone", n)
		}
	}
}

// The due time is the newest scheduled export's, whatever order the exports
// are reconciled in, and there is none where that export does not say.
func TestRecordExportDue(t *testing.T) {
	const tenant = "due"
	t.Cleanup(func() { forgetExportOutcomes(tenant) })
	night := time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC)
	scheduled := func(name string, created time.Time, due string) *gentianov1alpha1.TenantExport {
		e := endedExport(tenant, name, gentianov1alpha1.TenantExportPhaseRunning, created, "nightly")
		e.CreationTimestamp = metav1.NewTime(created)
		if due != "" {
			e.Annotations = map[string]string{gentianov1alpha1.TenantExportNextDueAnnotation: due}
		}
		return e
	}

	recordExportDue(scheduled("tx-2", night.Add(24*time.Hour), night.Add(48*time.Hour).Format(time.RFC3339)))
	recordExportDue(scheduled("tx-1", night, night.Add(24*time.Hour).Format(time.RFC3339)))
	// One a person started says nothing of the schedule.
	byHand := scheduled("tx-hand", night.Add(30*time.Hour), night.Add(96*time.Hour).Format(time.RFC3339))
	byHand.Labels = nil
	recordExportDue(byHand)
	if got, want := testutil.ToFloat64(tenantExportNextDue.WithLabelValues(tenant)), float64(night.Add(48*time.Hour).Unix()); got != want {
		t.Errorf("next due = %v, want the newest scheduled export's %v", got, want)
	}

	recordExportDue(scheduled("tx-3", night.Add(48*time.Hour), ""))
	if n := seriesOfTenant(t, tenantExportNextDue, tenant); n != 0 {
		t.Errorf("%d series for a tenant whose newest scheduled export names no due time", n)
	}
}

// seriesOfTenant counts a collector's series with the tenant's label. The
// registry is the package's, and other tests' exports are in it.
func seriesOfTenant(t *testing.T, c prometheus.Collector, tenant string) int {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	if err := reg.Register(c); err != nil {
		t.Fatal(err)
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "tenant" && l.GetValue() == tenant {
					n++
				}
			}
		}
	}
	return n
}

// An operator that started anew reconciles the exports in no particular
// order. Reconciling an older scheduled export first still reports the due
// time of the tenant's newest one, which the cache already holds.
func TestARestartedOperatorReportsTheNewestDueTime(t *testing.T) {
	const tenant = "restart"
	t.Cleanup(func() { forgetExportOutcomes(tenant) })
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := gentianov1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	night := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	scheduled := func(name string, created time.Time) *gentianov1alpha1.TenantExport {
		e := endedExport(tenant, name, gentianov1alpha1.TenantExportPhaseReady, created, "nightly")
		e.CreationTimestamp = metav1.NewTime(created)
		e.Annotations = map[string]string{gentianov1alpha1.TenantExportNextDueAnnotation: created.Add(24 * time.Hour).Format(time.RFC3339)}
		e.Finalizers = []string{exportFinalizer}
		return e
	}
	older, newer := scheduled("tx-older", night), scheduled("tx-newer", night.Add(24*time.Hour))
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(older, newer).Build()
	r := &TenantExportReconciler{Client: c, Scheme: s}

	if err := r.recordTenantExportDue(context.Background(), older.Namespace); err != nil {
		t.Fatal(err)
	}
	if got, want := testutil.ToFloat64(tenantExportNextDue.WithLabelValues(tenant)), float64(night.Add(48*time.Hour).Unix()); got != want {
		t.Errorf("next due = %v, want the newest scheduled export's %v", got, want)
	}
}
