/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy_test

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
)

// A-01 writes the kernel's twins before the operator exists, with
// scripts/lib/apiserver-twins.py, and the operator takes them over. They
// are the same objects only while both say the same: the installer's twin of
// every policy here is APIServerTwin's, field for field, and a policy that
// gets none from the one gets none from the other.
func TestTheInstallersTwinsAreTheOperators(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not on this host")
	}
	_, here, _, _ := runtime.Caller(0)
	script := filepath.Join(filepath.Dir(here), "..", "..", "..", "scripts", "lib", "apiserver-twins.py")

	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	port := func(p int32) *intstr.IntOrString { v := intstr.FromInt32(p); return &v }
	named := intstr.FromString("https")
	end := int32(7000)
	policy := func(name string, policyTypes []networkingv1.PolicyType, rules ...networkingv1.NetworkPolicyEgressRule) networkingv1.NetworkPolicy {
		return networkingv1.NetworkPolicy{
			TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kernel-secrets", UID: types.UID("uid-" + name)},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
				PolicyTypes: policyTypes,
				Egress:      rules,
			},
		}
	}
	to := func(cidr string, except ...string) []networkingv1.NetworkPolicyPeer {
		return []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: cidr, Except: except}}}
	}
	egress := []networkingv1.PolicyType{networkingv1.PolicyTypeEgress}
	policies := []networkingv1.NetworkPolicy{
		policy("host-rule", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.30.10/32"),
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: port(6443)}}}),
		policy("private-ranges", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10")}),
		policy("excepted", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10", "100.64.30.0/24")}),
		policy("udp-only", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10"),
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &udp, Port: port(6443)}}}),
		policy("named-port", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10"),
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &named}}}),
		policy("port-range", egress, networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10"),
			Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: port(6000), EndPort: &end}}}),
		policy("ingress-only", []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			networkingv1.NetworkPolicyEgressRule{To: to("100.64.0.0/10")}),
		policy("no-types-with-egress", nil, networkingv1.NetworkPolicyEgressRule{To: to("0.0.0.0/0")}),
		policy("elsewhere", egress, networkingv1.NetworkPolicyEgressRule{To: to("10.0.0.0/8")}),
	}

	cluster := tunnelingCluster()
	want := map[string]map[string]any{}
	for i := range policies {
		if twin := netpolicy.APIServerTwin(&policies[i], cluster); twin != nil {
			// Round-trip through JSON: the installer's output is JSON.
			raw, err := json.Marshal(twin.Object)
			if err != nil {
				t.Fatal(err)
			}
			var obj map[string]any
			if err := json.Unmarshal(raw, &obj); err != nil {
				t.Fatal(err)
			}
			want[twin.GetName()] = obj
		}
	}
	if len(want) == 0 || len(want) == len(policies) {
		t.Fatalf("the cases do not tell twins from none: %d of %d have one", len(want), len(policies))
	}

	in, err := json.Marshal(map[string]any{"kind": "List", "items": policies})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-I", script, "100.64.30.10/32\t6443")
	cmd.Stdin = bytes.NewReader(in)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("apiserver-twins.py: %v\n%s", err, stderr.String())
	}
	var list struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		t.Fatalf("apiserver-twins.py printed no JSON List: %v\n%s", err, out)
	}
	got := map[string]map[string]any{}
	for _, item := range list.Items {
		name := item["metadata"].(map[string]any)["name"].(string)
		got[name] = item
	}
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("the operator writes %s, the installer does not", name)
			continue
		}
		if !reflect.DeepEqual(g, w) {
			gj, _ := json.MarshalIndent(g, "", "  ")
			wj, _ := json.MarshalIndent(w, "", "  ")
			t.Errorf("%s differs\ninstaller: %s\noperator:  %s", name, gj, wj)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("the installer writes %s, the operator does not", name)
		}
	}
}
