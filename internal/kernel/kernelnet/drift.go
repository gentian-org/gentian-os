/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package kernelnet

import (
	"encoding/json"
	"sort"

	networkingv1 "k8s.io/api/networking/v1"
)

// The ways a kernel namespace's policies can be out of step with the set
// this build renders.
const (
	// DriftMissing is a policy the set has and the cluster does not.
	DriftMissing = "missing"
	// DriftChanged is a policy whose rules on the cluster are not the set's.
	DriftChanged = "changed"
	// DriftExtra is a policy labeled as the kernel's that the set no longer
	// has; the installer removes it on its next run.
	DriftExtra = "extra"
)

// PolicyDrift is one policy out of step.
type PolicyDrift struct {
	Namespace, Name, Reason string
}

// Drift compares the policies the cluster has (those labeled PolicyLabel)
// with the set rendered from the inventory. The rule the installer fills
// with the API server's addresses is compared by its shape only: address
// blocks to numbered ports, whatever the addresses are.
func Drift(rendered []*networkingv1.NetworkPolicy, live []networkingv1.NetworkPolicy) []PolicyDrift {
	type key struct{ ns, name string }
	have := map[key]*networkingv1.NetworkPolicy{}
	for i := range live {
		have[key{live[i].Namespace, live[i].Name}] = &live[i]
	}
	var out []PolicyDrift
	seen := map[key]bool{}
	for _, want := range rendered {
		k := key{want.Namespace, want.Name}
		seen[k] = true
		got, ok := have[k]
		switch {
		case !ok:
			out = append(out, PolicyDrift{k.ns, k.name, DriftMissing})
		case !sameSpec(want.Spec, got.Spec):
			out = append(out, PolicyDrift{k.ns, k.name, DriftChanged})
		}
	}
	for k := range have {
		if !seen[k] {
			out = append(out, PolicyDrift{k.ns, k.name, DriftExtra})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func sameSpec(want, got networkingv1.NetworkPolicySpec) bool {
	want, got = *want.DeepCopy(), *got.DeepCopy()
	for i, rule := range want.Egress {
		if !namesAPIServer(rule) {
			continue
		}
		if i >= len(got.Egress) || !apiServerShape(got.Egress[i]) {
			return false
		}
		want.Egress[i], got.Egress[i] = networkingv1.NetworkPolicyEgressRule{}, networkingv1.NetworkPolicyEgressRule{}
	}
	a, errA := json.Marshal(want)
	b, errB := json.Marshal(got)
	return errA == nil && errB == nil && string(a) == string(b)
}

// namesAPIServer is the rendered rule the installer fills in.
func namesAPIServer(rule networkingv1.NetworkPolicyEgressRule) bool {
	for _, p := range rule.To {
		if p.IPBlock != nil && p.IPBlock.CIDR == APIServerCIDR {
			return true
		}
	}
	return false
}

// apiServerShape is that rule as the installer writes it: address blocks
// only, to numbered ports.
func apiServerShape(rule networkingv1.NetworkPolicyEgressRule) bool {
	if len(rule.To) == 0 || len(rule.Ports) == 0 {
		return false
	}
	for _, p := range rule.To {
		if p.IPBlock == nil || p.IPBlock.CIDR == "" || p.IPBlock.CIDR == APIServerCIDR || p.PodSelector != nil || p.NamespaceSelector != nil {
			return false
		}
	}
	for _, p := range rule.Ports {
		if p.Port == nil || p.Port.IntValue() == 0 {
			return false
		}
	}
	return true
}
