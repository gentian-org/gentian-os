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
	"slices"
	"sort"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/componentkeys"
)

// A component that commissions accounts (requires.services.accounts.
// commission) asks the registrar to make an account in a tenant's realm for
// an address it vouches for, and is handed a single-use link that sets the
// password (internal/registrar/accounts.go). It presents its own key. The
// registrar reads no Secret, so it is told which keys exist the way it is
// told of the position givers: by their hashes, in a ConfigMap it mounts,
// each with the tenants it may make accounts in.
//
// A key is listed for a tenant only when both halves of the grant hold: the
// component's profile declares the requirement, and the tenant names the
// component in spec.accountCommissioners. Either one alone opens nothing.
// Whether the tenant takes sign-ups, and which positions the account holds,
// the registrar reads from the tenant at the call.
const (
	// registrarAccountCommissionersConfigMap is the list the registrar
	// mounts (charts/gentian-os/templates/registrar.yaml: the two must
	// agree).
	registrarAccountCommissionersConfigMap = "registrar-account-commissioners"
	// registrarAccountCommissionersKey is the file in it
	// (internal/registrar, REGISTRAR_ACCOUNT_COMMISSIONERS).
	registrarAccountCommissionersKey = "keys.json"
)

// wantsAccountCommission reports whether a profile commissions accounts in
// the tenants that name it.
func wantsAccountCommission(profile *gentianov1alpha1.ComponentProfile) bool {
	services := profile.Services()
	return services != nil && services.Accounts != nil && services.Accounts.Commission
}

// accountCommissioners are the entries the registrar's list must hold.
func accountCommissioners(ctx context.Context, c client.Reader) ([]componentkeys.Commission, error) {
	keys, err := componentKeys(ctx, c, rightsCheckKeys, wantsAccountCommission)
	if err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, nil
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, tenants); err != nil {
		return nil, err
	}
	// Who each tenant names, by component.
	granted := map[gentianov1alpha1.TenantComponentRef][]string{}
	for i := range tenants.Items {
		t := &tenants.Items[i]
		if t.DeletionTimestamp != nil {
			continue
		}
		for _, ref := range t.Spec.AccountCommissioners {
			if !slices.Contains(granted[ref], t.Name) {
				granted[ref] = append(granted[ref], t.Name)
			}
		}
	}
	var out []componentkeys.Commission
	for _, k := range keys {
		targets := granted[gentianov1alpha1.TenantComponentRef{Tenant: k.Tenant, Profile: k.Profile}]
		if len(targets) == 0 {
			continue
		}
		targets = append([]string(nil), targets...)
		sort.Strings(targets)
		out = append(out, componentkeys.Commission{
			Key:     componentkeys.Key{Tenant: k.Tenant, Component: k.Profile, KeyHash: k.KeyHash},
			Tenants: targets,
		})
	}
	return out, nil
}

// ensureRegistrarAccountCommissioners keeps the registrar's list equal to
// the components that may make accounts, and in which tenants.
func (r *GatewayPlatformReconciler) ensureRegistrarAccountCommissioners(ctx context.Context) error {
	keys, err := accountCommissioners(ctx, r.Client)
	if err != nil {
		return err
	}
	return ensureKeyList(ctx, r.Client, registrarAccountCommissionersConfigMap, registrarAccountCommissionersKey, keys)
}
