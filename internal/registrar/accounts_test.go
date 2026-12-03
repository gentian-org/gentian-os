/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/componentkeys"
	"github.com/gentian-org/gentian-os/internal/registrar"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// CommissionAccount makes an account unless the address has one
// (taken@example.com, or an address made before), and answers a link.
func (f *fakeIdentity) CommissionAccount(ctx context.Context, r identity.Realm, req identity.Commission) (identity.Commissioned, error) {
	f.note(ctx, r)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastCommission = req
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !strings.Contains(email, "@") {
		return identity.Commissioned{}, errNotAnAddress
	}
	if f.commissioned == nil {
		f.commissioned = map[string]bool{}
	}
	if email == "taken@example.com" || f.commissioned[r.Name()+"/"+email] {
		return identity.Commissioned{}, identity.ErrConflict
	}
	f.commissioned[r.Name()+"/"+email] = true
	id := "made-" + strings.Split(email, "@")[0]
	return identity.Commissioned{
		Person: identity.Person{ID: id, Username: email, Email: email, Enabled: true, Pending: true},
		Link:   "https://id.example/realms/" + r.Name() + "/login-actions/action-token?key=" + id, ExpiresAt: 42,
	}, nil
}

const (
	commerceKey = "key-of-the-commerce-service"
	shopKey     = "key-of-the-shop"
	accounts    = "/v1/tenants/customers/accounts"
)

// signUpTenants are a tenant that takes sign-ups and gives its sign-ups the
// position customer, one that takes none, and one that shares another's
// realm.
func signUpTenants() fakeTenants {
	customers := ownRealm("customers")
	customers.SignUp = true
	customers.SignUpPositions = []string{"customer"}
	shared := ownRealm("annex")
	shared.SignUp, shared.Realm = true, "customers"
	return fakeTenants{"customers": customers, "demo": ownRealm("demo"), "annex": shared}
}

// commissioners is the operator's list: the commerce service of tenant
// team, named by customers, demo and annex; the shop, named by nobody here.
func commissioners() []registrar.AccountCommissioner {
	return []registrar.AccountCommissioner{
		{Key: componentkeys.Key{Tenant: "team", Component: "commerce", KeyHash: componentkeys.Hash(commerceKey)},
			Tenants: []string{"annex", "customers", "demo"}},
		{Key: componentkeys.Key{Tenant: "team", Component: "shop", KeyHash: componentkeys.Hash(shopKey)},
			Tenants: []string{"other"}},
	}
}

func startCommissioning(t *testing.T) (*harness, *fakeIdentity, *registrar.AccountCommissioners) {
	t.Helper()
	f := newFakeIdentity("customers", "demo")
	h := startWithTenants(t, f, nil, signUpTenants(), newFakeMailboxes())
	h.commissioners.Set(commissioners())
	h.rights.positions["customer"] = true
	return h, f, h.commissioners
}

// A component the tenant names makes an account for a new address: it
// holds the tenant's sign-up positions and nothing else, the answer carries
// the link, short-lived, and the act is recorded with the component as who
// acted. The same address again gets no account and no link.
func TestANamedComponentMakesAnAccountWithALink(t *testing.T) {
	h, f, _ := startCommissioning(t)

	status, body := h.do(t, http.MethodPost, accounts, commerceKey, `{"email":"Ada@Example.com"}`)
	if status != http.StatusCreated {
		t.Fatalf("made: %d %v", status, body)
	}
	account, _ := body["account"].(map[string]any)
	if account["id"] != "made-ada" || account["email"] != "ada@example.com" {
		t.Fatalf("the account: %v", body)
	}
	if link, _ := body["link"].(string); !strings.Contains(link, "/realms/customers/") || body["expiresAt"] != float64(42) {
		t.Fatalf("the link: %v", body)
	}
	if got := h.rights.positionsOf("customers", "made-ada"); strings.Join(got, ",") != "customer" {
		t.Fatalf("the account holds %v", got)
	}
	if last := h.rights.asked[len(h.rights.asked)-1]; !strings.HasSuffix(last, " as component:team/commerce") {
		t.Errorf("the operator was asked %q", last)
	}
	if f.lastCommission.Lifespan != registrar.CommissionedLinkLifespan || f.lastCommission.Lifespan > 15*time.Minute {
		t.Errorf("the link lives %v", f.lastCommission.Lifespan)
	}
	if f.lastCommission.ClientID != "gentian-edge-customers" {
		t.Errorf("the link is for the client %q", f.lastCommission.ClientID)
	}
	logged := h.logged.String()
	if !strings.Contains(logged, "action=commission-account") || !strings.Contains(logged, "principal=component:team/commerce") ||
		!strings.Contains(logged, `decision="account_commissioner tenant:customers"`) {
		t.Errorf("the record: %s", logged)
	}
	if strings.Contains(logged, "login-actions") {
		t.Errorf("the link was logged: %s", logged)
	}

	asked := len(h.rights.asked)
	status, body = h.do(t, http.MethodPost, accounts, commerceKey, `{"email":"ada@example.com"}`)
	if status != http.StatusConflict || body["exists"] != true || body["link"] != nil || body["account"] != nil {
		t.Fatalf("again: %d %v", status, body)
	}
	if len(h.rights.asked) != asked {
		t.Errorf("an existing address was given something: %v", h.rights.asked[asked:])
	}
	if !strings.Contains(h.logged.String(), "action=commission-account-exists") {
		t.Errorf("the call for an existing address is not recorded: %s", h.logged.String())
	}
}

// Everything else is refused before the realm is reached: no key, a
// person's token, a key nobody lists, a component the tenant does not name,
// a tenant that takes no sign-ups, a tenant that shares its realm, and a
// body that is not one address.
func TestAnAccountIsMadeForNamedComponentsAlone(t *testing.T) {
	h, f, _ := startCommissioning(t)
	tom := h.token(t, "tenant-demo", "tom")
	for name, c := range map[string]struct {
		path, key, body string
		want            int
	}{
		"no key":                           {accounts, "", `{"email":"a@example.com"}`, http.StatusUnauthorized},
		"a person's token":                 {accounts, tom, `{"email":"a@example.com"}`, http.StatusForbidden},
		"an unknown key":                   {accounts, "not-a-key", `{"email":"a@example.com"}`, http.StatusForbidden},
		"a component the tenant names not": {accounts, shopKey, `{"email":"a@example.com"}`, http.StatusForbidden},
		"a tenant that takes no sign-ups":  {"/v1/tenants/demo/accounts", commerceKey, `{"email":"a@example.com"}`, http.StatusForbidden},
		"a tenant that shares its realm":   {"/v1/tenants/annex/accounts", commerceKey, `{"email":"a@example.com"}`, http.StatusForbidden},
		"not an address":                   {accounts, commerceKey, `{"email":"nobody"}`, http.StatusBadRequest},
		"more than an address":             {accounts, commerceKey, `{"email":"a@example.com","positions":["tenant-administrator"]}`, http.StatusBadRequest},
		"an invalid tenant":                {"/v1/tenants/Not_A_Name/accounts", commerceKey, `{"email":"a@example.com"}`, http.StatusBadRequest},
	} {
		if status, body := h.do(t, http.MethodPost, c.path, c.key, c.body); status != c.want {
			t.Errorf("%s: %d %v, want %d", name, status, body, c.want)
		}
	}
	if seen := f.realmsSeen(); len(seen) != 0 {
		t.Fatalf("a refused call reached %v", seen)
	}
	if len(h.rights.asked) != 0 {
		t.Fatalf("the operator was asked %v", h.rights.asked)
	}
}

// An account that cannot be given its positions is taken away again, so
// the component is not told "exists" for an account that holds nothing.
func TestACommissionedAccountThatHoldsNothingIsUndone(t *testing.T) {
	h, f, _ := startCommissioning(t)
	h.rights.fail = errors.New("down")
	status, body := h.do(t, http.MethodPost, accounts, commerceKey, `{"email":"bea@example.com"}`)
	if status != http.StatusBadGateway || body["link"] != nil {
		t.Fatalf("answered %d %v", status, body)
	}
	if len(f.removed) != 1 || f.removed[0] != "made-bea" {
		t.Fatalf("removed %v", f.removed)
	}
}

// Sign-up positions that administer never reach the list a commissioned
// account is given from, however the tenant is written, and a tenant that
// takes no sign-ups has none.
func TestSignUpPositionsLeaveTheAdministratorsOut(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme(t)).WithObjects(
		tenant("customers", func(t *gentianov1alpha1.Tenant) {
			t.Spec.Positions = []gentianov1alpha1.TenantPosition{
				{Name: "customer"},
				{Name: "chief", Roles: []gentianov1alpha1.TenantPositionRole{{Role: "admin"}}},
			}
			t.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Enabled: true,
				Positions: []string{"customer", "tenant-administrator", "app-administrator", "chief", "customer"}}
		}),
		tenant("closed", func(t *gentianov1alpha1.Tenant) {
			t.Spec.SignUp = &gentianov1alpha1.TenantSignUp{Positions: []string{"customer"}}
		}),
	).Build()
	tenants := &registrar.ClusterTenants{Client: c, KernelDomain: "k.example"}
	got, err := tenants.Tenant(context.Background(), "customers")
	if err != nil || !got.SignUp || strings.Join(got.SignUpPositions, ",") != "customer" {
		t.Fatalf("customers: %+v, %v", got, err)
	}
	if got, err := tenants.Tenant(context.Background(), "closed"); err != nil || got.SignUp || len(got.SignUpPositions) != 0 {
		t.Fatalf("closed: %+v, %v", got, err)
	}
}
