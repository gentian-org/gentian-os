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
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/authz"
	rights "github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/membership"
)

// Accounts people made on a tenant's registration page, and their removal
// every night.
//
// The realm does not say how an account came to be: one made on the
// registration page and one made by an invitation look the same to its
// admin API. The listener does say it, once (user.registered), so the
// operator keeps what it is told: a Secret per tenant in its own namespace,
// tenant-<name>-sign-ups, one key per account id, the value when the
// account was made. Only accounts in it are ever removed by the expiry, so
// an invited person, an administrator, or somebody who came in through an
// identity provider is never among them.
//
// A tenant with spec.signUp.expiry has these accounts removed at the time
// of day it names, in its time zone. Removing an account in the realm ends
// its sessions, and the realm states the removal like any other
// (user.deleted); the departures are also told here at once, so that what
// the person held is gone by the end of the run even when the statement is
// late. A person an administrator has since made an administrator is no
// longer a visitor: they are taken out of the record and left.

const (
	// signUpExpiryTick is how often the runner looks whether a run is due:
	// the removal is at most this late.
	signUpExpiryTick = time.Minute
	// reasonSignUpExpiry is the event reason of a run, and why a scheduled
	// export of such a tenant is skipped.
	reasonSignUpExpiry = "SignUpExpiry"
)

// signUpRecordName is the Secret that lists a tenant's signed-up accounts.
func signUpRecordName(tenant string) string { return "tenant-" + tenant + "-sign-ups" }

// signUpRecordNamespace is where the records are: the operator's namespace.
func signUpRecordNamespace() string {
	return envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control))
}

// signUpEntry is what the record holds for one account.
type signUpEntry struct {
	// At is when the account was made.
	At time.Time `json:"at"`
}

// recordSignUp notes that sub made an account in tenant on the
// registration page. A merge patch of one key, so that two registrations at
// once do not overwrite each other.
func recordSignUp(ctx context.Context, c client.Client, tenant, sub string, at time.Time) error {
	value, err := json.Marshal(signUpEntry{At: at.UTC()})
	if err != nil {
		return err
	}
	key := types.NamespacedName{Name: signUpRecordName(tenant), Namespace: signUpRecordNamespace()}
	secret := &corev1.Secret{}
	err = c.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
				Labels: map[string]string{"gentianos.io/tenant": tenant, "gentianos.io/record": "sign-ups"}},
			Data: map[string][]byte{sub: value},
		}
		err = c.Create(ctx, secret)
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if err = c.Get(ctx, key, secret); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	return patchSignUpRecord(ctx, c, secret, map[string]any{sub: value})
}

// forgetSignUps takes accounts out of a tenant's record.
func forgetSignUps(ctx context.Context, c client.Client, secret *corev1.Secret, subs []string) error {
	if len(subs) == 0 {
		return nil
	}
	data := map[string]any{}
	for _, sub := range subs {
		data[sub] = nil
	}
	return patchSignUpRecord(ctx, c, secret, data)
}

func patchSignUpRecord(ctx context.Context, c client.Client, secret *corev1.Secret, data map[string]any) error {
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	return c.Patch(ctx, secret, client.RawPatch(types.MergePatchType, body))
}

// signUpAccounts is the realm's side of the removal.
type signUpAccounts interface {
	DeleteUser(ctx context.Context, realm, userID string) error
}

// SignUpExpiry removes the signed-up accounts of every tenant with an
// expiry, once a night. A Runnable on the leader: there is nothing to
// watch, only a clock.
type SignUpExpiry struct {
	Client   client.Client
	Rights   rights.Store
	Recorder record.EventRecorder
	// Departures are told of every account removed, as the listener would
	// tell them: what the person held and what is kept for them.
	Departures []membership.Departures
	// Accounts is the realm; nil loads the platform's admin client.
	Accounts func(ctx context.Context) (signUpAccounts, error)
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: one
// operator removes.
func (e *SignUpExpiry) NeedLeaderElection() bool { return true }

// Start runs until the manager stops.
func (e *SignUpExpiry) Start(ctx context.Context) error {
	ticker := time.NewTicker(signUpExpiryTick)
	defer ticker.Stop()
	for {
		if err := e.Pass(ctx); err != nil {
			log.FromContext(ctx).Error(err, "sign-up expiry")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (e *SignUpExpiry) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Pass runs the removal of every tenant it is due for.
func (e *SignUpExpiry) Pass(ctx context.Context) error {
	tenants := &gentianov1alpha1.TenantList{}
	if err := e.Client.List(ctx, tenants); err != nil {
		return err
	}
	var errs []error
	for i := range tenants.Items {
		tenant := &tenants.Items[i]
		if tenant.DeletionTimestamp != nil || !tenant.SignUpExpires() {
			continue
		}
		if err := e.tenant(ctx, tenant); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", tenant.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (e *SignUpExpiry) tenant(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	now := e.now()
	var last *metav1.Time
	if tenant.Status.SignUp != nil {
		last = tenant.Status.SignUp.LastExpiry
	}
	if last == nil {
		// First seen: the next time of day is the first run, so that
		// turning the expiry on at noon does not remove anybody at once.
		return e.done(ctx, tenant, now, 0)
	}
	if now.Before(tenant.SignUpExpiryAfter(last.Time)) {
		return nil
	}
	removed, err := e.remove(ctx, tenant)
	if err != nil {
		e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpExpiry,
			"Removed %d signed-up account(s), then stopped: %v", removed, err)
		return err
	}
	log.FromContext(ctx).Info("signed-up accounts removed", "tenant", tenant.Name, "removed", removed)
	e.Recorder.Eventf(tenant, corev1.EventTypeNormal, reasonSignUpExpiry, "Removed %d signed-up account(s)", removed)
	if err := e.done(ctx, tenant, now, removed); err != nil {
		return err
	}
	// Then what they put into the apps and the desktop: the data goes
	// back to the saved state. Started here, run by the restore's own
	// reconciler; a failed start is said and tried again next night.
	if err := e.reset(ctx, tenant, now); err != nil {
		e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpReset, "The data was not put back to the saved state: %v", err)
		return err
	}
	return nil
}

// done notes the run on the tenant's status.
func (e *SignUpExpiry) done(ctx context.Context, tenant *gentianov1alpha1.Tenant, at time.Time, removed int) error {
	orig := tenant.DeepCopy()
	t := metav1.NewTime(at)
	tenant.Status.SignUp = &gentianov1alpha1.TenantSignUpStatus{LastExpiry: &t, Removed: removed}
	return e.Client.Status().Patch(ctx, tenant, client.MergeFrom(orig))
}

// remove removes the accounts in the tenant's record, and answers how many.
func (e *SignUpExpiry) remove(ctx context.Context, tenant *gentianov1alpha1.Tenant) (int, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: signUpRecordName(tenant.Name), Namespace: signUpRecordNamespace()}
	if err := e.Client.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, nil
		}
		return 0, err
	}
	subs := make([]string, 0, len(secret.Data))
	for sub := range secret.Data {
		subs = append(subs, sub)
	}
	sort.Strings(subs)
	if len(subs) == 0 {
		return 0, nil
	}
	load := e.Accounts
	if load == nil {
		load = func(ctx context.Context) (signUpAccounts, error) { return authz.LoadKeycloakAdminClient(ctx, e.Client) }
	}
	accounts, err := load(ctx)
	if err != nil {
		return 0, fmt.Errorf("load keycloak-admin: %w", err)
	}
	realm := keycloakRealmName(tenant)
	var gone, kept []string
	defer func() {
		// What was done is written down even when the run stops halfway:
		// the next run starts from what is left.
		if err := forgetSignUps(ctx, e.Client, secret, append(gone, kept...)); err != nil {
			log.FromContext(ctx).Error(err, "forget removed sign-ups", "tenant", tenant.Name)
		}
	}()
	for _, sub := range subs {
		administers, err := e.administers(ctx, tenant, sub)
		if err != nil {
			return len(gone), err
		}
		if administers {
			log.FromContext(ctx).Info("a signed-up account that now administers is kept", "tenant", tenant.Name, "account", sub)
			kept = append(kept, sub)
			continue
		}
		if err := accounts.DeleteUser(ctx, realm, sub); err != nil {
			return len(gone), err
		}
		for _, d := range e.Departures {
			if err := d.PersonRemoved(ctx, realm, sub); err != nil {
				return len(gone), err
			}
		}
		gone = append(gone, sub)
	}
	return len(gone), nil
}

// administers reports whether sub holds an administrator's position in the
// tenant, given by an administrator after the account was made.
func (e *SignUpExpiry) administers(ctx context.Context, tenant *gentianov1alpha1.Tenant, sub string) (bool, error) {
	if e.Rights == nil {
		return false, nil
	}
	held, err := rights.HoldsAnyPosition(ctx, e.Rights, tenant.Name, sub,
		[]string{rights.PositionTenantAdministrator, rights.PositionAppAdministrator})
	if errors.Is(err, rights.ErrInvalidID) {
		return false, nil
	}
	return held, err
}
