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
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/componentkeys"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/registrar"
)

func accountCommissionProfile(name string) *gentianov1alpha1.ComponentProfile {
	profile := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name}}
	profile.Spec.Requires = &gentianov1alpha1.RequirementSpec{
		Services: &gentianov1alpha1.ServiceRequirements{Accounts: &gentianov1alpha1.AccountsRequirement{Commission: true}},
	}
	return profile
}

func accountsTenant(name string, commissioners ...gentianov1alpha1.TenantComponentRef) *gentianov1alpha1.Tenant {
	t := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name}}
	t.Spec.AccountCommissioners = commissioners
	return t
}

func registrarsAccountList(t *testing.T, c client.Client) (string, []registrar.AccountCommissioner) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Name: "registrar-account-commissioners", Namespace: layout.Namespace(layout.Control)}
	if err := c.Get(context.Background(), key, cm); err != nil {
		t.Fatalf("the registrar's list: %v", err)
	}
	raw := cm.Data["keys.json"]
	keys, err := registrar.ParseAccountCommissioners([]byte(raw))
	if err != nil {
		t.Fatalf("the registrar refuses the operator's list: %v\n%s", err, raw)
	}
	return raw, keys
}

// A component that declares it commissions accounts is given a key and the
// registrar's address, and the registrar's list holds its hash with the
// tenants that name it, and with nothing until one does. A tenant that names
// a component whose profile does not declare it grants nothing.
func TestRegistrarListHoldsAnAccountCommissionerOnlyForTheTenantsThatNameIt(t *testing.T) {
	ctx := context.Background()
	scheme := rightsScheme(t)
	commerce := rightsComponent("team", "commerce")
	plain := rightsComponent("team", "plain")
	profiles := map[string]*gentianov1alpha1.ComponentProfile{
		"commerce": accountCommissionProfile("commerce"), "plain": rightsProfile("plain", true),
	}
	customers := accountsTenant("customers",
		gentianov1alpha1.TenantComponentRef{Tenant: "team", Profile: "commerce"},
		gentianov1alpha1.TenantComponentRef{Tenant: "team", Profile: "plain"})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		rightsTenant("team"), commerce, plain, profiles["commerce"], profiles["plain"], customers, accountsTenant("other"),
	).Build()
	components := &ComponentReconciler{Client: c, Scheme: scheme, RegistrarURL: "http://registrar.test:9445"}
	for _, comp := range []*gentianov1alpha1.Component{commerce, plain} {
		if err := components.ensureRightsCheck(ctx, comp, defaultTenantName(comp), profiles[comp.Name]); err != nil {
			t.Fatal(err)
		}
	}
	secret := rightsSecret(t, c, commerce)
	if got := string(secret.Data[registrarURLKey]); got != "http://registrar.test:9445" {
		t.Fatalf("the commerce component's Secret carries the registrar at %q", got)
	}
	if _, has := rightsSecret(t, c, plain).Data[registrarURLKey]; has {
		t.Fatal("a component that makes no accounts is told where the registrar is")
	}

	r := &GatewayPlatformReconciler{Client: c}
	if err := r.ensureRegistrarAccountCommissioners(ctx); err != nil {
		t.Fatal(err)
	}
	raw, keys := registrarsAccountList(t, c)
	if len(keys) != 1 || keys[0].Tenant != "team" || keys[0].Component != "commerce" ||
		keys[0].KeyHash != componentkeys.Hash(string(secret.Data[rightsCheckKeyKey])) ||
		!slices.Equal(keys[0].Tenants, []string{"customers"}) {
		t.Fatalf("the list is %s", raw)
	}
	if strings.Contains(raw, string(secret.Data[rightsCheckKeyKey])) {
		t.Fatal("the list carries a key itself")
	}

	// The tenant stops naming it: the list is written empty, not left.
	current := &gentianov1alpha1.Tenant{}
	if err := c.Get(ctx, types.NamespacedName{Name: "customers"}, current); err != nil {
		t.Fatal(err)
	}
	current.Spec.AccountCommissioners = nil
	if err := c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if err := r.ensureRegistrarAccountCommissioners(ctx); err != nil {
		t.Fatal(err)
	}
	if after, keys := registrarsAccountList(t, c); len(keys) != 0 {
		t.Fatalf("after the tenant stopped naming it: %s", after)
	}
}

// A component that commissions accounts reaches the control namespace,
// where the registrar is.
func TestAnAccountCommissionerReachesTheRegistrar(t *testing.T) {
	r := &ComponentReconciler{}
	if got := r.componentEgressNamespaces(accountCommissionProfile("commerce"), nil); !slices.Contains(got, layout.Namespace(layout.Control)) {
		t.Fatalf("an account commissioner's namespaces: %v", got)
	}
}

// A sign-up tenant that names a component that makes accounts projects
// commissionedAccounts, which composes the step its links end signed in
// with; the XRD declares it, and a tenant that names none projects nothing.
func TestCommissionedAccountsReachTheXTenant(t *testing.T) {
	r := &TenantReconciler{
		Client:       fake.NewClientBuilder().WithScheme(appStoreScheme(t)).Build(),
		KernelDomain: "k.example", TenancyMode: "multi",
	}
	tenant := &gentianov1alpha1.Tenant{}
	tenant.Name = "customers"
	tenant.Spec.DisplayName = "Customers"
	tenant.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Enabled: true}
	signUpOf := func() map[string]interface{} {
		xr, err := r.buildXTenant(context.Background(), tenant)
		if err != nil {
			t.Fatal(err)
		}
		signUp, _ := xr.Object["spec"].(map[string]interface{})["signUp"].(map[string]interface{})
		return signUp
	}
	if signUp := signUpOf(); signUp["commissionedAccounts"] != nil {
		t.Fatalf("a tenant that names no component projects commissionedAccounts: %v", signUp)
	}
	tenant.Spec.AccountCommissioners = []gentianov1alpha1.TenantComponentRef{{Tenant: "team", Profile: "commerce"}}
	if signUp := signUpOf(); signUp["commissionedAccounts"] != true {
		t.Fatalf("commissionedAccounts is not projected: %v", signUp)
	}
	xrd, err := os.ReadFile("../../crossplane/xrds/tenant.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(xrd), "commissionedAccounts:") {
		t.Error("crossplane/xrds/tenant.yaml does not declare signUp.commissionedAccounts")
	}
}
