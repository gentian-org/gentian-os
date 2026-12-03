/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package kernelnet

import (
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// applied is the rendered set as the installer applies it: the API
// server's rule filled with two addresses and one port.
func applied(t *testing.T) ([]*networkingv1.NetworkPolicy, []networkingv1.NetworkPolicy) {
	t.Helper()
	inv, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	rendered := inv.Policies()
	var live []networkingv1.NetworkPolicy
	for _, p := range rendered {
		c := p.DeepCopy()
		for i, rule := range c.Spec.Egress {
			if !namesAPIServer(rule) {
				continue
			}
			port := intstr.FromInt32(6443)
			proto := *rule.Ports[0].Protocol
			c.Spec.Egress[i].To = []networkingv1.NetworkPolicyPeer{
				{IPBlock: &networkingv1.IPBlock{CIDR: "10.1.2.3/32"}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "10.1.2.4/32"}},
			}
			c.Spec.Egress[i].Ports = []networkingv1.NetworkPolicyPort{{Protocol: &proto, Port: &port}}
		}
		live = append(live, *c)
	}
	return rendered, live
}

func TestASetAppliedByTheInstallerIsInStep(t *testing.T) {
	rendered, live := applied(t)
	if d := Drift(rendered, live); len(d) != 0 {
		t.Fatalf("drift on the applied set: %v", d)
	}
}

func TestMissingChangedAndExtraPoliciesAreNamed(t *testing.T) {
	rendered, live := applied(t)
	// One gone, one with its first ingress rule dropped, one left over.
	gone := live[0]
	live = live[1:]
	var changed *networkingv1.NetworkPolicy
	for i := range live {
		if len(live[i].Spec.Ingress) > 1 {
			changed = &live[i]
			changed.Spec.Ingress = changed.Spec.Ingress[1:]
			break
		}
	}
	if changed == nil {
		t.Fatal("the inventory has no policy with two ingress rules")
	}
	extra := *live[0].DeepCopy()
	extra.Name = "kernel-ingress-retired"
	live = append(live, extra)
	got := map[string]string{}
	for _, d := range Drift(rendered, live) {
		got[d.Namespace+"/"+d.Name] = d.Reason
	}
	want := map[string]string{
		gone.Namespace + "/" + gone.Name:       DriftMissing,
		changed.Namespace + "/" + changed.Name: DriftChanged,
		extra.Namespace + "/" + extra.Name:     DriftExtra,
	}
	if len(got) != len(want) {
		t.Fatalf("drift = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("drift = %v, want %v", got, want)
		}
	}
}

func TestTheAPIServerRuleLeftAsAPlaceholderIsChanged(t *testing.T) {
	rendered, _ := applied(t)
	var live []networkingv1.NetworkPolicy
	for _, p := range rendered {
		live = append(live, *p.DeepCopy())
	}
	found := false
	for _, d := range Drift(rendered, live) {
		if d.Name == EgressPolicyName && d.Reason == DriftChanged {
			found = true
		}
	}
	if !found {
		t.Fatal("an egress policy applied with API-SERVER in it must count as changed")
	}
}
