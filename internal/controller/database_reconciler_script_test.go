/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func TestBuildRoleScript_CreatesPostgreSQLSchema(t *testing.T) {
	t.Parallel()
	script := buildRoleScript("demo_xwiki", "demo_xwiki", gentianov1alpha1.SchemaPreferenceAppSchema, false, 25)
	for _, want := range []string{
		`CREATE SCHEMA IF NOT EXISTS \"demo_xwiki\" AUTHORIZATION \"demo_xwiki\"`,
		`GRANT ALL ON SCHEMA \"demo_xwiki\" TO \"demo_xwiki\"`,
		`ALTER ROLE \"demo_xwiki\" SET search_path TO \"demo_xwiki\", public`,
		`schema demo_xwiki ensured`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("buildRoleScript() missing %q\nscript:\n%s", want, script)
		}
	}
}

func TestBuildRoleScript_SchemaPreference(t *testing.T) {
	t.Parallel()
	// Default: the app's own schema resolves first.
	appFirst := buildRoleScript("demo_ap", "demo_ap", gentianov1alpha1.SchemaPreferenceAppSchema, false, 25)
	if !strings.Contains(appFirst, `search_path TO \"demo_ap\", public`) {
		t.Fatalf("app-schema preference did not put the app schema first:\n%s", appFirst)
	}

	// Opting into public first is for an app whose migrations create tables in
	// public and then look them up unqualified.
	publicFirst := buildRoleScript("demo_ap", "demo_ap", gentianov1alpha1.SchemaPreferencePublic, false, 25)
	if !strings.Contains(publicFirst, `search_path TO public, \"demo_ap\"`) {
		t.Fatalf("public preference did not put public first:\n%s", publicFirst)
	}

	// An unset preference must behave exactly like the previous default, or every
	// existing app silently changes search_path on the next reconcile.
	unset := buildRoleScript("demo_ap", "demo_ap", "", false, 25)
	if unset != appFirst {
		t.Fatal("unset preference must be identical to app-schema")
	}
}

// The permission must be stated in both directions. Granting only when asked
// would let a role keep CREATEDB forever after the profile turned it off, since
// this Job is the only thing that ever reconciles the role.
func TestBuildRoleScript_CreateDBIsConverged(t *testing.T) {
	granted := buildRoleScript("demo_m", "demo_m", gentianov1alpha1.SchemaPreferenceAppSchema, true, 25)
	if !strings.Contains(granted, `WITH CREATEDB;`) {
		t.Errorf("allowDynamicDatabaseCreation did not grant CREATEDB:\n%s", granted)
	}
	if strings.Contains(granted, "NOCREATEDB") {
		t.Errorf("granting also revoked")
	}

	revoked := buildRoleScript("demo_m", "demo_m", gentianov1alpha1.SchemaPreferenceAppSchema, false, 25)
	if !strings.Contains(revoked, `WITH NOCREATEDB;`) {
		t.Errorf("default did not revoke CREATEDB, so the permission would be sticky:\n%s", revoked)
	}
}

// An app's role holds at most its connection limit on the shared server: the
// profile's, or the default. The platform's own roles, given 0, hold none.
func TestTheRoleIsHeldToItsConnectionLimit(t *testing.T) {
	t.Parallel()
	capped := buildRoleScript("demo_wiki", "demo_wiki", gentianov1alpha1.SchemaPreferenceAppSchema, false, 25)
	for _, want := range []string{
		`CREATE ROLE \"demo_wiki\" WITH LOGIN CONNECTION LIMIT 25 PASSWORD`,
		`ALTER ROLE \"demo_wiki\" WITH LOGIN CONNECTION LIMIT 25 PASSWORD`,
	} {
		if !strings.Contains(capped, want) {
			t.Errorf("the role script does not say %q", want)
		}
	}
	if uncapped := buildRoleScript("apps", "apps", gentianov1alpha1.SchemaPreferencePublic, false, 0); !strings.Contains(uncapped, "CONNECTION LIMIT -1") {
		t.Error("a limit of 0 does not leave the role uncapped")
	}

	profile := &gentianov1alpha1.ComponentProfile{}
	if got := connectionLimitFor(profile); got != gentianov1alpha1.DefaultDatabaseConnectionLimit {
		t.Errorf("no requirement: limit %d, want the default", got)
	}
	limit := int32(60)
	profile.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
		Database: &gentianov1alpha1.DatabaseRequirement{ConnectionLimit: &limit},
	}}
	if got := connectionLimitFor(profile); got != 60 {
		t.Errorf("the profile's limit: %d, want 60", got)
	}
}

// A schema role is made with its mark, the right to connect, its schema and
// a search_path of that schema alone, and reads its password from the Job's
// Secret under a key of its own.
func TestRoleJobMakesTheSchemaRoles(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	job := makeRoleJob(tenant, "tenant-demo", "demo_wiki", "wiki", true, gentianov1alpha1.SchemaPreferenceAppSchema, false, 25,
		[]gentianov1alpha1.DatabaseSchemaRole{{Name: "worker"}})
	container := job.Spec.Template.Spec.Containers[0]
	script := container.Command[2]
	for _, want := range []string{
		"SR_ROLE='demo_wiki_worker'",
		"-v mark='gentian:schema-role:demo_wiki:worker'",
		"GRANT CONNECT ON DATABASE %I TO %I",
		"CREATE SCHEMA IF NOT EXISTS %I AUTHORIZATION %I",
		"ALTER ROLE %I SET search_path TO %I",
		"CONNECTION LIMIT 25 ",
		"-v declared='demo_wiki_worker'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the role script lacks %q", want)
		}
	}
	var from string
	for _, env := range container.Env {
		if env.Name == "SCHEMA_ROLE_PW_0" && env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
			from = env.ValueFrom.SecretKeyRef.Name + "/" + env.ValueFrom.SecretKeyRef.Key
		}
	}
	if from != job.Name+"/schema-role-worker" {
		t.Errorf("the schema role's password is read from %q", from)
	}
}

// The Job of an app that declares no schema role still takes the login from
// those its profile declared before: nothing else reconciles them.
func TestRoleJobTakesTheLoginOfUndeclaredSchemaRoles(t *testing.T) {
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "demo"}}
	script := makeRoleJob(tenant, "tenant-demo", "demo_wiki", "wiki", true, gentianov1alpha1.SchemaPreferenceAppSchema, false, 25, nil).
		Spec.Template.Spec.Containers[0].Command[2]
	for _, want := range []string{"ALTER ROLE %I NOLOGIN", "-v declared=''", "-v app_role='demo_wiki'"} {
		if !strings.Contains(script, want) {
			t.Errorf("the role script lacks %q", want)
		}
	}
	if strings.Contains(script, "SR_ROLE=") {
		t.Error("a schema role is made for an app that declares none")
	}
}
