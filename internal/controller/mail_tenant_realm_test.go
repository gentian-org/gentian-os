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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
)

// A tenant that names another realm -- here the kernel realm -- has its
// people there. Only they get a mail identity in its domain; the realm's other
// accounts, the kernel's administrators among them, get none.
func kernelRealmTenantWorld(t *testing.T) (*mailboxWorld, *gentianov1alpha1.Tenant) {
	t.Helper()
	tenant := selfhosted("ops")
	tenant.Spec.Isolation = &gentianov1alpha1.TenantIsolation{KeycloakRealm: "kernel"}
	w := newMailboxWorld(t, tenant, mailRegistry(map[string]string{
		kernelMailRegistryKey: "k.example",
		"ops":                 "ops.k.example",
	}))
	w.people.set("kernel",
		realmPerson{Username: "anna", Email: "anna@ops.k.example", Enabled: true},
		realmPerson{Username: "administrator", Email: "administrator@ops.k.example", Enabled: true})
	w.tr.Rights = newFakeRights(authz.Tuple{
		User: "user:id-anna", Relation: "holder", Object: authz.Position("ops", authz.PositionUser),
	})
	return w, tenant
}

func TestAppPasswordsOfATenantInTheKernelRealm(t *testing.T) {
	w, tenant := kernelRealmTenantWorld(t)
	if err := w.tr.syncMailAppPasswords(context.Background(), tenant); err != nil {
		t.Fatal(err)
	}
	sec := &corev1.Secret{}
	if err := w.c.Get(context.Background(), types.NamespacedName{
		Name: mailAppPasswordTenantSec, Namespace: tenantNamespaceName(tenant),
	}, sec); err != nil {
		t.Fatal(err)
	}
	if _, ok := sec.Data["anna"]; !ok || len(sec.Data) != 1 {
		keys := make([]string, 0, len(sec.Data))
		for k := range sec.Data {
			keys = append(keys, k)
		}
		t.Fatalf("app passwords for %v, want the tenant's person anna alone", keys)
	}
}

func TestStrictRecipientsOfATenantInTheKernelRealm(t *testing.T) {
	w, _ := kernelRealmTenantWorld(t)
	w.tr.MailRecipientPolicy = mailRecipientStrict
	maps := w.postfixMaps()[postfixVirtualMailboxMapsKey]
	lines := map[string]bool{}
	for _, l := range strings.Split(maps, "\n") {
		lines[l] = true
	}
	if !lines["anna@ops.k.example ops.k.example/"] {
		t.Errorf("the tenant's person is not a recipient: %q", maps)
	}
	if lines["administrator@ops.k.example ops.k.example/"] {
		t.Errorf("an account that is not the tenant's is a recipient: %q", maps)
	}
	if lines["@ops.k.example ops.k.example/"] {
		t.Errorf("the domain kept the catch-all: %q", maps)
	}
}

// The kernel domain's owners live in the kernel realm, and a key with no
// Tenant behind it is read as a realm of its name.
func TestMailOwnersForRegistryKey(t *testing.T) {
	w := newMailboxWorld(t, mailRegistry(map[string]string{kernelMailRegistryKey: "k.example"}))
	w.people.set("finnor", realmPerson{Username: "eva@finnor.example", Enabled: true})
	if realm, _, err := w.tr.mailOwnersForRegistryKey(context.Background(), kernelMailRegistryKey); err != nil || realm != "kernel" {
		t.Errorf("_kernel -> %q, %v; want kernel", realm, err)
	}
	realm, addrs, err := w.tr.mailOwnersForRegistryKey(context.Background(), "finnor")
	if err != nil || realm != "finnor" || len(addrs) != 1 || addrs[0] != "eva@finnor.example" {
		t.Errorf("finnor -> %q %v, %v; want the realm finnor and eva", realm, addrs, err)
	}
}
