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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/membership"
)

type fakeSignUpAccounts struct{ deleted []string }

func (f *fakeSignUpAccounts) DeleteUser(_ context.Context, realm, id string) error {
	f.deleted = append(f.deleted, realm+"/"+id)
	return nil
}

type recordedDepartures struct{ removed []string }

func (d *recordedDepartures) PersonRemoved(_ context.Context, realm, sub string) error {
	d.removed = append(d.removed, realm+"/"+sub)
	return nil
}

func demoTenant(at string) *gentianov1alpha1.Tenant {
	t := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	t.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Enabled: true, Positions: []string{"user"},
		Expiry: &gentianov1alpha1.TenantSignUpExpiry{At: at}}
	t.Spec.Organization = &gentianov1alpha1.TenantOrganization{TimeZone: "Europe/Zurich"}
	return t
}

func signUpRecord(t *testing.T, c client.Client, tenant string) map[string][]byte {
	t.Helper()
	s := &corev1.Secret{}
	err := c.Get(context.Background(), types.NamespacedName{Name: signUpRecordName(tenant), Namespace: signUpRecordNamespace()}, s)
	if client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	return s.Data
}

// The removal is due at the tenant's time of day in its time zone, 03:00
// when it names none, and the first one after the last run.
func TestTheExpiryIsDueAtTheTenantsTimeOfDay(t *testing.T) {
	zurich, _ := time.LoadLocation("Europe/Zurich")
	tenant := demoTenant("")
	since := time.Date(2026, 11, 30, 12, 0, 0, 0, zurich)
	if got, want := tenant.SignUpExpiryAfter(since), time.Date(2026, 12, 1, 3, 0, 0, 0, zurich); !got.Equal(want) {
		t.Errorf("after noon: due %v, want %v", got, want)
	}
	early := time.Date(2026, 11, 30, 2, 0, 0, 0, zurich)
	if got, want := tenant.SignUpExpiryAfter(early), time.Date(2026, 11, 30, 3, 0, 0, 0, zurich); !got.Equal(want) {
		t.Errorf("before three: due %v, want %v", got, want)
	}
	tenant.Spec.SignUp.Expiry.At = "23:30"
	tenant.Spec.Organization = nil
	if got, want := tenant.SignUpExpiryAfter(since), time.Date(2026, 11, 30, 23, 30, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("no time zone: due %v, want %v", got, want)
	}
	tenant.Spec.SignUp.Enabled = false
	if !tenant.SignUpExpiryAfter(since).IsZero() {
		t.Error("a tenant whose sign-up is closed has a removal due")
	}
}

// A registration is noted in the tenant's record, and a removal of the
// account takes it out again.
func TestARegistrationIsRecordedAndARemovalForgotten(t *testing.T) {
	ctx := context.Background()
	store := newFakeRights(declaredPositions("demo", "user")...)
	a := arrivalsFor(t, store, demoTenant(""))
	if err := a.PersonRegistered(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	if err := a.PersonRegistered(ctx, "demo", "u-2"); err != nil {
		t.Fatal(err)
	}
	if got := signUpRecord(t, a.Client, "demo"); len(got) != 2 || got["u-1"] == nil || got["u-2"] == nil {
		t.Fatalf("record = %v, want u-1 and u-2", got)
	}
	if err := a.PersonRemoved(ctx, "demo", "u-1"); err != nil {
		t.Fatal(err)
	}
	if got := signUpRecord(t, a.Client, "demo"); len(got) != 1 || got["u-2"] == nil {
		t.Fatalf("record after removal = %v, want u-2 alone", got)
	}
}

// The first pass only notes when it began; the run at the time of day
// removes every recorded account except one an administrator has since
// made an administrator, tells the departures, and empties the record. An
// account never recorded -- invited, or come through a provider -- is not
// touched.
func TestTheNightlyRunRemovesTheRecordedAccounts(t *testing.T) {
	ctx := context.Background()
	zurich, _ := time.LoadLocation("Europe/Zurich")
	tenant := demoTenant("03:00")
	store := newFakeRights(declaredPositions("demo", "user", "tenant-administrator")...)
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(tenant).WithStatusSubresource(tenant).Build()
	for _, sub := range []string{"visitor-1", "visitor-2", "promoted"} {
		if err := recordSignUp(ctx, c, "demo", sub, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := authz.Give(ctx, store, "demo", "promoted", authz.Assignment{Position: authz.PositionTenantAdministrator}); err != nil {
		t.Fatal(err)
	}
	accounts := &fakeSignUpAccounts{}
	departed := &recordedDepartures{}
	recorder := record.NewFakeRecorder(4)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, zurich)
	e := &SignUpExpiry{Client: c, Rights: store, Recorder: recorder, Departures: departedList(departed),
		Accounts: func(context.Context) (signUpAccounts, error) { return accounts, nil },
		Now:      func() time.Time { return now }}

	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(accounts.deleted) != 0 {
		t.Fatalf("the first pass removed %v", accounts.deleted)
	}
	now = time.Date(2026, 12, 1, 2, 59, 0, 0, zurich)
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(accounts.deleted) != 0 {
		t.Fatalf("a pass before the time removed %v", accounts.deleted)
	}
	now = time.Date(2026, 12, 1, 3, 0, 30, 0, zurich)
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	want := []string{"demo/visitor-1", "demo/visitor-2"}
	if !slices.Equal(accounts.deleted, want) || !slices.Equal(departed.removed, want) {
		t.Fatalf("deleted %v, departures told %v; want %v", accounts.deleted, departed.removed, want)
	}
	if got := signUpRecord(t, c, "demo"); len(got) != 0 {
		t.Errorf("record after the run = %v, want empty", got)
	}
	got := &gentianov1alpha1.Tenant{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(tenant), got); err != nil {
		t.Fatal(err)
	}
	if s := got.Status.SignUp; s == nil || s.Removed != 2 || !s.LastExpiry.Time.Equal(now) {
		t.Errorf("status = %+v, want 2 removed at %v", s, now)
	}
	if ev := <-recorder.Events; ev != "Normal SignUpExpiry Removed 2 signed-up account(s)" {
		t.Errorf("event = %q", ev)
	}

	// The same night again removes nothing more.
	accounts.deleted = nil
	now = now.Add(30 * time.Minute)
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if len(accounts.deleted) != 0 {
		t.Errorf("a second pass the same night removed %v", accounts.deleted)
	}
}

func departedList(d *recordedDepartures) []membership.Departures {
	return []membership.Departures{d}
}

// A scheduled export of a tenant with an expiry is skipped; one a person
// asks for is taken.
func TestAScheduledExportOfATenantWithAnExpiryIsSkipped(t *testing.T) {
	s := quiesceScheme(t)
	ctx := context.Background()
	tenant := demoTenant("")
	scheduled := &gentianov1alpha1.TenantExport{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: "tenant-demo",
		Finalizers: []string{exportFinalizer},
		Labels:     map[string]string{gentianov1alpha1.TenantExportScheduleLabel: "nightly"}}}
	asked := &gentianov1alpha1.TenantExport{ObjectMeta: metav1.ObjectMeta{Name: "by-hand", Namespace: "tenant-demo",
		Finalizers: []string{exportFinalizer}}}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant, scheduled, asked).
		WithStatusSubresource(scheduled, asked).Build()
	r := &TenantExportReconciler{Client: c, Scheme: s, Reconciler: &TenantReconciler{Client: c, Scheme: s}}

	for _, e := range []*gentianov1alpha1.TenantExport{scheduled, asked} {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e)}); err != nil {
			t.Fatal(err)
		}
	}
	got := &gentianov1alpha1.TenantExport{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(scheduled), got); err != nil {
		t.Fatal(err)
	}
	cond := apimeta.FindStatusCondition(got.Status.Conditions, conditionExportComplete)
	if got.Status.Phase != gentianov1alpha1.TenantExportPhaseSkipped || cond == nil || cond.Reason != reasonSignUpExpiry {
		t.Fatalf("scheduled export: status = %+v, want skipped for the expiry", got.Status)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(asked), got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase == gentianov1alpha1.TenantExportPhaseSkipped {
		t.Fatal("an export a person asked for is skipped")
	}
}
