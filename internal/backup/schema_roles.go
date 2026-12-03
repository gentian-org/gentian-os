/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

// A schema role is a further account on an app's database: the owner of one
// schema there, with no right on anything else in it
// (requires.services.database.schemaRoles). Which accounts are an app's, and
// which schema each owns, is on the server and not only in the profile: an
// app is purged and restored by what there is, also after its profile has
// changed or gone. Provisioning writes it as the role's comment
// (SchemaRoleMark), and purge and restore read it back.

// SchemaRoleMarkPrefix begins the comment of every schema role.
const SchemaRoleMarkPrefix = "gentian:schema-role:"

// PostgresSchemaRole returns the login role that owns the schema name in the
// database of a tenant's app. Neither a tenant's nor an app's name holds an
// underscore, so no app's own role (PostgresRole) has this name.
func PostgresSchemaRole(tenantName, app, name string) string {
	return PostgresRole(tenantName, app) + "_" + name
}

// SchemaRoleMark is the comment provisioning puts on a schema role: whose it
// is and which schema it owns. Neither part holds a colon.
func SchemaRoleMark(appRole, schema string) string {
	return SchemaRoleMarkPrefix + appRole + ":" + schema
}

// schemaRolesOf is a query's FROM item: one row per schema role of the app
// role :'app_role', with its name (rolname) and its schema (schema_name).
// starts_with and not LIKE: a role's name holds an underscore, which LIKE
// reads as any character. concat and not ||, which a shell reads otherwise.
const schemaRolesOf = `(SELECT r.rolname,
               split_part(shobj_description(r.oid, 'pg_authid'), ':', 4) AS schema_name
          FROM pg_roles r
         WHERE starts_with(shobj_description(r.oid, 'pg_authid'), concat('` + SchemaRoleMarkPrefix + `', :'app_role', ':'))) m`

// SchemaRoleNamesSQL lists the schemas the app role's schema roles own, one
// a line. psql: -v app_role.
const SchemaRoleNamesSQL = `SELECT m.schema_name FROM ` + schemaRolesOf + ` ORDER BY 1;`

// SchemaRoleOwnershipSQL gives each schema role its schema, and what is in
// it. Run in the app's database, as the admin; psql: -v app_role.
//
// Provisioning runs it, so that a schema an earlier build left with the app
// is handed over; and a restore runs it after the load, which puts every
// object back as the app's own (pg_restore --no-owner --role).
//
// Objects an extension owns, and those that follow another object's owner (a
// serial's sequence, a table's row type), are left alone, as in the restore's
// own normalising: postgres refuses to reassign them on their own. Statements
// are generated and run by \gexec, not in a procedural block: psql
// substitutes :'var' only outside a quoted literal, and a dollar-quoted body
// is one.
const SchemaRoleOwnershipSQL = `SELECT format('ALTER SCHEMA %I OWNER TO %I', n.nspname, m.rolname)
  FROM pg_namespace n JOIN ` + schemaRolesOf + ` ON m.schema_name = n.nspname
\gexec

SELECT format('ALTER %s %I.%I OWNER TO %I',
              CASE c.relkind
                WHEN 'S' THEN 'SEQUENCE'
                WHEN 'v' THEN 'VIEW'
                WHEN 'm' THEN 'MATERIALIZED VIEW'
                WHEN 'f' THEN 'FOREIGN TABLE'
                ELSE 'TABLE'
              END,
              n.nspname, c.relname, m.rolname)
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN ` + schemaRolesOf + ` ON m.schema_name = n.nspname
 WHERE c.relkind IN ('r', 'p', 'S', 'v', 'm', 'f')
   AND NOT EXISTS (SELECT 1 FROM pg_depend d
                    WHERE d.objid = c.oid
                      AND d.deptype IN ('a', 'i', 'e'))
\gexec

SELECT format('ALTER ROUTINE %s OWNER TO %I', p.oid::regprocedure, m.rolname)
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
  JOIN ` + schemaRolesOf + ` ON m.schema_name = n.nspname
 WHERE NOT EXISTS (SELECT 1 FROM pg_depend d
                    WHERE d.objid = p.oid
                      AND d.deptype IN ('a', 'i', 'e'))
\gexec

SELECT format('ALTER TYPE %s OWNER TO %I', t.oid::regtype, m.rolname)
  FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
  JOIN ` + schemaRolesOf + ` ON m.schema_name = n.nspname
 WHERE t.typtype IN ('e', 'd', 'r')
   AND NOT EXISTS (SELECT 1 FROM pg_depend d
                    WHERE d.objid = t.oid
                      AND d.deptype IN ('a', 'i', 'e'))
\gexec
`

// schemaRolesDropSQL drops the app role's schema roles. Run in the postgres
// database once the app's databases are gone: what a role still holds then
// is rights on shared objects, which DROP OWNED takes. psql: -v app_role.
const schemaRolesDropSQL = `SELECT format('DROP OWNED BY %I', m.rolname) FROM ` + schemaRolesOf + ` ORDER BY 1
\gexec
SELECT format('DROP ROLE %I', m.rolname) FROM ` + schemaRolesOf + ` ORDER BY 1
\gexec
`
