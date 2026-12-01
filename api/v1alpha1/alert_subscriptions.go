/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// Who is mailed which alerts is kept in AlertmanagerConfig objects in the
// observability namespace: one per tenant and one for the cluster. The
// registrar writes them; an export reads a tenant's list into its bundle and
// a restore puts it back for the registrar to look at.
const (
	// AlertSubscriptionsLabel is what the monitoring stack selects the
	// objects by.
	AlertSubscriptionsLabel = "gentianos.io/alert-subscriptions"
	// AlertSubscribersAnnotation holds an object's list, as the JSON of
	// []AlertSubscriber. What Alertmanager reads is rendered from it.
	AlertSubscribersAnnotation = "gentianos.io/alert-subscribers"
	// AlertSubscriptionsClusterObject is the cluster's list, and a
	// tenant's is AlertSubscriptionsTenantPrefix and its name.
	AlertSubscriptionsClusterObject = "alerts-cluster"
	AlertSubscriptionsTenantPrefix  = "alerts-tenant-"
)

// AlertSubscriber is one person on a list.
type AlertSubscriber struct {
	// Person is the account's id in its realm, Realm the realm.
	Person string `json:"person"`
	// +optional
	Realm string `json:"realm,omitempty"`
	// Address is where the mail goes: the account's address, as read at the
	// identity provider when the person was put on the list or last looked
	// at.
	Address string `json:"address"`
	// +optional
	Name string `json:"name,omitempty"`
	// MinSeverity is the least urgent severity the person is told of:
	// critical, warning or info.
	MinSeverity string `json:"minSeverity"`
	// By put the person on the list, At when.
	// +optional
	By string `json:"by,omitempty"`
	// +optional
	At *metav1.Time `json:"at,omitempty"`
}
