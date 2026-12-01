/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"errors"
	"net/http"

	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// A sign-up tenant's options (Tenant spec.signUp), in two halves. What
// grants something -- sign-up on or off, the positions a signed-up account
// holds, the component told of every confirmed address -- is written under
// /v1/clusters by the cluster's administrators (can_configure): it opens a
// realm to the internet and decides what strangers hold in it. How the
// tenant receives the people who sign up is written under /v1/tenants by
// its administrators (can_administer). Both read the whole.

func (s *Server) tenantSignUp(w http.ResponseWriter, r *http.Request, _ call) {
	signUp, err := s.cfg.Repo.TenantSignUp(r.Context(), r.PathValue("t"))
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	s.json(w, http.StatusOK, struct {
		Tenant string `json:"tenant"`
		gitops.SignUp
	}{r.PathValue("t"), signUp})
}

// setTenantSignUpGrants writes the cluster's administrators' half.
func (s *Server) setTenantSignUpGrants(w http.ResponseWriter, r *http.Request, c call) {
	var body gitops.SignUpGrants
	if err := decode(r, &body); err != nil {
		s.fail(w, r, http.StatusBadRequest,
			`body must be {"enabled": true, "positions": ["customer"], "notify": {"component": "<name>"} | null}`)
		return
	}
	res, err := s.cfg.Repo.SetTenantSignUpGrants(r.Context(), r.PathValue("t"), body, c.meta)
	s.writtenSignUp(w, r, res, err)
}

// setTenantSignUpOptions writes the tenant's administrators' half.
func (s *Server) setTenantSignUpOptions(w http.ResponseWriter, r *http.Request, c call) {
	var body gitops.SignUpOptions
	if err := decode(r, &body); err != nil {
		s.fail(w, r, http.StatusBadRequest, `body must be {"admission": "open|capped|approval", "seats": 50, `+
			`"approval": {"notify": [...]}, "texts": {...}, "consents": [...], "expiry": {"at": "03:00"} | null, `+
			`"passwordByLink": false, "home": "https://..."}`)
		return
	}
	res, err := s.cfg.Repo.SetTenantSignUpOptions(r.Context(), r.PathValue("t"), body, c.meta)
	s.writtenSignUp(w, r, res, err)
}

func (s *Server) writtenSignUp(w http.ResponseWriter, r *http.Request, res gitops.Result, err error) {
	if errors.Is(err, gitops.ErrInvalidSignUp) {
		s.fail(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.written(w, r, res, err)
}
