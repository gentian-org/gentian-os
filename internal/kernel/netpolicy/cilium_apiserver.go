/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy

import (
	"net/netip"
	"sort"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/gentian-org/gentian-os/internal/meta"
)

// CiliumNetworkPolicyGVK is Cilium's namespaced policy, written as
// unstructured: a cluster without Cilium has no such type, and the operator
// does not depend on Cilium's API.
var CiliumNetworkPolicyGVK = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}

// APIServerTwinSuffix ends the name of the twin a policy gets beside it.
const APIServerTwinSuffix = "-apiserver"

// APIServerTwinOfLabel names, on a twin, the policy it was made from.
const APIServerTwinOfLabel = "gentianos.io/apiserver-twin-of"

// ciliumKubeAPIServerEntity is the identity Cilium gives every address of the
// kubernetes Service's endpoints.
const ciliumKubeAPIServerEntity = "kube-apiserver"

// APIServerTwin is the CiliumNetworkPolicy that admits, for the pods policy
// selects, the API server ports policy admits, by Cilium's kube-apiserver
// identity instead of by address. Nil when policy admits no address and port
// of the API server's endpoints, or restricts no egress.
//
// Cilium does not let an ipBlock select an address it attributes to the
// cluster itself (reserved:host, remote-node, kube-apiserver). Where the API
// server's endpoint is such an address -- an agent on every node that holds
// it, as with Kubermatic's Tunneling expose strategy -- the rule APIServerEgress
// writes is accepted and matches nothing. The twin says the same by identity.
// It only adds: enableDefaultDeny is off, so it never closes what another
// policy left open, and on a Cilium too old to read that field the pods it
// selects are already closed to egress by policy itself.
func APIServerTwin(policy *networkingv1.NetworkPolicy, cluster ClusterServices) *unstructured.Unstructured {
	if !restrictsEgress(policy) {
		return nil
	}
	ports := admittedAPIServerPorts(policy, cluster)
	if len(ports) == 0 {
		return nil
	}
	selector, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&policy.Spec.PodSelector)
	if err != nil {
		return nil
	}
	var toPorts []any
	for _, p := range ports {
		toPorts = append(toPorts, map[string]any{"port": strconv.Itoa(int(p)), "protocol": string(corev1.ProtocolTCP)})
	}
	twin := &unstructured.Unstructured{}
	twin.SetGroupVersionKind(CiliumNetworkPolicyGVK)
	twin.SetName(policy.Name + APIServerTwinSuffix)
	twin.SetNamespace(policy.Namespace)
	twin.SetLabels(map[string]string{
		meta.ManagedByLabel:  meta.ManagedByValue,
		APIServerTwinOfLabel: policy.Name,
	})
	if policy.UID != "" {
		twin.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: networkingv1.SchemeGroupVersion.String(),
			Kind:       "NetworkPolicy",
			Name:       policy.Name,
			UID:        policy.UID,
		}})
	}
	twin.Object["spec"] = map[string]any{
		"endpointSelector":  selector,
		"enableDefaultDeny": map[string]any{"ingress": false, "egress": false},
		"egress": []any{map[string]any{
			"toEntities": []any{ciliumKubeAPIServerEntity},
			"toPorts":    []any{map[string]any{"ports": toPorts}},
		}},
	}
	return twin
}

func restrictsEgress(policy *networkingv1.NetworkPolicy) bool {
	for _, t := range policy.Spec.PolicyTypes {
		if t == networkingv1.PolicyTypeEgress {
			return true
		}
	}
	// Without policyTypes, a policy restricts egress when it has egress rules.
	return len(policy.Spec.PolicyTypes) == 0 && len(policy.Spec.Egress) > 0
}

// admittedAPIServerPorts are the ports of the API server's endpoints that one
// of policy's egress rules admits to one of their addresses, sorted.
func admittedAPIServerPorts(policy *networkingv1.NetworkPolicy, cluster ClusterServices) []int32 {
	found := map[int32]bool{}
	for i := range cluster.APIEndpoints {
		slice := &cluster.APIEndpoints[i]
		for _, ep := range slice.Endpoints {
			for _, raw := range ep.Addresses {
				addr, err := netip.ParseAddr(raw)
				if err != nil {
					continue
				}
				for _, p := range slice.Ports {
					if p.Port == nil || (p.Protocol != nil && *p.Protocol != corev1.ProtocolTCP) {
						continue
					}
					for _, rule := range policy.Spec.Egress {
						if ruleAdmits(rule, addr, *p.Port) {
							found[*p.Port] = true
						}
					}
				}
			}
		}
	}
	out := make([]int32, 0, len(found))
	for p := range found {
		out = append(out, p)
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}

// ruleAdmits is whether rule lets TCP to addr:port through by address: one of
// its peers is an ipBlock holding addr (and not excepting it), and its ports
// are empty or name port.
func ruleAdmits(rule networkingv1.NetworkPolicyEgressRule, addr netip.Addr, port int32) bool {
	if !rulePortsAdmit(rule.Ports, port) {
		return false
	}
	for _, peer := range rule.To {
		if peer.IPBlock == nil || !prefixHolds(peer.IPBlock.CIDR, addr) {
			continue
		}
		excepted := false
		for _, ex := range peer.IPBlock.Except {
			if prefixHolds(ex, addr) {
				excepted = true
				break
			}
		}
		if !excepted {
			return true
		}
	}
	return false
}

func rulePortsAdmit(ports []networkingv1.NetworkPolicyPort, port int32) bool {
	if len(ports) == 0 {
		return true
	}
	for _, p := range ports {
		if p.Protocol != nil && *p.Protocol != corev1.ProtocolTCP {
			continue
		}
		if p.Port == nil {
			return true
		}
		// A named port names a container's port, not the API server's.
		if p.Port.IntValue() == 0 {
			continue
		}
		first := int32(p.Port.IntValue())
		last := first
		if p.EndPort != nil {
			last = *p.EndPort
		}
		if port >= first && port <= last {
			return true
		}
	}
	return false
}

func prefixHolds(cidr string, addr netip.Addr) bool {
	prefix, err := netip.ParsePrefix(cidr)
	return err == nil && prefix.Contains(addr)
}
