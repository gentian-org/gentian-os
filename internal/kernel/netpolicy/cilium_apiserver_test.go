/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy_test

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
)

// tunnelingCluster is a cluster whose API server endpoint is the address an
// agent on every node holds (Kubermatic's Tunneling expose strategy).
func tunnelingCluster() netpolicy.ClusterServices {
	tcp := corev1.ProtocolTCP
	port := int32(6443)
	return netpolicy.ClusterServices{APIEndpoints: []discoveryv1.EndpointSlice{{
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"100.64.30.10"}}},
		Ports:     []discoveryv1.EndpointPort{{Protocol: &tcp, Port: &port}},
	}}}
}

func egressPolicy(rules ...networkingv1.NetworkPolicyEgressRule) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-isolation", Namespace: "tenant-acme", UID: "uid-1"},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: "gentianos.io/bridge", Operator: metav1.LabelSelectorOpDoesNotExist,
			}}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Egress:      rules,
		},
	}
}

func hostRule(cidr string, port int32) networkingv1.NetworkPolicyEgressRule {
	tcp := corev1.ProtocolTCP
	p := intstr.FromInt32(port)
	return networkingv1.NetworkPolicyEgressRule{
		To:    []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr}}},
		Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &p}},
	}
}

func twinPorts(t *testing.T, twin *unstructured.Unstructured) []any {
	t.Helper()
	egress, _, _ := unstructured.NestedSlice(twin.Object, "spec", "egress")
	if len(egress) != 1 {
		t.Fatalf("egress = %v, want one rule", egress)
	}
	rule := egress[0].(map[string]any)
	if !reflect.DeepEqual(rule["toEntities"], []any{"kube-apiserver"}) {
		t.Errorf("toEntities = %v", rule["toEntities"])
	}
	return rule["toPorts"].([]any)[0].(map[string]any)["ports"].([]any)
}

// The rule APIServerEgress writes gets a twin that says the same by
// identity, for the same pods, and never closes anything.
func TestAPIServerTwinForTheAPIServerRule(t *testing.T) {
	cluster := tunnelingCluster()
	policy := egressPolicy(netpolicy.APIServerEgress("", cluster)...)
	twin := netpolicy.APIServerTwin(policy, cluster)
	if twin == nil {
		t.Fatal("no twin for a policy that admits the API server")
	}
	if twin.GetName() != "tenant-isolation-apiserver" || twin.GetNamespace() != "tenant-acme" {
		t.Errorf("twin is %s/%s", twin.GetNamespace(), twin.GetName())
	}
	if twin.GetLabels()[netpolicy.APIServerTwinOfLabel] != "tenant-isolation" {
		t.Errorf("labels = %v", twin.GetLabels())
	}
	if refs := twin.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != "uid-1" || refs[0].Kind != "NetworkPolicy" {
		t.Errorf("owner references = %v", refs)
	}
	deny, _, _ := unstructured.NestedMap(twin.Object, "spec", "enableDefaultDeny")
	if deny["ingress"] != false || deny["egress"] != false {
		t.Errorf("enableDefaultDeny = %v, want both off", deny)
	}
	selector, _, _ := unstructured.NestedMap(twin.Object, "spec", "endpointSelector")
	exprs, _ := selector["matchExpressions"].([]any)
	if len(exprs) != 1 || exprs[0].(map[string]any)["key"] != "gentianos.io/bridge" {
		t.Errorf("endpointSelector = %v, want the policy's pod selector", selector)
	}
	want := []any{map[string]any{"port": "6443", "protocol": "TCP"}}
	if got := twinPorts(t, twin); !reflect.DeepEqual(got, want) {
		t.Errorf("ports = %v, want %v", got, want)
	}
}

// A wide block without ports (the kernel's private ranges) admits the
// endpoint too, on its own port.
func TestAPIServerTwinForAWideBlock(t *testing.T) {
	policy := egressPolicy(networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "100.64.0.0/10"}}},
	})
	twin := netpolicy.APIServerTwin(policy, tunnelingCluster())
	if twin == nil {
		t.Fatal("no twin for a block that holds the endpoint")
	}
	if got := twinPorts(t, twin); len(got) != 1 {
		t.Errorf("ports = %v", got)
	}
}

func TestAPIServerTwinNone(t *testing.T) {
	cluster := tunnelingCluster()
	excepted := egressPolicy(networkingv1.NetworkPolicyEgressRule{
		To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{
			CIDR: "0.0.0.0/0", Except: []string{"100.64.0.0/10"},
		}}},
	})
	ingressOnly := egressPolicy(hostRule("100.64.30.10/32", 6443))
	ingressOnly.Spec.PolicyTypes = []networkingv1.PolicyType{networkingv1.PolicyTypeIngress}
	for name, policy := range map[string]*networkingv1.NetworkPolicy{
		"another address":            egressPolicy(hostRule("100.64.30.11/32", 6443)),
		"another port":               egressPolicy(hostRule("100.64.30.10/32", 443)),
		"the address excepted":       excepted,
		"no egress restricted":       ingressOnly,
		"only the cluster address":   egressPolicy(hostRule("10.241.0.1/32", 443)),
		"no rule for the API at all": egressPolicy(),
	} {
		if twin := netpolicy.APIServerTwin(policy, cluster); twin != nil {
			t.Errorf("%s: twin %v, want none", name, twin.Object["spec"])
		}
	}
}
