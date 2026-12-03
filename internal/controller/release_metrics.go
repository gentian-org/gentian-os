/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The release as metrics, for the monitoring stack's alert rules: a release
// that waits for the administrators, and a move of the cluster. The operator
// sends no mail about either; Alertmanager mails the subscribers
// (docs/concepts/versioning.md §2.1).
var (
	// releaseInfo is the release the Cluster claim pins (spec.release.version),
	// always 1. A cluster on a track or without spec.release has no series.
	releaseInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_release_info",
		Help: "The release the Cluster claim pins (spec.release.version); always 1.",
	}, []string{"version"})
	// releasePendingInfo is a newer release the cluster's autoUpgrade mode
	// does not take by itself (status.release.pending), always 1.
	releasePendingInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_release_pending_info",
		Help: "A newer release that waits for an administrator, because the cluster's autoUpgrade mode does not take it; always 1.",
	}, []string{"release", "running"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(releaseInfo, releasePendingInfo)
}

// releaseMetrics is one pass's release series, set together at its end so a
// scrape never sees a pass half done.
type releaseMetrics struct {
	versions []string
	pending  [][2]string
	// indexRead says whether the release index was read this pass. Without
	// it the pending series stay as they were: an unreachable index is not
	// a release taken.
	indexRead bool
}

func (m *releaseMetrics) publish() {
	releaseInfo.Reset()
	for _, v := range m.versions {
		releaseInfo.WithLabelValues(v).Set(1)
	}
	if !m.indexRead {
		return
	}
	releasePendingInfo.Reset()
	for _, p := range m.pending {
		releasePendingInfo.WithLabelValues(p[0], p[1]).Set(1)
	}
}
