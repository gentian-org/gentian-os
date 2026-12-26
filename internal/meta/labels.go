/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package meta holds shared Kubernetes label keys and values used by the
// operator and tenant shell helpers.
package meta

const (
	TenantLabel    = "gentianos.io/tenant"
	AppLabel       = "gentianos.io/app"
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "gentian-os"

	// NetPolicyTypeLabel classifies operator-managed NetworkPolicies.
	NetPolicyTypeLabel    = "gentianos.io/netpolicy-type"
	NetPolicyBaseline     = "baseline"
	NetPolicyKernel       = "kernel-access"
	NetPolicyAppInternal  = "app-internal-access"
	NetPolicyAppEgress    = "app-egress"
	NetPolicyContract     = "contract-allow"
	NetPolicyTenantCache  = "tenant-cache-access"
	NetPolicyTenantExport = "tenant-export"
	// NetPolicyExportDestination marks the policy that opens one export's or
	// restore's way to the external destination its bundle is at. It is the
	// run's, owned by it and removed with it, not the tenant's: the tenant's
	// policies are pruned around it.
	NetPolicyExportDestination = "export-destination"
	// NetPolicyBundleFetch marks the policy that confines one fetch of a
	// bundle from a source outside the cluster to that source, the object
	// store and DNS. The fetch's, owned by its Job and removed when it ends.
	NetPolicyBundleFetch = "bundle-fetch"
	// NetPolicyAgentBridge marks the policies that close an agent bridge to
	// everything but its callers, and open its way to its app.
	NetPolicyAgentBridge = "agent-bridge"
	// NetPolicyHomeSync marks the policies that open the tenant's home sync's
	// way to the apps it keeps equal and to the homes, and theirs for it.
	NetPolicyHomeSync = "homesync"
	// NetPolicyPorter marks the policies that open the tenant's porter's way
	// to the tenant's file home, and the home's for it.
	NetPolicyPorter = "porter"
	// NetPolicyHomeBridge marks the policies that open a bridge to the home
	// its way to the homes of its approved ways and to the liaison, and
	// theirs for it.
	NetPolicyHomeBridge = "home-bridge"

	// ComponentLabel classifies pods within a tenant app (init jobs, sidecars, etc.).
	ComponentLabel = "gentianos.io/component"
	// TenantCacheComponentValue marks the shared per-tenant Memcached workload.
	TenantCacheComponentValue = "tenant-cache"
)
