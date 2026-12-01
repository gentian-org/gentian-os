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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// fakeDesktop answers departures with status and keeps what it was sent.
type fakeDesktop struct {
	mu      sync.Mutex
	status  int
	hosts   []string
	paths   []string
	headers []string
	bodies  []string
}

func (f *fakeDesktop) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hosts = append(f.hosts, r.Host)
	f.paths = append(f.paths, r.URL.Path)
	f.headers = append(f.headers, r.Header.Get(signUpSignatureHeader))
	f.bodies = append(f.bodies, string(body))
	w.WriteHeader(f.status)
}

func desktopOf(t *gentianov1alpha1.Tenant) []client.Object {
	profile := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: DesktopProfileName}}
	profile.Spec.Provides = []gentianov1alpha1.ContractRef{{Name: desktopAPIContract, Protocol: "http",
		Endpoint: &gentianov1alpha1.ContractEndpoint{Service: "desktop-gentian-portal-api", Port: 8000}}}
	comp := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: DesktopComponentName, Namespace: t.NamespaceName()}}
	comp.Spec.ProfileRef.Name = DesktopProfileName
	return []client.Object{profile, comp}
}

func desktopDeparturesOf(t *testing.T, c client.Client, tenant string) map[string][]byte {
	t.Helper()
	s := &corev1.Secret{}
	err := c.Get(context.Background(), types.NamespacedName{Name: desktopDeparturesRecordName(tenant), Namespace: signUpRecordNamespace()}, s)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return s.Data
}

// A removed person is told to the desktop of the tenant once, signed with
// the tenant's key, also when the desktop was down at the time; a tenant
// without a desktop is not told and keeps nothing.
func TestARemovedPersonIsToldToTheDesktopOnce(t *testing.T) {
	ctx := context.Background()
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	bare := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "bare"}}
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).
		WithObjects(append(desktopOf(tenant), tenant, bare)...).Build()
	desktop := &fakeDesktop{status: http.StatusServiceUnavailable}
	srv := httptest.NewServer(desktop)
	defer srv.Close()
	now := time.Now()
	d := &DesktopDepartures{Client: c, HTTP: toServer(srv), Now: func() time.Time { return now }}

	// The desktop is down: the departure is kept, and the listener is not
	// failed for it.
	if err := d.PersonRemoved(ctx, keycloakRealmName(tenant), "u-1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := desktopDeparturesOf(t, c, "demo")["u-1"]; !ok {
		t.Fatal("a departure the desktop did not answer is not kept")
	}
	if err := d.Pass(ctx); err == nil {
		t.Fatal("a desktop that does not answer is not an error of the pass")
	}
	if len(desktopDeparturesOf(t, c, "demo")) != 1 {
		t.Fatal("a departure the desktop did not answer is forgotten")
	}

	// A tenant without a desktop is not told and keeps nothing.
	if err := d.PersonRemoved(ctx, keycloakRealmName(bare), "u-2"); err != nil {
		t.Fatal(err)
	}
	if len(desktopDeparturesOf(t, c, "bare")) != 0 {
		t.Fatal("a tenant without a desktop keeps a departure")
	}
	// Not an id the desktop keeps anything under.
	if err := d.PersonRemoved(ctx, keycloakRealmName(tenant), "../x"); err != nil {
		t.Fatal(err)
	}

	desktop.status = http.StatusNoContent
	if err := d.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(desktopDeparturesOf(t, c, "demo")) != 0 {
		t.Fatal("a departure the desktop answered is kept")
	}
	if err := d.Pass(ctx); err != nil {
		t.Fatal(err)
	}

	desktop.mu.Lock()
	defer desktop.mu.Unlock()
	// Two refused, one answered, and none after.
	if len(desktop.bodies) != 3 {
		t.Fatalf("the desktop was posted %d times, want 3", len(desktop.bodies))
	}
	last := len(desktop.bodies) - 1
	if desktop.bodies[last] != `{"sub":"u-1"}` {
		t.Fatalf("body %s", desktop.bodies[last])
	}
	if desktop.paths[last] != desktopDeparturesPath {
		t.Fatalf("path %s", desktop.paths[last])
	}
	if want := "desktop-gentian-portal-api." + tenant.NamespaceName() + ".svc.cluster.local:8000"; desktop.hosts[last] != want {
		t.Fatalf("host %s, want %s", desktop.hosts[last], want)
	}
	keySecret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: desktopDeparturesKeySecret, Namespace: tenant.NamespaceName()}, keySecret); err != nil {
		t.Fatal(err)
	}
	key := keySecret.Data[desktopDeparturesKeyField]
	parts := strings.SplitN(desktop.headers[last], ",", 2)
	ts := strings.TrimPrefix(parts[0], "t=")
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(ts + "." + desktop.bodies[last]))
	if len(parts) != 2 || parts[1] != "sig="+hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("signature %q does not verify with the tenant's key", desktop.headers[last])
	}
	// The bare tenant was handed no key either.
	if err := c.Get(ctx, types.NamespacedName{Name: desktopDeparturesKeySecret, Namespace: bare.NamespaceName()}, &corev1.Secret{}); client.IgnoreNotFound(err) != nil || err == nil {
		t.Fatal("a tenant without a desktop was handed a departures key")
	}
}

// A tenant's desktop is handed its key before anybody is removed, and the
// record of a desktop that is gone goes with it.
func TestTheDesktopsKeyIsWrittenAheadAndARecordWithoutDesktopGoes(t *testing.T) {
	ctx := context.Background()
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	objs := desktopOf(tenant)
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(append(objs, tenant)...).Build()
	desktop := &fakeDesktop{status: http.StatusServiceUnavailable}
	srv := httptest.NewServer(desktop)
	defer srv.Close()
	d := &DesktopDepartures{Client: c, HTTP: toServer(srv)}

	if err := d.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	keySecret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: desktopDeparturesKeySecret, Namespace: tenant.NamespaceName()}, keySecret); err != nil {
		t.Fatal(err)
	}
	if len(keySecret.Data[desktopDeparturesKeyField]) < 32 {
		t.Fatal("the key is too short")
	}

	if err := d.PersonRemoved(ctx, keycloakRealmName(tenant), "u-1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, objs[1]); err != nil {
		t.Fatal(err)
	}
	if err := d.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: desktopDeparturesRecordName("demo"), Namespace: signUpRecordNamespace()}, &corev1.Secret{}); client.IgnoreNotFound(err) != nil || err == nil {
		t.Fatal("the record of a tenant without a desktop is kept")
	}
}
