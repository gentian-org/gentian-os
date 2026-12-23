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
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// searchBridge is a bridge to the outside for the tenant's apps and agents:
// it provides web-search through its way from the apps, and runs a tool
// server for its way from the agents.
func searchBridge() *gentianov1alpha1.ComponentProfile {
	return bridgeListProfile([]gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}, func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Package.Chart = &gentianov1alpha1.ChartRef{}
		p.Spec.Provides = []gentianov1alpha1.ContractRef{{
			Name: "web-search", Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "search", Port: 8080, Path: "/search"},
		}}
		p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{Ways: []gentianov1alpha1.BridgeWay{
			{
				Name: "apps", Caller: gentianov1alpha1.BridgeCallerApps, Callee: gentianov1alpha1.BridgeCalleeOutside,
				Protocol: gentianov1alpha1.BridgeProtocolHTTP, SpeaksAs: gentianov1alpha1.BridgeSpeakerTenant, Contract: "web-search",
			},
			{
				Name: "agents", Caller: gentianov1alpha1.BridgeCallerAgents, Callee: gentianov1alpha1.BridgeCalleeOutside,
				Protocol: gentianov1alpha1.BridgeProtocolMCP, SpeaksAs: gentianov1alpha1.BridgeSpeakerTenant,
				Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "search", Port: 8765, Path: "/mcp"},
			},
		}}
	})
}

func approvedWay(install, way string, expires *metav1.Time) gentianov1alpha1.TenantExposure {
	return gentianov1alpha1.TenantExposure{
		Install: install, ExposureName: way, Kind: gentianov1alpha1.ExposureKindBridgeWay, ExpiresAt: expires,
	}
}

// A bridge provides the contract of its way from the apps only while the
// tenant's perimeter approver has that way approved: approving the way from
// the agents, an approval of another kind, one for another install and one
// that has expired provide nothing. A provider that is no bridge provides
// as it always has.
func TestABridgeProvidesItsContractOnceTheWayFromTheAppsIsApproved(t *testing.T) {
	now := time.Now()
	bridge := searchBridge()
	tenant := rightsTenant("acme")
	if !servesApps(bridge) {
		t.Fatal("a bridge that provides the contract of its way from the apps is not served")
	}
	if providesTo(tenant, "search", bridge, "web-search", now) {
		t.Fatal("provided with nothing approved")
	}
	past := metav1.NewTime(now.Add(-time.Hour))
	for name, approvals := range map[string][]gentianov1alpha1.TenantExposure{
		"the way from the agents": {approvedWay("search", "agents", nil)},
		"another install":         {approvedWay("other", "apps", nil)},
		"another kind":            {{Install: "search", ExposureName: "apps", Kind: gentianov1alpha1.ExposureKindTokenEntry}},
		"an expired approval":     {approvedWay("search", "apps", &past)},
	} {
		tenant.Spec.Exposures = approvals
		if providesTo(tenant, "search", bridge, "web-search", now) {
			t.Errorf("provided with %s approved", name)
		}
	}
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{approvedWay("search", "apps", nil)}
	if !providesTo(tenant, "search", bridge, "web-search", now) {
		t.Fatal("not provided with the way approved")
	}
	if providesTo(tenant, "search", bridge, "file-store", now) {
		t.Fatal("a contract the bridge does not list is provided")
	}
	// A contract a bridge lists and no way from the apps names is nobody's.
	bridge.Spec.Provides = append(bridge.Spec.Provides, gentianov1alpha1.ContractRef{Name: "file-store"})
	if providesTo(tenant, "search", bridge, "file-store", now) {
		t.Fatal("a contract no way serves is provided")
	}
	app := &gentianov1alpha1.ComponentProfile{Spec: gentianov1alpha1.ComponentProfileSpec{
		Provides: []gentianov1alpha1.ContractRef{{Name: "file-store"}},
	}}
	if !providesTo(rightsTenant("acme"), "files", app, "file-store", now) {
		t.Fatal("an app's contract waits for an approval nobody is asked for")
	}
}

// The callers of the tenant's agent bridges are told of a bridge whose way
// from the agents goes to the outside through its own pods once that way is
// approved, and not before; approving its way from the apps tells them
// nothing. A bridge to an app is told as before.
func TestABridgesWayFromTheAgentsToTheOutsideIsListedOnceApproved(t *testing.T) {
	ctx := context.Background()
	toApp := bridgeListProfile([]gentianov1alpha1.ComponentClass{gentianov1alpha1.ComponentClassBridge}, func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Package.Chart = &gentianov1alpha1.ChartRef{}
		p.Spec.Bridge = &gentianov1alpha1.BridgeSpec{
			App: &gentianov1alpha1.BridgedApp{Profile: "odoo"},
			Ways: []gentianov1alpha1.BridgeWay{{
				Name: "tools", Caller: gentianov1alpha1.BridgeCallerAgents, Callee: gentianov1alpha1.BridgeCalleeApp,
				Protocol: gentianov1alpha1.BridgeProtocolMCP, SpeaksAs: gentianov1alpha1.BridgeSpeakerPerson,
				Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "odoo-bridge", Port: 8765, Path: "/mcp"},
			}},
		}
	})
	profiles := map[string]*gentianov1alpha1.ComponentProfile{"search": searchBridge(), "odoo-bridge": toApp}
	names := []string{"odoo-bridge", "search"}
	c := fake.NewClientBuilder().WithScheme(outgoingScheme()).Build()
	tenant := rightsTenant("acme")

	listed := func() string {
		t.Helper()
		got, err := answeredBridges(ctx, c, tenant, names, profiles)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}
	if got := listed(); got != "odoo-bridge" {
		t.Fatalf("before any approval: %q", got)
	}
	tenant.Spec.Exposures = []gentianov1alpha1.TenantExposure{approvedWay("search", "apps", nil)}
	if got := listed(); got != "odoo-bridge" {
		t.Fatalf("with the way from the apps approved: %q", got)
	}
	tenant.Spec.Exposures = append(tenant.Spec.Exposures, approvedWay("search", "agents", nil))
	if got := listed(); got != "odoo-bridge search" {
		t.Fatalf("with the way from the agents approved: %q", got)
	}
}
