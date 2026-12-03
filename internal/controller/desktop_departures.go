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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A removed person, told to the desktop.
//
// The desktop keeps rows of its own for a person (their settings, their
// tiles, the notices they dismissed) and cannot learn on its own that the
// person is gone: it holds no credential to ask the realm. So when the realm
// says a person is removed (membership.Departures), the operator tells the
// desktop of every tenant whose people are in that realm: it posts
// {"sub": "<sub>"} to the desktop's API, at a path the edge does not route,
// signed the way sign-up notices are (signSignUp) with a key of the
// tenant's own: DEPARTURES_KEY in the Secret departures-desktop of the
// tenant's namespace, which the desktop mounts.
//
// A departure is first written down -- one key per person in a Secret per
// tenant in the operator's namespace, tenant-<name>-desktop-departures --
// and then posted. A desktop that does not answer is told again, once a
// minute, until it does; only then is the departure forgotten. A tenant
// that runs no desktop is not told and keeps nothing.

const (
	// desktopDeparturesKeySecret is the tenant's Secret with the key.
	desktopDeparturesKeySecret = "departures-desktop"
	// desktopDeparturesKeyField is the key's field in it.
	desktopDeparturesKeyField = "DEPARTURES_KEY"
	// desktopDeparturesPath is where the desktop's API takes a departure.
	desktopDeparturesPath = "/platform/v1/departures"
	// desktopAPIContract is the desktop's API as its profile provides it:
	// its Service and port are the ones a departure is posted to.
	desktopAPIContract = "desktop-api"
	// desktopDeparturesTick is how often the departures not yet told are
	// posted again.
	desktopDeparturesTick = time.Minute
	// desktopDeparturesRecordLabel marks the records.
	desktopDeparturesRecordLabel = "desktop-departures"
)

// desktopDeparturesRecordName is the Secret that lists a tenant's
// departures the desktop is still to be told of.
func desktopDeparturesRecordName(tenant string) string {
	return "tenant-" + tenant + "-desktop-departures"
}

// DesktopDepartures tells the desktop of every tenant of a realm that a
// person of that realm was removed (membership.Departures), and is the
// Runnable on the leader that tells it again until it answered.
type DesktopDepartures struct {
	Client client.Client
	// HTTP posts departures; nil is the default client.
	HTTP *http.Client
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// NeedLeaderElection implements manager.LeaderElectionRunnable: one
// operator tells again.
func (d *DesktopDepartures) NeedLeaderElection() bool { return true }

// Start tells again, once a minute, until the manager stops.
func (d *DesktopDepartures) Start(ctx context.Context) error {
	ticker := time.NewTicker(desktopDeparturesTick)
	defer ticker.Stop()
	for {
		if err := d.Pass(ctx); err != nil {
			log.FromContext(ctx).Error(err, "desktop departures")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (d *DesktopDepartures) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// PersonRemoved implements membership.Departures: the departure is written
// down for every tenant of the realm that runs a desktop, and posted once.
// A desktop that does not answer now is not an error: the record is what
// it is told from again.
func (d *DesktopDepartures) PersonRemoved(ctx context.Context, realm, sub string) error {
	if !personID.MatchString(sub) {
		// Not an id the desktop keeps anything under.
		return nil
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := d.Client.List(ctx, tenants); err != nil {
		return err
	}
	for i := range tenants.Items {
		tenant := &tenants.Items[i]
		if tenant.DeletionTimestamp != nil || keycloakRealmName(tenant) != realm {
			continue
		}
		desktop, err := d.desktop(ctx, tenant)
		if err != nil {
			return err
		}
		if desktop == nil {
			continue
		}
		if err := d.record(ctx, tenant.Name, sub); err != nil {
			return fmt.Errorf("keep the departure for the desktop of %s: %w", tenant.Name, err)
		}
		if err := d.tell(ctx, tenant, desktop); err != nil {
			log.FromContext(ctx).Info("the desktop was not told of a departure yet; told again in a minute",
				"tenant", tenant.Name, "error", err.Error())
		}
	}
	return nil
}

// Pass hands every tenant's desktop its key, and posts every departure a
// desktop is still to be told of. A record whose tenant is gone, or runs
// no desktop any more, goes: there is nobody to tell.
func (d *DesktopDepartures) Pass(ctx context.Context) error {
	tenants := &gentianov1alpha1.TenantList{}
	if err := d.Client.List(ctx, tenants); err != nil {
		return err
	}
	byName := map[string]*gentianov1alpha1.Tenant{}
	var errs []error
	for i := range tenants.Items {
		tenant := &tenants.Items[i]
		if tenant.DeletionTimestamp != nil {
			continue
		}
		byName[tenant.Name] = tenant
		desktop, err := d.desktop(ctx, tenant)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if desktop == nil {
			continue
		}
		// Written ahead of the first departure, so that the desktop has
		// mounted it by the time it is first told.
		if _, err := d.key(ctx, tenant); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: the desktop's departures key: %w", tenant.Name, err))
		}
	}
	records := &corev1.SecretList{}
	if err := d.Client.List(ctx, records, client.InNamespace(signUpRecordNamespace()),
		client.MatchingLabels{"gentianos.io/record": desktopDeparturesRecordLabel}); err != nil {
		return errors.Join(append(errs, err)...)
	}
	for i := range records.Items {
		secret := &records.Items[i]
		if len(secret.Data) == 0 {
			continue
		}
		tenant := byName[secret.Labels["gentianos.io/tenant"]]
		var desktop *gentianov1alpha1.Component
		if tenant != nil {
			var err error
			if desktop, err = d.desktop(ctx, tenant); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if desktop == nil {
			if err := d.Client.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := d.tell(ctx, tenant, desktop); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: tell the desktop of departures: %w", tenant.Name, err))
		}
	}
	return errors.Join(errs...)
}

// desktop is the tenant's desktop, or nil when it runs none.
func (d *DesktopDepartures) desktop(ctx context.Context, tenant *gentianov1alpha1.Tenant) (*gentianov1alpha1.Component, error) {
	comp := &gentianov1alpha1.Component{}
	key := types.NamespacedName{Name: DesktopComponentName, Namespace: tenant.NamespaceName()}
	if err := d.Client.Get(ctx, key, comp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if comp.DeletionTimestamp != nil {
		return nil, nil
	}
	return comp, nil
}

// record writes one departure down. A merge patch of one key, so that two
// departures at once do not overwrite each other.
func (d *DesktopDepartures) record(ctx context.Context, tenant, sub string) error {
	value := []byte(d.now().UTC().Format(time.RFC3339))
	key := types.NamespacedName{Name: desktopDeparturesRecordName(tenant), Namespace: signUpRecordNamespace()}
	secret := &corev1.Secret{}
	err := d.Client.Get(ctx, key, secret)
	if apierrors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
				Labels: map[string]string{"gentianos.io/tenant": tenant, "gentianos.io/record": desktopDeparturesRecordLabel}},
			Data: map[string][]byte{sub: value},
		}
		err = d.Client.Create(ctx, secret)
		if err == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
		err = d.Client.Get(ctx, key, secret)
	}
	if err != nil {
		return err
	}
	return patchSignUpRecord(ctx, d.Client, secret, map[string]any{sub: value})
}

// tell posts every departure of the tenant's record to its desktop, and
// forgets each one the desktop answered.
func (d *DesktopDepartures) tell(ctx context.Context, tenant *gentianov1alpha1.Tenant, desktop *gentianov1alpha1.Component) error {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: desktopDeparturesRecordName(tenant.Name), Namespace: signUpRecordNamespace()}
	if err := d.Client.Get(ctx, key, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if len(secret.Data) == 0 {
		return nil
	}
	subs := make([]string, 0, len(secret.Data))
	for sub := range secret.Data {
		subs = append(subs, sub)
	}
	sort.Strings(subs)
	target, err := d.target(ctx, desktop)
	if err != nil {
		return err
	}
	signingKey, err := d.key(ctx, tenant)
	if err != nil {
		return err
	}
	var told []string
	var failed error
	for _, sub := range subs {
		body, err := json.Marshal(map[string]string{"sub": sub})
		if err != nil {
			return err
		}
		if err := d.post(ctx, target, signingKey, body); err != nil {
			// The rest wait with it: a minute later, in the same order.
			failed = err
			break
		}
		told = append(told, sub)
	}
	if len(told) > 0 {
		if err := forgetSignUps(ctx, d.Client, secret, told); err != nil {
			return err
		}
		log.FromContext(ctx).Info("the desktop was told of departures", "tenant", tenant.Name, "count", len(told))
	}
	return failed
}

// target is the desktop's address for departures: the Service and port of
// the API its profile provides.
func (d *DesktopDepartures) target(ctx context.Context, desktop *gentianov1alpha1.Component) (string, error) {
	profile, err := getProfileFor(ctx, d.Client, desktop.Spec.ProfileRef.Name, desktop.Spec.ProfileRef.Digest)
	if err != nil {
		return "", err
	}
	for _, p := range profile.Spec.Provides {
		if p.Name == desktopAPIContract && p.Endpoint != nil && p.Endpoint.Service != "" && p.Endpoint.Port != 0 {
			return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d%s",
				p.Endpoint.Service, desktop.Namespace, p.Endpoint.Port, desktopDeparturesPath), nil
		}
	}
	return "", fmt.Errorf("the profile %s provides no %s", profile.Name, desktopAPIContract)
}

// key is the tenant's departures key, written the first time it is asked
// for.
func (d *DesktopDepartures) key(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]byte, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: desktopDeparturesKeySecret, Namespace: tenant.NamespaceName()}
	err := d.Client.Get(ctx, key, secret)
	if err == nil {
		if k := secret.Data[desktopDeparturesKeyField]; len(k) >= 32 {
			return k, nil
		}
		return nil, fmt.Errorf("secret %s holds no %s", key, desktopDeparturesKeyField)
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
			Labels: map[string]string{"gentianos.io/tenant": tenant.Name, "gentianos.io/component": DesktopComponentName}},
		Data: map[string][]byte{desktopDeparturesKeyField: value},
	}
	if err := d.Client.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return d.key(ctx, tenant)
		}
		return nil, err
	}
	return value, nil
}

// post sends one departure; a 2xx answer means the desktop was told.
func (d *DesktopDepartures) post(ctx context.Context, target string, key, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(signUpSignatureHeader, signSignUp(key, body, d.now()))
	httpClient := d.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errors.New("the desktop answered " + resp.Status)
	}
	return nil
}
