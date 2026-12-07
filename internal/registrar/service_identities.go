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
	"strings"

	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// Service identities (identity/services.go): accounts of the tenant's realm
// that are nobody's and cannot sign in, for an agent that acts for the
// tenant itself with nobody present.
//
// Whoever manages the tenant's people makes one, gives it positions and
// links it to the component that vouches for it, in one call. That is the
// one exception to "a person links only themself" (vouching.go), and it is
// narrow: the account linked is one this call made, nobody signs in as it,
// and a person is never linked this way. The link is taken away, and the
// account removed, as anybody's.
//
// The call is opened by a token of someone who manages the tenant's people,
// for this API, or by the token the front door hands the consent page the
// component's profile names, whose subject manages them: the administrator
// makes the identity where they approve what it may do. Either token is
// the tenant's own realm's.

// serviceLinking registers the route that makes a service identity and
// links it to the component in the path.
func (s *Server) serviceLinking(pattern string, h func(http.ResponseWriter, *http.Request, call)) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if ident := s.consentToken(r); ident != nil {
			if ident.Client != consentIssuedTo {
				s.fail(w, r, http.StatusForbidden,
					"forbidden: a consent page makes a service identity with the token the front door handed that page, and no other")
				return
			}
			g := s.gate()
			g.Authn = verified{ident}
			if c, ok := s.authorizeWith(g, w, r, pattern, guard.One("can_manage_users"), tenantObject); ok {
				h(w, r, c)
			}
			return
		}
		if c, ok := s.authorize(w, r, pattern, "can_manage_users", tenantObject); ok {
			h(w, r, c)
		}
	})
}

// listServiceIdentities answers the tenant's service identities.
func (s *Server) listServiceIdentities(w http.ResponseWriter, r *http.Request, _ call) {
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	list, err := s.cfg.Identity.ServiceIdentities(identityContext(r), realm)
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	s.json(w, http.StatusOK, map[string]any{"tenant": r.PathValue("t"), "serviceIdentities": list})
}

// createServiceIdentity makes a service identity, gives it its positions and
// links it to the component in the path. A link that cannot be made takes
// the account away again: an identity nothing vouches for is of no use, and
// the caller who is told of the failure can ask again.
func (s *Server) createServiceIdentity(w http.ResponseWriter, r *http.Request, c call) {
	profile, ok := s.vouchingProfile(w, r)
	if !ok {
		return
	}
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	if !s.ownToken(w, r, c, realm) {
		return
	}
	var body struct {
		// Name becomes the login, service-<name>.
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		// Positions are what it holds, beside user.
		Positions []string `json:"positions"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	tenant := r.PathValue("t")
	positions, ok := invitedPositions(tenant, body.Positions)
	if !ok {
		s.fail(w, r, http.StatusBadRequest, "a position is named as the tenant names it: lower-case letters, digits and dashes")
		return
	}
	if s.cfg.Rights == nil {
		s.fail(w, r, http.StatusServiceUnavailable,
			"this registrar has no way to the rights store, so a service identity could hold nothing. Nothing was made.")
		return
	}
	ctx := identityContext(r)
	made, err := s.cfg.Identity.CreateServiceIdentity(ctx, realm, body.Name, body.DisplayName)
	if err != nil {
		if errors.Is(err, identity.ErrConflict) {
			s.fail(w, r, http.StatusConflict, "a service identity of that name is here already")
			return
		}
		if strings.Contains(err.Error(), "name is lower-case") || strings.Contains(err.Error(), "display name") {
			s.fail(w, r, http.StatusBadRequest, err.Error())
			return
		}
		s.identityError(w, r, err)
		return
	}
	undo := func(why string) {
		if rmErr := s.cfg.Identity.RemovePerson(ctx, realm, made.ID); rmErr != nil {
			s.cfg.Log.ErrorContext(r.Context(), "a service identity that could not be "+why+" could not be removed again",
				"request_id", guard.ID(r.Context()), "tenant", tenant, "identity", made.Username, "error", rmErr.Error())
		}
		for _, position := range positions {
			_, _ = s.cfg.Rights.Take(r.Context(), c.subject, tenant, made.ID, authz.Assignment{Position: position})
		}
	}
	for _, position := range positions {
		if _, err := s.cfg.Rights.Give(r.Context(), c.subject, tenant, made.ID, authz.Assignment{Position: position}); err != nil {
			undo("given its positions")
			s.fail(w, r, http.StatusBadGateway, "the service identity could not be given "+position+", so nothing was made: "+err.Error())
			return
		}
	}
	if err := s.cfg.Identity.LinkVouching(ctx, realm, made.ID, profile); err != nil {
		undo("linked")
		if errors.Is(err, identity.ErrNoSuchIssuer) {
			s.fail(w, r, http.StatusNotFound, "no component named "+profile+" vouches for people in this tenant: "+
				"its profile has to declare requires.services.vouching and be installed here")
			return
		}
		s.identityError(w, r, err)
		return
	}
	s.recordIdentityAction(r, c, "create-service-identity:"+profile, realm, made.Username)
	s.json(w, http.StatusCreated, map[string]any{"serviceIdentity": made, "positions": positions, "linked": profile})
}

// vouchedServiceIdentity is a service identity, by its id: whether it is
// one, and whether it is linked to the component in the path. The consent
// page asks it, with the token of the administrator who is there, before it
// takes their yes on the identity's behalf: the answer says both that the
// account is nobody's and that the one asking manages the tenant's people.
// An account that is a person's is not found.
func (s *Server) vouchedServiceIdentity(w http.ResponseWriter, r *http.Request, _ call) {
	profile, ok := s.vouchingProfile(w, r)
	if !ok {
		return
	}
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	ctx := identityContext(r)
	list, err := s.cfg.Identity.ServiceIdentities(ctx, realm)
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	id := r.PathValue("id")
	for _, found := range list {
		if found.ID != id {
			continue
		}
		linked, err := s.cfg.Identity.VouchingLinked(ctx, realm, id, profile)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		s.json(w, http.StatusOK, map[string]any{"serviceIdentity": found, "linked": linked})
		return
	}
	s.fail(w, r, http.StatusNotFound, "no service identity with this id")
}

// vouchedServiceIdentities lists the tenant's service identities, each with
// whether it is linked to the component in the path.
func (s *Server) vouchedServiceIdentities(w http.ResponseWriter, r *http.Request, _ call) {
	profile, ok := s.vouchingProfile(w, r)
	if !ok {
		return
	}
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	ctx := identityContext(r)
	list, err := s.cfg.Identity.ServiceIdentities(ctx, realm)
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	type entry struct {
		identity.ServiceIdentity
		Linked bool `json:"linked"`
	}
	out := make([]entry, 0, len(list))
	for _, found := range list {
		linked, err := s.cfg.Identity.VouchingLinked(ctx, realm, found.ID, profile)
		if err != nil {
			s.identityError(w, r, err)
			return
		}
		out = append(out, entry{found, linked})
	}
	s.json(w, http.StatusOK, map[string]any{"tenant": r.PathValue("t"), "profile": profile, "serviceIdentities": out})
}
