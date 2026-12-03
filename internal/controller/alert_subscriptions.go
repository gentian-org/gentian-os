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
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// Who is mailed which alerts, in a tenant's bundle.
//
// The lists are the registrar's: AlertmanagerConfig objects in the
// observability namespace, each with its list as an annotation and, rendered
// from it, what Alertmanager reads (internal/registrar/alert_subscriptions.go).
// They are people's addresses and belong to the tenant, so an export takes a
// tenant's list into its manifest, and the platform tenant's takes the
// cluster's with it.
//
// A restore puts a list back only where the cluster holds none, and puts
// back the list alone: the object it writes tells nobody. The registrar
// finds it at its next look, asks for every person on it whether they may
// still be told, and renders what Alertmanager reads from who is left. So a
// bundle cannot have anybody mailed whom the cluster it is restored on would
// not put on the list.

// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=alertmanagerconfigs,verbs=get;list;watch;create

var alertmanagerConfigGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig"}

// alertLists are the two lists a bundle may hold.
type alertLists struct {
	tenant, cluster []gentianov1alpha1.AlertSubscriber
}

func alertListObject(name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(alertmanagerConfigGVK)
	obj.SetNamespace(layout.Namespace(layout.Observability))
	obj.SetName(name)
	return obj
}

// noAlertmanagerConfigs is a cluster that runs no monitoring: the kind is
// not there.
func noAlertmanagerConfigs(err error) bool {
	return meta.IsNoMatchError(err)
}

// readAlertList is the list an object holds, nil where there is none.
func readAlertList(ctx context.Context, c client.Client, name string) ([]gentianov1alpha1.AlertSubscriber, error) {
	obj := alertListObject(name)
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if noAlertmanagerConfigs(err) || apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read who is mailed alerts (%s): %w", name, err)
	}
	raw := obj.GetAnnotations()[gentianov1alpha1.AlertSubscribersAnnotation]
	if raw == "" {
		return nil, nil
	}
	var list []gentianov1alpha1.AlertSubscriber
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("who is mailed alerts (%s) cannot be read: %w", name, err)
	}
	return list, nil
}

// alertSubscriptions is what an export records: the tenant's list and, for
// the tenant that adopts the kernel realm, the cluster's. Nothing for an
// export that leaves the tenant's own out.
func (r *TenantExportReconciler) alertSubscriptions(ctx context.Context, export *gentianov1alpha1.TenantExport, tenant *gentianov1alpha1.Tenant) (alertLists, error) {
	var out alertLists
	if !export.CapturesTenantCore() {
		return out, nil
	}
	var err error
	if out.tenant, err = readAlertList(ctx, r.Client, gentianov1alpha1.AlertSubscriptionsTenantPrefix+tenant.Name); err != nil {
		return out, err
	}
	if r.Reconciler != nil && r.Reconciler.adoptsKernelRealm(tenant) {
		out.cluster, err = readAlertList(ctx, r.Client, gentianov1alpha1.AlertSubscriptionsClusterObject)
	}
	return out, err
}

// restoreAlertSubscriptions puts the bundle's lists back where the cluster
// holds none.
func (r *TenantRestoreReconciler) restoreAlertSubscriptions(ctx context.Context, tenant *gentianov1alpha1.Tenant, restore *gentianov1alpha1.TenantRestore) error {
	if err := putAlertList(ctx, r.Client, gentianov1alpha1.AlertSubscriptionsTenantPrefix+tenant.Name, tenant.Name, restore.Status.AlertSubscriptions); err != nil {
		return err
	}
	return putAlertList(ctx, r.Client, gentianov1alpha1.AlertSubscriptionsClusterObject, "", restore.Status.ClusterAlertSubscriptions)
}

// putAlertList creates the object of a list, with the list and a
// configuration that tells nobody. An object that is there stays as it is.
func putAlertList(ctx context.Context, c client.Client, name, tenant string, list []gentianov1alpha1.AlertSubscriber) error {
	if len(list) == 0 {
		return nil
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	obj := alertListObject(name)
	labels := map[string]string{gentianov1alpha1.AlertSubscriptionsLabel: "true"}
	if tenant != "" {
		labels[tenantLabel] = tenant
	}
	obj.SetLabels(labels)
	obj.SetAnnotations(map[string]string{gentianov1alpha1.AlertSubscribersAnnotation: string(raw)})
	// Nobody is told until the registrar has looked: one route, to a
	// receiver that does nothing.
	obj.Object["spec"] = map[string]any{
		"route":     map[string]any{"receiver": "nobody"},
		"receivers": []any{map[string]any{"name": "nobody"}},
	}
	err = c.Create(ctx, obj)
	if apierrors.IsAlreadyExists(err) || noAlertmanagerConfigs(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("put back who is mailed alerts (%s): %w", name, err)
	}
	return nil
}
