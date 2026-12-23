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

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
)

const (
	conditionBindingsReady = "BindingsReady"
	bindingsRequeueAfter   = 2 * time.Second
)

// ensureIntegrationBindings waits for Crossplane-provisioned IntegrationBinding
// CRs and garbage-collects stale bindings.
func (r *TenantReconciler) ensureIntegrationBindings(ctx context.Context, tenant *gentianov1alpha1.Tenant) (ctrl.Result, error) {
	nsName := tenantNamespaceName(tenant)

	desiredList, err := r.collectDesiredIntegrationBindings(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}

	desired := make(map[string]*gentianov1alpha1.IntegrationBinding, len(desiredList))
	for _, ib := range desiredList {
		desired[ib.Name] = ib
	}

	if len(desired) == 0 {
		r.setCondition(tenant, conditionBindingsReady, metav1.ConditionTrue,
			"NoBindingsRequired", "No integration bindings are required for this tenant")
		return ctrl.Result{}, r.gcStaleIntegrationBindings(ctx, nsName, desired)
	}

	allReady := true
	for _, ib := range desired {
		existing := &gentianov1alpha1.IntegrationBinding{}
		err := r.Get(ctx, types.NamespacedName{Name: ib.Name, Namespace: ib.Namespace}, existing)
		if errors.IsNotFound(err) {
			allReady = false
			continue
		}
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("get IntegrationBinding %s: %w", ib.Name, err)
		}
	}

	if err := r.gcStaleIntegrationBindings(ctx, nsName, desired); err != nil {
		return ctrl.Result{}, err
	}

	if !allReady {
		r.setCondition(tenant, conditionBindingsReady, metav1.ConditionFalse,
			"Provisioning", "Waiting for integration bindings to be provisioned")
		return ctrl.Result{RequeueAfter: bindingsRequeueAfter}, nil
	}

	r.setCondition(tenant, conditionBindingsReady, metav1.ConditionTrue,
		"Provisioned", "All integration bindings are provisioned")
	return ctrl.Result{}, nil
}

// gcStaleIntegrationBindings deletes IntegrationBinding CRs in the tenant namespace
// that are no longer in the desired set (i.e., provider was removed from the tenant).
func (r *TenantReconciler) gcStaleIntegrationBindings(
	ctx context.Context,
	nsName string,
	desired map[string]*gentianov1alpha1.IntegrationBinding,
) error {
	existing := &gentianov1alpha1.IntegrationBindingList{}
	if err := r.List(ctx, existing,
		client.InNamespace(nsName),
		client.MatchingLabels{managedByLabel: managedByValue},
	); err != nil {
		return fmt.Errorf("list IntegrationBindings in %s: %w", nsName, err)
	}
	for i := range existing.Items {
		ib := &existing.Items[i]
		if _, keep := desired[ib.Name]; !keep {
			if err := r.Delete(ctx, ib); client.IgnoreNotFound(err) != nil {
				return fmt.Errorf("delete stale IntegrationBinding %s: %w", ib.Name, err)
			}
		}
	}
	return nil
}

// deleteIntegrationBindings removes all managed IntegrationBinding CRs from the
// tenant namespace. Called unconditionally on tenant deletion regardless of
// DeletionPolicy.
func (r *TenantReconciler) deleteIntegrationBindings(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	nsName := tenantNamespaceName(tenant)
	existing := &gentianov1alpha1.IntegrationBindingList{}
	if err := r.List(ctx, existing,
		client.InNamespace(nsName),
		client.MatchingLabels{managedByLabel: managedByValue},
	); err != nil {
		return fmt.Errorf("list IntegrationBindings for deletion in %s: %w", nsName, err)
	}
	for i := range existing.Items {
		ib := &existing.Items[i]
		if err := r.Delete(ctx, ib); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete IntegrationBinding %s: %w", ib.Name, err)
		}
	}
	return nil
}

// findProviderInTenant scans the tenant's app list for an app whose ComponentProfile
// declares the given contract in its Provides list and provides it now
// (providesTo: a bridge only through an approved way). Returns the provider app name
// or an empty string if none is found. The consumer app is excluded from the search.
// The apps are asked in the order of their names, so that two providers of one
// contract give the same answer on every pass; the tenant names the one it means
// in spec.homes.
func (r *TenantReconciler) findProviderInTenant(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	contract string,
	presentApps map[string]struct{},
	consumerApp string,
) string {
	names := make([]string, 0, len(presentApps))
	for appName := range presentApps {
		names = append(names, appName)
	}
	sort.Strings(names)
	for _, appName := range names {
		if appName == consumerApp {
			continue
		}
		if r.providesNow(ctx, tenant, appName, contract) {
			return appName
		}
	}
	return ""
}

// providesNow is providesTo for an installed app by name. An app whose
// profile cannot be read provides nothing.
func (r *TenantReconciler) providesNow(ctx context.Context, tenant *gentianov1alpha1.Tenant, app, contract string) bool {
	profile := &gentianov1alpha1.ComponentProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: app}, profile); err != nil {
		return false
	}
	return providesTo(tenant, app, profile, contract, time.Now())
}

// providedEndpoint is where a provider says it answers a contract: the
// endpoint of its profile's spec.provides entry for it, or nil where it names
// none or does not list the contract.
func (r *TenantReconciler) providedEndpoint(ctx context.Context, providerApp, contract string) (*gentianov1alpha1.ContractEndpoint, error) {
	profile := &gentianov1alpha1.ComponentProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: providerApp}, profile); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get ComponentProfile %s: %w", providerApp, err)
	}
	for _, c := range profile.Spec.Provides {
		if c.Name == contract && c.Endpoint != nil {
			return c.Endpoint.DeepCopy(), nil
		}
	}
	return nil, nil
}

// providedEntry is the provider's token entry a contract is answered at:
// the entry of its profile's spec.provides item for it, or nil where it
// names none, does not list the contract, or the name is not one of its
// gateway entries that takes a token.
func (r *TenantReconciler) providedEntry(ctx context.Context, providerApp, contract string) (*gentianov1alpha1.ContractEntry, error) {
	profile := &gentianov1alpha1.ComponentProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: providerApp}, profile); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get ComponentProfile %s: %w", providerApp, err)
	}
	return contractEntryOf(profile, contract), nil
}

// contractEntryOf is providedEntry for a profile already read.
func contractEntryOf(profile *gentianov1alpha1.ComponentProfile, contract string) *gentianov1alpha1.ContractEntry {
	for _, c := range profile.Spec.Provides {
		if c.Name != contract || c.Entry == nil {
			continue
		}
		for i := range profile.Spec.Expose {
			e := &profile.Spec.Expose[i]
			if e.Name == c.Entry.Name && e.Surface == gentianov1alpha1.SurfaceGateway && e.AuthMode == gentianov1alpha1.AuthModeBearer {
				return c.Entry.DeepCopy()
			}
		}
	}
	return nil
}

// contractURL is the address a consumer in the same namespace calls the
// provider's endpoint at. In-cluster rather than through the gateway: the
// endpoint is for a machine, and a round trip out to the edge and back would
// need a session neither app has any business holding.
func contractURL(e *gentianov1alpha1.ContractEndpoint, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", e.Service, namespace, e.Port, e.Path)
}

// --- Builder ----------------------------------------------------------------

// buildIntegrationBinding constructs an IntegrationBinding CR.
func buildIntegrationBinding(
	name, nsName, tenantName, consumerApp, providerApp string,
	integration gentianov1alpha1.IntegrationRef,
	endpoint *gentianov1alpha1.ContractEndpoint,
) *gentianov1alpha1.IntegrationBinding {
	return &gentianov1alpha1.IntegrationBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: nsName,
			Labels: map[string]string{
				tenantLabel:    tenantName,
				appLabel:       consumerApp,
				managedByLabel: managedByValue,
			},
		},
		Spec: gentianov1alpha1.IntegrationBindingSpec{
			Contract: integration.Contract,
			Provider: gentianov1alpha1.AppEndpoint{
				App:       providerApp,
				Namespace: nsName,
			},
			Consumer: gentianov1alpha1.AppEndpoint{
				App:       consumerApp,
				Namespace: nsName,
			},
			Capabilities: bindingCapabilities(integration),
			Auth: &gentianov1alpha1.BindingAuth{
				VaultPath: secrets.ContractPath(tenantName, integration.Contract),
			},
			Endpoint: endpoint,
		},
	}
}

// bindingCapabilities are what a binding asks for: the integration's
// capabilities, and one dialog:<use> for each use of the file dialog it
// declares, which the tenant's administrator grants like the others.
func bindingCapabilities(integration gentianov1alpha1.IntegrationRef) []string {
	out := append([]string(nil), integration.Capabilities...)
	for _, use := range integration.Dialog {
		out = append(out, netpolicy.DialogCapability(string(use)))
	}
	return out
}

// --- Name helpers -----------------------------------------------------------

// integrationBindingName returns a deterministic name for an IntegrationBinding.
// Format: {tenantName}--{consumerApp}--{contract}
func integrationBindingName(tenantName, consumerApp, contract string) string {
	return fmt.Sprintf("%s--%s--%s", tenantName, consumerApp, contract)
}
