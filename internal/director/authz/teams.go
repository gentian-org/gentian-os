/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package authz

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Teams.
//
// A team is people of a tenant who work together, whatever position each
// holds. Its members hold the roles the tenant declares for it on its apps,
// beside what their positions hold: rights only add, so two people with one
// position differ by the teams they are in.
//
// What a team IS -- its name and the roles its members hold -- is declared
// with the tenant, and the operator writes it into the store and removes
// what is no longer declared (ReconcileTeamsTaking). WHO is in a team, and
// who leads it, is not declared anywhere: it is written when it is given
// (assign.go), lives in the store alone, and travels in the tenant's backup
// (StoreOnlyOf).
//
// A team holds no role on the tenant itself and never admin, on anything:
// a team's lead adds its members without managing the tenant's people, and
// that must not be a way to make an administrator. The model refuses it
// (authz/model/v1/model.fga), and so does the declaration here.

// The two things a person is on a team.
const (
	// TeamMember holds what the team holds.
	TeamMember = "member"
	// TeamLead adds and removes the team's members. It is not membership.
	TeamLead = "lead"
)

// Team is the object a tenant's team is in the store: team:<tenant>/<name>.
func Team(tenant, name string) string { return "team:" + tenant + "/" + name }

// Members is a team's members, as the holder of something else:
// team:<t>/<n>#member.
func Members(object string) string { return object + "#" + TeamMember }

// TeamSpec is a team as it is declared.
type TeamSpec struct {
	// Name is the team's name within its tenant.
	Name string
	// Roles are the roles its members hold: on an app, user or a role the
	// app's profile declares.
	Roles []RoleGrant
}

// teamGrantTuple is a role a team's members hold, as the store's entry.
func teamGrantTuple(tenant, team string, g RoleGrant) (Tuple, error) {
	members := Members(Team(tenant, team))
	if g.App == "" {
		return Tuple{}, fmt.Errorf("team %s: a team holds roles on apps, not on the tenant itself", team)
	}
	if !ValidName(g.App) {
		return Tuple{}, fmt.Errorf("team %s: %q is not an app's name", team, g.App)
	}
	switch {
	case g.Role == RoleAdmin:
		return Tuple{}, fmt.Errorf("team %s: a team does not administer; admin on %s is given through a position, or to a person", team, g.App)
	case g.Role == RoleUser:
		return Tuple{User: members, Relation: RoleUser, Object: App(tenant, g.App)}, nil
	case !ValidName(g.Role):
		return Tuple{}, fmt.Errorf("team %s: %q is not a role's name", team, g.Role)
	}
	return Tuple{User: members, Relation: "holder", Object: Role(tenant, g.App, g.Role)}, nil
}

// teamTuples is what a tenant's declared teams are in the store: each
// attached to its tenant, and the roles its members hold. A declaration the
// store cannot hold is refused whole, naming what is wrong with it.
func teamTuples(tenant string, teams []TeamSpec) (map[string]Tuple, error) {
	declared := map[string]bool{}
	want := map[string]Tuple{}
	for _, team := range teams {
		if !ValidName(team.Name) {
			return nil, fmt.Errorf("tenant %s: %q is not a team's name", tenant, team.Name)
		}
		if declared[team.Name] {
			return nil, fmt.Errorf("tenant %s: team %s is declared twice", tenant, team.Name)
		}
		declared[team.Name] = true
		attach := Tuple{User: Tenant(tenant), Relation: "tenant", Object: Team(tenant, team.Name)}
		want[key(attach)] = attach
		for _, g := range team.Roles {
			t, err := teamGrantTuple(tenant, team.Name, g)
			if err != nil {
				return nil, fmt.Errorf("tenant %s: %w", tenant, err)
			}
			want[key(t)] = t
		}
	}
	return want, nil
}

// ValidateTeams reports why a tenant's teams cannot be declared as given,
// or nil.
func ValidateTeams(tenant string, teams []TeamSpec) error {
	_, err := teamTuples(tenant, teams)
	return err
}

// teamRolesHeldOn are the kinds of object a team's members hold roles on.
var teamRolesHeldOn = []string{"app:", "role:"}

// ReconcileTeamsTaking makes the store hold exactly the teams declared for
// each tenant given: what each is, and nothing left of one that is no
// longer declared. A tenant not in the map is not touched. Who is in a team
// and who leads it is not this function's and stays -- except for a team
// that is no longer declared, whose members and leads go with it.
//
// It answers from whom it took something, by tenant: the members of a team
// that lost a role, or that is no longer declared. A token carries what its
// person held when it was written, so the caller ends those people's
// sessions. present says whether a thing a team held a role on is still
// there; a role on an app that is no longer installed is not counted as
// taken from anyone. Nil counts every role.
//
// A tenant whose declaration the store cannot hold is left as it is and
// named in the error; the others are reconciled.
func (c *OpenFGA) ReconcileTeamsTaking(ctx context.Context, declared map[string][]TeamSpec, present func(object string) bool) (map[string][]string, error) {
	taken, written, removed, err := reconcileTeams(ctx, c, declared, present)
	if written+removed > 0 {
		c.log.InfoContext(ctx, "teams reconciled", "tenants", len(declared), "written", written, "removed", removed)
	}
	return taken, err
}

// reconcileTeams is ReconcileTeamsTaking on any store, answering how many
// entries it wrote and removed.
func reconcileTeams(ctx context.Context, c Store, declared map[string][]TeamSpec, present func(object string) bool) (map[string][]string, int, int, error) {
	tenants := make([]string, 0, len(declared))
	for t := range declared {
		tenants = append(tenants, t)
	}
	sort.Strings(tenants)

	var writes, deletes []Tuple
	var refused []error
	taken := map[string][]string{}
	for _, tenant := range tenants {
		want, err := teamTuples(tenant, declared[tenant])
		if err != nil {
			refused = append(refused, err)
			continue
		}
		objects := map[string]bool{}
		wanted := map[string]bool{}
		for _, team := range declared[tenant] {
			wanted[Team(tenant, team.Name)] = true
			objects[Team(tenant, team.Name)] = true
		}
		attached, err := c.Read(ctx, Tuple{User: Tenant(tenant), Relation: "tenant", Object: "team:"})
		if err != nil {
			return nil, 0, 0, fmt.Errorf("read teams of tenant %s: %w", tenant, err)
		}
		for _, t := range attached {
			if ofTenant(t.Object, "team:", tenant) {
				objects[t.Object] = true
			}
		}
		names := make([]string, 0, len(objects))
		for object := range objects {
			names = append(names, object)
		}
		sort.Strings(names)
		lost := map[string]bool{}
		for _, object := range names {
			on, err := c.Read(ctx, Tuple{Object: object})
			if err != nil {
				return nil, 0, 0, fmt.Errorf("read %s: %w", object, err)
			}
			var members []string
			for _, t := range on {
				p := plain(t)
				switch p.Relation {
				case TeamMember, TeamLead:
					if p.Relation == TeamMember {
						members = append(members, p.User)
					}
					if !wanted[object] {
						deletes = append(deletes, p)
					}
				default:
					if _, keep := want[key(p)]; keep {
						delete(want, key(p))
						continue
					}
					deletes = append(deletes, p)
				}
			}
			tookRole := !wanted[object]
			for _, kind := range teamRolesHeldOn {
				held, err := c.Read(ctx, Tuple{User: Members(object), Object: kind})
				if err != nil {
					return nil, 0, 0, fmt.Errorf("read what %s holds: %w", object, err)
				}
				for _, t := range held {
					p := plain(t)
					// What follows from what the team holds is the
					// derivation's to keep (derived.go), not this one's.
					if !ofTenant(p.Object, kind, tenant) || IsDerived(p.Relation) {
						continue
					}
					if _, keep := want[key(p)]; keep {
						delete(want, key(p))
						continue
					}
					deletes = append(deletes, p)
					if present == nil || present(p.Object) {
						tookRole = true
					}
				}
			}
			if tookRole {
				for _, user := range members {
					if sub, ok := strings.CutPrefix(user, "user:"); ok && sub != "" && !strings.ContainsAny(sub, "/#") {
						lost[sub] = true
					}
				}
			}
		}
		for _, t := range want {
			writes = append(writes, t)
		}
		if len(lost) > 0 {
			subjects := make([]string, 0, len(lost))
			for sub := range lost {
				subjects = append(subjects, sub)
			}
			sort.Strings(subjects)
			taken[tenant] = subjects
		}
	}
	if len(writes) > 0 || len(deletes) > 0 {
		sort.Slice(writes, func(i, j int) bool { return key(writes[i]) < key(writes[j]) })
		sort.Slice(deletes, func(i, j int) bool { return key(deletes[i]) < key(deletes[j]) })
		if err := c.Write(ctx, writes, deletes); err != nil {
			return nil, 0, 0, fmt.Errorf("reconcile teams: %w", err)
		}
	}
	return taken, len(writes), len(deletes), errors.Join(refused...)
}

// teamNameOf is the name of a tenant's team object.
func teamNameOf(object, tenant string) string {
	return strings.TrimPrefix(object, "team:"+tenant+"/")
}

// TeamPeople is who is in a team and who leads it, by subject, sorted.
type TeamPeople struct {
	Members []string `json:"members"`
	Leads   []string `json:"leads"`
}

// TeamPeopleOf reads who is in a team of tenant and who leads it. A team
// the tenant does not have is ErrNoSuchThing.
func TeamPeopleOf(ctx context.Context, s Store, tenant, team string) (TeamPeople, error) {
	out := TeamPeople{Members: []string{}, Leads: []string{}}
	if !ValidName(tenant) || !ValidName(team) {
		return out, fmt.Errorf("%w: %q", ErrInvalidID, tenant+"/"+team)
	}
	object := Team(tenant, team)
	on, err := s.Read(ctx, Tuple{Object: object})
	if err != nil {
		return out, fmt.Errorf("read %s: %w", object, err)
	}
	exists := false
	for _, t := range on {
		p := plain(t)
		switch {
		case p.Relation == "tenant" && p.User == Tenant(tenant):
			exists = true
		case p.Relation == TeamMember && isPerson(p.User):
			out.Members = append(out.Members, strings.TrimPrefix(p.User, "user:"))
		case p.Relation == TeamLead && isPerson(p.User):
			out.Leads = append(out.Leads, strings.TrimPrefix(p.User, "user:"))
		}
	}
	if !exists {
		return TeamPeople{Members: []string{}, Leads: []string{}}, fmt.Errorf("%w: %s", ErrNoSuchThing, object)
	}
	sort.Strings(out.Members)
	sort.Strings(out.Leads)
	return out, nil
}
