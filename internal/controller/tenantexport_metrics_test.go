/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
