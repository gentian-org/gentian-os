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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
)

// The addresses a tenant that admits by approval has approved.
//
// An approval is of an address, not of one account: an account made with an
// approved address is seated at once, also when the nightly removal took the
// one before it, and also when nobody had registered yet when the address
// was approved. Kept as a Secret per tenant in the operator's namespace
// beside the record of sign-ups, one key per address -- its digest, since an
// address is no Secret key. The tenant owns the Secret, so that a later
// tenant of the same name does not start with it.

// maxApprovedSignUps bounds the list: a Secret holds one mebibyte.
const maxApprovedSignUps = 2000

// approvedSignUpsName is the Secret that lists a tenant's approved addresses.
func approvedSignUpsName(tenant string) string { return "tenant-" + tenant + "-approved-sign-ups" }

func normalAddress(address string) string { return strings.ToLower(strings.TrimSpace(address)) }

func approvedKey(address string) string {
	sum := sha256.Sum256([]byte(normalAddress(address)))
	return hex.EncodeToString(sum[:])
}

// approvedSignUps reads a tenant's list, or nil when it has none.
func (s *SignUpAdmission) approvedSignUps(ctx context.Context, tenant string) (*corev1.Secret, error) {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Name: approvedSignUpsName(tenant), Namespace: signUpRecordNamespace()}
	if err := s.Client.Get(ctx, key, secret); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return secret, nil
}

// isApproved reports whether the list holds the address.
func isApproved(list *corev1.Secret, address string) bool {
	if list == nil || normalAddress(address) == "" {
		return false
	}
	_, ok := list.Data[approvedKey(address)]
	return ok
}

// approvedAddresses are the list's entries, by address.
func approvedAddresses(list *corev1.Secret) []applifecycle.ApprovedSignUp {
	out := []applifecycle.ApprovedSignUp{}
	if list == nil {
		return out
	}
	for _, raw := range list.Data {
		var a applifecycle.ApprovedSignUp
		if json.Unmarshal(raw, &a) == nil && a.Address != "" {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out
}

// approveAddress puts an address on the list. One that is there keeps its
// entry: who approved it first, and when.
func (s *SignUpAdmission) approveAddress(ctx context.Context, tenant *gentianov1alpha1.Tenant, address, by string) error {
	list, err := s.approvedSignUps(ctx, tenant.Name)
	if err != nil || isApproved(list, address) {
		return err
	}
	if list != nil && len(list.Data) >= maxApprovedSignUps {
		return fmt.Errorf("%w: it holds %d", applifecycle.ErrApprovedSignUpsFull, maxApprovedSignUps)
	}
	value, err := json.Marshal(applifecycle.ApprovedSignUp{
		Address: normalAddress(address), ApprovedAt: s.now().UTC().Truncate(time.Second), By: by})
	if err != nil {
		return err
	}
	if list == nil {
		list = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: approvedSignUpsName(tenant.Name), Namespace: signUpRecordNamespace(),
				Labels: map[string]string{"gentianos.io/tenant": tenant.Name, "gentianos.io/record": "approved-sign-ups"},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: gentianov1alpha1.GroupVersion.String(), Kind: "Tenant", Name: tenant.Name, UID: tenant.UID}},
			},
			Data: map[string][]byte{approvedKey(address): value},
		}
		err := s.Client.Create(ctx, list)
		if !apierrors.IsAlreadyExists(err) {
			return err
		}
	}
	// A merge patch of one key, so that two approvals at once do not
	// overwrite each other.
	return patchSignUpRecord(ctx, s.Client, list, map[string]any{approvedKey(address): value})
}

// withdrawAddress takes an address off the list, and answers whether it was
// on it.
func (s *SignUpAdmission) withdrawAddress(ctx context.Context, tenant, address string) (bool, error) {
	list, err := s.approvedSignUps(ctx, tenant)
	if err != nil || !isApproved(list, address) {
		return false, err
	}
	return true, forgetSignUps(ctx, s.Client, list, []string{approvedKey(address)})
}
