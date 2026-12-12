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

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// A tenant's teams (Tenant spec.teams).
//
// Declaring what a team is belongs to whoever manages the tenant's people
// (can_manage_users), as declaring a position does: it decides what the
// team's members may do. The declaration is a commit; who is in a team and
// who leads it is not here, and is given through the registrar.

func (s *Server) tenantTeams(w http.ResponseWriter, r *http.Request, _ call) {
	teams, err := s.cfg.Repo.TenantTeams(r.Context(), r.PathValue("t"))
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	if teams == nil {
		teams = []gentianov1alpha1.TenantTeam{}
	}
	s.json(w, http.StatusOK, map[string]any{"tenant": r.PathValue("t"), "teams": teams})
}

func (s *Server) setTenantTeam(w http.ResponseWriter, r *http.Request, c call) {
	var body struct {
		Title       string                            `json:"title"`
		Description string                            `json:"description"`
		Roles       []gentianov1alpha1.TenantTeamRole `json:"roles"`
	}
	if err := decode(r, &body); err != nil {
		s.fail(w, r, http.StatusBadRequest,
			`body must be {"title": "...", "description": "...", "roles": [{"app": "profile", "role": "user"}, ...]}`)
		return
	}
	res, err := s.cfg.Repo.SetTenantTeam(r.Context(), r.PathValue("t"), gentianov1alpha1.TenantTeam{
		Name: r.PathValue("name"), Title: body.Title, Description: body.Description, Roles: body.Roles,
	}, c.meta)
	if errors.Is(err, gitops.ErrInvalidTeam) {
		s.fail(w, r, http.StatusUnprocessableEntity, err.Error())
		return
	}
	s.written(w, r, res, err)
}

func (s *Server) removeTenantTeam(w http.ResponseWriter, r *http.Request, c call) {
	res, err := s.cfg.Repo.RemoveTenantTeam(r.Context(), r.PathValue("t"), r.PathValue("name"), c.meta)
	switch {
	case errors.Is(err, gitops.ErrNoSuchTeam):
		s.fail(w, r, http.StatusNotFound, "this tenant declares no such team")
	case errors.Is(err, gitops.ErrInvalidTeam):
		s.fail(w, r, http.StatusUnprocessableEntity, err.Error())
	default:
		s.written(w, r, res, err)
	}
}
