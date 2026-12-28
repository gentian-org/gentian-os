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
	"net/url"
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/apprender"
	"github.com/gentian-org/gentian-os/internal/hostnames"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/security"
)

// liaisonProfile is the profile of the component that keeps people's
// sign-ins at services outside the cluster (internal/liaison).
const liaisonProfile = "liaison"

// isLiaison reports the liaison the platform ships. A catalog cannot bring a
// profile of that name (gitops.PlatformProfile), and asking where it came
// from keeps one that did out all the same.
func isLiaison(profile *gentianov1alpha1.ComponentProfile) bool {
	return profile != nil && profile.Name == liaisonProfile && hostnames.PlatformShipped(profile)
}

// signInIssuers are the authorization servers a bridge's ways name, where a
// person signs in at the outside service: the tool server of a way from the
// agents, and the service a way to the home reads from.
func signInIssuers(profile *gentianov1alpha1.ComponentProfile) []string {
	if profile == nil || profile.Spec.Bridge == nil {
		return nil
	}
	var out []string
	for _, w := range profile.Spec.Bridge.Ways {
		if oauth := w.OAuth(); oauth != nil {
			out = append(out, oauth.Issuer)
		}
	}
	return out
}

// signInHosts are the hosts the liaison reaches for a bridge's sign-ins: the
// host of each authorization server, and the further hosts a sign-in says
// the server's endpoints are at (signIn.oauth.endpointHosts).
func signInHosts(profile *gentianov1alpha1.ComponentProfile) []string {
	if profile == nil || profile.Spec.Bridge == nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(host string) {
		if host != "" && !seen[host] {
			seen[host] = true
			out = append(out, host)
		}
	}
	for _, w := range profile.Spec.Bridge.Ways {
		oauth := w.OAuth()
		if oauth == nil {
			continue
		}
		// The schema admits https:// and a host only; anything else is
		// left out, never carried.
		if u, err := url.Parse(oauth.Issuer); err == nil && u.Scheme == "https" {
			add(u.Host)
		}
		for _, host := range oauth.EndpointHosts {
			add(host)
		}
	}
	return out
}

// signInServed reports whether the liaison signs people in for a bridge now,
// as far as the bridge's ways say: always for a way from the agents, and for
// a bridge to the home only while one of its ways is approved.
func signInServed(tenant *gentianov1alpha1.Tenant, install string, profile *gentianov1alpha1.ComponentProfile, now time.Time) bool {
	if !servesHome(profile) {
		return true
	}
	return len(approvedHomeWays(tenant, install, profile, now)) > 0
}

// signInClientOf is the client registered by hand one sign-in names: the
// supplied credential of the bridge's profile, and the keys of the two
// fields that hold the client's id and its secret. ok is false for a
// sign-in that names none; problem says what keeps a named one from being
// read.
func signInClientOf(profile *gentianov1alpha1.ComponentProfile, oauth *gentianov1alpha1.OutsideOAuth) (credential, idKey, secretKey, problem string, ok bool) {
	if oauth == nil || oauth.Client == "" {
		return "", "", "", "", false
	}
	if profile.Spec.Secrets != nil {
		for _, sc := range profile.Spec.Secrets.Supplied {
			if sc.Name != oauth.Client {
				continue
			}
			for _, f := range sc.Fields {
				switch f.ValuePath {
				case "id":
					idKey = f.Key
				case "secret":
					secretKey = f.Key
				}
			}
			if idKey == "" || secretKey == "" {
				return "", "", "", fmt.Sprintf("the sign-in at %s names the client %s, and that supplied credential has no field with valuePath id and one with valuePath secret", oauth.Issuer, oauth.Client), true
			}
			return sc.Name, idKey, secretKey, "", true
		}
	}
	return "", "", "", fmt.Sprintf("the sign-in at %s names the client %s, and the profile asks for no supplied credential of that name (spec.secrets.supplied)", oauth.Issuer, oauth.Client), true
}

// signInClientProblem says what keeps a client a sign-in of the profile
// names from being read, or nothing.
func signInClientProblem(profile *gentianov1alpha1.ComponentProfile) string {
	if profile == nil || profile.Spec.Bridge == nil {
		return ""
	}
	for _, w := range profile.Spec.Bridge.Ways {
		if _, _, _, problem, _ := signInClientOf(profile, w.OAuth()); problem != "" {
			return problem
		}
	}
	return ""
}

// signInClients are the clients registered by hand the liaison signs people
// in as: what the tenant's bridges name at their sign-ins
// (signIn.oauth.client, or signIn.oauth.deviceClient for a public client
// people sign in as by device code), each only for a bridge whose own privileges are
// all answered, as its hosts are (bridgeHosts). Approving the bridge is
// what hands the liaison the client its administrator set; a bridge that
// goes, or loses a grant, takes the client with it.
//
// An authorization server has one client: where two bridges name one for
// the same server, the liaison is handed that of the bridge first by name.
//
// For any other component there are none.
func signInClients(ctx context.Context, c client.Client, profile *gentianov1alpha1.ComponentProfile, comp *gentianov1alpha1.Component, tenant *gentianov1alpha1.Tenant) ([]apprender.SignInClient, error) {
	if !isLiaison(profile) || comp == nil || tenant == nil {
		return nil, nil
	}
	comps := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, comps, client.InNamespace(comp.Namespace)); err != nil {
		return nil, err
	}
	sort.Slice(comps.Items, func(i, j int) bool { return comps.Items[i].Name < comps.Items[j].Name })
	now := time.Now()
	taken := map[string]bool{}
	var out []apprender.SignInClient
	for i := range comps.Items {
		bridge := &comps.Items[i]
		if !bridge.DeletionTimestamp.IsZero() || bridge.Name == comp.Name {
			continue
		}
		bp := &gentianov1alpha1.ComponentProfile{}
		if err := c.Get(ctx, client.ObjectKey{Name: bridge.Spec.ProfileRef.Name}, bp); err != nil {
			if client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			continue
		}
		if bp.Spec.Bridge == nil {
			continue
		}
		var named []apprender.SignInClient
		for _, w := range bp.Spec.Bridge.Ways {
			oauth := w.OAuth()
			if oauth == nil {
				continue
			}
			if oauth.DeviceClient != "" {
				named = append(named, apprender.SignInClient{
					Name: bridge.Name + "-" + w.Name, Issuer: oauth.Issuer, Bridge: bridge.Name, DeviceID: oauth.DeviceClient,
				})
				continue
			}
			credential, idKey, secretKey, problem, ok := signInClientOf(bp, oauth)
			if !ok || problem != "" {
				continue
			}
			named = append(named, apprender.SignInClient{
				Name: bridge.Name + "-" + w.Name, Issuer: oauth.Issuer,
				Bridge: bridge.Name, Credential: credential, IDKey: idKey, SecretKey: secretKey,
			})
		}
		if len(named) == 0 {
			continue
		}
		answered, err := answeredEgress(ctx, c, bp, tenant)
		if err != nil {
			return nil, err
		}
		if len(security.PendingPrivilegesUnder(bp, bridge, now, answered)) > 0 || !signInServed(tenant, bridge.Name, bp, now) {
			continue
		}
		for _, named := range named {
			server := strings.TrimRight(named.Issuer, "/")
			if taken[server] {
				continue
			}
			taken[server] = true
			out = append(out, named)
		}
	}
	return out, nil
}

// bridgeHosts are the hosts outside the cluster a component reaches for the
// tenant's bridges, without naming them itself:
//
//   - the liaison reaches the hosts of the authorization servers the bridges
//     name (signIn.oauth.issuer, and endpointHosts beside it), where their
//     people sign in; for a bridge to the home, while one of its ways is
//     approved;
//   - a caller of the tenant's agent bridges (netpolicy.CallsAgentBridges)
//     reaches the hosts granted to each agent bridge that
//     runs nothing of its own (an api bridge to a tool server outside): the
//     bridge is reached where it is, so its way out is its callers'.
//
// Each only for a bridge whose own privileges are all answered. Approving a
// bridge is what opens these ways; nobody names the hosts again, and a
// bridge that goes, or loses a grant, takes its hosts with it.
//
// For any other component there are none.
func bridgeHosts(ctx context.Context, c client.Client, profile *gentianov1alpha1.ComponentProfile, comp *gentianov1alpha1.Component, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	liaison, caller := isLiaison(profile), netpolicy.CallsAgentBridges(profile)
	if (!liaison && !caller) || comp == nil || tenant == nil {
		return nil, nil
	}
	comps := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, comps, client.InNamespace(comp.Namespace)); err != nil {
		return nil, err
	}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{}
	now := time.Now()
	var out []string
	for i := range comps.Items {
		bridge := &comps.Items[i]
		if !bridge.DeletionTimestamp.IsZero() || bridge.Name == comp.Name {
			continue
		}
		name := bridge.Spec.ProfileRef.Name
		bp, read := profiles[name]
		if !read {
			bp = &gentianov1alpha1.ComponentProfile{}
			if err := c.Get(ctx, client.ObjectKey{Name: name}, bp); err != nil {
				if client.IgnoreNotFound(err) != nil {
					return nil, err
				}
				bp = nil
			}
			profiles[name] = bp
		}
		var signIns []string
		if liaison && signInServed(tenant, bridge.Name, bp, now) {
			signIns = signInHosts(bp)
		}
		outsideBridge := caller && netpolicy.IsAgentBridge(bp) && !netpolicy.DeploysPods(bp)
		if len(signIns) == 0 && !outsideBridge {
			continue
		}
		answered, err := answeredEgress(ctx, c, bp, tenant)
		if err != nil {
			return nil, err
		}
		if len(security.PendingPrivilegesUnder(bp, bridge, now, answered)) > 0 {
			continue
		}
		out = append(out, signIns...)
		if outsideBridge {
			out = append(out, security.GrantedEgressHostsUnder(bp, bridge, now, answered)...)
		}
	}
	return out, nil
}

// liaisonOfBridge wakes the liaison of a bridge's tenant when the bridge
// changes: installed, granted, refused or gone, it changes what the liaison
// reaches.
func liaisonOfBridge(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		return liaisonsWokenBy(ctx, c, obj)
	})
}

// liaisonsWokenBy are the components liaisonOfBridge wakes for obj: the
// liaison, for a bridge that names where people sign in, and the callers of
// the tenant's agent bridges, for an agent bridge that runs nothing of its
// own.
func liaisonsWokenBy(ctx context.Context, c client.Client, obj client.Object) []reconcile.Request {
	bridge, ok := obj.(*gentianov1alpha1.Component)
	if !ok || bridge.Spec.ProfileRef.Name == liaisonProfile {
		return nil
	}
	bp := &gentianov1alpha1.ComponentProfile{}
	if err := c.Get(ctx, client.ObjectKey{Name: bridge.Spec.ProfileRef.Name}, bp); err != nil {
		return nil
	}
	signIn := len(signInIssuers(bp)) > 0
	outside := netpolicy.IsAgentBridge(bp) && !netpolicy.DeploysPods(bp)
	if !signIn && !outside {
		return nil
	}
	comps := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, comps, client.InNamespace(bridge.Namespace)); err != nil {
		return nil
	}
	callers := map[string]bool{}
	if outside {
		profiles := &gentianov1alpha1.ComponentProfileList{}
		if err := c.List(ctx, profiles); err == nil {
			for i := range profiles.Items {
				if netpolicy.CallsAgentBridges(&profiles.Items[i]) {
					callers[profiles.Items[i].Name] = true
				}
			}
		}
	}
	var out []reconcile.Request
	for i := range comps.Items {
		name := comps.Items[i].Spec.ProfileRef.Name
		if (signIn && name == liaisonProfile) || callers[name] {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&comps.Items[i])})
		}
	}
	return out
}
