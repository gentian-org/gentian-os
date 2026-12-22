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

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/chartsign"
)

type fixedChartChecker struct{ result chartsign.Result }

func (f *fixedChartChecker) Check(context.Context, chartsign.Chart) chartsign.Result { return f.result }

func TestAChartSignatureIsReportedNotRefused(t *testing.T) {
	chart := &gentianov1alpha1.ChartRef{Repository: "oci://ghcr.io/gentian-org/charts", Name: "wiki", Version: "1.0.0"}
	ref := "ghcr.io/gentian-org/charts/wiki:1.0.0"
	checker := &fixedChartChecker{}
	events := record.NewFakeRecorder(10)
	r := &ComponentReconciler{Charts: checker, Recorder: events}
	comp := &gentianov1alpha1.Component{}

	checker.result = chartsign.Result{Outcome: chartsign.Verified, Reference: ref, Digest: "sha256:aa", Subject: "workflow"}
	r.checkChartSignature(context.Background(), comp, chart)
	if c := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionChartSigned); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("a signed chart: %+v", c)
	}
	if comp.Status.Chart == nil || comp.Status.Chart.Digest != "sha256:aa" || comp.Status.Chart.Signer != "workflow" {
		t.Fatalf("a signed chart's digest was not recorded: %+v", comp.Status.Chart)
	}

	// The registry out of reach keeps what the version resolved to.
	checker.result = chartsign.Result{Outcome: chartsign.Unchecked, Reference: ref}
	r.checkChartSignature(context.Background(), comp, chart)
	if c := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionChartSigned); c.Status != metav1.ConditionUnknown {
		t.Fatalf("an unchecked chart: %+v", c)
	}
	if comp.Status.Chart.Digest != "sha256:aa" {
		t.Fatalf("an unreachable registry dropped the recorded digest: %+v", comp.Status.Chart)
	}

	// An unsigned chart is reported once, as a warning, and stays reported.
	checker.result = chartsign.Result{Outcome: chartsign.Unsigned, Reference: ref, Digest: "sha256:bb"}
	r.checkChartSignature(context.Background(), comp, chart)
	r.checkChartSignature(context.Background(), comp, chart)
	if c := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionChartSigned); c.Status != metav1.ConditionFalse {
		t.Fatalf("an unsigned chart: %+v", c)
	}
	if len(events.Events) != 1 {
		t.Fatalf("%d events for one unsigned chart, want 1", len(events.Events))
	}
	if comp.Status.Chart.Digest != "sha256:bb" || comp.Status.Chart.Signer != "" {
		t.Fatalf("an unsigned chart's digest: %+v", comp.Status.Chart)
	}

	// A repository without a signer says nothing.
	checker.result = chartsign.Result{Outcome: chartsign.NoSigner}
	r.checkChartSignature(context.Background(), comp, chart)
	if apimeta.FindStatusCondition(comp.Status.Conditions, ConditionChartSigned) != nil || comp.Status.Chart != nil {
		t.Fatalf("a chart without a signer is reported: %+v", comp.Status)
	}
}
