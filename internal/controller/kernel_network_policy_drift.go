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
	"time"

	"github.com/prometheus/client_golang/prometheus"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/gentian-org/gentian-os/internal/kernel/kernelnet"
)

// The kernel namespaces' network policies against the set this build
// renders from its inventory. The installer applies them (step A-01); the
// operator only looks, so an edit by hand, a deletion, or a cluster whose
// last install run is older than its operator shows as an alert.
var (
	kernelNetworkPoliciesOutOfStep = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "gentianos_kernel_network_policies_out_of_step",
		Help: "Kernel network policies that are not as this build renders them; absent while the kernel's policies are off.",
	})
	kernelNetworkPolicyOutOfStepInfo = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "gentianos_kernel_network_policy_out_of_step_info",
		Help: "Always 1: a kernel network policy that is missing, changed, or no longer rendered (extra).",
	}, []string{"namespace", "policy", "reason"})
)

func init() {
	ctrlmetrics.Registry.MustRegister(kernelNetworkPoliciesOutOfStep, kernelNetworkPolicyOutOfStepInfo)
}

const defaultKernelNetworkPolicyTick = 10 * time.Minute

// KernelNetworkPolicyDrift compares the kernel's policies on the cluster
// with the rendered set, every Interval, and exports what differs.
type KernelNetworkPolicyDrift struct {
	Reader   client.Reader
	Interval time.Duration
}

// NeedLeaderElection is false: it writes nothing but its own metrics, and
// every replica reports the same.
func (d *KernelNetworkPolicyDrift) NeedLeaderElection() bool { return false }

// Start implements manager.Runnable. It returns only when ctx ends.
func (d *KernelNetworkPolicyDrift) Start(ctx context.Context) error {
	interval := d.Interval
	if interval <= 0 {
		interval = defaultKernelNetworkPolicyTick
	}
	for {
		if err := d.Once(ctx); err != nil {
			log.FromContext(ctx).WithName("kernel-network-policies").Error(err, "the kernel's network policies could not be compared")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// Once compares once and sets the metrics. On an error they stay as they
// were: a failed read is not a cluster in step.
func (d *KernelNetworkPolicyDrift) Once(ctx context.Context) error {
	inv, err := kernelnet.Load()
	if err != nil {
		return err
	}
	var live networkingv1.NetworkPolicyList
	if err := d.Reader.List(ctx, &live, client.HasLabels{kernelnet.PolicyLabel}); err != nil {
		return err
	}
	drift := kernelnet.Drift(inv.Policies(), live.Items)
	kernelNetworkPolicyOutOfStepInfo.Reset()
	for _, p := range drift {
		kernelNetworkPolicyOutOfStepInfo.WithLabelValues(p.Namespace, p.Name, p.Reason).Set(1)
	}
	kernelNetworkPoliciesOutOfStep.Set(float64(len(drift)))
	return nil
}
