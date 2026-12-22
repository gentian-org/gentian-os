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

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/chartsign"
)

// The signature on an app's chart.
//
// Before the chart is handed over to be installed, the operator checks the
// signature on it where its repository names a signer (internal/chartsign):
// which digest the profile's version resolves to, and whether that digest
// carries a valid signature of the signer. What it found is the ChartSigned
// condition and status.chart. A chart without a valid signature is reported,
// not refused, as the platform's images are reported by admission
// (kernel/security/kyverno/policies/gentian-image-signatures.yaml): charts
// published before the signing landed are unsigned and still install. Both
// move to refusing together, once every chart and image a cluster runs is
// signed.

// ConditionChartSigned is whether the component's chart carries a valid
// signature of its repository's signer.
const ConditionChartSigned = "ChartSigned"

// ChartChecker checks the signature on a chart.
type ChartChecker interface {
	Check(ctx context.Context, chart chartsign.Chart) chartsign.Result
}

// checkChartSignature records what the check of a component's chart found.
// A repository without a signer leaves neither the condition nor
// status.chart.
func (r *ComponentReconciler) checkChartSignature(ctx context.Context, comp *gentianov1alpha1.Component, chart *gentianov1alpha1.ChartRef) {
	if r.Charts == nil || chart == nil {
		return
	}
	result := r.Charts.Check(ctx, chartsign.Chart{Repository: chart.Repository, Name: chart.Name, Version: chart.Version})
	if result.Outcome == chartsign.NoSigner {
		apimeta.RemoveStatusCondition(&comp.Status.Conditions, ConditionChartSigned)
		comp.Status.Chart = nil
		return
	}

	cond := metav1.Condition{
		Type: ConditionChartSigned, Reason: string(result.Outcome), Message: result.Message,
		ObservedGeneration: comp.Generation,
	}
	switch result.Outcome {
	case chartsign.Verified:
		cond.Status = metav1.ConditionTrue
	case chartsign.Unchecked:
		cond.Status = metav1.ConditionUnknown
	default:
		cond.Status = metav1.ConditionFalse
		cond.Message += ". Reported, not refused: the chart is installed"
	}
	before := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionChartSigned)
	changed := before == nil || before.Status != cond.Status || before.Reason != cond.Reason
	apimeta.SetStatusCondition(&comp.Status.Conditions, cond)
	if changed && cond.Status == metav1.ConditionFalse && r.Recorder != nil {
		reason := "ChartUnsigned"
		if result.Outcome == chartsign.Invalid {
			reason = "ChartSignatureInvalid"
		}
		r.Recorder.Event(comp, corev1.EventTypeWarning, reason, cond.Message)
	}

	// What the version resolved to is kept while a later check cannot be
	// made: the chart did not change because the registry was out of reach.
	if result.Outcome == chartsign.Unchecked {
		if comp.Status.Chart != nil && comp.Status.Chart.Reference == result.Reference {
			return
		}
	}
	comp.Status.Chart = &gentianov1alpha1.ChartStatus{Reference: result.Reference, Digest: result.Digest, Signer: result.Subject}
}
