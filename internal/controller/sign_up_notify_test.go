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
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/authz"
	"github.com/gentian-org/gentian-os/internal/membership"
)

type fakeSignUpUsers map[string]authz.KeycloakUser

func (f fakeSignUpUsers) User(_ context.Context, _, id string) (authz.KeycloakUser, bool, error) {
	u, ok := f[id]
	return u, ok, nil
}

// component is a fake component that takes sign-ups: it answers with
// status, and keeps what it was sent and how it was signed.
type component struct {
	mu       sync.Mutex
	status   int
	received []signUpNotice
	headers  []string
	bodies   [][]byte
}

func (c *component) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.URL.Path != "/sign-ups" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var n signUpNotice
	_ = json.Unmarshal(body, &n)
	c.received = append(c.received, n)
	c.headers = append(c.headers, r.Header.Get(signUpSignatureHeader))
	c.bodies = append(c.bodies, body)
	w.WriteHeader(c.status)
}

// toServer sends every request to srv, whatever host it names: the
// component's in-cluster address stands for the test server.
func toServer(srv *httptest.Server) *http.Client {
	u, _ := url.Parse(srv.URL)
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = u.Scheme, u.Host
		return http.DefaultTransport.RoundTrip(r)
	})}
}

func notifyingTenant() *gentianov1alpha1.Tenant {
	t := demoTenant("03:00")
	t.Spec.SignUp.Notify = &gentianov1alpha1.TenantSignUpNotify{Component: "leads"}
	return t
}

func leadsComponent(t *gentianov1alpha1.Tenant, declares bool) []client.Object {
	profile := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "leads-ee"}}
	if declares {
		profile.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
			SignUps: &gentianov1alpha1.SignUpsRequirement{Service: "leads", Port: 8080, Path: "/sign-ups"}}}
	}
	comp := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "leads", Namespace: t.NamespaceName()}}
	comp.Spec.ProfileRef.Name = "leads-ee"
	return []client.Object{profile, comp}
}

// A confirmed sign-up is kept with its address and consents, posted to the
// component signed with the component's own key, retried while the
// component refuses, and posted once.
func TestAConfirmedSignUpIsToldToTheComponentOnce(t *testing.T) {
	ctx := context.Background()
	tenant := notifyingTenant()
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(append(leadsComponent(tenant, true), tenant)...).
		WithStatusSubresource(tenant).Build()
	store := newFakeRights(declaredPositions("demo", "user")...)
	users := fakeSignUpUsers{"u-1": {ID: "u-1", Email: "visitor@example.test",
		Attributes: map[string][]string{"gentianConsent.contact": {"2026-12@2026-12-01T10:00:00Z"}, "other": {"x"}}}}
	a := &RealmArrivals{Client: c, Rights: store, Users: func(context.Context) (signUpUsers, error) { return users, nil }}

	if err := a.PersonRegistered(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.PersonRegistered(ctx, "demo", "u-2"); err != nil {
		t.Fatal(err)
	}
	if err := a.PersonConfirmed(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	// An invited person confirming an address is nobody's sign-up.
	if err := a.PersonConfirmed(ctx, "demo", "invited"); err != nil {
		t.Fatal(err)
	}

	comp := &component{status: http.StatusServiceUnavailable}
	srv := httptest.NewServer(comp)
	defer srv.Close()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	e := &SignUpExpiry{Client: c, Rights: store, Recorder: record.NewFakeRecorder(8), HTTP: toServer(srv),
		Accounts: func(context.Context) (signUpAccounts, error) { return &fakeSignUpAccounts{}, nil },
		Now:      func() time.Time { return now }}

	// The component is down: told again on the next pass.
	if err := e.Pass(ctx); err == nil {
		t.Fatal("a refused delivery is not an error of the pass")
	}
	comp.status = http.StatusNoContent
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(comp.received) != 2 {
		t.Fatalf("the component was posted %d times, want 2 (one refused, one taken)", len(comp.received))
	}
	got := comp.received[1]
	if got.ID != "demo/u-1" || got.Email != "visitor@example.test" || got.Account != "u-1" ||
		len(got.Consents) != 1 || got.Consents[0] != (signUpConsent{ID: "contact", Version: "2026-12", At: "2026-12-01T10:00:00Z"}) {
		t.Fatalf("notice = %+v", got)
	}

	// Signed with the key in the component's Secret.
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: "sign-ups-leads", Namespace: tenant.NamespaceName()}, secret); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, secret.Data[signUpKeyField])
	ts := strconv.FormatInt(now.Unix(), 10)
	mac.Write([]byte(ts + "."))
	mac.Write(comp.bodies[1])
	if want := "t=" + ts + ",sig=" + hex.EncodeToString(mac.Sum(nil)); comp.headers[1] != want {
		t.Errorf("signature = %q, want %q", comp.headers[1], want)
	}
}

// The nightly run removes a confirmed account the component has not been
// told of yet; its entry stays until the component answers, then goes.
func TestARemovedSignUpIsStillTold(t *testing.T) {
	ctx := context.Background()
	tenant := notifyingTenant()
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(append(leadsComponent(tenant, true), tenant)...).
		WithStatusSubresource(tenant).Build()
	users := fakeSignUpUsers{"u-1": {ID: "u-1", Email: "late@example.test"}}
	a := &RealmArrivals{Client: c, Rights: newFakeRights(declaredPositions("demo", "user")...),
		Users: func(context.Context) (signUpUsers, error) { return users, nil }}
	if err := a.PersonRegistered(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.PersonConfirmed(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	// The realm says the account is gone before the component was told.
	if err := a.PersonRemoved(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	entry := readSignUpEntry(signUpsOf(t, c, "demo")["u-1"])
	if !entry.Removed || !entry.pending() {
		t.Fatalf("entry after removal = %+v, want removed and still to be told", entry)
	}
	comp := &component{status: http.StatusOK}
	srv := httptest.NewServer(comp)
	defer srv.Close()
	e := &SignUpExpiry{Client: c, Recorder: record.NewFakeRecorder(8), HTTP: toServer(srv),
		Accounts: func(context.Context) (signUpAccounts, error) { return &fakeSignUpAccounts{}, nil }}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(comp.received) != 1 || comp.received[0].Email != "late@example.test" {
		t.Fatalf("received %+v", comp.received)
	}
	if got := signUpsOf(t, c, "demo"); len(got) != 0 {
		t.Errorf("record after delivery = %v, want empty", got)
	}
}

// A component whose profile does not declare the calls is told nothing,
// and the tenant says why.
func TestAComponentThatDoesNotDeclareSignUpsIsToldNothing(t *testing.T) {
	ctx := context.Background()
	tenant := notifyingTenant()
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(append(leadsComponent(tenant, false), tenant)...).
		WithStatusSubresource(tenant).Build()
	a := &RealmArrivals{Client: c, Rights: newFakeRights(declaredPositions("demo", "user")...),
		Users: func(context.Context) (signUpUsers, error) {
			return fakeSignUpUsers{"u-1": {ID: "u-1", Email: "x@example.test"}}, nil
		}}
	if err := a.PersonRegistered(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.PersonConfirmed(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	comp := &component{status: http.StatusOK}
	srv := httptest.NewServer(comp)
	defer srv.Close()
	recorder := record.NewFakeRecorder(8)
	e := &SignUpExpiry{Client: c, Recorder: recorder, HTTP: toServer(srv)}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(comp.received) != 0 {
		t.Fatalf("a component that does not declare the calls was told %v", comp.received)
	}
	if ev := <-recorder.Events; !strings.Contains(ev, "does not declare requires.services.signUps") {
		t.Errorf("event = %q", ev)
	}
}

var _ membership.Confirmations = (*RealmArrivals)(nil)
