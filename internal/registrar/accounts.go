/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"github.com/gentian-org/gentian-os/internal/componentkeys"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// Accounts a component makes.
//
// A tenant that takes sign-ups may let a component, of its own or of
// another tenant, make an account in its realm for an address the component
// vouches for: a person who confirmed the address elsewhere keeps an
// account here without registering again. The tenant names the component in
// spec.accountCommissioners, the component's profile declares
// requires.services.accounts.commission, and the operator lists the
// component's key with the tenants that name it
// (internal/controller/account_commissioners.go).
//
// The component presents the key it holds for acting on the platform, on
// one route of its own, and is admitted there for exactly those tenants.
// The account is made with the address as its login, recorded as
// confirmed, and with no password; it is given the tenant's
// spec.signUp.positions and nothing else, never a position that
// administers. The answer carries a single-use link that sets the password
// and signs the person in, short-lived, for the component to hand to the
// person at once. An address that has an account gets nothing: no account,
// no link, and the answer says it exists, so the component sends the person
// to the ordinary sign-in. Nothing else is opened by the key here, and no
// person's token opens the route. Every call that reaches a tenant is
// recorded with the component as who acted.

// AccountCommissioner is one component tenants let make accounts, as the
// operator lists it for the registrar (the ConfigMap
// registrar-account-commissioners). Its Component is the profile it runs.
type AccountCommissioner = componentkeys.Commission

// AccountCommissioners is the list the registrar currently holds, followed
// as AccountCommissionersList. The zero value, and nil, hold none.
type AccountCommissioners = componentkeys.List[AccountCommissioner]

// AccountCommissionersList names the list in the log and in a refusal.
const AccountCommissionersList = "account commissioners"

// ParseAccountCommissioners reads the operator's list, refused whole by
// componentkeys.Check.
func ParseAccountCommissioners(raw []byte) ([]AccountCommissioner, error) {
	return componentkeys.Parse[AccountCommissioner](raw, AccountCommissionersList)
}

// CommissionedLinkLifespan is how long the link of a commissioned account
// works: the component hands it to the person who is waiting for it, so it
// is meant to be followed at once.
const CommissionedLinkLifespan = 15 * time.Minute

// accountCommissioning registers the route a component makes an account
// on. Like positionGiving, it admits a component's key and nothing else.
func (s *Server) accountCommissioning(pattern string) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		bearer := guard.Bearer(r)
		if bearer == "" {
			s.fail(w, r, http.StatusUnauthorized, "unauthenticated")
			return
		}
		holder := s.cfg.AccountCommissioners.Find(bearer)
		if holder == nil {
			s.cfg.Log.WarnContext(ctx, "refused: a caller that is no account commissioner asked for an account",
				"request_id", guard.ID(ctx), "route", pattern, "tenant", r.PathValue("t"))
			s.fail(w, r, http.StatusForbidden,
				"forbidden: accounts are made here by a component a tenant names in spec.accountCommissioners, with its own key, and by nobody else")
			return
		}
		tenant := r.PathValue("t")
		if !gentianov1alpha1.ValidTenantName(tenant) {
			s.fail(w, r, http.StatusBadRequest, "invalid name")
			return
		}
		if !slices.Contains(holder.Tenants, tenant) {
			s.cfg.Log.WarnContext(ctx, "refused: a component's key was used for a tenant that does not name it",
				"request_id", guard.ID(ctx), "route", pattern, "key_tenant", holder.Tenant, "key_component", holder.Component,
				"tenant", tenant)
			s.fail(w, r, http.StatusForbidden,
				"forbidden: this component makes accounts only in the tenants that name it in spec.accountCommissioners")
			return
		}
		s.commissionAccount(w, r, call{
			component: "component:" + holder.Tenant + "/" + holder.Component,
			decision:  "account_commissioner tenant:" + tenant,
		})
	})
}

// commissionAccount makes the account and its link, once the component is
// known to be named by the tenant.
func (s *Server) commissionAccount(w http.ResponseWriter, r *http.Request, c call) {
	var body struct {
		// Email is the address the component vouches for.
		Email string `json:"email"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	if !identity.LooksLikeAddress(body.Email) {
		s.fail(w, r, http.StatusBadRequest, "that is not an address")
		return
	}
	tenant, ok := s.tenantFor(w, r)
	if !ok {
		return
	}
	// The grant holds only while the tenant takes sign-ups, and only in a
	// realm of its own: an account in a realm several tenants share would be
	// an account of theirs too.
	if !tenant.SignUp {
		s.fail(w, r, http.StatusForbidden,
			"forbidden: tenant "+tenant.Name+" takes no sign-ups (spec.signUp.enabled), and accounts are made by a component only in one that does")
		return
	}
	if tenant.Realm != tenant.Name {
		s.fail(w, r, http.StatusForbidden,
			"forbidden: tenant "+tenant.Name+" shares the realm "+tenant.Realm+", and accounts are made by a component only in a realm of the tenant's own")
		return
	}
	if len(tenant.SignUpPositions) > 0 && s.cfg.Rights == nil {
		s.fail(w, r, http.StatusServiceUnavailable,
			"this registrar has no way to the rights store, so the account could hold none of the tenant's sign-up positions. Nothing was made.")
		return
	}
	realm, err := s.cfg.Identity.Realm(tenant.Realm)
	if err != nil {
		s.fail(w, r, http.StatusServiceUnavailable,
			"this registrar holds no credential for the realm "+tenant.Realm+" yet: the tenant is still being provisioned")
		return
	}
	ctx := identityContext(r)
	client := s.inviteClientID(realm)
	redirect := s.cfg.InviteRedirectURI
	if redirect == "" {
		redirect = s.cfg.Identity.ZoneLanding(ctx, realm, client)
	}
	made, err := s.cfg.Identity.CommissionAccount(ctx, realm, identity.Commission{
		Email: body.Email, ClientID: client, RedirectURI: redirect, Lifespan: CommissionedLinkLifespan,
	})
	switch {
	case errors.Is(err, identity.ErrConflict):
		// Recorded as well: a component that asks about addresses it does
		// not vouch for is seen asking.
		s.recordIdentityAction(r, c, "commission-account-exists", realm, strings.ToLower(strings.TrimSpace(body.Email)))
		s.json(w, http.StatusConflict, map[string]any{
			"exists":     true,
			"error":      "an account with this address exists: send the person to the sign-in",
			"request_id": guard.ID(r.Context()),
		})
		return
	case errors.Is(err, identity.ErrNoSuchClient):
		s.fail(w, r, http.StatusServiceUnavailable,
			"the client "+client+" does not exist in the realm yet: the tenant is still being provisioned. Nothing was made.")
		return
	case isAddressError(err):
		s.fail(w, r, http.StatusBadRequest, "that is not an address")
		return
	case err != nil:
		s.identityError(w, r, err)
		return
	}

	// What the account holds: the sign-up positions, as an account made on
	// the registration page. A position the tenant does not have is passed
	// over, as there; any other failure takes the account away again, so the
	// component can ask again and is not told "exists" for an account that
	// holds nothing.
	var given []string
	for _, position := range tenant.SignUpPositions {
		_, err := s.cfg.Rights.Give(r.Context(), c.component, tenant.Name, made.Person.ID, authz.Assignment{Position: position})
		if errors.Is(err, authz.ErrNoSuchThing) {
			s.cfg.Log.InfoContext(r.Context(), "a commissioned account is not given a position the tenant has not",
				"request_id", guard.ID(r.Context()), "tenant", tenant.Name, "position", position)
			continue
		}
		if err != nil {
			s.cfg.Log.ErrorContext(r.Context(), "a commissioned account could not be given its positions; it is removed again",
				"request_id", guard.ID(r.Context()), "tenant", tenant.Name, "position", position, "error", err.Error())
			s.undoCommission(r, c, realm, tenant.Name, made.Person.ID)
			s.fail(w, r, http.StatusBadGateway, "the rights store could not be reached. Nothing was made.")
			return
		}
		given = append(given, position)
	}
	s.recordIdentityAction(r, c, "commission-account", realm, made.Person.Username)
	if given == nil {
		given = []string{}
	}
	s.json(w, http.StatusCreated, map[string]any{
		"account":   map[string]any{"id": made.Person.ID, "username": made.Person.Username, "email": made.Person.Email},
		"positions": given,
		"link":      made.Link,
		"expiresAt": made.ExpiresAt,
	})
}

// undoCommission takes an account that was made and not finished away
// again, with what it was given.
func (s *Server) undoCommission(r *http.Request, c call, realm identity.Realm, tenant, id string) {
	ctx := identityContext(r)
	if _, err := s.cfg.Rights.RemovePerson(r.Context(), c.component, tenant, id); err != nil {
		s.cfg.Log.ErrorContext(ctx, "what a commissioned account was given could not be taken again",
			"request_id", guard.ID(ctx), "tenant", tenant, "error", err.Error())
	}
	if err := s.cfg.Identity.RemovePerson(ctx, realm, id); err != nil {
		s.cfg.Log.ErrorContext(ctx, "a commissioned account could not be removed again",
			"request_id", guard.ID(ctx), "tenant", tenant, "error", err.Error())
	}
}
