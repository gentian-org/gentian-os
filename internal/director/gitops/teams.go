/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
)

// A tenant's teams, as commits.
//
// What a team is -- its name and the roles its members hold -- is declared
// state (Tenant spec.teams), written by the director as a patch beside the
// tenant (teams.yaml), reviewed and restored with it. The operator writes
// it into the rights store from there. Who is in a team and who leads it is
// not declared and is not here.

// TeamsFile is the patch.
const TeamsFile = "teams.yaml"

// ErrInvalidTeam is a team that cannot be declared; its text says why and
// is the caller's to read.
var ErrInvalidTeam = errors.New("invalid team")

// ErrNoSuchTeam is a team the tenant does not declare.
var ErrNoSuchTeam = errors.New("the tenant declares no such team")

type teamsPatch struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Teams []gentianov1alpha1.TenantTeam `json:"teams"`
	} `json:"spec"`
}

// TenantTeams reads a tenant's declared teams back, by name.
func (g *GitOps) TenantTeams(ctx context.Context, tenant string) ([]gentianov1alpha1.TenantTeam, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return nil, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tenantTeamsLocked(ctx, tenant)
}

func (g *GitOps) tenantTeamsLocked(ctx context.Context, tenant string) ([]gentianov1alpha1.TenantTeam, error) {
	var doc teamsPatch
	if err := g.readTenantPatch(ctx, tenant, TeamsFile, &doc); err != nil {
		return nil, err
	}
	return doc.Spec.Teams, nil
}

// SetTenantTeam declares one team of a tenant, new or changed, and leaves
// the tenant's others as they are. The whole declaration has to hold
// together: a name that is one, roles on apps, and no admin.
func (g *GitOps) SetTenantTeam(ctx context.Context, tenant string, team gentianov1alpha1.TenantTeam, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	team = cleanTeam(team)
	g.mu.Lock()
	defer g.mu.Unlock()
	have, err := g.tenantTeamsLocked(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	next := make([]gentianov1alpha1.TenantTeam, 0, len(have)+1)
	for _, t := range have {
		if t.Name != team.Name {
			next = append(next, t)
		}
	}
	next = append(next, team)
	return g.writeTeamsLocked(ctx, tenant, next, fmt.Sprintf("Tenant %s: team %s", tenant, team.Name), meta)
}

// RemoveTenantTeam takes one team out of a tenant's declaration. Its
// members and leads go with it, at the operator's next pass.
func (g *GitOps) RemoveTenantTeam(ctx context.Context, tenant, name string, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	have, err := g.tenantTeamsLocked(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	var next []gentianov1alpha1.TenantTeam
	for _, t := range have {
		if t.Name != name {
			next = append(next, t)
		}
	}
	if len(next) == len(have) {
		return Result{}, fmt.Errorf("%w: %s", ErrNoSuchTeam, name)
	}
	return g.writeTeamsLocked(ctx, tenant, next, fmt.Sprintf("Tenant %s: team %s removed", tenant, name), meta)
}

// writeTeamsLocked checks a tenant's whole declaration and commits it; none
// removes the patch.
func (g *GitOps) writeTeamsLocked(ctx context.Context, tenant string, teams []gentianov1alpha1.TenantTeam, message string, meta Meta) (Result, error) {
	sort.Slice(teams, func(i, j int) bool { return teams[i].Name < teams[j].Name })
	specs := make([]authz.TeamSpec, 0, len(teams))
	for _, t := range teams {
		spec := authz.TeamSpec{Name: t.Name}
		for _, role := range t.Roles {
			spec.Roles = append(spec.Roles, authz.RoleGrant{App: role.App, Role: role.Role})
		}
		specs = append(specs, spec)
	}
	if err := authz.ValidateTeams(tenant, specs); err != nil {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalidTeam, err.Error())
	}
	body := ""
	if len(teams) > 0 {
		var doc teamsPatch
		doc.APIVersion, doc.Kind = "gentianos.io/v1alpha1", "Tenant"
		doc.Metadata.Name = tenant
		doc.Spec.Teams = teams
		raw, err := yaml.Marshal(doc)
		if err != nil {
			return Result{}, err
		}
		body = "# Managed by the director: this tenant's teams. What a team is, is\n" +
			"# declared here; who is in it and who leads it is given through the\n" +
			"# registrar and lives in the rights store.\n" + string(raw)
	}
	return g.writeTenantFileLocked(ctx, tenant, TeamsFile, body, listPatch, message, meta)
}

// cleanTeam is a team as it is written: trimmed, its roles without repeats
// and in a fixed order, so that the same declaration is the same file.
func cleanTeam(t gentianov1alpha1.TenantTeam) gentianov1alpha1.TenantTeam {
	t.Name = strings.TrimSpace(t.Name)
	t.Title = strings.TrimSpace(t.Title)
	t.Description = strings.TrimSpace(t.Description)
	held := map[gentianov1alpha1.TenantTeamRole]bool{}
	var roles []gentianov1alpha1.TenantTeamRole
	for _, role := range t.Roles {
		role.App, role.Role = strings.TrimSpace(role.App), strings.TrimSpace(role.Role)
		if !held[role] {
			held[role] = true
			roles = append(roles, role)
		}
	}
	sort.Slice(roles, func(i, j int) bool {
		if roles[i].App != roles[j].App {
			return roles[i].App < roles[j].App
		}
		return roles[i].Role < roles[j].Role
	})
	t.Roles = roles
	return t
}
