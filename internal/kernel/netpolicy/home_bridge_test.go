/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy_test

import (
	"testing"

	networkingv1 "k8s.io/api/networking/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/meta"
)

func homeBridgeProfile() *gentianov1alpha1.ComponentProfile {
	signIn := &gentianov1alpha1.OutsideSignIn{OAuth: &gentianov1alpha1.OutsideOAuth{Issuer: "https://sign-in.example"}}
	way := func(name string, protocol gentianov1alpha1.BridgeProtocolName) gentianov1alpha1.BridgeWay {
		return gentianov1alpha1.BridgeWay{
			Name: name, Caller: gentianov1alpha1.BridgeCallerOutside, Callee: gentianov1alpha1.BridgeCalleeHome,
			Protocol: protocol, SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson, SignIn: signIn,
		}
	}
	p := &gentianov1alpha1.ComponentProfile{}
	p.Spec.Classes = []gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}
	p.Spec.Package.Chart = &gentianov1alpha1.ChartRef{Name: "sync"}
	p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{Ways: []gentianov1alpha1.BridgeWay{
		way("files", gentianov1alpha1.BridgeProtocolWebDAV), way("calendars", gentianov1alpha1.BridgeProtocolCalDAV),
	}}
	return p
}

func homeProvider(contracts ...string) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{}
	p.Spec.Package.Chart = &gentianov1alpha1.ChartRef{Name: "home"}
	for _, c := range contracts {
		p.Spec.Provides = append(p.Spec.Provides, gentianov1alpha1.ContractRef{
			Name: c, Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "home", Port: 8080, Path: "/dav/"},
		})
	}
	return p
}

func approval(install, way string) gentianov1alpha1.TenantExposure {
	return gentianov1alpha1.TenantExposure{Install: install, ExposureName: way, Kind: gentianov1alpha1.ExposureKindBridgeWay}
}

func policyNamed(policies []*networkingv1.NetworkPolicy, name string) *networkingv1.NetworkPolicy {
	for _, np := range policies {
		if np.Name == name {
			return np
		}
	}
	return nil
}

// A bridge to the home reaches the home of each way that is approved and the
// liaison, and those admit it. A way that is not approved opens nothing, and
// a bridge with no approved way has no policy at all.
func TestABridgeToTheHomeReachesTheHomesOfItsApprovedWays(t *testing.T) {
	in := netpolicy.BuildInput{
		TenantName: "acme", Namespace: "tenant-acme",
		Apps: []gentianov1alpha1.TenantApp{{Profile: "drive"}, {Profile: "files"}, {Profile: "groupware"}, {Profile: "liaison"}},
		Profiles: map[string]*gentianov1alpha1.ComponentProfile{
			"drive": homeBridgeProfile(), "files": homeProvider("file-store"),
			"groupware": homeProvider("calendar-store", "contacts-store"), "liaison": {},
		},
	}
	if got := netpolicy.HomeBridgeNetworkPolicies(in); len(got) != 0 {
		t.Fatalf("no way is approved, and %d policies open something", len(got))
	}

	in.Exposures = []gentianov1alpha1.TenantExposure{approval("drive", "files")}
	got := netpolicy.HomeBridgeNetworkPolicies(in)
	own := policyNamed(got, "home-bridge-drive")
	if own == nil || len(own.Spec.Egress) != 2 {
		t.Fatalf("the bridge's own policy: %+v", own)
	}
	if to := own.Spec.Egress[0].To; len(to) != 1 || to[0].PodSelector.MatchLabels[meta.AppLabel] != "files" {
		t.Fatalf("with the files way approved the bridge reaches %+v", to)
	}
	if to := own.Spec.Egress[1]; to.To[0].PodSelector.MatchLabels[meta.AppLabel] != "liaison" || to.Ports[0].Port.IntValue() != 8000 {
		t.Fatalf("the way to the liaison: %+v", to)
	}
	if policyNamed(got, "home-bridge-target-groupware") != nil {
		t.Fatal("the calendars way is not approved, and the calendar home admits the bridge")
	}
	for _, target := range []string{"files", "liaison"} {
		np := policyNamed(got, "home-bridge-target-"+target)
		if np == nil || np.Spec.Ingress[0].From[0].PodSelector.MatchLabels[meta.AppLabel] != "drive" {
			t.Fatalf("%s does not admit the bridge: %+v", target, np)
		}
	}

	// Another bridge's approval, or one of another kind, is not this one's.
	in.Exposures = []gentianov1alpha1.TenantExposure{
		approval("other", "files"),
		{Install: "drive", ExposureName: "files", Kind: gentianov1alpha1.ExposureKindTokenEntry},
	}
	if got := netpolicy.HomeBridgeNetworkPolicies(in); len(got) != 0 {
		t.Fatalf("an approval that is not this way's opened %d policies", len(got))
	}

	// The tenant names its calendar home: the bridge reaches that one.
	in.Exposures = []gentianov1alpha1.TenantExposure{approval("drive", "calendars")}
	in.Homes = map[string]string{"calendar-store": "groupware"}
	got = netpolicy.HomeBridgeNetworkPolicies(in)
	if to := policyNamed(got, "home-bridge-drive").Spec.Egress[0].To; len(to) != 1 || to[0].PodSelector.MatchLabels[meta.AppLabel] != "groupware" {
		t.Fatalf("with the calendars way approved the bridge reaches %+v", to)
	}
	// A home the tenant names and has not installed is nobody's.
	in.Homes = map[string]string{"calendar-store": "elsewhere"}
	got = netpolicy.HomeBridgeNetworkPolicies(in)
	if own := policyNamed(got, "home-bridge-drive"); own == nil || len(own.Spec.Egress) != 1 {
		t.Fatalf("with no home installed the bridge reaches the liaison alone: %+v", own)
	}

	// Every policy built is one the tenant's reconciler keeps.
	names := netpolicy.ManagedPolicyNames(in)
	for _, np := range got {
		if _, kept := names[np.Name]; !kept {
			t.Fatalf("%s is built and would be pruned", np.Name)
		}
	}
}
