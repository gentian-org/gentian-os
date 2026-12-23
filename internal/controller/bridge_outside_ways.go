/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A bridge's ways to the outside that its own pods serve
// (api/v1alpha1, BridgeWay.OutsideWay): from the tenant's apps, by the grant
// of the contract the way serves, and from the tenant's agents, to a tool
// server the bridge runs inside the tenant. A search bridge is one: an app
// asks it for results over HTTP, an agent calls its search tool, and the
// bridge asks the search engines its own egress request names.
//
// Such a bridge is the tenant's way out for whoever may call it, so each of
// its ways is the perimeter approver's to switch on, on its own, in the
// registry every other approval is in (Tenant spec.exposures, kind
// bridgeWay). The approval waives nothing and is never waived. Until a way
// is approved the platform does nothing for it:
//
//   - a way from the agents is left off the list its callers are told
//     (agent_bridge_list.go), as a bridge to an outside tool server is until
//     its requests are answered;
//   - a way from the apps provides its contract to nobody: no app is bound
//     to the bridge (tenant_data_plane_manifests.go), so none is told its
//     address and no network rule leads to it.
//
// What the bridge itself may reach is not decided here: that is its request
// for outbound access, answered by the same approver.

// servesApps reports a bridge with a way from the tenant's apps the platform
// can serve: the way's contract is among what the profile provides, with the
// endpoint the bridge's pods answer at.
func servesApps(profile *gentianov1alpha1.ComponentProfile) bool {
	if !isBridge(profile) {
		return false
	}
	for _, c := range profile.Spec.Provides {
		if c.Endpoint != nil && profile.AppsWay(c.Name) != nil {
			return true
		}
	}
	return false
}

// providesTo reports whether an installed component provides a contract to
// the tenant's apps now. Every provider that is no bridge does, as it always
// has. A bridge does only through a way from the apps that names the
// contract, and only while the tenant's perimeter approver has that way
// approved: a contract a bridge's profile lists without such a way is
// provided to nobody.
func providesTo(tenant *gentianov1alpha1.Tenant, install string, profile *gentianov1alpha1.ComponentProfile, contract string, now time.Time) bool {
	if profile == nil {
		return false
	}
	listed := false
	for _, c := range profile.Spec.Provides {
		listed = listed || c.Name == contract
	}
	if !listed {
		return false
	}
	if profile.Spec.Bridge == nil {
		return true
	}
	way := profile.AppsWay(contract)
	return way != nil && profile.BridgeWayApproved(install, way.Name, tenant.Spec.Exposures, now)
}

// agentWayApproved reports whether a bridge's way from the tenant's agents
// may be told to its callers: always for a way that asks for no approval,
// and for a way to the outside once it is approved.
func agentWayApproved(tenant *gentianov1alpha1.Tenant, install string, profile *gentianov1alpha1.ComponentProfile, now time.Time) bool {
	way := profile.AgentWay()
	return way == nil || profile.BridgeWayApproved(install, way.Name, tenant.Spec.Exposures, now)
}
