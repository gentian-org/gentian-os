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
	"fmt"
	"sort"
	"strings"
	"time"

	"filippo.io/age"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
)

// A sign-up tenant's data, put back to its saved state after every nightly
// removal.
//
// Removing a visitor's account leaves what they put into the apps and the
// desktop. The tenant's administrator sets the tenant up as it should look
// -- apps, their settings, sample data, the background -- and takes a
// backup marked as the saved state (kubectl gentian tenants save-state;
// TenantExportSavedStateLabel). After each removal the runner starts a
// restore of the newest such backup that is Ready, data only
// (TenantRestore spec.dataOnly): the apps' data and the desktop's database
// go back to it, while the realm, the rights store's entries and the
// mailboxes stay as they are. The restore is an ordinary TenantRestore,
// run by its own reconciler, labeled signUpResetLabel; the last few are
// kept to read, older ones deleted.
//
// A tenant without a saved state is said so in its events, and nothing is
// restored. The component a tenant names to be told of confirmed sign-ups
// is left out of the restore (resetApps): what it has not passed on yet
// would be lost.
//
// The saved state is encrypted to a key of its own, not to the platform's:
// the export reconciler sets the recipient of a saved-state export to the
// tenant's saved-state key (savedStateKeySecret in the tenant's namespace,
// made the first time), and the nightly restore names that Secret as its
// identity. The platform's backup identity stays off the cluster's hands,
// and this key opens the saved states of this one tenant and nothing else.

const (
	// reasonSignUpReset is the event reason of the nightly restore.
	reasonSignUpReset = "SignUpReset"
	// signUpResetLabel marks the restores the runner starts.
	signUpResetLabel = "gentianos.io/sign-up-reset"
	// signUpResetsKept is how many of those restores are kept.
	signUpResetsKept = 3
	// savedStateKeySecret holds the tenant's saved-state key: identity
	// (AGE-SECRET-KEY-1...) and recipient (age1...).
	savedStateKeySecret = "saved-state-key"
)

// ensureSavedStateKey answers the recipient of the tenant's saved-state
// key, making the key the first time.
func ensureSavedStateKey(ctx context.Context, c client.Client, namespace, tenant string) (string, error) {
	secret := &corev1.Secret{}
	err := c.Get(ctx, types.NamespacedName{Name: savedStateKeySecret, Namespace: namespace}, secret)
	if err == nil {
		if r := string(secret.Data["recipient"]); strings.HasPrefix(r, "age1") && len(secret.Data["identity"]) > 0 {
			return r, nil
		}
		return "", fmt.Errorf("secret %s/%s holds no saved-state key", namespace, savedStateKeySecret)
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	id, err := age.GenerateX25519Identity() //nolint:staticcheck // SA1019: classic X25519 keys stay supported alongside hybrid ones
	if err != nil {
		return "", err
	}
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: savedStateKeySecret, Namespace: namespace,
			Labels: map[string]string{"gentianos.io/tenant": tenant}},
		Data: map[string][]byte{"identity": []byte(id.String()), "recipient": []byte(id.Recipient().String())},
	}
	if err := c.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return ensureSavedStateKey(ctx, c, namespace, tenant)
		}
		return "", err
	}
	return id.Recipient().String(), nil
}

// savedState is the newest Ready export of the tenant marked as its saved
// state, or nil.
func savedState(ctx context.Context, c client.Client, namespace string) (*gentianov1alpha1.TenantExport, error) {
	exports := &gentianov1alpha1.TenantExportList{}
	if err := c.List(ctx, exports, client.InNamespace(namespace),
		client.MatchingLabels{gentianov1alpha1.TenantExportSavedStateLabel: "true"}); err != nil {
		return nil, err
	}
	var newest *gentianov1alpha1.TenantExport
	for i := range exports.Items {
		x := &exports.Items[i]
		if x.DeletionTimestamp != nil || x.Status.Phase != gentianov1alpha1.TenantExportPhaseReady {
			continue
		}
		if newest == nil || x.CreationTimestamp.After(newest.CreationTimestamp.Time) ||
			(x.CreationTimestamp.Equal(&newest.CreationTimestamp) && x.Name > newest.Name) {
			newest = x
		}
	}
	return newest, nil
}

// reset starts the restore of the tenant's saved state.
func (e *SignUpExpiry) reset(ctx context.Context, tenant *gentianov1alpha1.Tenant, now time.Time) error {
	// A tenant that sleeps is restored into on a night after it has woken:
	// a restore started now would be refused.
	if tenant.Asleep(now) || sleeps(tenant) {
		return nil
	}
	namespace := backup.TenantNamespace(tenant)
	saved, err := savedState(ctx, e.Client, namespace)
	if err != nil {
		return err
	}
	if saved == nil {
		e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpReset,
			"No saved state to put the data back to: take one with kubectl gentian tenants save-state %s", tenant.Name)
		return nil
	}
	apps, err := e.resetApps(ctx, tenant, saved)
	if err != nil {
		return err
	}
	if apps != nil && len(apps) == 0 {
		e.Recorder.Eventf(tenant, corev1.EventTypeWarning, reasonSignUpReset,
			"The saved state %s holds no app to put back but the one told of sign-ups", saved.Name)
		return nil
	}
	restore := &gentianov1alpha1.TenantRestore{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sign-up-reset-" + now.UTC().Format("20060102-1504"),
			Namespace: namespace,
			Labels:    map[string]string{signUpResetLabel: "true"},
			Annotations: map[string]string{
				gentianov1alpha1.RequestedByAnnotation: "the nightly removal of the tenant's signed-up accounts",
			},
		},
		Spec: gentianov1alpha1.TenantRestoreSpec{
			ExportRef:     saved.Name,
			ConfirmTenant: tenant.Name,
			DataOnly:      true,
			Apps:          apps,
			Decryption: &gentianov1alpha1.RestoreDecryption{
				IdentitySecretRef: &gentianov1alpha1.SecretKeyRef{Name: savedStateKeySecret, Key: "identity"},
			},
		},
	}
	if err := e.Client.Create(ctx, restore); client.IgnoreAlreadyExists(err) != nil {
		return fmt.Errorf("start the restore of %s: %w", saved.Name, err)
	}
	e.Recorder.Eventf(tenant, corev1.EventTypeNormal, reasonSignUpReset,
		"Putting the apps' data and the desktop back to the saved state %s (restore %s)", saved.Name, restore.Name)
	return e.pruneResets(ctx, namespace)
}

// resetApps are the apps the nightly restore puts back: nil for every app
// the saved state holds, or, where the tenant names a component told of
// sign-ups and the saved state holds it, every installed app of the saved
// state but that one. The component keeps the sign-ups it has not passed
// on yet, and putting its data back would lose them.
func (e *SignUpExpiry) resetApps(ctx context.Context, tenant *gentianov1alpha1.Tenant, saved *gentianov1alpha1.TenantExport) ([]string, error) {
	name := tenant.SignUpNotifies()
	if name == "" {
		return nil, nil
	}
	comp := &gentianov1alpha1.Component{}
	if err := e.Client.Get(ctx, types.NamespacedName{Name: name, Namespace: backup.TenantNamespace(tenant)}, comp); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	keep := comp.Spec.ProfileRef.Name
	installed := map[string]bool{}
	for _, a := range tenant.Spec.Apps {
		installed[a.Profile] = true
	}
	held := false
	apps := []string{}
	for _, a := range saved.Status.Apps {
		if a.Name == keep {
			held = true
			continue
		}
		if a.Retained || !installed[a.Name] {
			continue
		}
		apps = append(apps, a.Name)
	}
	if !held {
		return nil, nil
	}
	sort.Strings(apps)
	return apps, nil
}

// pruneResets keeps the newest few finished nightly restores.
func (e *SignUpExpiry) pruneResets(ctx context.Context, namespace string) error {
	restores := &gentianov1alpha1.TenantRestoreList{}
	if err := e.Client.List(ctx, restores, client.InNamespace(namespace), client.MatchingLabels{signUpResetLabel: "true"}); err != nil {
		return err
	}
	items := restores.Items
	sort.Slice(items, func(i, j int) bool { return items[i].Name > items[j].Name })
	for i := range items {
		if i < signUpResetsKept || !items[i].IsTerminal() {
			continue
		}
		if err := e.Client.Delete(ctx, &items[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}
