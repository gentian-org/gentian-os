/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/registrar"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// memoryAlerts keeps the lists in memory.
type memoryAlerts map[string][]registrar.AlertSubscription

func (m memoryAlerts) List(_ context.Context, scope string) ([]registrar.AlertSubscription, error) {
	return append([]registrar.AlertSubscription{}, m[scope]...), nil
}

func (m memoryAlerts) Replace(_ context.Context, scope string, list []registrar.AlertSubscription) error {
	if len(list) == 0 {
		delete(m, scope)
		return nil
	}
	m[scope] = append([]registrar.AlertSubscription{}, list...)
	return nil
}

func (m memoryAlerts) Scopes(context.Context) ([]string, error) {
	out := []string{}
	for scope := range m {
		out = append(out, scope)
	}
	return out, nil
}

func alertsHarness(t *testing.T, rights dt.Table) (*harness, *fakeIdentity, memoryAlerts) {
	t.Helper()
	f := newFakeIdentity("demo", "solo", "gentian")
	f.people = map[string]identity.Person{
		"u1": {ID: "u1", Email: "ada@demo.example", Name: "Ada", Enabled: true},
		"u2": {ID: "u2", Email: "bert@demo.example", Enabled: true},
		"u3": {ID: "u3", Email: "", Enabled: true},
		"u4": {ID: "u4", Email: "off@demo.example", Enabled: false},
		// The platform's administrator: the address is the login, and the
		// e-mail field is empty.
		"u5": {ID: "u5", Username: "admin@demo.example", Enabled: true},
	}
	tenants := fakeTenants{"demo": ownRealm("demo"), "platform": {Name: "platform", Realm: "gentian"}}
	h := startWithTenants(t, f, rights, tenants, newFakeMailboxes())
	store := memoryAlerts{}
	h.registrar.WithAlertSubscriptions(store)
	return h, f, store
}

// A person is put on a tenant's list only while they administer the tenant,
// and with the address their account has.
func TestOnlyWhoAdministersATenantIsToldOfItsAlerts(t *testing.T) {
	h, _, store := alertsHarness(t, dt.Table{
		"user:tom can_administer tenant:demo": true,
		"user:u1 can_administer tenant:demo":  true,
		"user:u5 can_administer tenant:demo":  true,
	})
	tok := h.token(t, "tenant-demo", "tom")
	post := func(action, body string) (int, map[string]any) {
		return h.do(t, http.MethodPost, "/v1/tenants/demo/actions/"+action, tok, body)
	}
	if status, answer := post("subscribe-alerts", `{"person":"u1","minSeverity":"critical"}`); status != http.StatusOK || answer["address"] != "ada@demo.example" {
		t.Fatalf("an administrator: %d %v", status, answer)
	}
	for body, want := range map[string]int{
		`{"person":"u2"}`:                       http.StatusForbidden,  // no right on the tenant
		`{"person":"u3"}`:                       http.StatusConflict,   // no address
		`{"person":"u4"}`:                       http.StatusConflict,   // switched off
		`{"person":"nobody"}`:                   http.StatusNotFound,   // no such account
		`{"person":"u1","minSeverity":"loud"}`:  http.StatusBadRequest, // no such severity
		`{"person":"u1","address":"x@evil.ex"}`: http.StatusBadRequest, // nobody types an address in
	} {
		if status, answer := post("subscribe-alerts", body); status != want {
			t.Errorf("%s: %d %v, want %d", body, status, answer, want)
		}
	}
	if status, answer := post("subscribe-alerts", `{"person":"u5"}`); status != http.StatusOK || answer["address"] != "admin@demo.example" {
		t.Errorf("an account whose login is its address and has no e-mail: %d %v", status, answer)
	}
	post("unsubscribe-alerts", `{"person":"u5"}`)
	if list := store["demo"]; len(list) != 1 || list[0].Person != "u1" || list[0].MinSeverity != "critical" || list[0].By == "" {
		t.Fatalf("the list holds %+v", list)
	}
	// Again changes the severity and adds nobody.
	post("subscribe-alerts", `{"person":"u1"}`)
	if list := store["demo"]; len(list) != 1 || list[0].MinSeverity != "warning" {
		t.Errorf("after a second time the list holds %+v", list)
	}
	if status, answer := h.do(t, http.MethodGet, "/v1/tenants/demo/alert-subscriptions", tok, ""); status != http.StatusOK || len(answer["subscriptions"].([]any)) != 1 {
		t.Errorf("the list as read: %d %v", status, answer)
	}
	if status, _ := post("unsubscribe-alerts", `{"person":"u1"}`); status != http.StatusOK || len(store["demo"]) != 0 {
		t.Errorf("taken off: %d, list %+v", status, store["demo"])
	}
	if status, _ := post("unsubscribe-alerts", `{"person":"u1"}`); status != http.StatusNotFound {
		t.Errorf("taken off twice: %d", status)
	}
	// Whoever does not administer the tenant writes no list.
	if status, _ := h.do(t, http.MethodPost, "/v1/tenants/demo/actions/subscribe-alerts", h.token(t, "tenant-demo", "u1x"), `{"person":"u1"}`); status != http.StatusForbidden {
		t.Errorf("a caller without the right: %d", status)
	}
}

// The cluster's list takes people of the platform tenant who may audit the
// cluster, a role holder named by realm among them.
func TestOnlyWhoMayAuditTheClusterIsToldOfItsAlerts(t *testing.T) {
	cluster := "cluster:" + dt.Cluster
	h, _, store := alertsHarness(t, dt.Table{
		"user:alice can_configure " + cluster:  true,
		"user:gentian/u1 can_audit " + cluster: true,
	})
	tok := h.token(t, "gentian", "alice")
	path := "/v1/clusters/" + dt.Cluster + "/actions/subscribe-alerts"
	if status, answer := h.do(t, http.MethodPost, path, tok, `{"person":"u1","minSeverity":"info"}`); status != http.StatusOK {
		t.Fatalf("an auditor: %d %v", status, answer)
	}
	if status, _ := h.do(t, http.MethodPost, path, tok, `{"person":"u2"}`); status != http.StatusForbidden {
		t.Errorf("somebody who may not audit: %d", status)
	}
	if list := store[""]; len(list) != 1 || list[0].Realm != "gentian" {
		t.Errorf("the cluster's list holds %+v", list)
	}
}

// The review takes off whoever lost the right or the account, follows a
// changed address, and removes the list of a tenant that is gone.
func TestTheReviewTakesOffWhoMayNoLongerBeTold(t *testing.T) {
	h, f, store := alertsHarness(t, dt.Table{"user:u1 can_administer tenant:demo": true})
	store["demo"] = []registrar.AlertSubscription{
		{Person: "u1", Address: "old@demo.example", MinSeverity: "warning"},
		{Person: "u2", Address: "bert@demo.example", MinSeverity: "warning"},   // no right
		{Person: "u4", Address: "off@demo.example", MinSeverity: "warning"},    // switched off
		{Person: "gone", Address: "gone@demo.example", MinSeverity: "warning"}, // no account
	}
	store["left"] = []registrar.AlertSubscription{{Person: "u1", Address: "ada@demo.example", MinSeverity: "info"}}
	_ = f
	h.registrar.ReviewAlertSubscriptions(context.Background())
	if list := store["demo"]; len(list) != 1 || list[0].Person != "u1" || list[0].Address != "ada@demo.example" {
		t.Errorf("after the review the list holds %+v", list)
	}
	if _, kept := store["left"]; kept {
		t.Error("the list of a tenant that is gone was kept")
	}
}

var alertmanagerConfig = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig"}

// A list is one labeled AlertmanagerConfig: a route for the tenant's alerts,
// and under it one for the critical ones, each person mailed separately.
// Warnings and info are mailed to nobody, whatever a person's minSeverity;
// an empty list is no object.
func TestAListIsRenderedForAlertmanager(t *testing.T) {
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(alertmanagerConfig, &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(alertmanagerConfig.GroupVersion().WithKind("AlertmanagerConfigList"), &unstructured.UnstructuredList{})
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	store := &registrar.ClusterAlertSubscriptions{Client: c, Namespace: "kernel-observability"}
	ctx := context.Background()
	list := []registrar.AlertSubscription{
		{Person: "u2", Address: "bert@demo.example", MinSeverity: "critical"},
		{Person: "u1", Address: "ada@demo.example", MinSeverity: "warning"},
	}
	if err := store.Replace(ctx, "demo", list); err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(alertmanagerConfig)
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kernel-observability", Name: "alerts-tenant-demo"}, obj); err != nil {
		t.Fatal(err)
	}
	if obj.GetLabels()[registrar.AlertSubscriptionsLabel] != "true" {
		t.Errorf("labels %v: the monitoring stack would not select it", obj.GetLabels())
	}
	matchers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "route", "matchers")
	if len(matchers) != 1 || matchers[0].(map[string]any)["name"] != "tenant" || matchers[0].(map[string]any)["value"] != "demo" {
		t.Errorf("the route matches %v, want the tenant's alerts", matchers)
	}
	told := map[string]string{}
	receivers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "receivers")
	for _, r := range receivers {
		rec := r.(map[string]any)
		var to []string
		mails, _ := rec["emailConfigs"].([]any)
		for _, m := range mails {
			to = append(to, m.(map[string]any)["to"].(string))
		}
		told[rec["name"].(string)] = strings.Join(to, ",")
	}
	if told["critical"] != "ada@demo.example,bert@demo.example" {
		t.Errorf("told %v", told)
	}
	for _, quiet := range []string{"warning", "info"} {
		if _, has := told[quiet]; has {
			t.Errorf("a receiver mails %s alerts: %v", quiet, told)
		}
	}
	routes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "route", "routes")
	if len(routes) != 1 {
		t.Errorf("routes %v, want the critical one alone", routes)
	}
	if got, err := store.List(ctx, "demo"); err != nil || len(got) != 2 {
		t.Errorf("read back %+v, %v", got, err)
	}
	if scopes, err := store.Scopes(ctx); err != nil || len(scopes) != 1 || scopes[0] != "demo" {
		t.Errorf("scopes %v, %v", scopes, err)
	}
	if err := store.Replace(ctx, "demo", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kernel-observability", Name: "alerts-tenant-demo"}, obj); err == nil {
		t.Error("an empty list left its object")
	}
	// The cluster's list matches every alert.
	if err := store.Replace(ctx, "", list[:1]); err != nil {
		t.Fatal(err)
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(alertmanagerConfig)
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kernel-observability", Name: "alerts-cluster"}, cluster); err != nil {
		t.Fatal(err)
	}
	if m, found, _ := unstructured.NestedSlice(cluster.Object, "spec", "route", "matchers"); found {
		t.Errorf("the cluster's route matches only %v", m)
	}
}
