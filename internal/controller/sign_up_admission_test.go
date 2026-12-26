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
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/authz"
	dauthz "github.com/gentian-org/gentian-os/internal/director/authz"
)

// fakeRealm is the realm as admission sees it.
type fakeRealm struct {
	users   map[string]authz.KeycloakUser
	actions map[string]bool
	deleted []string
}

func newFakeRealm(subs ...string) *fakeRealm {
	r := &fakeRealm{users: map[string]authz.KeycloakUser{}, actions: map[string]bool{}}
	for _, s := range subs {
		r.users[s] = authz.KeycloakUser{ID: s, Email: s + "@example.test", Attributes: map[string][]string{}}
	}
	return r
}

func (r *fakeRealm) User(_ context.Context, _, id string) (authz.KeycloakUser, bool, error) {
	u, ok := r.users[id]
	return u, ok, nil
}

func (r *fakeRealm) SetUserAttribute(_ context.Context, _, id, name, value string) error {
	u := r.users[id]
	if value == "" {
		delete(u.Attributes, name)
	} else {
		u.Attributes[name] = []string{value}
	}
	return nil
}

func (r *fakeRealm) SetRequiredAction(_ context.Context, _, id, action string, on bool) error {
	r.actions[id+"/"+action] = on
	return nil
}

func (r *fakeRealm) DeleteUser(_ context.Context, _, id string) error {
	r.deleted = append(r.deleted, id)
	delete(r.users, id)
	return nil
}


// page is a waiting account's page text in a language.
func (r *fakeRealm) page(t *testing.T, sub, lang string) string {
	t.Helper()
	raw := r.users[sub].Attributes[waitingAttribute]
	if len(raw) == 0 {
		return ""
	}
	texts := map[string]string{}
	if err := json.Unmarshal([]byte(raw[0]), &texts); err != nil {
		t.Fatal(err)
	}
	return texts[lang]
}

type sentMail struct{ to, subject, body string }

type admissionWorld struct {
	c        client.Client
	store    *fakeRights
	realm    *fakeRealm
	mails    []sentMail
	arrivals *RealmArrivals
	adm      *SignUpAdmission
	now      time.Time
}

func newAdmissionWorld(t *testing.T, tenant *gentianov1alpha1.Tenant, subs ...string) *admissionWorld {
	t.Helper()
	w := &admissionWorld{
		c:     fake.NewClientBuilder().WithScheme(appStoreScheme(t)).WithObjects(tenant).WithStatusSubresource(tenant).Build(),
		store: newFakeRights(declaredPositions("demo", "user")...),
		realm: newFakeRealm(subs...),
	}
	zurich, _ := time.LoadLocation("Europe/Zurich")
	w.now = time.Date(2026, 12, 1, 12, 0, 0, 0, zurich)
	w.adm = &SignUpAdmission{Client: w.c, Rights: w.store, Recorder: record.NewFakeRecorder(32),
		Realm: func(context.Context) (signUpRealm, error) { return w.realm, nil },
		Mail: func(_ context.Context, to []string, subject, body string) error {
			w.mails = append(w.mails, sentMail{strings.Join(to, ","), subject, body})
			return nil
		},
		KernelDomain: "k.example", TenancyMode: "multi",
		Now:          func() time.Time { return w.now }}
	w.arrivals = &RealmArrivals{Client: w.c, Rights: w.store, Admission: w.adm}
	return w
}

func (w *admissionWorld) register(t *testing.T, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if err := w.arrivals.PersonRegistered(context.Background(), "demo", s); err != nil {
			t.Fatal(err)
		}
		w.now = w.now.Add(time.Minute)
	}
}

func (w *admissionWorld) seated(t *testing.T, sub string) bool {
	t.Helper()
	return w.store.has(userOf(t, sub), "holder", dauthz.Position("demo", "user"))
}

func cappedTenant(seats int32) *gentianov1alpha1.Tenant {
	t := demoTenant("03:00")
	t.Spec.SignUp.Admission = gentianov1alpha1.SignUpAdmissionCapped
	t.Spec.SignUp.Seats = seats
	return t
}

// With two seats the third account waits at place 3 for the next run, the
// fifth for the one after; the run removes the seated, seats the next two
// and mails them, and tells the fifth its new place.
func TestACappedTenantQueuesAndSeatsAtTheNightlyRun(t *testing.T) {
	ctx := context.Background()
	tenant := cappedTenant(2)
	w := newAdmissionWorld(t, tenant, "u-1", "u-2", "u-3", "u-4", "u-5")
	w.register(t, "u-1", "u-2", "u-3", "u-4", "u-5")

	if !w.seated(t, "u-1") || !w.seated(t, "u-2") || w.seated(t, "u-3") {
		t.Fatal("the first two are not seated, or the third is")
	}
	if !w.realm.actions["u-3/"+waitingAction] {
		t.Fatal("a queued account is not held on its page")
	}
	if got := w.realm.page(t, "u-3", "en"); !strings.Contains(got, "number 3") || !strings.Contains(got, "December 2, 2026 at 03:00") {
		t.Errorf("the third's page = %q", got)
	}
	if got := w.realm.page(t, "u-5", "de"); !strings.Contains(got, "Nummer 5") || !strings.Contains(got, "03.12.2026 um 03:00") {
		t.Errorf("the fifth's page = %q", got)
	}

	// The night: the first two go, the next two come in.
	zurich, _ := time.LoadLocation("Europe/Zurich")
	last := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, zurich))
	tenant.Status.SignUp = &gentianov1alpha1.TenantSignUpStatus{LastExpiry: &last}
	if err := w.c.Status().Update(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	w.now = time.Date(2026, 12, 2, 3, 0, 30, 0, zurich)
	e := &SignUpExpiry{Client: w.c, Rights: w.store, Recorder: record.NewFakeRecorder(32), Admission: w.adm,
		Accounts: func(context.Context) (signUpAccounts, error) { return &fakeSignUpAccounts{}, nil },
		Now:      func() time.Time { return w.now }}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if !w.seated(t, "u-3") || !w.seated(t, "u-4") || w.seated(t, "u-5") {
		t.Fatal("the queue's first two are not seated, or the fifth is")
	}
	if w.realm.actions["u-3/"+waitingAction] || w.realm.page(t, "u-3", "en") != "" {
		t.Error("a seated account is still held on its page")
	}
	if len(w.mails) != 2 || w.mails[0].to != "u-3@example.test" || !strings.Contains(w.mails[0].body, "https://demo.k.example/") {
		t.Fatalf("mails = %+v", w.mails)
	}
	if got := w.realm.page(t, "u-5", "en"); !strings.Contains(got, "number 3") || !strings.Contains(got, "December 3, 2026") {
		t.Errorf("the fifth's page after the run = %q", got)
	}
	record := signUpsOf(t, w.c, "demo")
	if _, ok := record["u-1"]; ok {
		t.Error("a seated account is still in the record after the run")
	}
	if readSignUpEntry(record["u-5"]).State != signUpQueued {
		t.Error("the fifth is no longer queued")
	}
}

// In approval mode a new account is pending and its approver is mailed;
// approving seats it and mails it, refusing removes it, and the nightly
// run leaves a pending account alone.
func TestAnApprovalTenantHoldsAccountsUntilDecided(t *testing.T) {
	ctx := context.Background()
	tenant := demoTenant("03:00")
	tenant.Spec.SignUp.Admission = gentianov1alpha1.SignUpAdmissionApproval
	tenant.Spec.SignUp.Approval = &gentianov1alpha1.TenantSignUpApproval{Notify: []string{"boss@example.test"}}
	w := newAdmissionWorld(t, tenant, "u-1", "u-2")
	w.register(t, "u-1", "u-2")
	if w.seated(t, "u-1") || !w.realm.actions["u-1/"+waitingAction] {
		t.Fatal("a pending account is seated or not held")
	}
	if !strings.Contains(w.realm.page(t, "u-1", "en"), "waiting for approval") {
		t.Errorf("page = %q", w.realm.page(t, "u-1", "en"))
	}
	if len(w.mails) != 2 || w.mails[0].to != "boss@example.test" || !strings.Contains(w.mails[0].body, "u-1@example.test") {
		t.Fatalf("approver mails = %+v", w.mails)
	}

	list, err := w.adm.List(ctx, "demo")
	if err != nil || list.Admission != "approval" || len(list.SignUps) != 2 || list.SignUps[0].State != signUpPending || list.SignUps[0].Address != "u-1@example.test" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if waited, err := w.adm.Approve(ctx, "demo", "U-1@example.test", "boss"); err != nil || !waited {
		t.Fatalf("approve: %v, %v", waited, err)
	}
	if !w.seated(t, "u-1") || w.realm.actions["u-1/"+waitingAction] {
		t.Fatal("an approved account is not seated, or still held")
	}
	if last := w.mails[len(w.mails)-1]; last.to != "u-1@example.test" || !strings.Contains(last.subject, "approved") {
		t.Fatalf("approved mail = %+v", last)
	}
	if err := w.adm.Refuse(ctx, "demo", "u-2@example.test"); err != nil {
		t.Fatal(err)
	}
	if len(w.realm.deleted) != 1 || w.realm.deleted[0] != "u-2" {
		t.Fatalf("deleted = %v", w.realm.deleted)
	}
	if err := w.adm.Refuse(ctx, "demo", "nobody@example.test"); !errors.Is(err, applifecycle.ErrSignUpNotWaiting) {
		t.Fatalf("an address that does not wait: %v", err)
	}
}

// An approval is of the address: the nightly removal takes the account and
// not the approval, so the person's next account comes in at once, and so
// does the first account of an address approved beforehand. Nobody is mailed
// for either. A withdrawn address waits again.
func TestAnApprovedAddressComesInAtOnce(t *testing.T) {
	ctx := context.Background()
	tenant := demoTenant("03:00")
	tenant.UID = "tenant-uid"
	tenant.Spec.SignUp.Admission = gentianov1alpha1.SignUpAdmissionApproval
	last := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	tenant.Status.SignUp = &gentianov1alpha1.TenantSignUpStatus{LastExpiry: &last}
	w := newAdmissionWorld(t, tenant, "u-1", "u-2", "u-3")
	w.register(t, "u-1")
	if _, err := w.adm.Approve(ctx, "demo", "u-1@example.test", "boss"); err != nil {
		t.Fatal(err)
	}
	// Beforehand, in another spelling, twice.
	for _, by := range []string{"boss", "other"} {
		if waited, err := w.adm.Approve(ctx, "demo", " U-2@Example.test ", by); err != nil || waited {
			t.Fatalf("approve beforehand: %v, %v", waited, err)
		}
	}
	list, err := w.adm.List(ctx, "demo")
	if err != nil || len(list.SignUps) != 0 || len(list.Approved) != 2 ||
		list.Approved[1].Address != "u-2@example.test" || list.Approved[1].By != "boss" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	kept, err := w.adm.approvedSignUps(ctx, "demo")
	if err != nil || len(kept.OwnerReferences) != 1 || kept.OwnerReferences[0].UID != "tenant-uid" {
		t.Fatalf("the list does not go with its tenant: %+v, %v", kept, err)
	}

	// The night takes the account, not the approval.
	w.now = time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)
	accounts := &fakeSignUpAccounts{}
	e := &SignUpExpiry{Client: w.c, Rights: w.store, Recorder: record.NewFakeRecorder(32), Admission: w.adm,
		Accounts: func(context.Context) (signUpAccounts, error) { return accounts, nil },
		Now:      func() time.Time { return w.now }}
	if err := e.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := signUpsOf(t, w.c, "demo")["u-1"]; ok {
		t.Fatal("the approved account is still in the record after the night")
	}
	w.mails = nil
	w.realm.users["u-9"] = authz.KeycloakUser{ID: "u-9", Email: "u-1@example.test", Attributes: map[string][]string{}}
	w.register(t, "u-9", "u-2", "u-3")
	if !w.seated(t, "u-9") || !w.seated(t, "u-2") || w.realm.actions["u-2/"+waitingAction] {
		t.Fatal("an account with an approved address waits")
	}
	if w.seated(t, "u-3") || len(w.mails) != 0 {
		t.Fatalf("an address nobody approved is in, or somebody was mailed: %+v", w.mails)
	}

	if err := w.adm.Withdraw(ctx, "demo", "u-2@example.test"); err != nil {
		t.Fatal(err)
	}
	if err := w.adm.Withdraw(ctx, "demo", "u-2@example.test"); !errors.Is(err, applifecycle.ErrSignUpNotApproved) {
		t.Fatalf("withdraw twice: %v", err)
	}
	if !w.seated(t, "u-2") {
		t.Error("withdrawing an approval took an account that was in")
	}
	w.realm.users["u-8"] = authz.KeycloakUser{ID: "u-8", Email: "u-2@example.test", Attributes: map[string][]string{}}
	w.register(t, "u-8")
	if w.seated(t, "u-8") {
		t.Error("a withdrawn address still comes in at once")
	}
}

// Approved addresses count in approval admission alone; a queue switched to
// approval lets the approved in; the list has an end.
func TestApprovedAddressesBelongToApprovalAdmission(t *testing.T) {
	ctx := context.Background()
	tenant := cappedTenant(1)
	w := newAdmissionWorld(t, tenant, "u-1", "u-2", "u-3")
	w.register(t, "u-1", "u-2", "u-3")
	if _, err := w.adm.Approve(ctx, "demo", "u-2@example.test", "boss"); !errors.Is(err, applifecycle.ErrSignUpNotWaiting) {
		t.Fatalf("approve in a capped tenant: %v", err)
	}
	if err := w.adm.approveAddress(ctx, tenant, "u-3@example.test", "boss"); err != nil {
		t.Fatal(err)
	}
	tenant.Spec.SignUp.Admission = gentianov1alpha1.SignUpAdmissionApproval
	if err := w.adm.Follow(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if w.seated(t, "u-2") || !w.seated(t, "u-3") || w.realm.actions["u-3/"+waitingAction] {
		t.Fatal("switching to approval did not let in exactly the approved")
	}

	full, err := w.adm.approvedSignUps(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	for i := len(full.Data); i < maxApprovedSignUps; i++ {
		full.Data[fmt.Sprintf("k-%d", i)] = []byte("{}")
	}
	if err := w.c.Update(ctx, full); err != nil {
		t.Fatal(err)
	}
	if err := w.adm.approveAddress(ctx, tenant, "more@example.test", "boss"); !errors.Is(err, applifecycle.ErrApprovedSignUpsFull) {
		t.Fatalf("one too many: %v", err)
	}
}

// Switching a tenant to open lets every waiting account in.
func TestOpeningATenantLetsTheWaitingIn(t *testing.T) {
	ctx := context.Background()
	tenant := cappedTenant(1)
	w := newAdmissionWorld(t, tenant, "u-1", "u-2", "u-3")
	w.register(t, "u-1", "u-2", "u-3")
	if w.seated(t, "u-2") {
		t.Fatal("the second is seated with one seat")
	}
	tenant.Spec.SignUp.Admission = gentianov1alpha1.SignUpAdmissionOpen
	if err := w.adm.Follow(ctx, tenant); err != nil {
		t.Fatal(err)
	}
	if !w.seated(t, "u-2") || !w.seated(t, "u-3") || w.realm.actions["u-3/"+waitingAction] {
		t.Fatal("opening did not let the waiting in")
	}
}

var _ applifecycle.SignUps = (*SignUpAdmission)(nil)

// The operator reaches the cluster's own Postfix at its Service, and any
// other mail server at the name the settings give.
func TestSubmissionDialHost(t *testing.T) {
	service := postfixServiceName() + "." + postfixNamespace + ".svc.cluster.local"
	for _, c := range []struct{ host, kernelDomain, want string }{
		{"submission.example.org", "example.org", service},
		{"Submission.Example.org", "example.org", service},
		{"smtp.relay.example", "example.org", ""},
		{"mail.example.org", "example.org", ""},
		{"submission.example.org", "", ""},
	} {
		if got := submissionDialHost(c.host, c.kernelDomain); got != c.want {
			t.Errorf("submissionDialHost(%q, %q) = %q, want %q", c.host, c.kernelDomain, got, c.want)
		}
	}
}
