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
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/authz"
	rights "github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/mailer"
)

// How a confirmed account of a sign-up tenant comes in
// (spec.signUp.admission).
//
// Open: it is given spec.signUp.positions when the realm says it was made,
// as before. Capped: while fewer than spec.signUp.seats accounts of the
// record hold them; the rest wait in a queue, in the order they were made,
// and the first seats of it get theirs right after each nightly removal,
// which removes every seated account and no waiting one. Approval: it is
// pending until an administrator of the tenant approves (it is given the
// positions) or refuses (it is removed), through the director. An approved
// address stays approved (sign_up_approved.go): an account made with it is
// seated at once.
//
// A waiting account -- queued or pending -- holds no position, so it enters
// nothing. The realm shows it why at every sign-in: the platform's required
// action gentian-waiting stops the sign-in on a page with the account's own
// text, which the operator writes on the account (gentianWaiting, one text
// per language, as JSON, with the place in the queue and the date already
// filled in) and takes off with the action once the account comes in.
//
// The mails -- a seat is ready, an account is approved, an account waits for
// the approver -- are sent through the cluster's relay as the platform's
// other mails are. Every text is the tenant's (spec.signUp.texts) where it
// gives one, and the platform's own wording otherwise.

const (
	// signUpQueued and signUpPending are the states of a waiting account
	// in the record; a seated account has none.
	signUpQueued  = "queued"
	signUpPending = "pending"
	// waitingAction is the realm's required action that holds a waiting
	// account on its page.
	waitingAction = "gentian-waiting"
	// waitingAttribute is the account's page text, per language, as JSON.
	waitingAttribute = "gentianWaiting"
	// reasonSignUpAdmission is the event reason of what admission does.
	reasonSignUpAdmission = "SignUpAdmission"
)

// signUpRealm is what admission does in the realm.
type signUpRealm interface {
	User(ctx context.Context, realm, id string) (authz.KeycloakUser, bool, error)
	SetUserAttribute(ctx context.Context, realm, userID, name, value string) error
	SetRequiredAction(ctx context.Context, realm, userID, action string, on bool) error
	DeleteUser(ctx context.Context, realm, userID string) error
}

// SignUpAdmission seats, queues and approves the accounts of sign-up
// tenants. One is shared by the realm's listener (a new account), the
// nightly runner (the queue) and the director's decisions.
type SignUpAdmission struct {
	Client   client.Client
	Rights   rights.Store
	Recorder record.EventRecorder
	// Realm is the realm; nil loads the platform's admin client.
	Realm func(ctx context.Context) (signUpRealm, error)
	// Mail sends one mail; nil sends through the cluster's relay.
	Mail func(ctx context.Context, to []string, subject, text string) error
	// KernelDomain and TenancyMode are what a tenant's address is made of.
	KernelDomain string
	TenancyMode  string
	// Departures are told of a refused account, as the listener would.
	Departures []departure
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// departure is membership.Departures, named here to keep this file's
// imports to what it uses.
type departure interface {
	PersonRemoved(ctx context.Context, realm, sub string) error
}

func (s *SignUpAdmission) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *SignUpAdmission) realm(ctx context.Context) (signUpRealm, error) {
	if s.Realm != nil {
		return s.Realm(ctx)
	}
	return authz.LoadKeycloakAdminClient(ctx, s.Client)
}

func (s *SignUpAdmission) event(tenant *gentianov1alpha1.Tenant, kind, format string, args ...any) {
	if s.Recorder != nil {
		s.Recorder.Eventf(tenant, kind, reasonSignUpAdmission, format, args...)
	}
}

// link is the tenant's desktop.
func (s *SignUpAdmission) link(tenant *gentianov1alpha1.Tenant) string {
	if d := tenant.EffectiveDomain(s.KernelDomain, s.TenancyMode); d != "" {
		return "https://" + d + "/"
	}
	return ""
}

// waitingEntry is one waiting account of the record, in queue order.
type waitingEntry struct {
	sub   string
	entry signUpEntry
}

// entries are the record's accounts in the order they were made: seated,
// queued and pending, the removed left out.
func entries(secret *corev1.Secret) (seated, queued, pending []waitingEntry) {
	if secret == nil {
		return nil, nil, nil
	}
	var all []waitingEntry
	for sub, raw := range secret.Data {
		e := readSignUpEntry(raw)
		if e.Removed {
			continue
		}
		all = append(all, waitingEntry{sub, e})
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].entry.At.Equal(all[j].entry.At) {
			return all[i].entry.At.Before(all[j].entry.At)
		}
		return all[i].sub < all[j].sub
	})
	for _, w := range all {
		switch w.entry.State {
		case signUpQueued:
			queued = append(queued, w)
		case signUpPending:
			pending = append(pending, w)
		default:
			seated = append(seated, w)
		}
	}
	return seated, queued, pending
}

// Admit decides how a new account of the tenant's record comes in, and
// answers whether it is seated: given its positions now. A waiting account
// is marked in the record and in the realm.
func (s *SignUpAdmission) Admit(ctx context.Context, tenant *gentianov1alpha1.Tenant, sub string) (bool, error) {
	mode := tenant.SignUpAdmission()
	if mode == gentianov1alpha1.SignUpAdmissionOpen {
		return true, nil
	}
	secret, err := signUpRecord(ctx, s.Client, tenant.Name)
	if err != nil || secret == nil {
		return true, err
	}
	seated, queued, _ := entries(secret)
	state := signUpPending
	if mode == gentianov1alpha1.SignUpAdmissionCapped {
		taken := 0
		for _, w := range seated {
			if w.sub != sub {
				taken++
			}
		}
		if taken < int(tenant.Spec.SignUp.Seats) {
			return true, nil
		}
		state = signUpQueued
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return false, err
	}
	if state == signUpPending {
		approved, err := s.approvedAccount(ctx, realm, tenant, sub)
		if err != nil || approved {
			return approved, err
		}
	}
	entry := readSignUpEntry(secret.Data[sub])
	entry.State = state
	if err := writeSignUpEntry(ctx, s.Client, secret, sub, entry); err != nil {
		return false, err
	}
	place := 0
	if state == signUpQueued {
		place = len(queued) // the ones before it; it is last
	}
	if err := s.hold(ctx, realm, tenant, sub, state, place); err != nil {
		return false, err
	}
	if state == signUpPending {
		s.tellApprover(ctx, realm, tenant, sub)
	}
	return false, nil
}

// approvedAccount reports whether the account's address is approved.
func (s *SignUpAdmission) approvedAccount(ctx context.Context, realm signUpRealm, tenant *gentianov1alpha1.Tenant, sub string) (bool, error) {
	list, err := s.approvedSignUps(ctx, tenant.Name)
	if err != nil || list == nil {
		return false, err
	}
	user, found, err := realm.User(ctx, keycloakRealmName(tenant), sub)
	return found && isApproved(list, user.Email), err
}

// hold keeps a waiting account on its page: the text, and the action.
// place is its index among the queued.
func (s *SignUpAdmission) hold(ctx context.Context, realm signUpRealm, tenant *gentianov1alpha1.Tenant, sub, state string, place int) error {
	texts := s.pageTexts(tenant, state, place)
	raw, err := json.Marshal(texts)
	if err != nil {
		return err
	}
	name := keycloakRealmName(tenant)
	if err := realm.SetUserAttribute(ctx, name, sub, waitingAttribute, string(raw)); err != nil {
		return err
	}
	return realm.SetRequiredAction(ctx, name, sub, waitingAction, true)
}

// release lets a waiting account in: its positions, and its page gone.
func (s *SignUpAdmission) release(ctx context.Context, realm signUpRealm, secret *corev1.Secret, tenant *gentianov1alpha1.Tenant, w waitingEntry) error {
	arrivals := &RealmArrivals{Client: s.Client, Rights: s.Rights}
	if err := arrivals.give(ctx, tenant, w.sub, notAdministrators(tenant.SignUpPositions()), "at", "admission"); err != nil {
		return err
	}
	name := keycloakRealmName(tenant)
	if err := realm.SetRequiredAction(ctx, name, w.sub, waitingAction, false); err != nil {
		return err
	}
	if err := realm.SetUserAttribute(ctx, name, w.sub, waitingAttribute, ""); err != nil {
		return err
	}
	w.entry.State = ""
	return writeSignUpEntry(ctx, s.Client, secret, w.sub, w.entry)
}

// Seat gives the queue its seats, as many as are free, after a removal.
// Every queued account that stays is told its new place.
func (s *SignUpAdmission) Seat(ctx context.Context, tenant *gentianov1alpha1.Tenant) (int, error) {
	if tenant.SignUpAdmission() != gentianov1alpha1.SignUpAdmissionCapped {
		return 0, nil
	}
	secret, err := signUpRecord(ctx, s.Client, tenant.Name)
	if err != nil || secret == nil {
		return 0, err
	}
	seated, queued, _ := entries(secret)
	if len(queued) == 0 {
		return 0, nil
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return 0, err
	}
	free := int(tenant.Spec.SignUp.Seats) - len(seated)
	given := 0
	for _, w := range queued {
		if given >= free {
			break
		}
		if err := s.release(ctx, realm, secret, tenant, w); err != nil {
			return given, err
		}
		s.mailAccount(ctx, realm, tenant, w.sub, s.mail(tenant, "seatReady"), nil)
		given++
	}
	for i, w := range queued[given:] {
		if err := s.hold(ctx, realm, tenant, w.sub, signUpQueued, i); err != nil {
			return given, err
		}
	}
	return given, nil
}

// Follow keeps the waiting accounts to the tenant's mode when it changes:
// open lets every one in, approval lets the approved in and makes the other
// queued pending, capped makes the pending queued. It does nothing while the mode and the record agree.
func (s *SignUpAdmission) Follow(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	secret, err := signUpRecord(ctx, s.Client, tenant.Name)
	if err != nil || secret == nil {
		return err
	}
	_, queued, pending := entries(secret)
	mode := tenant.SignUpAdmission()
	var move []waitingEntry
	switch mode {
	case gentianov1alpha1.SignUpAdmissionOpen:
		move = append(queued, pending...)
	case gentianov1alpha1.SignUpAdmissionApproval:
		move = queued
	case gentianov1alpha1.SignUpAdmissionCapped:
		move = pending
	}
	if len(move) == 0 {
		return nil
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return err
	}
	for _, w := range move {
		switch mode {
		case gentianov1alpha1.SignUpAdmissionOpen:
			if err := s.release(ctx, realm, secret, tenant, w); err != nil {
				return err
			}
		case gentianov1alpha1.SignUpAdmissionApproval:
			approved, err := s.approvedAccount(ctx, realm, tenant, w.sub)
			if err != nil {
				return err
			}
			if approved {
				if err := s.release(ctx, realm, secret, tenant, w); err != nil {
					return err
				}
				continue
			}
			w.entry.State = signUpPending
			if err := writeSignUpEntry(ctx, s.Client, secret, w.sub, w.entry); err != nil {
				return err
			}
			if err := s.hold(ctx, realm, tenant, w.sub, signUpPending, 0); err != nil {
				return err
			}
		case gentianov1alpha1.SignUpAdmissionCapped:
			w.entry.State = signUpQueued
			if err := writeSignUpEntry(ctx, s.Client, secret, w.sub, w.entry); err != nil {
				return err
			}
		}
	}
	if mode == gentianov1alpha1.SignUpAdmissionCapped {
		// Their places, now that they are in the queue.
		_, queued, _ = entries(secret)
		for i, w := range queued {
			if err := s.hold(ctx, realm, tenant, w.sub, signUpQueued, i); err != nil {
				return err
			}
		}
	}
	s.event(tenant, corev1.EventTypeNormal, "%d waiting account(s) follow the admission %s", len(move), mode)
	return nil
}

// ErrNotWaiting is an approval or refusal of an address that is not
// waiting.
var ErrNotWaiting = applifecycle.ErrSignUpNotWaiting

// List implements applifecycle.SignUps: how the tenant admits, its waiting
// accounts in queue order with where each stands, and the addresses it has
// approved.
func (s *SignUpAdmission) List(ctx context.Context, tenantName string) (applifecycle.SignUpList, error) {
	out := applifecycle.SignUpList{SignUps: []applifecycle.WaitingSignUp{}, Approved: []applifecycle.ApprovedSignUp{}}
	tenant, secret, err := s.open(ctx, tenantName)
	if err != nil {
		return out, err
	}
	out.Admission = tenant.SignUpAdmission()
	approved, err := s.approvedSignUps(ctx, tenantName)
	if err != nil {
		return out, err
	}
	out.Approved = approvedAddresses(approved)
	_, queued, pending := entries(secret)
	if len(queued)+len(pending) == 0 {
		return out, nil
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return out, err
	}
	for i, w := range append(queued, pending...) {
		user, found, err := realm.User(ctx, keycloakRealmName(tenant), w.sub)
		if err != nil {
			return out, err
		}
		if !found {
			continue
		}
		item := applifecycle.WaitingSignUp{Address: user.Email, Account: w.sub, State: w.entry.State, SignedUpAt: w.entry.At}
		if w.entry.State == signUpQueued {
			item.Place = int(tenant.Spec.SignUp.Seats) + i + 1
			if at := s.seatAt(tenant, i); !at.IsZero() {
				item.SeatAt = &at
			}
		}
		out.SignUps = append(out.SignUps, item)
	}
	return out, nil
}

// waiting finds the waiting account with an address.
func (s *SignUpAdmission) waiting(ctx context.Context, realm signUpRealm, tenant *gentianov1alpha1.Tenant, secret *corev1.Secret, address string) (waitingEntry, bool, error) {
	_, queued, pending := entries(secret)
	for _, w := range append(pending, queued...) {
		user, found, err := realm.User(ctx, keycloakRealmName(tenant), w.sub)
		if err != nil {
			return waitingEntry{}, false, err
		}
		if found && normalAddress(user.Email) == normalAddress(address) {
			return w, true, nil
		}
	}
	return waitingEntry{}, false, nil
}

// Approve implements applifecycle.SignUps: the address is approved from now
// on, and a pending account with it comes in. It answers whether there was
// one. Only a tenant that admits by approval keeps approved addresses.
func (s *SignUpAdmission) Approve(ctx context.Context, tenantName, address, by string) (bool, error) {
	tenant, secret, err := s.open(ctx, tenantName)
	if err != nil {
		return false, err
	}
	if tenant.SignUpAdmission() != gentianov1alpha1.SignUpAdmissionApproval {
		return false, fmt.Errorf("%w: the tenant does not admit by approval", ErrNotWaiting)
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return false, err
	}
	w, found, err := s.waiting(ctx, realm, tenant, secret, address)
	if err != nil {
		return false, err
	}
	if err := s.approveAddress(ctx, tenant, address, by); err != nil {
		return false, err
	}
	if !found {
		s.event(tenant, corev1.EventTypeNormal, "An address was approved")
		return false, nil
	}
	if err := s.release(ctx, realm, secret, tenant, w); err != nil {
		return false, err
	}
	s.mailAccount(ctx, realm, tenant, w.sub, s.mail(tenant, "approved"), nil)
	s.event(tenant, corev1.EventTypeNormal, "A waiting account was approved")
	return true, nil
}

// Refuse implements applifecycle.SignUps: the waiting account with the
// address is removed.
func (s *SignUpAdmission) Refuse(ctx context.Context, tenantName, address string) error {
	tenant, secret, err := s.open(ctx, tenantName)
	if err != nil {
		return err
	}
	realm, err := s.realm(ctx)
	if err != nil {
		return err
	}
	w, found, err := s.waiting(ctx, realm, tenant, secret, address)
	if err != nil {
		return err
	}
	if !found {
		return ErrNotWaiting
	}
	name := keycloakRealmName(tenant)
	if err := realm.DeleteUser(ctx, name, w.sub); err != nil {
		return err
	}
	for _, d := range s.Departures {
		if err := d.PersonRemoved(ctx, name, w.sub); err != nil {
			return err
		}
	}
	s.event(tenant, corev1.EventTypeNormal, "A waiting account was refused and removed")
	return retireSignUps(ctx, s.Client, secret, []string{w.sub})
}

// Withdraw implements applifecycle.SignUps: the address is no longer
// approved. An account that is in stays in until it is removed.
func (s *SignUpAdmission) Withdraw(ctx context.Context, tenantName, address string) error {
	tenant, _, err := s.open(ctx, tenantName)
	if err != nil {
		return err
	}
	was, err := s.withdrawAddress(ctx, tenant.Name, address)
	if err != nil {
		return err
	}
	if !was {
		return applifecycle.ErrSignUpNotApproved
	}
	s.event(tenant, corev1.EventTypeNormal, "An address is no longer approved")
	return nil
}

func (s *SignUpAdmission) open(ctx context.Context, tenantName string) (*gentianov1alpha1.Tenant, *corev1.Secret, error) {
	tenant := &gentianov1alpha1.Tenant{}
	if err := s.Client.Get(ctx, types.NamespacedName{Name: tenantName}, tenant); err != nil {
		return nil, nil, err
	}
	secret, err := signUpRecord(ctx, s.Client, tenant.Name)
	return tenant, secret, err
}

// seatAt is when the i-th queued account gets its seat: at the removal
// run ⌈(i+1)/seats⌉ from now. Zero for a tenant without a removal run.
func (s *SignUpAdmission) seatAt(tenant *gentianov1alpha1.Tenant, i int) time.Time {
	seats := int(tenant.Spec.SignUp.Seats)
	if seats < 1 || !tenant.SignUpExpires() {
		return time.Time{}
	}
	since := s.now()
	if st := tenant.Status.SignUp; st != nil && st.LastExpiry != nil && st.LastExpiry.After(since) {
		since = st.LastExpiry.Time
	}
	first := tenant.SignUpExpiryAfter(since)
	return first.AddDate(0, 0, i/seats)
}

// --- texts --------------------------------------------------------------

// platformTexts are the platform's own wording, where the tenant gives none.
var platformTexts = map[string]map[string]string{
	"queued": {
		"en": "All seats are taken for now. You are number {position} in line and should get a seat on {date} at {time}. We will send you an email when it is ready.",
		"de": "Alle Plätze sind im Moment belegt. Sie sind Nummer {position} in der Warteschlange und sollten am {date} um {time} einen Platz erhalten. Wir senden Ihnen eine E-Mail, sobald er bereit ist.",
	},
	"pending": {
		"en": "Thank you. Your account is waiting for approval. You will get an email once it is approved.",
		"de": "Danke. Ihr Konto wartet auf die Freigabe. Sie erhalten eine E-Mail, sobald es freigegeben ist.",
	},
	"seatReady.subject": {"en": "Your seat is ready", "de": "Ihr Platz ist bereit"},
	"seatReady.body": {
		"en": "Your seat is ready. Sign in here: {link}",
		"de": "Ihr Platz ist bereit. Melden Sie sich hier an: {link}",
	},
	"approved.subject": {"en": "Your account has been approved", "de": "Ihr Konto wurde freigegeben"},
	"approved.body": {
		"en": "Your account has been approved. Sign in here: {link}",
		"de": "Ihr Konto wurde freigegeben. Melden Sie sich hier an: {link}",
	},
	"toApprover.subject": {"en": "A sign-up is waiting for approval", "de": "Eine Anmeldung wartet auf Freigabe"},
	"toApprover.body": {
		"en": "{address} has signed up and is waiting for approval: {link}",
		"de": "{address} hat sich angemeldet und wartet auf Freigabe: {link}",
	},
}

// mailTexts is one mail's subject and body, per language.
type mailTexts struct{ subject, body map[string]string }

func (s *SignUpAdmission) mail(tenant *gentianov1alpha1.Tenant, which string) mailTexts {
	out := mailTexts{subject: platformTexts[which+".subject"], body: platformTexts[which+".body"]}
	t := tenant.Spec.SignUp.Texts
	if t == nil {
		return out
	}
	var m *gentianov1alpha1.TenantSignUpMail
	switch which {
	case "seatReady":
		m = t.SeatReady
	case "approved":
		m = t.Approved
	case "toApprover":
		m = t.ToApprover
	}
	if m != nil && len(m.Subject) > 0 {
		out.subject = m.Subject
	}
	if m != nil && len(m.Body) > 0 {
		out.body = m.Body
	}
	return out
}

// pageTexts are a waiting account's page, per language, filled in.
func (s *SignUpAdmission) pageTexts(tenant *gentianov1alpha1.Tenant, state string, place int) map[string]string {
	texts := platformTexts[state]
	if t := tenant.Spec.SignUp.Texts; t != nil {
		if state == signUpQueued && len(t.Queued) > 0 {
			texts = t.Queued
		}
		if state == signUpPending && len(t.Pending) > 0 {
			texts = t.Pending
		}
	}
	at := s.seatAt(tenant, place)
	out := map[string]string{}
	for lang, text := range texts {
		vars := map[string]string{"position": strconv.Itoa(int(tenant.Spec.SignUp.Seats) + place + 1)}
		if !at.IsZero() {
			local := at.In(tenant.SignUpExpiryLocation())
			vars["date"], vars["time"] = localDate(local, lang), local.Format("15:04")
		}
		out[lang] = fill(text, vars)
	}
	return out
}

func localDate(t time.Time, lang string) string {
	if lang == "de" {
		return t.Format("02.01.2006")
	}
	return t.Format("January 2, 2006")
}

func fill(text string, vars map[string]string) string {
	for k, v := range vars {
		text = strings.ReplaceAll(text, "{"+k+"}", v)
	}
	return text
}

// pick is the text of a language, else English, else any.
func pick(texts map[string]string, lang string) string {
	if t, ok := texts[lang]; ok {
		return t
	}
	if t, ok := texts["en"]; ok {
		return t
	}
	keys := make([]string, 0, len(texts))
	for k := range texts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return ""
	}
	return texts[keys[0]]
}

// --- mail ---------------------------------------------------------------

// mailAccount mails an account in the language it chose, else English. A
// mail that cannot be sent is said in the tenant's events; the account is
// let in all the same.
func (s *SignUpAdmission) mailAccount(ctx context.Context, realm signUpRealm, tenant *gentianov1alpha1.Tenant, sub string, m mailTexts, vars map[string]string) {
	user, found, err := realm.User(ctx, keycloakRealmName(tenant), sub)
	if err != nil || !found || user.Email == "" {
		s.event(tenant, corev1.EventTypeWarning, "An account let in could not be mailed: its address could not be read")
		return
	}
	lang := "en"
	if l := user.Attributes["locale"]; len(l) > 0 && l[0] != "" {
		lang = l[0]
	}
	s.send(ctx, tenant, []string{user.Email}, lang, m, vars)
}

// tellApprover mails the approvers of a new pending account.
func (s *SignUpAdmission) tellApprover(ctx context.Context, realm signUpRealm, tenant *gentianov1alpha1.Tenant, sub string) {
	to := []string{}
	if a := tenant.Spec.SignUp.Approval; a != nil {
		to = append(to, a.Notify...)
	}
	if len(to) == 0 && tenant.Status.AdminEmail != "" {
		to = []string{tenant.Status.AdminEmail}
	}
	if len(to) == 0 {
		s.event(tenant, corev1.EventTypeWarning, "An account waits for approval and nobody could be mailed: name spec.signUp.approval.notify")
		return
	}
	user, _, _ := realm.User(ctx, keycloakRealmName(tenant), sub)
	s.send(ctx, tenant, to, "en", s.mail(tenant, "toApprover"), map[string]string{"address": user.Email})
}

func (s *SignUpAdmission) send(ctx context.Context, tenant *gentianov1alpha1.Tenant, to []string, lang string, m mailTexts, vars map[string]string) {
	all := map[string]string{"link": s.link(tenant)}
	for k, v := range vars {
		all[k] = v
	}
	subject, body := fill(pick(m.subject, lang), all), fill(pick(m.body, lang), all)
	send := s.Mail
	if send == nil {
		send = s.relay
	}
	if err := send(ctx, to, subject, body); err != nil {
		log.FromContext(ctx).Error(err, "sign-up mail not sent", "tenant", tenant.Name)
		s.event(tenant, corev1.EventTypeWarning, "A sign-up mail was not sent: %v", err)
	}
}

// relay sends through the cluster's mail relay, as the platform's other
// mails are.
func (s *SignUpAdmission) relay(ctx context.Context, to []string, subject, text string) error {
	secret := &corev1.Secret{}
	if err := s.Client.Get(ctx, types.NamespacedName{Name: "keycloak-smtp-credentials", Namespace: layout.Namespace(layout.Authentication)}, secret); err != nil {
		return fmt.Errorf("%w: %v", mailer.ErrNotConfigured, err)
	}
	settings, err := mailer.SettingsFromSecret(secret.Data, s.KernelDomain)
	if err != nil {
		return err
	}
	settings.Dial = submissionDialHost(settings.Host, s.KernelDomain)
	return mailer.Send(ctx, settings, mailer.Message{To: to, Subject: subject, Text: text})
}

// submissionDialHost is where the operator opens its connection to the mail
// server the cluster's settings name: Postfix's Service, when the settings
// name the cluster's own Postfix (submission.<kernelDomain>), and "" -- the
// name itself -- for any other server. The certificate is still verified
// against the name in the settings, which the kernel wildcard covers and the
// Service's own name is not in.
func submissionDialHost(host, kernelDomain string) string {
	if kernelDomain == "" || !strings.EqualFold(host, submissionHost(kernelDomain)) {
		return ""
	}
	return fmt.Sprintf("%s.%s.svc.cluster.local", postfixServiceName(), postfixNamespace)
}
