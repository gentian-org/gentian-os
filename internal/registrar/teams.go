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

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// A team's members, for whoever may manage them.
//
// Whoever manages a tenant's people gives and takes everything a person
// holds, a place in a team and its lead among it, on the routes every
// assignment has (assignments.go). The routes here are the ones a team's
// lead may use too, and they are asked of the team, not of the tenant
// (team#can_manage_members, team#can_view_members): who is in the team,
// adding one of the tenant's people to it, and removing one. Nothing else
// of the tenant is opened by leading a team: not its people, not who leads,
// not another team.

// teamObject is the team a route names, as the store's object. A team the
// tenant does not have is held by nobody, so the store's answer is no.
func teamObject(r *http.Request) (string, error) {
	t, team := r.PathValue("t"), r.PathValue("team")
	if !gentianov1alpha1.ValidTenantName(t) || !authz.ValidName(team) {
		return "", errInvalidName
	}
	return authz.Team(t, team), nil
}

// teamRoutes registers the routes about one team's members.
func (s *Server) teamRoutes() {
	s.guarded("GET /v1/tenants/{t}/teams/{team}/members", "can_view_members", teamObject, s.listTeamMembers)
	s.action("POST /v1/tenants/{t}/teams/{team}/actions/add-member", "can_manage_members", teamObject, s.addTeamMember)
	s.action("POST /v1/tenants/{t}/teams/{team}/actions/remove-member", "can_manage_members", teamObject, s.removeTeamMember)
}

// teamPerson is one person of a team, as its lead reads them.
type teamPerson struct {
	ID       string `json:"id"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
}

// listTeamMembers answers who is in the team and who leads it. An account
// the store names that the realm no longer has is listed by its id alone.
func (s *Server) listTeamMembers(w http.ResponseWriter, r *http.Request, _ call) {
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	rights := s.rights(w, r)
	if rights == nil {
		return
	}
	tenant, team := r.PathValue("t"), r.PathValue("team")
	people, err := rights.TeamPeople(r.Context(), tenant, team)
	if err != nil {
		s.rightsError(w, r, err)
		return
	}
	named := func(subjects []string) []teamPerson {
		out := make([]teamPerson, 0, len(subjects))
		for _, sub := range subjects {
			person := teamPerson{ID: sub}
			switch found, err := s.cfg.Identity.Person(identityContext(r), realm, sub); {
			case err == nil:
				person.Username, person.Name = found.Username, found.Name
			case !errors.Is(err, identity.ErrNotFound):
				s.cfg.Log.WarnContext(r.Context(), "a team's member could not be read from the realm",
					"request_id", guard.ID(r.Context()), "error", err.Error())
			}
			out = append(out, person)
		}
		return out
	}
	s.json(w, http.StatusOK, map[string]any{
		"tenant": tenant, "team": team, "members": named(people.Members), "leads": named(people.Leads),
	})
}

// teamMemberBody names the person a team gains or loses.
type teamMemberBody struct {
	Person string `json:"person"`
}

func (s *Server) addTeamMember(w http.ResponseWriter, r *http.Request, c call) {
	s.teamMember(w, r, c, true)
}

func (s *Server) removeTeamMember(w http.ResponseWriter, r *http.Request, c call) {
	s.teamMember(w, r, c, false)
}

// teamMember adds one of the tenant's people to the team the route names,
// or removes them. Membership and nothing else: the body cannot name a
// lead, a position or a role.
func (s *Server) teamMember(w http.ResponseWriter, r *http.Request, c call, add bool) {
	var body teamMemberBody
	if !s.decode(w, r, &body) {
		return
	}
	s.assignTo(w, r, c, add, assignmentBody{Person: body.Person, Team: r.PathValue("team")})
}
