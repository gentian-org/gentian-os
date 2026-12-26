/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package netpolicy

import (
	"maps"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/controller/provisioner"
	"github.com/gentian-org/gentian-os/internal/meta"
	"github.com/gentian-org/gentian-os/internal/security"
)

// grantedEgress are the egress rules for one install that the tenant's grants
// answer. A declared privilege nobody granted opens nothing, and the two
// callers below must agree on that or the policy would be built and then not
// listed, or listed and not built.
func (in BuildInput) grantedEgress(install string, profile *gentianov1alpha1.ComponentProfile) []networkingv1.NetworkPolicyEgressRule {
	return egressGrantedBy(in.Privileges, install, profile)
}

// bridgeEgress are the egress rules the tenant's grants answer for an agent
// bridge that runs nothing in the tenant: its callers' way out to it.
func (in BuildInput) bridgeEgress(bridge string, profile *gentianov1alpha1.ComponentProfile) []networkingv1.NetworkPolicyEgressRule {
	return egressGrantedBy(in.BridgeGrants, bridge, profile)
}

func egressGrantedBy(grants []gentianov1alpha1.TenantPrivilegeGrant, install string, profile *gentianov1alpha1.ComponentProfile) []networkingv1.NetworkPolicyEgressRule {
	if profile == nil {
		return nil
	}
	return security.GrantedEgress(profile, security.TenantGrants(
		&gentianov1alpha1.Tenant{Spec: gentianov1alpha1.TenantSpec{Privileges: grants}},
		install), time.Now(), nil).Rules
}

// BuildInput collects tenant state for MAC policy generation.
type BuildInput struct {
	TenantName string
	Namespace  string
	// Apps are the apps the tenant installed: the per-app policies are
	// built for these. A component the platform places writes its own and
	// is not among them.
	Apps []gentianov1alpha1.TenantApp
	// Placed are the install names of the components the platform places
	// in the tenant, which Apps leaves out. One of them that may speak as a
	// person is a caller of the tenant's agent bridges like an installed one;
	// nothing else is derived from them here.
	Placed []string
	// Profiles are the profiles by install name. They may name more than
	// Apps -- a placed component's, for the pod selectors of a contract.
	Profiles map[string]*gentianov1alpha1.ComponentProfile

	// Privileges are the grants the Tenant carries. Egress beyond the
	// baseline is a privilege somebody has to have answered (AD-5), and this
	// is where the answer is: an app installed through Tenant.spec.apps has
	// no Component to hang a grant on.
	Privileges []gentianov1alpha1.TenantPrivilegeGrant
	// BridgeGrants are the grants the Tenant carries, read for the agent
	// bridges that run nothing in the tenant and nothing else: such a
	// bridge's granted egress is its callers' way out to it
	// (AgentBridgeNetworkPolicies). An installed app's own grants reach it
	// through its component policy, not through these.
	BridgeGrants []gentianov1alpha1.TenantPrivilegeGrant
	Bindings     []*gentianov1alpha1.IntegrationBinding
	// Exposures are the approvals the Tenant carries, read for the ways of
	// its bridges to the home and nothing else: such a bridge's pods reach
	// the home of a way only while that way is approved
	// (HomeBridgeNetworkPolicies).
	Exposures []gentianov1alpha1.TenantExposure
	// Homes are the providers the Tenant names for its homes, by contract
	// (spec.homes).
	Homes  map[string]string
	Grants map[string]*gentianov1alpha1.AppGrant
	// PodSelectors are the labels each app's pods carry, for an app whose
	// delivery does not put the app label on them. A contract's two sides,
	// and the app's own policies (forPods), are selected by these.
	PodSelectors map[string]map[string]string
	// ModelAccessWithheld are the apps released without the model gateway:
	// the requirement is optional and the app's key is not delivered. Such
	// an app's policy opens no path to the gateway.
	ModelAccessWithheld map[string]bool
	Config              Config
	// Cluster are the cluster's DNS and API server, which every pod of the
	// tenant reaches (BaselineEgress).
	Cluster ClusterServices
}

// BuildDesired returns all operator-managed NetworkPolicies for a tenant.
func BuildDesired(in BuildInput) []*networkingv1.NetworkPolicy {
	out := []*networkingv1.NetworkPolicy{
		BaselineNetworkPolicy(in.TenantName, in.Namespace, in.Config, in.Cluster, in.agentBridgeExclusion()...),
		ExportJobNetworkPolicy(in.TenantName, in.Namespace, in.Config),
	}
	out = append(out, AgentBridgeNetworkPolicies(in)...)
	out = append(out, HomeSyncNetworkPolicies(in)...)
	out = append(out, PorterNetworkPolicies(in)...)
	out = append(out, HomeBridgeNetworkPolicies(in)...)

	for _, app := range in.Apps {
		profile := in.Profiles[app.Profile]
		if profile == nil {
			continue
		}
		if np := kernelAccessNetworkPolicy(in.TenantName, in.Namespace, app.Profile, profile, in.Config, !in.ModelAccessWithheld[app.Profile]); np != nil {
			out = append(out, in.forPods(app.Profile, np))
		}
		out = append(out, in.forPods(app.Profile, AppInternalAccessNetworkPolicy(in.TenantName, in.Namespace, app.Profile)))
		// Only egress somebody GRANTED. This used to apply whatever the
		// profile declared, to every tenant that installed it, with nobody
		// asked -- which is the hole AD-5 exists to close.
		if rules := in.grantedEgress(app.Profile, profile); len(rules) > 0 {
			out = append(out, in.forPods(app.Profile, AppEgressNetworkPolicy(in.TenantName, in.Namespace, app.Profile, rules)))
		}
	}

	for _, binding := range in.Bindings {
		var grant *gentianov1alpha1.AppGrant
		if in.Grants != nil {
			grant = in.Grants[binding.Spec.Consumer.App]
		}
		out = append(out, ContractNetworkPolicies(in.TenantName, binding, grant, in.PodSelectors)...)
	}

	cacheApps := cacheAppNames(in)
	if np := TenantCacheEgressNetworkPolicy(in.TenantName, in.Namespace, cacheApps); np != nil {
		out = append(out, np)
	}
	if np := TenantCacheIngressNetworkPolicy(in.TenantName, in.Namespace, cacheApps); np != nil {
		out = append(out, np)
	}
	return out
}

func cacheAppNames(in BuildInput) []string {
	var names []string
	seen := map[string]struct{}{}
	for _, app := range in.Apps {
		profile := in.Profiles[app.Profile]
		// Memcached only: it is the cache that lives in the tenant's own
		// namespace. An app on the shared cache has no business with it.
		if provisioner.CacheEngineOf(profile) != gentianov1alpha1.CacheEngineMemcached {
			continue
		}
		if _, ok := seen[app.Profile]; ok {
			continue
		}
		seen[app.Profile] = struct{}{}
		names = append(names, app.Profile)
	}
	return names
}

// anyProfileUnknown reports whether an installed app's profile could not be
// read, so that what it declares is not known.
func (in BuildInput) anyProfileUnknown() bool {
	for _, app := range in.Apps {
		if in.Profiles[app.Profile] == nil {
			return true
		}
	}
	return false
}

// ManagedPolicyNames returns the set of operator-owned policy names (excluding baseline).
func ManagedPolicyNames(in BuildInput) map[string]struct{} {
	names := map[string]struct{}{
		baselinePolicyName: {},
		exportPolicyName(): {},
	}
	for _, app := range in.Apps {
		// Kept while it is built, and while the profile cannot be read:
		// what an unknown profile opens is unknown, and its app keeps what
		// it had. A profile that is known to open nothing here loses the
		// policy that opened what it used to.
		profile := in.Profiles[app.Profile]
		if profile == nil || KernelAccessNetworkPolicy(in.TenantName, in.Namespace, app.Profile, profile, in.Config) != nil {
			names[kernelPolicyName(app.Profile)] = struct{}{}
		}
		names[appInternalPolicyName(app.Profile)] = struct{}{}

		if len(in.grantedEgress(app.Profile, in.Profiles[app.Profile])) > 0 {
			names[appEgressPolicyName(app.Profile)] = struct{}{}
		}
	}
	// Only the policies of a contract somebody granted: one that lost its
	// grant loses its policies, and with them the way between the two apps.
	for _, binding := range in.Bindings {
		var grant *gentianov1alpha1.AppGrant
		if in.Grants != nil {
			grant = in.Grants[binding.Spec.Consumer.App]
		}
		for _, np := range ContractNetworkPolicies(in.TenantName, binding, grant, in.PodSelectors) {
			names[np.Name] = struct{}{}
		}
	}
	for _, np := range AgentBridgeNetworkPolicies(in) {
		names[np.Name] = struct{}{}
	}
	for _, np := range HomeSyncNetworkPolicies(in) {
		names[np.Name] = struct{}{}
	}
	for _, np := range PorterNetworkPolicies(in) {
		names[np.Name] = struct{}{}
	}
	for _, np := range HomeBridgeNetworkPolicies(in) {
		names[np.Name] = struct{}{}
	}
	// Only while there is a Memcached app to build them for: named
	// unconditionally they were never removed, and a tenant whose last such
	// app had gone kept the policies that app had needed. As above, an app
	// whose profile cannot be read keeps what it had.
	if len(cacheAppNames(in)) > 0 || in.anyProfileUnknown() {
		names[tenantCacheEgressPolicyName()] = struct{}{}
		names[tenantCacheIngressPolicyName()] = struct{}{}
	}
	return names
}

// forPods points one app's policy at the pods the app has: built for the app
// label the operator gives the pods of every chart it does not place (the
// label rule of its release), and given the labels in PodSelectors instead
// for a chart the platform places, whose pods carry its release's. Every
// selector in the policy that names the app by its label is replaced, the
// peers of its in-app policy included.
func (in BuildInput) forPods(app string, np *networkingv1.NetworkPolicy) *networkingv1.NetworkPolicy {
	labels := in.PodSelectors[app]
	if len(labels) == 0 {
		return np
	}
	byApp := func(s *metav1.LabelSelector) bool {
		return s != nil && len(s.MatchExpressions) == 0 && len(s.MatchLabels) == 1 && s.MatchLabels[meta.AppLabel] == app
	}
	swap := func(s *metav1.LabelSelector) {
		if byApp(s) {
			s.MatchLabels = maps.Clone(labels)
		}
	}
	swap(&np.Spec.PodSelector)
	for i := range np.Spec.Ingress {
		for j := range np.Spec.Ingress[i].From {
			swap(np.Spec.Ingress[i].From[j].PodSelector)
		}
	}
	for i := range np.Spec.Egress {
		for j := range np.Spec.Egress[i].To {
			swap(np.Spec.Egress[i].To[j].PodSelector)
		}
	}
	return np
}
