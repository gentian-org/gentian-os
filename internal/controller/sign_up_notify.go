/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/authz"
	"github.com/gentian-org/gentian-os/internal/backup"
)

// Confirmed sign-ups, told to the component a tenant names
// (spec.signUp.notify).
//
// The realm's listener says when a person confirmed the address
// (user.confirmed). For a tenant that names a component, the operator then
// reads the account once -- its address and the consents it recorded
// (gentianConsent.<id>) -- and keeps them on the account's entry in the
// tenant's record of sign-ups. The runner of sign_up_expiry.go posts every
// entry not yet delivered to the component, once a minute until it answers,
// and before it removes anybody: a removed account's entry stays, marked
// removed, until its component was told, and then goes.
//
// The component declares the calls in its profile
// (requires.services.signUps): the Service, port and path. It is given a
// key of its own, SIGN_UPS_KEY in the Secret sign-ups-<component> of its
// tenant's namespace, and every request is signed with it
// (signUpSignatureHeader). A tenant that names a component whose profile
// does not declare the calls has nobody told, and says so in an event.

const (
	// signUpSignatureHeader carries "t=<unix seconds>,sig=<hex HMAC-SHA256
	// over "<t>.<body>">".
	signUpSignatureHeader = "X-Gentian-Signature"
	// signUpKeyField is the key's field in the component's Secret.
	signUpKeyField = "SIGN_UPS_KEY"
	// reasonSignUpNotify is the event reason of a delivery that cannot be
	// made.
	reasonSignUpNotify = "SignUpNotify"
	// consentAttributePrefix is the account attribute a consent is
	// recorded under at sign-up.
	consentAttributePrefix = "gentianConsent."
)

// signUpKeySecretName is the component's Secret with its key.
func signUpKeySecretName(component string) string { return "sign-ups-" + component }

// signUpUsers is the realm's side of a confirmation.
type signUpUsers interface {
	User(ctx context.Context, realm, id string) (authz.KeycloakUser, bool, error)
}

// PersonConfirmed implements membership.Confirmations: for every tenant of
// the realm that names a component to tell, the confirmed account's address
// and consents are kept on its entry, to be delivered.
func (a *RealmArrivals) PersonConfirmed(ctx context.Context, realm, sub string) error {
	tenants, err := a.tenantsOfRealm(ctx, realm, true)
	if err != nil {
		return err
	}
	for _, tenant := range tenants {
		if tenant.SignUpNotifies() == "" {
			continue
		}
		secret, err := signUpRecord(ctx, a.Client, tenant.Name)
		if err != nil {
			return err
		}
		if secret == nil {
			continue
		}
		raw, ok := secret.Data[sub]
		if !ok {
			// Not an account made on the registration page: an invited
			// person confirming an address is nobody's sign-up.
			continue
		}
		entry := readSignUpEntry(raw)
		if entry.ConfirmedAt != nil {
			continue
		}
		users, err := a.signUpUsers(ctx)
		if err != nil {
			return err
		}
		user, found, err := users.User(ctx, realm, sub)
		if err != nil {
			return fmt.Errorf("read the confirmed account in %s: %w", realm, err)
		}
		if !found || user.Email == "" {
			continue
		}
		now := time.Now().UTC().Truncate(time.Second)
		entry.ConfirmedAt = &now
		entry.Email = user.Email
		entry.Consents = consentsOf(user.Attributes)
		if err := writeSignUpEntry(ctx, a.Client, secret, sub, entry); err != nil {
			return fmt.Errorf("keep the confirmed sign-up in %s: %w", tenant.Name, err)
		}
	}
	return nil
}

func (a *RealmArrivals) signUpUsers(ctx context.Context) (signUpUsers, error) {
	if a.Users != nil {
		return a.Users(ctx)
	}
	return authz.LoadKeycloakAdminClient(ctx, a.Client)
}

// consentsOf are the consents an account recorded, by id.
func consentsOf(attributes map[string][]string) map[string]string {
	out := map[string]string{}
	for name, values := range attributes {
		id, ok := strings.CutPrefix(name, consentAttributePrefix)
		if !ok || id == "" || len(values) == 0 {
			continue
		}
		out[id] = values[0]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// signUpConsent is one consent as the component is told it.
type signUpConsent struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	At      string `json:"at"`
}

// signUpNotice is what the component is told of one sign-up.
type signUpNotice struct {
	ID          string          `json:"id"`
	Tenant      string          `json:"tenant"`
	Account     string          `json:"account"`
	Email       string          `json:"email"`
	ConfirmedAt time.Time       `json:"confirmedAt"`
	Consents    []signUpConsent `json:"consents"`
}

func noticeOf(tenant, sub string, e signUpEntry) signUpNotice {
	n := signUpNotice{ID: tenant + "/" + sub, Tenant: tenant, Account: sub, Email: e.Email, Consents: []signUpConsent{}}
	if e.ConfirmedAt != nil {
		n.ConfirmedAt = *e.ConfirmedAt
	}
	for id, value := range e.Consents {
		version, at, _ := strings.Cut(value, "@")
		n.Consents = append(n.Consents, signUpConsent{ID: id, Version: version, At: at})
	}
	sort.Slice(n.Consents, func(i, j int) bool { return n.Consents[i].ID < n.Consents[j].ID })
	return n
}

// signSignUp is the signature header of body under key at t.
func signSignUp(key []byte, body []byte, t time.Time) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(ts + "."))
	mac.Write(body)
	return "t=" + ts + ",sig=" + hex.EncodeToString(mac.Sum(nil))
}

// deliver tells the tenant's component of every confirmed sign-up it has
// not been told of yet.
func (e *SignUpExpiry) deliver(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	secret, err := signUpRecord(ctx, e.Client, tenant.Name)
	if err != nil || secret == nil {
		return err
	}
	var pending []string
	for sub, raw := range secret.Data {
		if readSignUpEntry(raw).pending() {
			pending = append(pending, sub)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	sort.Strings(pending)
	target, key, err := e.signUpTarget(ctx, tenant)
	if err != nil || target == "" {
		return err
	}
	for _, sub := range pending {
		entry := readSignUpEntry(secret.Data[sub])
		body, err := json.Marshal(noticeOf(tenant.Name, sub, entry))
		if err != nil {
			return err
		}
		if err := e.post(ctx, target, key, body); err != nil {
			// The rest wait with it: a minute later, in the same order.
			return err
		}
		if entry.Removed {
			if err := forgetSignUps(ctx, e.Client, secret, []string{sub}); err != nil {
				return err
			}
			continue
		}
		entry.Delivered = true
		if err := writeSignUpEntry(ctx, e.Client, secret, sub, entry); err != nil {
			return err
		}
	}
	log.FromContext(ctx).Info("confirmed sign-ups told", "tenant", tenant.Name, "component", tenant.SignUpNotifies(), "count", len(pending))
	return nil
}

// signUpTarget is where the tenant's component takes sign-ups and the key
// they are signed with, or "" when the component cannot be told: it is not
// installed, or its profile does not declare the calls.
func (e *SignUpExpiry) signUpTarget(ctx context.Context, tenant *gentianov1alpha1.Tenant) (string, []byte, error) {
	name := tenant.SignUpNotifies()
	namespace := backup.TenantNamespace(tenant)
	comp := &gentianov1alpha1.Component{}
	if err := e.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, comp); err != nil {
		if apierrors.IsNotFound(err) {
			e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpNotify,
				"Confirmed sign-ups wait: the component %s is not installed", name)
			return "", nil, nil
		}
		return "", nil, err
	}
	profile, err := getProfileFor(ctx, e.Client, comp.Spec.ProfileRef.Name, comp.Spec.ProfileRef.Digest)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil, nil
		}
		return "", nil, err
	}
	services := profile.Services()
	if services == nil || services.SignUps == nil {
		e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpNotify,
			"Confirmed sign-ups wait: the profile of %s does not declare requires.services.signUps", name)
		return "", nil, nil
	}
	key, err := e.signUpKey(ctx, tenant, namespace, name)
	if err != nil {
		return "", nil, err
	}
	s := services.SignUps
	path := s.Path
	if path == "" {
		path = "/"
	}
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s", s.Service, namespace, s.Port, path), key, nil
}

// signUpKey is the component's key, written the first time it is asked
// for: SIGN_UPS_KEY of the Secret sign-ups-<component> in its namespace.
func (e *SignUpExpiry) signUpKey(ctx context.Context, tenant *gentianov1alpha1.Tenant, namespace, component string) ([]byte, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: signUpKeySecretName(component), Namespace: namespace}
	err := e.Client.Get(ctx, key, secret)
	if err == nil {
		if k := secret.Data[signUpKeyField]; len(k) >= 32 {
			return k, nil
		}
		return nil, fmt.Errorf("secret %s holds no %s", key, signUpKeyField)
	}
	if !apierrors.IsNotFound(err) {
		return nil, err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	value := []byte(hex.EncodeToString(raw))
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
			Labels: map[string]string{"gentianos.io/tenant": tenant.Name, "gentianos.io/component": component}},
		Data: map[string][]byte{signUpKeyField: value},
	}
	if err := e.Client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return e.signUpKey(ctx, tenant, namespace, component)
		}
		return nil, err
	}
	return value, nil
}

// post sends one notice; a 2xx answer is a delivery.
func (e *SignUpExpiry) post(ctx context.Context, target string, key, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(signUpSignatureHeader, signSignUp(key, body, e.now()))
	httpClient := e.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("the component answered " + resp.Status)
	}
	return nil
}
