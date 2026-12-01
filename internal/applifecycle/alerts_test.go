/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// alertsService is a service over a cluster that holds objects.
func alertsService(t *testing.T, url string, objects ...client.Object) *Service {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return &Service{client: c, opts: Options{AlertmanagerURL: url}}
}

func alertmanagerServiceObject() *corev1.Service {
	return &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: alertmanagerService, Namespace: "kernel-observability"}}
}

// A cluster without monitoring says so, and asks nobody.
func TestAlertsWithoutMonitoringSaySo(t *testing.T) {
	s := alertsService(t, "http://127.0.0.1:1")
	view, err := s.Alerts(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if view.Monitoring || view.Alerts == nil || len(view.Alerts) != 0 {
		t.Errorf("got %+v, want monitoring false and an empty list", view)
	}
}

// What fires is answered most urgent first, without the stack's own
// signals, and a tenant's read asks for that tenant's alone.
func TestAlertsAreReadFromAlertmanager(t *testing.T) {
	var asked string
	am := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RawQuery
		if r.URL.Path != "/api/v2/alerts" {
			t.Errorf("asked %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`[
		 {"labels":{"alertname":"Watchdog","severity":"none"},"annotations":{},"startsAt":"2026-01-01T00:00:00Z"},
		 {"labels":{"alertname":"TenantExportFailed","severity":"warning","tenant":"demo"},
		  "annotations":{"summary":"s","description":"d","runbook_url":"https://docs.example/a"},"startsAt":"2026-01-02T00:00:00Z"},
		 {"labels":{"alertname":"TenantBackupMissed","severity":"critical","tenant":"demo"},"annotations":{},"startsAt":"2026-01-03T00:00:00Z"}]`))
	}))
	defer am.Close()
	s := alertsService(t, am.URL, alertmanagerServiceObject())

	view, err := s.Alerts(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !view.Monitoring || len(view.Alerts) != 2 {
		t.Fatalf("got %+v", view)
	}
	if view.Alerts[0].Name != "TenantBackupMissed" || view.Alerts[1].RunbookURL != "https://docs.example/a" {
		t.Errorf("order or fields: %+v", view.Alerts)
	}
	for _, want := range []string{"active=true", "silenced=false", "inhibited=false", "filter=tenant%3D%22demo%22"} {
		if !strings.Contains(asked, want) {
			t.Errorf("asked %q, without %s", asked, want)
		}
	}
	if _, err := s.Alerts(context.Background(), `x"} or {a="`); !errors.Is(err, ErrAlertTenant) {
		t.Errorf("a name that is no tenant's: %v", err)
	}
}
