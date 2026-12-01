/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Who is mailed which alerts.
//
// Alertmanager is the platform's one notifier, and whom it tells is its own
// configuration: AlertmanagerConfig objects in the observability namespace,
// which the monitoring stack reads when they carry the label below. One per
// tenant and one for the cluster. An empty list tells nobody, and there is no
// default: a list is filled by somebody who administers the tenant, or
// configures the cluster, one person at a time.
//
// The registrar writes these objects because they are about people -- an
// address, and whether its holder may still be told -- and it is where a
// person's rights are asked and a person is removed. Like everything else
// about people they are not in git. A person is on a list by account, and
// the address written for Alertmanager is the account's own, read at the
// identity provider; nobody types an address in.
//
// Each object keeps its list twice: as the annotation below, which is what
// this file reads and writes, and as the routes and receivers rendered from
// it, which is what Alertmanager reads. The rendering is a function of the
// list and is written with it in one update.

const (
	// AlertSubscriptionsLabel is what the monitoring stack selects on
	// (alertmanagerConfigSelector in the Cluster Composition).
	AlertSubscriptionsLabel = "gentianos.io/alert-subscriptions"
	// alertSubscribersAnnotation holds the list, as JSON.
	alertSubscribersAnnotation = "gentianos.io/alert-subscribers"
	alertTenantLabel           = "gentianos.io/tenant"
	// clusterAlertsObject is the cluster's list; a tenant's is
	// tenantAlertsPrefix and its name.
	clusterAlertsObject = "alerts-cluster"
	tenantAlertsPrefix  = "alerts-tenant-"
)

var alertmanagerConfigGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig"}

// alertSeverities are the platform's severities, most urgent first. A person
// is told of the one they name and of every one more urgent.
var alertSeverities = []string{"critical", "warning", "info"}

// AlertSubscription is one person on a list.
type AlertSubscription struct {
	// Person is the account's id in its realm, Realm the realm.
	Person string `json:"person"`
	Realm  string `json:"realm"`
	// Address is where the mail goes: the account's address, as read at the
	// identity provider when the person was put on the list or last looked
	// at.
	Address string `json:"address"`
	Name    string `json:"name,omitempty"`
	// MinSeverity is the least urgent severity the person is told of.
	MinSeverity string `json:"minSeverity"`
	// By put the person on the list, At when.
	By string    `json:"by,omitempty"`
	At time.Time `json:"at"`
}

// ErrNoMonitoring is a cluster that runs no monitoring stack: there is no
// Alertmanager to configure and no kind to write.
var ErrNoMonitoring = errors.New("this cluster runs no monitoring")

// AlertSubscriptions is where the lists are kept. scope is a tenant's name,
// or "" for the cluster's list.
type AlertSubscriptions interface {
	List(ctx context.Context, scope string) ([]AlertSubscription, error)
	// Replace writes scope's list; an empty one removes the object.
	Replace(ctx context.Context, scope string, list []AlertSubscription) error
	// Scopes are the scopes that have a list.
	Scopes(ctx context.Context) ([]string, error)
}

// ClusterAlertSubscriptions keeps the lists as AlertmanagerConfig objects in
// Namespace, the observability namespace.
type ClusterAlertSubscriptions struct {
	Client    client.Client
	Namespace string
}

func alertsObjectName(scope string) string {
	if scope == "" {
		return clusterAlertsObject
	}
	return tenantAlertsPrefix + scope
}

func noMonitoring(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err) && strings.Contains(err.Error(), "the server could not find the requested resource")
}

func (c *ClusterAlertSubscriptions) get(ctx context.Context, scope string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(alertmanagerConfigGVK)
	err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: alertsObjectName(scope)}, obj)
	switch {
	case noMonitoring(err):
		return nil, ErrNoMonitoring
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("reading the alert subscriptions: %w", err)
	}
	return obj, nil
}

func subscribersOf(obj *unstructured.Unstructured) ([]AlertSubscription, error) {
	list := []AlertSubscription{}
	raw := obj.GetAnnotations()[alertSubscribersAnnotation]
	if raw == "" {
		return list, nil
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("the alert subscriptions of %s cannot be read: %w", obj.GetName(), err)
	}
	return list, nil
}

// List reads scope's list, by address.
func (c *ClusterAlertSubscriptions) List(ctx context.Context, scope string) ([]AlertSubscription, error) {
	obj, err := c.get(ctx, scope)
	if err != nil || obj == nil {
		return []AlertSubscription{}, err
	}
	return subscribersOf(obj)
}

// Replace writes scope's list and what Alertmanager reads of it.
func (c *ClusterAlertSubscriptions) Replace(ctx context.Context, scope string, list []AlertSubscription) error {
	obj, err := c.get(ctx, scope)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		if obj == nil {
			return nil
		}
		return client.IgnoreNotFound(c.Client.Delete(ctx, obj))
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Address < list[j].Address })
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	create := obj == nil
	if create {
		obj = &unstructured.Unstructured{}
		obj.SetGroupVersionKind(alertmanagerConfigGVK)
		obj.SetNamespace(c.Namespace)
		obj.SetName(alertsObjectName(scope))
	}
	labels := map[string]string{AlertSubscriptionsLabel: "true"}
	if scope != "" {
		labels[alertTenantLabel] = scope
	}
	obj.SetLabels(labels)
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[alertSubscribersAnnotation] = string(raw)
	obj.SetAnnotations(annotations)
	obj.Object["spec"] = alertmanagerConfigSpec(scope, list)
	if create {
		err = c.Client.Create(ctx, obj)
	} else {
		err = c.Client.Update(ctx, obj)
	}
	if noMonitoring(err) {
		return ErrNoMonitoring
	}
	if err != nil {
		return fmt.Errorf("writing the alert subscriptions: %w", err)
	}
	return nil
}

// Scopes lists the scopes that have an object.
func (c *ClusterAlertSubscriptions) Scopes(ctx context.Context) ([]string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(alertmanagerConfigGVK)
	err := c.Client.List(ctx, list, client.InNamespace(c.Namespace), client.MatchingLabels{AlertSubscriptionsLabel: "true"})
	if noMonitoring(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing the alert subscriptions: %w", err)
	}
	scopes := []string{}
	for i := range list.Items {
		switch name := list.Items[i].GetName(); {
		case name == clusterAlertsObject:
			scopes = append(scopes, "")
		case strings.HasPrefix(name, tenantAlertsPrefix):
			scopes = append(scopes, strings.TrimPrefix(name, tenantAlertsPrefix))
		}
	}
	return scopes, nil
}

// alertmanagerConfigSpec renders a list for Alertmanager: one route per
// severity somebody is told of, to a receiver that mails each of them
// separately, so that no person's mail names another's address.
//
// A tenant's object matches the alerts labeled with the tenant. The
// cluster's matches every alert, the tenants' among them: whoever may audit
// the cluster reads every tenant's alerts too.
func alertmanagerConfigSpec(scope string, list []AlertSubscription) map[string]any {
	const nobody = "nobody"
	receivers := []any{map[string]any{"name": nobody}}
	routes := []any{}
	for rank, severity := range alertSeverities {
		mails := []any{}
		for _, sub := range list {
			if severityRank(sub.MinSeverity) >= rank {
				mails = append(mails, map[string]any{"to": sub.Address, "sendResolved": true})
			}
		}
		if len(mails) == 0 {
			continue
		}
		receivers = append(receivers, map[string]any{"name": severity, "emailConfigs": mails})
		routes = append(routes, map[string]any{
			"receiver": severity,
			"matchers": []any{map[string]any{"name": "severity", "matchType": "=", "value": severity}},
		})
	}
	route := map[string]any{
		"receiver": nobody,
		"groupBy":  []any{"alertname", "tenant"},
		"routes":   routes,
	}
	if scope != "" {
		route["matchers"] = []any{map[string]any{"name": "tenant", "matchType": "=", "value": scope}}
	}
	return map[string]any{"route": route, "receivers": receivers}
}

// severityRank is a severity's place in alertSeverities, or -1.
func severityRank(severity string) int {
	for i, s := range alertSeverities {
		if s == severity {
			return i
		}
	}
	return -1
}
