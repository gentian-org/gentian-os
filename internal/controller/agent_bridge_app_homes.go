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

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// An agent bridge to an app that works on a person's files (an editor, say)
// has to fetch and save those files where the app does: in the tenant's
// home, as the person the call is made for. The app is granted that home as
// the person (spec.integrations[].asPerson, granted by the tenant's
// administrator); the bridge acts by that grant and has none of its own.
//
// A bridge says which homes it works in (spec.bridge.homes). For each, while
// the app it connects is granted the home's contract as the person:
//
//   - the bridge's entry on its callers' list names the home's scope, and
//     the bridges' callers are given it, as for a bridge to a home
//     (agent_bridge_home.go);
//   - the bridge's chart is told the home's address, at the value its
//     profile names (bridgeHomeValues);
//   - the bridge's pods reach the home's (netpolicy/agent_bridge.go).
//
// The grant withdrawn or the app uninstalled, all three end. A bridge that
// names no home has none of them, whatever its app is granted.

// bridgeAppHomes are the homes an agent bridge works in now, by contract:
// of those its profile names, the ones its app's profile asks for as the
// person and whose binding to that app is granted. Each is the binding that
// says which app the home is and where it answers. Nil for anything that is
// not such a bridge. The app is named as it is installed, which is how a
// binding names its consumer.
func bridgeAppHomes(
	bridge *gentianov1alpha1.ComponentProfile, appName string, app *gentianov1alpha1.ComponentProfile,
	bindings []gentianov1alpha1.IntegrationBinding,
) map[string]*gentianov1alpha1.IntegrationBinding {
	if bridge == nil || app == nil || bridge.Spec.Bridge == nil || len(bridge.Spec.Bridge.Homes) == 0 ||
		bridge.AgentWay() == nil || appName == "" || bridge.BridgedAppName() != appName {
		return nil
	}
	out := map[string]*gentianov1alpha1.IntegrationBinding{}
	for _, home := range bridge.Spec.Bridge.Homes {
		asPerson := false
		for _, in := range app.Spec.Integrations {
			asPerson = asPerson || (in.Contract == home.Contract && in.AsPerson)
		}
		if !asPerson {
			continue
		}
		for i := range bindings {
			ib := &bindings[i]
			if ib.Spec.Consumer.App != appName || ib.Spec.Contract != home.Contract || ib.Spec.Provider.App == "" ||
				ib.DeletionTimestamp != nil || !apimeta.IsStatusConditionTrue(ib.Status.Conditions, conditionBindingGranted) {
				continue
			}
			out[home.Contract] = ib
			break
		}
	}
	return out
}

// bridgeHomeScopes are the scopes of the homes an agent bridge works in now,
// in the order its profile names the homes.
func bridgeHomeScopes(
	bridge *gentianov1alpha1.ComponentProfile, appName string, app *gentianov1alpha1.ComponentProfile,
	bindings []gentianov1alpha1.IntegrationBinding,
) []string {
	homes := bridgeAppHomes(bridge, appName, app, bindings)
	if len(homes) == 0 {
		return nil
	}
	var out []string
	for _, home := range bridge.Spec.Bridge.Homes {
		if ib := homes[home.Contract]; ib != nil {
			out = append(out, HomeTokenScope(ib.Spec.Provider.App))
		}
	}
	return out
}

// bridgeHomeValues are the addresses of the homes an agent bridge works in
// now, at the keys its profile names for them. A home whose binding names no
// endpoint has no address to tell.
//
// Values and not entries of a Secret, as a home's scope is
// (component_home_scope.go): an address inside the tenant is a name.
func bridgeHomeValues(
	ctx context.Context, c client.Reader, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile,
) (map[string]interface{}, error) {
	out := map[string]interface{}{}
	if profile == nil || profile.Spec.Bridge == nil || len(profile.Spec.Bridge.Homes) == 0 || profile.BridgedAppName() == "" {
		return out, nil
	}
	app := &gentianov1alpha1.ComponentProfile{}
	if err := c.Get(ctx, client.ObjectKey{Name: profile.BridgedAppName()}, app); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return out, nil
		}
		return nil, fmt.Errorf("get the profile of the app %s connects: %w", profile.Name, err)
	}
	bindings := &gentianov1alpha1.IntegrationBindingList{}
	if err := c.List(ctx, bindings, client.InNamespace(comp.Namespace)); err != nil {
		if apimeta.IsNoMatchError(err) {
			return out, nil
		}
		return nil, fmt.Errorf("list integration bindings in %s: %w", comp.Namespace, err)
	}
	homes := bridgeAppHomes(profile, profile.BridgedAppName(), app, bindings.Items)
	for _, home := range profile.Spec.Bridge.Homes {
		ib := homes[home.Contract]
		if ib == nil || ib.Spec.Endpoint == nil {
			continue
		}
		setPath(out, home.EndpointKey, contractURL(ib.Spec.Endpoint, ib.Namespace))
	}
	return out, nil
}

// bridgesOfBinding re-runs, when a binding changes, the bridges in its
// namespace that work in a home by the grant of the binding's consumer:
// whether it is granted, and which home answers it, is what they are told
// the address from.
func bridgesOfBinding(c client.Client) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		ib, ok := obj.(*gentianov1alpha1.IntegrationBinding)
		if !ok || ib.Spec.Consumer.App == "" {
			return nil
		}
		profiles := &gentianov1alpha1.ComponentProfileList{}
		if err := c.List(ctx, profiles); err != nil {
			return nil
		}
		bridges := map[string]bool{}
		for i := range profiles.Items {
			p := &profiles.Items[i]
			if p.Spec.Bridge != nil && len(p.Spec.Bridge.Homes) > 0 && p.BridgedAppName() == ib.Spec.Consumer.App {
				bridges[p.Name] = true
			}
		}
		if len(bridges) == 0 {
			return nil
		}
		comps := &gentianov1alpha1.ComponentList{}
		if err := c.List(ctx, comps, client.InNamespace(ib.Namespace)); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range comps.Items {
			if bridges[comps.Items[i].Spec.ProfileRef.Name] {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&comps.Items[i])})
			}
		}
		return out
	})
}
