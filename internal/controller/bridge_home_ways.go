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
	"fmt"
	"sort"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A bridge to the home (api/v1alpha1, BridgeWay.HomeWay) keeps a person's
// data at an outside service in step with the tenant's home: its own pods
// read at the service, with the short credential the liaison hands them for
// a person who signed in there, and write to the home as that person, with a
// token of the tenant's realm they obtain by vouching. It works while the
// person is away, which no other bridge does.
//
// Each of its ways is one kind of data (webdav the files, caldav the
// calendars, carddav the contacts) and is the perimeter approver's to switch
// on, on its own, as every way a bridge's pods carry to the outside is
// (bridge_outside_ways.go). The approval is also what gives the bridge the
// home of that kind. For an approved way, and for as long as it is:
//
//   - the bridge's client at the realm may ask for the home's scope
//     (zone_hosts_projection.go), and for no app's;
//   - the bridge's chart is told the home's address and that scope, at the
//     values its profile names for the home's contract (homeWayValues);
//   - the bridge's pods reach the home's, which admit them (netpolicy);
//   - the liaison knows the bridge's connection, asks at the service for the
//     way's scopes, and hands its credentials to this bridge alone
//     (liaison_consumers.go).
//
// A way goes one way, from the service into the home, unless its approver
// has it go both ways (TenantExposure.Direction) and the profile's way names
// the scopes to write at the service with (scopesBothWays). Then the liaison
// asks for those scopes in place of the way's own, and tells the bridge with
// every credential that the way goes both ways. An approval both ways of a
// way whose profile names no such scopes is an approval of the way one way.
// The install's administrator may hold a way approved both ways to one way,
// with a setting the profile declares for it (wayDirection), and cannot have
// a way approved one way go both.
//
// The approval withdrawn, the bridge uninstalled or the home gone, all four
// end. A way that is not approved has none of them.

// servesHome reports a bridge with a way to the home the platform can serve:
// one that runs pods of its own to carry it.
func servesHome(profile *gentianov1alpha1.ComponentProfile) bool {
	return isBridge(profile) && len(profile.BridgeHomeWays()) > 0
}

// approvedHomeWays are a bridge's ways to the home the tenant's perimeter
// approver has approved now, in the profile's order.
func approvedHomeWays(tenant *gentianov1alpha1.Tenant, install string, profile *gentianov1alpha1.ComponentProfile, now time.Time) []gentianov1alpha1.BridgeWay {
	if tenant == nil || !servesHome(profile) {
		return nil
	}
	var out []gentianov1alpha1.BridgeWay
	for _, w := range profile.BridgeHomeWays() {
		if profile.BridgeWayApproved(install, w.Name, tenant.Spec.Exposures, now) {
			out = append(out, w)
		}
	}
	return out
}

// bridgeHomesOf are the homes a bridge to the home writes to now, by
// contract: for each approved way, the tenant's home of the way's kind.
// providers are the installed providers of each home contract, by profile.
// A kind whose home is not installed is absent.
func bridgeHomesOf(
	tenant *gentianov1alpha1.Tenant, install string, profile *gentianov1alpha1.ComponentProfile,
	providers map[string][]string, now time.Time,
) map[string]string {
	out := map[string]string{}
	for _, w := range approvedHomeWays(tenant, install, profile, now) {
		if home := homeOf(tenant, providers, w.HomeContract()); home != "" {
			out[w.HomeContract()] = home
		}
	}
	return out
}

// homeProviders are the profiles installed in a namespace that provide a
// home's contract, by contract, and every installed profile by name: what
// the tenant's home of a kind is chosen among (homeOf), as the realm's
// scopes are.
func homeProviders(ctx context.Context, c client.Reader, namespace string) (map[string][]string, map[string]*gentianov1alpha1.ComponentProfile, error) {
	comps := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, comps, client.InNamespace(namespace)); err != nil {
		return nil, nil, err
	}
	providers := map[string][]string{}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{}
	for i := range comps.Items {
		comp := &comps.Items[i]
		if !comp.DeletionTimestamp.IsZero() {
			continue
		}
		name := comp.Spec.ProfileRef.Name
		if _, read := profiles[name]; read {
			continue
		}
		p, err := getProfileFor(ctx, c, name, comp.Spec.ProfileRef.Digest)
		if err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, nil, err
			}
			continue
		}
		profiles[name] = p
		for _, c := range p.Spec.Provides {
			if isHomeContract(c.Name) {
				providers[c.Name] = append(providers[c.Name], name)
			}
		}
	}
	for _, names := range providers {
		sort.Strings(names)
	}
	return providers, profiles, nil
}

// homeWayValues are what a bridge to the home is told of the homes of its
// approved ways: each home's address inside the tenant and the scope a
// person's token for it is asked with, at the keys the profile names for the
// home's contract (spec.bridge.homes). Nothing for a way that is not
// approved, or whose kind has no home installed: a bridge reads an empty
// value as a kind that is switched off.
//
// Values and not entries of a Secret: an address inside the tenant and a
// scope are names (component_home_scope.go).
func homeWayValues(
	ctx context.Context, c client.Reader, comp *gentianov1alpha1.Component,
	profile *gentianov1alpha1.ComponentProfile, tenant *gentianov1alpha1.Tenant,
) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	ways := approvedHomeWays(tenant, comp.Name, profile, time.Now())
	if len(ways) == 0 {
		return out, nil
	}
	providers, profiles, err := homeProviders(ctx, c, comp.Namespace)
	if err != nil {
		return nil, fmt.Errorf("list the homes of %s: %w", comp.Namespace, err)
	}
	for _, w := range ways {
		contract := w.HomeContract()
		told := profile.BridgeHomeFor(contract)
		home := homeOf(tenant, providers, contract)
		if told == nil || home == "" {
			continue
		}
		endpoint := providedEndpointOf(profiles[home], contract)
		if endpoint == nil {
			// A home that names no address inside the tenant cannot be
			// written to from there.
			continue
		}
		setPath(out, told.EndpointKey, contractURL(endpoint, comp.Namespace))
		if told.ScopeKey != "" {
			setPath(out, told.ScopeKey, HomeTokenScope(home))
		}
	}
	return out, nil
}
