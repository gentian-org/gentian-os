/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy

import (
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/meta"
)

// A bridge to the home (api/v1alpha1, BridgeWay.HomeWay) keeps a person's
// data at an outside service in step with the tenant's home. Inside the
// tenant its pods call two things, and only for a way the tenant's perimeter
// approver has approved:
//
//   - the home of the way's kind, over DAV, with a token of the person the
//     realm issued it, so what a call may do there is the home's answer;
//   - the liaison, for the short credential of a person at the outside
//     service, with the bridge's own key.
//
// The network opens these two ways and the homes and the liaison admit the
// bridge. What the bridge reaches outside the cluster is its own request for
// outbound access, answered apart.

const (
	homeBridgePolicyPrefix       = "home-bridge-"
	homeBridgeTargetPolicyPrefix = "home-bridge-target-"
	// LiaisonProfile is the component that keeps people's sign-ins at
	// services outside the cluster, as it is installed in a tenant.
	LiaisonProfile = "liaison"
	// liaisonPort is where the liaison answers (charts/liaison).
	liaisonPort = 8000
)

func homeBridgePolicyName(bridge string) string {
	return trimPolicyName(homeBridgePolicyPrefix + bridge)
}

func homeBridgeTargetPolicyName(target string) string {
	return trimPolicyName(homeBridgeTargetPolicyPrefix + target)
}

// IsHomeBridge reports a bridge with a way to the home that runs pods of its
// own to carry it.
func IsHomeBridge(profile *gentianov1alpha1.ComponentProfile) bool {
	return profile != nil && len(profile.BridgeHomeWays()) > 0
}

// homeOf is the tenant's home for one contract: the installed provider the
// tenant names, or the first by name; empty where none is installed, or the
// one named is not. The same answer the operator binds every consumer of
// the contract by.
func (in BuildInput) homeOf(contract string) string {
	var candidates []string
	for _, app := range in.Apps {
		p := in.Profiles[app.Profile]
		if p == nil {
			continue
		}
		for _, c := range p.Spec.Provides {
			if c.Name == contract {
				candidates = append(candidates, app.Profile)
				break
			}
		}
	}
	if len(candidates) == 0 {
		return ""
	}
	sort.Strings(candidates)
	if named := in.Homes[contract]; named != "" {
		for _, c := range candidates {
			if c == named {
				return named
			}
		}
		return ""
	}
	return candidates[0]
}

// homeBridgeTargets are, for each installed bridge to the home with an
// approved way, the homes its pods reach, sorted.
func (in BuildInput) homeBridgeTargets(now time.Time) map[string][]string {
	out := map[string][]string{}
	for _, app := range in.Apps {
		profile := in.Profiles[app.Profile]
		if !IsHomeBridge(profile) {
			continue
		}
		set := map[string]bool{}
		approved := false
		for _, w := range profile.BridgeHomeWays() {
			if !profile.BridgeWayApproved(app.Profile, w.Name, in.Exposures, now) {
				continue
			}
			approved = true
			// A home that runs no pods in the tenant has none to reach.
			if home := in.homeOf(w.HomeContract()); home != "" && deploysPods(in.Profiles[home]) {
				set[home] = true
			}
		}
		if !approved {
			continue
		}
		homes := make([]string, 0, len(set))
		for home := range set {
			homes = append(homes, home)
		}
		sort.Strings(homes)
		out[app.Profile] = homes
	}
	return out
}

// hasLiaison reports whether the tenant has a liaison, installed or placed.
func (in BuildInput) hasLiaison() bool {
	if in.installed(LiaisonProfile) {
		return true
	}
	for _, name := range in.Placed {
		if name == LiaisonProfile {
			return true
		}
	}
	return false
}

// HomeBridgeNetworkPolicies are the ways of the tenant's bridges to the home:
// each bridge's to the homes of its approved ways and to the liaison, and
// theirs in for it.
func HomeBridgeNetworkPolicies(in BuildInput) []*networkingv1.NetworkPolicy {
	return in.homeBridgeNetworkPolicies(time.Now())
}

func (in BuildInput) homeBridgeNetworkPolicies(now time.Time) []*networkingv1.NetworkPolicy {
	targets := in.homeBridgeTargets(now)
	if len(targets) == 0 {
		return nil
	}
	labels := func() map[string]string { return policyLabels(in.TenantName, meta.NetPolicyHomeBridge) }
	bridges := make([]string, 0, len(targets))
	for bridge := range targets {
		bridges = append(bridges, bridge)
	}
	sort.Strings(bridges)

	tcp := corev1.ProtocolTCP
	port := intstr.FromInt32(liaisonPort)
	liaison := in.podsOf(LiaisonProfile)
	// Who each target admits: the bridges that reach it.
	admitted := map[string][]networkingv1.NetworkPolicyPeer{}
	var out []*networkingv1.NetworkPolicy
	for _, bridge := range bridges {
		pods := in.podsOf(bridge)
		var egress []networkingv1.NetworkPolicyEgressRule
		if homes := targets[bridge]; len(homes) > 0 {
			peers := make([]networkingv1.NetworkPolicyPeer, 0, len(homes))
			for _, home := range homes {
				selector := in.podsOf(home)
				peers = append(peers, networkingv1.NetworkPolicyPeer{PodSelector: &selector})
				admitted[home] = append(admitted[home], networkingv1.NetworkPolicyPeer{PodSelector: &pods})
			}
			egress = append(egress, networkingv1.NetworkPolicyEgressRule{To: peers})
		}
		if in.hasLiaison() {
			egress = append(egress, networkingv1.NetworkPolicyEgressRule{
				To:    []networkingv1.NetworkPolicyPeer{{PodSelector: &liaison}},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}},
			})
			admitted[LiaisonProfile] = append(admitted[LiaisonProfile], networkingv1.NetworkPolicyPeer{PodSelector: &pods})
		}
		if len(egress) == 0 {
			continue
		}
		out = append(out, &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: homeBridgePolicyName(bridge), Namespace: in.Namespace, Labels: labels()},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: pods,
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				Egress:      egress,
			},
		})
	}
	names := make([]string, 0, len(admitted))
	for name := range admitted {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, target := range names {
		rule := networkingv1.NetworkPolicyIngressRule{From: admitted[target]}
		if target == LiaisonProfile {
			rule.Ports = []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &port}}
		}
		out = append(out, &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: homeBridgeTargetPolicyName(target), Namespace: in.Namespace, Labels: labels()},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: in.podsOf(target),
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				Ingress:     []networkingv1.NetworkPolicyIngressRule{rule},
			},
		})
	}
	return out
}
