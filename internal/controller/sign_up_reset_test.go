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
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/gentian-org/gentian-os/api/bundle"
	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func savedExport(name string, created time.Time, phase gentianov1alpha1.TenantExportPhase) *gentianov1alpha1.TenantExport {
	x := &gentianov1alpha1.TenantExport{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-demo",
		CreationTimestamp: metav1.NewTime(created),
		Labels:            map[string]string{gentianov1alpha1.TenantExportSavedStateLabel: "true"}}}
	x.Status.Phase = phase
	return x
}

// The nightly run, after removing the visitors, starts a data-only restore
// of the newest saved state that is Ready; without one it says so and
// restores nothing.
func TestTheNightlyRunPutsTheDataBackToTheSavedState(t *testing.T) {
	ctx := context.Background()
	zurich, _ := time.LoadLocation("Europe/Zurich")
	tenant := demoTenant("03:00")
	last := metav1.NewTime(time.Date(2026, 11, 30, 12, 0, 0, 0, zurich))
	tenant.Status.SignUp = &gentianov1alpha1.TenantSignUpStatus{LastExpiry: &last}
	day := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	older := savedExport("saved-state-old", day, gentianov1alpha1.TenantExportPhaseReady)
	newest := savedExport("saved-state-new", day.Add(48*time.Hour), gentianov1alpha1.TenantExportPhaseReady)
	running := savedExport("saved-state-running", day.Add(96*time.Hour), gentianov1alpha1.TenantExportPhaseRunning)
	unmarked := &gentianov1alpha1.TenantExport{ObjectMeta: metav1.ObjectMeta{Name: "manual-later", Namespace: "tenant-demo",
		CreationTimestamp: metav1.NewTime(day.Add(120 * time.Hour))}}
	unmarked.Status.Phase = gentianov1alpha1.TenantExportPhaseReady
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).
		WithObjects(tenant, older, newest, running, unmarked).WithStatusSubresource(tenant, older, newest, running, unmarked).Build()
	recorder := record.NewFakeRecorder(8)
	now := time.Date(2026, 12, 1, 3, 0, 30, 0, zurich)
	e := &SignUpExpiry{Client: c, Recorder: recorder, Now: func() time.Time { return now },
		Accounts: func(context.Context) (signUpAccounts, error) { return &fakeSignUpAccounts{}, nil }}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	restores := &gentianov1alpha1.TenantRestoreList{}
	if err := c.List(ctx, restores, client.InNamespace("tenant-demo")); err != nil {
		t.Fatal(err)
	}
	if len(restores.Items) != 1 {
		t.Fatalf("restores = %d, want 1", len(restores.Items))
	}
	r := restores.Items[0]
	if r.Spec.ExportRef != "saved-state-new" || !r.Spec.DataOnly || r.Spec.ConfirmTenant != "demo" || r.Labels[signUpResetLabel] != "true" ||
		r.Spec.Decryption == nil || r.Spec.Decryption.IdentitySecretRef == nil || r.Spec.Decryption.IdentitySecretRef.Name != savedStateKeySecret {
		t.Fatalf("restore = %+v", r)
	}

	// Without a saved state: said, and nothing restored.
	for _, x := range []*gentianov1alpha1.TenantExport{older, newest} {
		if err := c.Delete(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	got := &gentianov1alpha1.Tenant{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(tenant), got); err != nil {
		t.Fatal(err)
	}
	now = now.Add(24 * time.Hour)
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.List(ctx, restores, client.InNamespace("tenant-demo")); err != nil {
		t.Fatal(err)
	}
	if len(restores.Items) != 1 {
		t.Fatalf("a run without a saved state started a restore: %d", len(restores.Items))
	}
	saidNone := false
	for len(recorder.Events) > 0 {
		if ev := <-recorder.Events; strings.Contains(ev, "No saved state") {
			saidNone = true
		}
	}
	if !saidNone {
		t.Error("a run without a saved state does not say so")
	}
}

// Data only leaves the realm, the rights and the mailboxes as they are and
// puts back the desktop's database.
func TestADataOnlyRestoreLeavesTheRealmRightsAndMailboxes(t *testing.T) {
	plan := &restorePlan{
		tenantWide: []gentianov1alpha1.BundleArtefact{
			{Kind: bundle.ArtefactPostgres, Name: "shell"},
			{Kind: bundle.ArtefactIdentity, Name: "demo"},
			{Kind: bundle.ArtefactMailboxes, Name: "demo.example"},
		},
		rights:            &gentianov1alpha1.RestoreRights{},
		archivedMailboxes: []gentianov1alpha1.RestoredArchive{{}},
	}
	got := dataOnly(plan)
	if len(got.tenantWide) != 1 || got.tenantWide[0].Kind != bundle.ArtefactPostgres || got.rights != nil || got.archivedMailboxes != nil {
		t.Fatalf("plan = %+v", got)
	}
}

// A saved state is encrypted to the tenant's own saved-state key, made the
// first time and the same every time after; an export a person gave
// recipients to keeps them.
func TestASavedStateIsEncryptedToTheTenantsOwnKey(t *testing.T) {
	s := quiesceScheme(t)
	ctx := context.Background()
	tenant := demoTenant("")
	first := savedExport("saved-state-1", time.Now(), "")
	second := savedExport("saved-state-2", time.Now(), "")
	given := savedExport("saved-state-given", time.Now(), "")
	given.Spec.Encryption = &gentianov1alpha1.ExportEncryption{Mode: gentianov1alpha1.ExportEncryptionRecipient, Recipients: []string{"age1given"}}
	for _, x := range []*gentianov1alpha1.TenantExport{first, second, given} {
		x.Finalizers = []string{exportFinalizer}
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(tenant, first, second, given).
		WithStatusSubresource(first, second, given).Build()
	r := &TenantExportReconciler{Client: c, Scheme: s, Reconciler: &TenantReconciler{Client: c, Scheme: s}}
	recipients := map[string]string{}
	for _, x := range []*gentianov1alpha1.TenantExport{first, second, given} {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(x)}); err != nil {
			t.Fatal(err)
		}
		got := &gentianov1alpha1.TenantExport{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(x), got); err != nil {
			t.Fatal(err)
		}
		if got.Spec.Encryption == nil || len(got.Spec.Encryption.Recipients) != 1 {
			t.Fatalf("%s: encryption = %+v", x.Name, got.Spec.Encryption)
		}
		recipients[x.Name] = got.Spec.Encryption.Recipients[0]
	}
	key := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: savedStateKeySecret, Namespace: "tenant-demo"}, key); err != nil {
		t.Fatal(err)
	}
	want := string(key.Data["recipient"])
	if !strings.HasPrefix(want, "age1") || !strings.HasPrefix(string(key.Data["identity"]), "AGE-SECRET-KEY-1") {
		t.Fatalf("key = %v", key.Data)
	}
	if recipients["saved-state-1"] != want || recipients["saved-state-2"] != want || recipients["saved-state-given"] != "age1given" {
		t.Fatalf("recipients = %v, want %s for the first two", recipients, want)
	}
}

// The component told of sign-ups keeps its data: the nightly restore names
// every other installed app of the saved state, and leaves out one the
// tenant no longer has installed.
func TestTheNightlyRestoreLeavesTheSignUpComponentOut(t *testing.T) {
	ctx := context.Background()
	tenant := demoTenant("03:00")
	tenant.Spec.SignUp.Notify = &gentianov1alpha1.TenantSignUpNotify{Component: "leads"}
	tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "wiki"}, {Profile: "notes"}, {Profile: "leads-ee"}}
	saved := savedExport("saved-state-1", time.Now(), gentianov1alpha1.TenantExportPhaseReady)
	saved.Status.Apps = []gentianov1alpha1.AppExportStatus{{Name: "wiki"}, {Name: "leads-ee"}, {Name: "notes"}, {Name: "gone"}}
	comp := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "leads", Namespace: "tenant-demo"}}
	comp.Spec.ProfileRef.Name = "leads-ee"
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(tenant, saved, comp).Build()
	e := &SignUpExpiry{Client: c, Recorder: record.NewFakeRecorder(8)}
	apps, err := e.resetApps(ctx, tenant, saved)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(apps, ",") != "notes,wiki" {
		t.Fatalf("apps = %v, want notes,wiki", apps)
	}
	// Without a component told of sign-ups, every app: no list.
	tenant.Spec.SignUp.Notify = nil
	if apps, _ := e.resetApps(ctx, tenant, saved); apps != nil {
		t.Fatalf("apps = %v, want nil", apps)
	}
}

// A tenant that sleeps is not restored into: the nightly run starts no
// restore for it, which would only be refused.
func TestTheNightlyRunStartsNoRestoreForASleepingTenant(t *testing.T) {
	ctx := context.Background()
	zurich, _ := time.LoadLocation("Europe/Zurich")
	tenant := demoTenant("03:00")
	tenant.Spec.Hibernation = &gentianov1alpha1.TenantHibernation{Asleep: true}
	last := metav1.NewTime(time.Date(2026, 11, 30, 12, 0, 0, 0, zurich))
	tenant.Status.SignUp = &gentianov1alpha1.TenantSignUpStatus{LastExpiry: &last}
	saved := savedExport("saved-state", time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC), gentianov1alpha1.TenantExportPhaseReady)
	c := fake.NewClientBuilder().WithScheme(appStoreScheme(t)).
		WithObjects(tenant, saved).WithStatusSubresource(tenant, saved).Build()
	now := time.Date(2026, 12, 1, 3, 0, 30, 0, zurich)
	e := &SignUpExpiry{Client: c, Recorder: record.NewFakeRecorder(8), Now: func() time.Time { return now },
		Accounts: func(context.Context) (signUpAccounts, error) { return &fakeSignUpAccounts{}, nil }}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	restores := &gentianov1alpha1.TenantRestoreList{}
	if err := c.List(ctx, restores, client.InNamespace("tenant-demo")); err != nil {
		t.Fatal(err)
	}
	if len(restores.Items) != 0 {
		t.Fatalf("restores = %d, want none for a sleeping tenant", len(restores.Items))
	}
}
