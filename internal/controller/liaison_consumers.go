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
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/componentkeys"
	"github.com/gentian-org/gentian-os/internal/security"
)

// The liaison keeps people's sign-ins at outside services for more than one
// consumer. The component that carries the agents' tool calls tells it the
// tool servers of the tenant's agent bridges and asks with the key of the
// contract between the two. A bridge to the home (bridge_home_ways.go) is a
// consumer of another kind: it is told nothing and tells nothing. The
// operator writes down, for the liaison, each such bridge of the tenant
// with:
//
//   - the hash of the bridge's own key (rights-check-<bridge>), which is
//     what the bridge asks with;
//   - its one connection: the authorization server its ways name, the
//     scopes of the ways approved now, each in the direction it goes, and
//     the parameters the sign-in is sent with;
//   - those of its approved ways that go both ways, which the liaison tells
//     the bridge with every credential: a way approved to, unless the
//     install's administrator holds it to one way with a setting;
//   - the profile it runs, which is what a person is linked to at the
//     realm when they connect.
//
// So a key opens the credentials of its own bridge's connection and of no
// other, in either direction: the contract's key opens none of a bridge to
// the home, and a bridge's key none of an agent bridge.
//
// A bridge is written down once its own requests are answered and one of
// its ways is approved, and is taken out when that ends: the liaison then
// knows no connection of that name, and hands nothing out for it.

// liaisonConsumersKey is the liaison's chart value the consumers are told at
// (charts/liaison: the two must agree).
const liaisonConsumersKey = "consumers"

// liaisonConsumers are the bridges to the home the tenant's liaison serves,
// as its chart takes them. Nil for any other component.
func liaisonConsumers(
	ctx context.Context, c client.Client, profile *gentianov1alpha1.ComponentProfile,
	comp *gentianov1alpha1.Component, tenant *gentianov1alpha1.Tenant,
) (map[string]interface{}, error) {
	if !isLiaison(profile) || comp == nil || tenant == nil {
		return nil, nil
	}
	comps := &gentianov1alpha1.ComponentList{}
	if err := c.List(ctx, comps, client.InNamespace(comp.Namespace)); err != nil {
		return nil, err
	}
	now := time.Now()
	consumers := map[string]interface{}{}
	for i := range comps.Items {
		bridge := &comps.Items[i]
		if !bridge.DeletionTimestamp.IsZero() || bridge.Name == comp.Name {
			continue
		}
		bp, err := getProfileFor(ctx, c, bridge.Spec.ProfileRef.Name, bridge.Spec.ProfileRef.Digest)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		ways := approvedHomeWays(tenant, bridge.Name, bp, now)
		if len(ways) == 0 {
			continue
		}
		answered, err := answeredEgress(ctx, c, bp, tenant)
		if err != nil {
			return nil, err
		}
		if len(security.PendingPrivilegesUnder(bp, bridge, now, answered)) > 0 {
			continue
		}
		// The key the bridge asks with. Until it is written the bridge
		// cannot ask, and is not a consumer.
		secret := &corev1.Secret{}
		err = c.Get(ctx, types.NamespacedName{Name: rightsCheckSecretName(bridge.Name), Namespace: bridge.Namespace}, secret)
		if err != nil && !errors.IsNotFound(err) {
			return nil, err
		}
		key := secret.Data[rightsCheckKeyKey]
		if err != nil || len(key) == 0 {
			continue
		}
		oauth := ways[0].OAuth()
		if oauth == nil {
			continue
		}
		scopes := map[string]bool{}
		names := make([]interface{}, 0, len(ways))
		var both []interface{}
		for _, w := range ways {
			names = append(names, w.Name)
			// The scopes of the direction the way goes: both ways while its
			// approval says so and the install's administrator does not
			// hold it to one way (component_settings.go). Those to write
			// with are asked of nobody while it goes one way.
			bothWays := bp.BridgeWayBothWays(bridge.Name, w.Name, tenant.Spec.Exposures, now) &&
				!bp.WayHeldOneWay(w.Name, installConfig(tenant, bridge))
			if bothWays {
				both = append(both, w.Name)
			}
			for _, s := range w.ScopesFor(bothWays) {
				scopes[s] = true
			}
		}
		parameters := map[string]interface{}{}
		for _, p := range oauth.Parameters {
			parameters[p.Name] = p.Value
		}
		asked := make([]interface{}, 0, len(scopes))
		for _, s := range sortedKeys(scopes) {
			asked = append(asked, s)
		}
		consumer := map[string]interface{}{
			"profile":    bp.Name,
			"keyHash":    componentkeys.Hash(string(key)),
			"issuer":     oauth.Issuer,
			"scopes":     asked,
			"parameters": parameters,
			"ways":       names,
		}
		if len(both) > 0 {
			consumer["both"] = both
		}
		consumers[bridge.Name] = consumer
	}
	return map[string]interface{}{liaisonConsumersKey: consumers}, nil
}

// bridgeWayApprovals are a tenant's approvals of bridges' ways, as far as
// what a bridge to the home is given turns on them: which way of which
// install, until when, and in which direction.
func bridgeWayApprovals(tenant *gentianov1alpha1.Tenant) []string {
	var out []string
	for i := range tenant.Spec.Exposures {
		on := &tenant.Spec.Exposures[i]
		if on.Kind != gentianov1alpha1.ExposureKindBridgeWay {
			continue
		}
		until := ""
		if on.ExpiresAt != nil {
			until = on.ExpiresAt.UTC().Format(time.RFC3339)
		}
		direction := on.Direction
		if direction == "" {
			direction = gentianov1alpha1.ExposureDirectionOneWay
		}
		out = append(out, on.Install+"/"+on.ExposureName+"@"+until+"@"+string(direction))
	}
	sort.Strings(out)
	return out
}

// homeWaysChanged admits a change to what a tenant's bridges to the home are
// given: an approval of a way made, withdrawn, given another end or another
// direction, a setting of an install changed, which may hold a way to one
// way, and another home named.
func homeWaysChanged() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, ok1 := e.ObjectOld.(*gentianov1alpha1.Tenant)
			after, ok2 := e.ObjectNew.(*gentianov1alpha1.Tenant)
			return ok1 && ok2 && (!equality.Semantic.DeepEqual(bridgeWayApprovals(before), bridgeWayApprovals(after)) ||
				!equality.Semantic.DeepEqual(installSettings(before), installSettings(after)) ||
				!equality.Semantic.DeepEqual(before.Spec.Homes, after.Spec.Homes))
		},
	}
}

// componentsOfHomeWays re-runs, for a tenant whose approvals of ways changed,
// its bridges to the home, which are told the homes of their approved ways,
// and its liaison, which is told those bridges.
func componentsOfHomeWays(c client.Reader) handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
		tenant, ok := obj.(*gentianov1alpha1.Tenant)
		if !ok {
			return nil
		}
		comps := &gentianov1alpha1.ComponentList{}
		if err := c.List(ctx, comps, client.InNamespace(tenant.NamespaceName())); err != nil {
			return nil
		}
		var out []reconcile.Request
		for i := range comps.Items {
			comp := &comps.Items[i]
			if comp.Spec.ProfileRef.Name != liaisonProfile {
				bp := &gentianov1alpha1.ComponentProfile{}
				if err := c.Get(ctx, client.ObjectKey{Name: comp.Spec.ProfileRef.Name}, bp); err != nil || !servesHome(bp) {
					continue
				}
			}
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(comp)})
		}
		return out
	})
}
