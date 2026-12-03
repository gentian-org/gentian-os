/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/kernel"
	"github.com/gentian-org/gentian-os/internal/meta"
)

const (
	conditionDatabaseReady = "DatabaseReady"
	cnpgGroup              = "postgresql.cnpg.io"
	cnpgVersion            = "v1"
	cnpgDatabaseKind       = "Database"
	databaseRequeueAfter   = 2 * time.Second
	// portalShellAppName names the desktop's database as exports and restores
	// address it. The tenant reconciler no longer provisions it: the desktop
	// is a component, and its database is that component's granted
	// requirement (admin-console.md §1.2), fulfilled where the component is.
	portalShellAppName = backup.DesktopStore
)

// cnpgClusterName is the shared CloudNativePG Cluster in platform-kernel.
var cnpgClusterName = envvar.Or("CNPG_CLUSTER_NAME", "postgres")

// ensureDatabase provisions per-app-per-tenant PostgreSQL databases via
// CloudNativePG Database CRs and per-app role Jobs.
func (r *TenantReconciler) ensureDatabase(ctx context.Context, tenant *gentianov1alpha1.Tenant, waits appWaits) (ctrl.Result, error) {
	pgApps, err := r.collectPostgresApps(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(pgApps) == 0 {
		r.setCondition(tenant, conditionDatabaseReady, metav1.ConditionTrue,
			"NoDatabaseRequired", "No app databases required")
		return ctrl.Result{}, nil
	}
	allDone := true
	var pendingJobs []string

	for _, appName := range pgApps {
		dbName := databaseName(tenant, appName)

		roleJobDone, err := r.ensureRoleJob(ctx, tenant, dbName, appName)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure role Job for app %s: %w", appName, err)
		}
		if !roleJobDone {
			allDone = false
			pendingJobs = append(pendingJobs, roleJobName(tenant.Name, appName))
			waits.add(appName, "its PostgreSQL role")
			continue
		}

		dbReady, err := r.ensureDatabaseCR(ctx, tenant, dbName, appName)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure Database CR for app %s: %w", appName, err)
		}
		if !dbReady {
			allDone = false
			waits.add(appName, "its PostgreSQL database")
		}
	}

	if !allDone {
		r.setCondition(tenant, conditionDatabaseReady, metav1.ConditionFalse,
			"Provisioning", "Waiting for PostgreSQL databases and roles to be ready")
		return r.requeueForPendingJob(ctx, tenant.Name, pendingJobs...), nil
	}

	r.setCondition(tenant, conditionDatabaseReady, metav1.ConditionTrue,
		"Provisioned", "All PostgreSQL databases and roles are ready")
	return ctrl.Result{}, nil
}

// collectPostgresApps returns profile names of apps that require a per-tenant
// PostgreSQL database.
func (r *TenantReconciler) collectPostgresApps(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	return r.collectKernelApps(ctx, tenant, CollectForProvision, matchPostgresProfile, nil, nil)
}

func matchPostgresProfile(profile *gentianov1alpha1.ComponentProfile) bool {
	return backup.ProfileStores(profile).Database == gentianov1alpha1.DatabaseEnginePostgreSQL
}

// schemaPreferenceFor reports the search_path order an app's profile asked for.
// Unset means the app's own schema comes first, which is the safe default: it is
// what an app doing its own schema isolation expects, and it is the behavior
// every app had before the preference was declarable.
func schemaPreferenceFor(profile *gentianov1alpha1.ComponentProfile) gentianov1alpha1.SchemaPreference {
	if profile == nil || profile.Services() == nil ||
		profile.Services().Database == nil {
		return gentianov1alpha1.SchemaPreferenceAppSchema
	}
	if pref := profile.Services().Database.SchemaPreference; pref != "" {
		return pref
	}
	return gentianov1alpha1.SchemaPreferenceAppSchema
}

// connectionLimitFor is the most connections the app's account may hold on
// the shared server: the profile's, or the default. One app's pools must not
// be able to take the server from every other tenant's apps.
func connectionLimitFor(profile *gentianov1alpha1.ComponentProfile) int32 {
	if profile != nil && profile.Services() != nil && profile.Services().Database != nil &&
		profile.Services().Database.ConnectionLimit != nil {
		return *profile.Services().Database.ConnectionLimit
	}
	return gentianov1alpha1.DefaultDatabaseConnectionLimit
}

// allowsDynamicDatabaseCreation reports whether the app may create databases of
// its own at runtime. Only apps whose whole purpose is letting a user make
// databases should ask for it — every database created this way is owned by the
// app role, which is what lets the purge find and drop them again.
func allowsDynamicDatabaseCreation(profile *gentianov1alpha1.ComponentProfile) bool {
	if profile == nil || profile.Services() == nil ||
		profile.Services().Database == nil {
		return false
	}
	return profile.Services().Database.AllowDynamicDatabaseCreation
}

// ensureDatabaseCR waits for the Crossplane-owned CloudNativePG Database CR.
func (r *TenantReconciler) ensureDatabaseCR(ctx context.Context, tenant *gentianov1alpha1.Tenant, dbName, appName string) (bool, error) {
	crName := databaseCRName(tenant.Name, appName)
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   cnpgGroup,
		Version: cnpgVersion,
		Kind:    cnpgDatabaseKind,
	})
	err := r.Get(ctx, types.NamespacedName{Name: crName, Namespace: postgresNamespace}, existing)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return cnpgDatabaseIsReady(existing), nil
}

// ensureRoleJob waits for the Crossplane-owned psql role Job.
func (r *TenantReconciler) ensureRoleJob(ctx context.Context, tenant *gentianov1alpha1.Tenant, dbName, appName string) (bool, error) {
	return r.waitForProvisioningJob(ctx, tenant.Name, roleJobName(tenant.Name, appName))
}

// deleteDatabase handles database cleanup on tenant deletion.
// DeletionPolicy=Delete: drops every PostgreSQL database and role the tenant
// was ever provisioned, then deletes the tenant-labeled CloudNativePG Database
// CRs. The CRs alone were what used to go, and CloudNativePG's default
// reclaim policy retains the database behind a deleted CR, so a purged tenant
// kept every table and a login role nobody could remove from the console.
// DeletionPolicy=Retain: no-op — databases and data are preserved.
func (r *TenantReconciler) deleteDatabase(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if tenant.Spec.DeletionPolicy != gentianov1alpha1.DeletionPolicyDelete {
		return nil
	}
	apps, err := r.collectPostgresAppsForDelete(ctx, tenant)
	if err != nil {
		return err
	}
	if err := r.ensureDeleteJobs(ctx, postgresNamespace, tenant, apps, pgDeleteJobName, makePostgresDeleteJob); err != nil {
		return err
	}
	return r.deleteTenantLabeledDatabaseCRs(ctx, tenant.Name)
}

// collectPostgresAppsForDelete is every app a database was provisioned for:
// the ones the spec names now, the ones the tenant's record of what was
// provisioned names, and the ones a Database CR still records -- the last two
// cover apps uninstalled without a purge, and the CR also the desktop's own
// database, which is no app's.
func (r *TenantReconciler) collectPostgresAppsForDelete(ctx context.Context, tenant *gentianov1alpha1.Tenant) ([]string, error) {
	apps, err := r.collectKernelApps(ctx, tenant, CollectForDelete, matchPostgresProfile, nil,
		func(p backup.Provisioned) bool { return p.DatabaseEngine == gentianov1alpha1.DatabaseEnginePostgreSQL })
	if err != nil {
		return nil, err
	}
	dbList := &unstructured.UnstructuredList{}
	dbList.SetGroupVersionKind(schema.GroupVersionKind{Group: cnpgGroup, Version: cnpgVersion, Kind: cnpgDatabaseKind + "List"})
	if err := r.List(ctx, dbList, client.InNamespace(postgresNamespace), tenantKernelLabelSelector(tenant.Name)); err != nil {
		return nil, fmt.Errorf("list Database CRs for tenant %s: %w", tenant.Name, err)
	}
	for i := range dbList.Items {
		if app := dbList.Items[i].GetLabels()[appLabel]; app != "" {
			apps = appendUniqueStrings(apps, app)
		}
	}
	return apps, nil
}

// makePostgresDeleteJob drops an app's database, every database its role
// still owns, and the role: the Job the purge of one app runs too.
func makePostgresDeleteJob(tenant *gentianov1alpha1.Tenant, appName string) *batchv1.Job {
	return backup.PostgresDestroyJob(tenant, appName, backup.DestroyInTheBackground)
}

// --- CR constructors ---------------------------------------------------------

func buildDatabaseCR(tenant *gentianov1alpha1.Tenant, dbName, appName string) *unstructured.Unstructured {
	roleName := roleUserName(tenant.Name, appName)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   cnpgGroup,
		Version: cnpgVersion,
		Kind:    cnpgDatabaseKind,
	})
	obj.SetName(databaseCRName(tenant.Name, appName))
	obj.SetNamespace(postgresNamespace) // must be in the same namespace as the CNPG Cluster
	obj.SetLabels(map[string]string{
		tenantLabel:    tenant.Name,
		managedByLabel: managedByValue,
		appLabel:       appName,
	})
	// CloudNativePG Database CR spec: references the shared cluster and declares
	// the database name and owner role.
	if err := unstructured.SetNestedField(obj.Object, cnpgClusterName, "spec", "cluster", "name"); err == nil {
		_ = unstructured.SetNestedField(obj.Object, dbName, "spec", "name")
		_ = unstructured.SetNestedField(obj.Object, roleName, "spec", "owner")
		_ = unstructured.SetNestedField(obj.Object, "present", "spec", "ensure")
	}
	return obj
}

// makeRoleJob creates a psql Job that creates the per-app PostgreSQL role
// and grants full privileges on the provisioned database.
//
// When withPassword is set (Seeder enabled) the Job applies the password
// the vault holds for the app to the role via CREATE/ALTER ROLE, so the live
// PostgreSQL password equals the OpenBao-seeded value. The pod reads it from
// the Secret of the Job's name, which the Job owns (jobSecret); it is in no
// Job spec, no ConfigMap and no composed Object. Without it the Job
// generates a random password locally (legacy behavior).
//
// schemaRoles are the further accounts the profile declares, each made with
// the schema it owns (schemaRolesScript); their passwords are in the same
// Secret, one key each (schemaRoleSecretKey).
func makeRoleJob(tenant *gentianov1alpha1.Tenant, nsName, dbName, appName string, withPassword bool, schemaPref gentianov1alpha1.SchemaPreference, allowCreateDB bool, connLimit int32, schemaRoles []gentianov1alpha1.DatabaseSchemaRole) *batchv1.Job {
	roleName := roleUserName(tenant.Name, appName)
	jobName := roleJobName(tenant.Name, appName)
	script := buildRoleScript(dbName, roleName, schemaPref, allowCreateDB, connLimit) + "\n" +
		schemaRolesScript(tenant.Name, appName, dbName, schemaRoles)
	container := psqlContainer("provision-role", script)
	if withPassword {
		container.Env = append(container.Env, meta.SecretEnv("ROLE_PW", jobName, jobSecretPasswordKey))
		for i, sr := range schemaRoles {
			container.Env = append(container.Env, meta.SecretEnv(schemaRolePasswordEnv(i), jobName, schemaRoleSecretKey(sr.Name)))
		}
	}
	return newKernelProvisioningJob(jobName, postgresNamespace, tenant, appName, container)
}

// psqlContainer returns a Container that runs a psql script via the postgres provisioner image.
// Credentials are injected from the postgres-admin Secret in the kernel namespace.
func psqlContainer(name, script string) corev1.Container {
	return corev1.Container{
		Name:            name,
		Image:           kernel.PostgresProvisionerImage(),
		Command:         []string{"/bin/bash", "-c", script},
		SecurityContext: meta.RestrictedContainer(),
		// The admin connection is the inventory's, as every Job's that
		// reaches the shared server is.
		Env: backup.PostgresAdminEnv(),
	}
}

// --- Shell scripts -----------------------------------------------------------

// connLimit caps the connections the role may hold (CONNECTION LIMIT); 0 is
// none, for the platform's own services, whose pools are known.
func buildRoleScript(dbName, roleName string, schemaPref gentianov1alpha1.SchemaPreference, allowCreateDB bool, connLimit int32) string {
	// When ROLE_PW is provided (Inc 21a — Seeder enabled) the script applies
	// that exact password to the role via CREATE/ALTER ROLE WITH PASSWORD,
	// keeping the live PostgreSQL password in lockstep with OpenBao. When
	// unset, a random password is generated locally and discarded after Job
	// completion (legacy behavior — apps without seeded OpenBao cannot
	// connect, but backends that only need the database to exist still work).
	// The app's own schema first, unless the profile asked for public first
	// (spec.kernelRequirements.database.schemaPreference).
	pgLimit := int32(-1)
	if connLimit > 0 {
		pgLimit = connLimit
	}
	searchPath := fmt.Sprintf("\\\"%s\\\", public", dbName)
	if schemaPref == gentianov1alpha1.SchemaPreferencePublic {
		searchPath = fmt.Sprintf("public, \\\"%s\\\"", dbName)
	}

	script := fmt.Sprintf(`set -euo pipefail
if [ -z "${ROLE_PW:-}" ]; then
  ROLE_PW=$(head -c 16 /dev/urandom | base64 | tr -d '/+=' | head -c 20)
fi
ROLE_EXISTS=$(psql -tAc "SELECT 1 FROM pg_roles WHERE rolname='%s'" postgres)
if [ "${ROLE_EXISTS}" != "1" ]; then
  psql -c "CREATE ROLE \"%s\" WITH LOGIN CONNECTION LIMIT %d PASSWORD '${ROLE_PW}';" postgres
  echo "role %s created"
else
  psql -c "ALTER ROLE \"%s\" WITH LOGIN CONNECTION LIMIT %d PASSWORD '${ROLE_PW}';" postgres
  echo "role %s password updated"
fi
DB_EXISTS=$(psql -tAc "SELECT 1 FROM pg_database WHERE datname='%s'" postgres)
if [ "${DB_EXISTS}" != "1" ]; then
  psql -c "CREATE DATABASE \"%s\" OWNER \"%s\";" postgres
  echo "database %s created"
fi
psql -c "GRANT ALL PRIVILEGES ON DATABASE \"%s\" TO \"%s\";" postgres
# Some catalogue apps (e.g. XWiki) use PostgreSQL schema virtual_mode: tables live in a schema
# matching the database name (e.g. demo_xwiki), not public.
psql -d "%s" -v ON_ERROR_STOP=1 -c "CREATE SCHEMA IF NOT EXISTS \"%s\" AUTHORIZATION \"%s\";"
psql -d "%s" -v ON_ERROR_STOP=1 -c "GRANT ALL ON SCHEMA \"%s\" TO \"%s\";"
psql -c "ALTER ROLE \"%s\" SET search_path TO %s;" postgres
echo "schema %s ensured"
echo "privileges granted"`, roleName, roleName, pgLimit, roleName, roleName, pgLimit, roleName, dbName, dbName, roleName, dbName, dbName, roleName, dbName, dbName, roleName, dbName, dbName, roleName, roleName, searchPath, dbName)

	// Stated both ways rather than only when enabled: a profile that turns the
	// permission back off must actually lose it, and this Job is the only thing
	// that ever reconciles the role.
	if allowCreateDB {
		script += fmt.Sprintf("\npsql -c \"ALTER ROLE \\\"%s\\\" WITH CREATEDB;\" postgres\necho \"createdb granted\"", roleName)
	} else {
		script += fmt.Sprintf("\npsql -c \"ALTER ROLE \\\"%s\\\" WITH NOCREATEDB;\" postgres\necho \"createdb revoked\"", roleName)
	}
	return script
}

// schemaRolesFor are the further accounts an app's profile declares on its
// database.
func schemaRolesFor(profile *gentianov1alpha1.ComponentProfile) []gentianov1alpha1.DatabaseSchemaRole {
	if profile == nil || profile.Services() == nil || profile.Services().Database == nil {
		return nil
	}
	return profile.Services().Database.SchemaRoles
}

// schemaRoleSecretKey is the key of a role Job's Secret that holds the
// password of the schema role name.
func schemaRoleSecretKey(name string) string { return "schema-role-" + name }

// schemaRolePasswordEnv is the variable the role Job reads the i-th schema
// role's password from.
func schemaRolePasswordEnv(i int) string { return fmt.Sprintf("SCHEMA_ROLE_PW_%d", i) }

// schemaRolesScript makes an app's schema roles: for each, the login role
// with its password and its mark (backup.SchemaRoleMark), the right to
// connect to the app's database, the schema, owned by the role, and a
// search_path of that schema alone. A schema role is given nothing else: what
// the app's own role makes is the app's, and a role reads no other's table
// unasked.
//
// It runs for every app, also one that declares none: a schema role the
// profile no longer declares must lose its login, and this Job is the only
// thing that reconciles the roles. Its schema and what is in it are kept; a
// purge of the app drops them.
//
// Every name reaches psql as a variable, and the server quotes it (format's
// %I and %L): the statements are generated and run by \gexec.
func schemaRolesScript(tenantName, appName, dbName string, schemaRoles []gentianov1alpha1.DatabaseSchemaRole) string {
	appRole := roleUserName(tenantName, appName)
	var b strings.Builder
	declared := make([]string, 0, len(schemaRoles))
	for i, sr := range schemaRoles {
		role := backup.PostgresSchemaRole(tenantName, appName, sr.Name)
		declared = append(declared, role)
		limit := gentianov1alpha1.DefaultDatabaseConnectionLimit
		if sr.ConnectionLimit != nil {
			limit = *sr.ConnectionLimit
		}
		fmt.Fprintf(&b, `SR_ROLE=%[1]s
if [ "${#SR_ROLE}" -gt 63 ]; then
  echo "ERROR: the role name ${SR_ROLE} is longer than PostgreSQL's 63 characters" >&2; exit 1
fi
SR_PW="${%[2]s:-}"
if [ -z "${SR_PW}" ]; then
  SR_PW=$(head -c 16 /dev/urandom | base64 | tr -d '/+=' | head -c 20)
fi
psql -v ON_ERROR_STOP=1 -q -v role="${SR_ROLE}" -v pw="${SR_PW}" -v mark=%[3]s -v db=%[4]s -v schema=%[5]s -d postgres >/dev/null <<'PSQL'
SELECT format('CREATE ROLE %%I', :'role') WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'role')
\gexec
SELECT format('ALTER ROLE %%I WITH LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION CONNECTION LIMIT %[6]d PASSWORD %%L', :'role', :'pw')
\gexec
SELECT format('COMMENT ON ROLE %%I IS %%L', :'role', :'mark')
\gexec
SELECT format('GRANT CONNECT ON DATABASE %%I TO %%I', :'db', :'role')
\gexec
SELECT format('ALTER ROLE %%I SET search_path TO %%I', :'role', :'schema')
\gexec
PSQL
psql -v ON_ERROR_STOP=1 -q -v role="${SR_ROLE}" -v schema=%[5]s -d %[4]s >/dev/null <<'PSQL'
SELECT format('CREATE SCHEMA IF NOT EXISTS %%I AUTHORIZATION %%I', :'schema', :'role')
\gexec
PSQL
echo "schema role ${SR_ROLE} ensured"
`, shellQuote(role), schemaRolePasswordEnv(i), shellQuote(backup.SchemaRoleMark(appRole, sr.Name)),
			shellQuote(dbName), shellQuote(sr.Name), limit)
	}
	fmt.Fprintf(&b, `psql -v ON_ERROR_STOP=1 -q -v app_role=%[1]s -v declared=%[2]s -d %[3]s >/dev/null <<'PSQL'
SELECT format('ALTER ROLE %%I NOLOGIN', r.rolname)
  FROM pg_roles r
 WHERE starts_with(shobj_description(r.oid, 'pg_authid'), concat(%[4]s, :'app_role', ':'))
   AND r.rolname <> ALL (string_to_array(:'declared', ','))
\gexec
%[5]s
PSQL
echo "schema roles reconciled"`, shellQuote(appRole), shellQuote(strings.Join(declared, ",")), shellQuote(dbName),
		"'"+backup.SchemaRoleMarkPrefix+"'", backup.SchemaRoleOwnershipSQL)
	return b.String()
}

// shellQuote quotes a value for the shell: in single quotes, a single quote
// in it closed, escaped and reopened.
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// --- Status helpers ----------------------------------------------------------

// cnpgDatabaseIsReady returns true when a CloudNativePG Database CR has been
// applied successfully (status.applied == true). CNPG sets this field after
// the database has been created in PostgreSQL.
func cnpgDatabaseIsReady(obj *unstructured.Unstructured) bool {
	applied, found, err := unstructured.NestedBool(obj.Object, "status", "applied")
	if err != nil || !found {
		return false
	}
	return applied
}

// --- Name helpers ------------------------------------------------------------

// The rules behind these names live in internal/backup, shared with purge and
// export so all three agree on what a tenant's stores are called.

// databaseName returns the PostgreSQL database name for a tenant + app.
func databaseName(tenant *gentianov1alpha1.Tenant, appName string) string {
	return backup.DatabaseName(tenant, appName)
}

// databaseCRName returns the Kubernetes resource name for the CloudNativePG Database CR.
func databaseCRName(tenantName, appName string) string {
	return backup.CNPGDatabaseCR(tenantName, appName)
}

// roleUserName returns the PostgreSQL role/user name for a tenant + app.
func roleUserName(tenantName, appName string) string {
	return backup.PostgresRole(tenantName, appName)
}

func roleJobName(tenantName, appName string) string {
	return fmt.Sprintf("pg-role-%s-%s", tenantName, appName)
}

func pgDeleteJobName(tenantName, appName string) string {
	return backup.PostgresDestroyJobName(tenantName, appName)
}
