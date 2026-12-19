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
	"sort"
	"strings"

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

// teamRoutes registers the routes about one team's members, and the one
// that answers a person which teams they lead.
func (s *Server) teamRoutes() {
	s.guarded("GET /v1/tenants/{t}/account/teams", "can_enter", tenantObject, s.listOwnTeams)
	s.guarded("GET /v1/tenants/{t}/teams/{team}/members", "can_view_members", teamObject, s.listTeamMembers)
	s.guarded("GET /v1/tenants/{t}/teams/{team}/candidates", "can_manage_members", teamObject, s.teamCandidates)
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

// ownTeam is one team the caller leads.
type ownTeam struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
}

// listOwnTeams answers which of the tenant's teams the caller leads: theirs
// to know, and nobody else's through this route, since the person is the
// token's subject and nothing in the request can name another.
func (s *Server) listOwnTeams(w http.ResponseWriter, r *http.Request, c call) {
	realm, ok := s.realmFor(w, r)
	if !ok || !s.ownToken(w, r, c, realm) {
		return
	}
	rights := s.rights(w, r)
	if rights == nil {
		return
	}
	tenant := r.PathValue("t")
	held, err := rights.Assignments(r.Context(), tenant, c.subject)
	if err != nil {
		s.rightsError(w, r, err)
		return
	}
	var titles map[string]string
	if t, err := s.cfg.Tenants.Tenant(r.Context(), tenant); err == nil {
		titles = t.TeamTitles
	}
	led := []ownTeam{}
	for _, a := range held {
		if a.Team != "" && a.Lead {
			led = append(led, ownTeam{Name: a.Team, Title: titles[a.Team]})
		}
	}
	sort.Slice(led, func(i, j int) bool { return label(led[i]) < label(led[j]) })
	s.json(w, http.StatusOK, map[string]any{"tenant": tenant, "leads": led})
}

func label(t ownTeam) string {
	if t.Title != "" {
		return strings.ToLower(t.Title)
	}
	return t.Name
}

// The fewest characters a search for a team's candidates needs, and the
// most people it answers. A lead finds a colleague by name; they do not page
// through the tenant's people, which is the administrator's to list.
const (
	minCandidateSearch = 2
	maxCandidates      = 20
)

// teamCandidates answers the tenant's people whose name matches a search,
// for a team's lead to add one: their id, login and name, and nothing else
// of their account. Accounts that may not sign in are left out.
func (s *Server) teamCandidates(w http.ResponseWriter, r *http.Request, _ call) {
	search := strings.TrimSpace(r.URL.Query().Get("search"))
	if len([]rune(search)) < minCandidateSearch {
		s.fail(w, r, http.StatusBadRequest, "search needs at least 2 characters")
		return
	}
	realm, ok := s.realmFor(w, r)
	if !ok {
		return
	}
	people, err := s.cfg.Identity.People(identityContext(r), realm, search, maxCandidates)
	if err != nil {
		s.identityError(w, r, err)
		return
	}
	out := []teamPerson{}
	for _, p := range people {
		if p.Enabled && len(out) < maxCandidates {
			out = append(out, teamPerson{ID: p.ID, Username: p.Username, Name: p.Name})
		}
	}
	s.json(w, http.StatusOK, map[string]any{"tenant": r.PathValue("t"), "team": r.PathValue("team"), "people": out})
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
