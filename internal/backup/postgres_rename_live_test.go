/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package backup

import (
	"fmt"
	"os/exec"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/gentian-org/gentian-os/internal/kernel"
)

// The restore of an app's database against a PostgreSQL server, for a dump
// taken of another tenant's database: a bundle brought to another tenant.
//
// The app's tables are in a schema of its database's name, which its role
// reads first. A dump of corp's database names that schema corp_...; loaded
// into test's it went in beside test's own, and the app went on reading its
// own. A view in a dependency loop, as Odoo has, failed the load outright.
// Run when asked for:
//
//	GENTIAN_LIVE_POSTGRES=1 go test ./internal/backup -run TestARestoreFromAnotherTenantsDump -v
func TestARestoreFromAnotherTenantsDumpIsTheDatabasesOwnSchema(t *testing.T) {
	p := startLivePostgres(t)
	for _, tenant := range []string{"corp", "test"} {
		role, db := tenant+"_odoo-base-ce", tenant+"_odoo_base_ce"
		// As provisioning makes them (database_reconciler.go).
		p.admin("postgres", fmt.Sprintf(`CREATE ROLE "%[1]s" LOGIN PASSWORD 'app-pw';
CREATE DATABASE %[2]s OWNER "%[1]s";
ALTER ROLE "%[1]s" SET search_path TO "%[2]s", public;`, role, db))
		p.admin(db, fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS "%[2]s" AUTHORIZATION "%[1]s";`, role, db))
		fill := fmt.Sprintf(`CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE TABLE purchase_order_line (id serial PRIMARY KEY, name text, qty numeric);
CREATE INDEX pol_name ON purchase_order_line USING gin (name gin_trgm_ops);
CREATE VIEW vendor_delay_report AS SELECT id, qty FROM purchase_order_line;
CREATE FUNCTION open_qty() RETURNS bigint LANGUAGE sql BEGIN ATOMIC SELECT count(*) FROM vendor_delay_report; END;
CREATE OR REPLACE VIEW vendor_delay_report AS SELECT id, qty, CASE WHEN false THEN open_qty() END AS n FROM purchase_order_line;
INSERT INTO purchase_order_line (name, qty) VALUES ('%[1]s widget', 2), ('%[1]s gadget', 3);`, tenant)
		if out, err := p.sql(role, "app-pw", db, fill); err != nil {
			t.Fatalf("%s: %v\n%s", tenant, err, out)
		}
	}
	if out, err := p.sql("test_odoo-base-ce", "app-pw", "test_odoo_base_ce", "CREATE TABLE only_in_test (id int)"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	// corp's dump, as a backup takes it.
	if out, err := p.inWork("pg_dump --format=custom --no-owner --no-acl --dbname=corp_odoo_base_ce --file=" + workDir + "/dump.pgc"); err != nil {
		t.Fatalf("dump: %v\n%s", err, out)
	}

	restore := func(role, db string) (string, error) {
		return p.restore(PostgresRestoreJob(JobParams{Role: role}, recipientDecryption(), PostgresArtefact(db), db))
	}
	if out, err := restore("test_odoo-base-ce", "test_odoo_base_ce"); err != nil {
		t.Fatalf("restore into test: %v\n%s", err, out)
	}
	if got := p.admin("test_odoo_base_ce", `SELECT string_agg(nspname, ',' ORDER BY nspname) FROM pg_namespace
WHERE nspname NOT LIKE 'pg\_%' AND nspname <> 'information_schema'`); got != "public,test_odoo_base_ce" {
		t.Errorf("schemas after the restore: %s, want test's own only", got)
	}
	// What the app reads through its search_path is corp's, and works.
	got, err := p.sql("test_odoo-base-ce", "app-pw", "test_odoo_base_ce", `SELECT string_agg(name, ',' ORDER BY id) FROM purchase_order_line;
SELECT count(*) FROM vendor_delay_report;
SELECT open_qty();
SELECT similarity('widget', 'wigdet') > 0;
INSERT INTO purchase_order_line (name) VALUES ('new') RETURNING id;
SELECT to_regclass('only_in_test') IS NULL;`)
	if err != nil || got != "corp widget,corp gadget\n2\n2\nt\n3\nINSERT 0 1\nt" {
		t.Errorf("the app reads %q (%v), want corp's rows, its view, function and sequence, and test's own gone", got, err)
	}

	// Again: a retry of a restore that already ran.
	if out, err := restore("test_odoo-base-ce", "test_odoo_base_ce"); err != nil {
		t.Fatalf("restore again: %v\n%s", err, out)
	}
	// The load's login is gone again, and the app's own is as it was.
	if got := p.admin("postgres", "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'restore.%'"); got != "0" {
		t.Errorf("%s login(s) for a load are left", got)
	}
	if _, err := p.sql("test_odoo-base-ce", "app-pw", "test_odoo_base_ce", "SELECT 1"); err != nil {
		t.Errorf("the app's own login no longer works: %v", err)
	}
	// Into the tenant the dump is of: loaded as it is.
	if out, err := restore("corp_odoo-base-ce", "corp_odoo_base_ce"); err != nil || !strings.Contains(out, "restored corp_odoo_base_ce\n") {
		t.Fatalf("restore into corp: %v\n%s", err, out)
	}
}

// restore runs a restore Job's database steps as the Job would, in order:
// those that are the admin's with its credential, the load with the server's
// address alone. The bundle's artifact is in the scratch directory already.
// between, when given, runs after the prepare step, before the load.
func (p *livePostgres) restore(job *batchv1.Job, between ...func()) (string, error) {
	var all strings.Builder
	for _, c := range append(append([]corev1.Container{}, job.Spec.Template.Spec.InitContainers...), job.Spec.Template.Spec.Containers...) {
		if !strings.HasPrefix(c.Name, "pg-restore") {
			continue
		}
		if !strings.HasSuffix(c.Name, "-prepare") && !strings.HasSuffix(c.Name, "-finish") {
			for _, f := range between {
				f()
			}
		}
		args := []string{"run", "--rm", "-i", "--network", "container:" + p.server, "-v", p.work + ":" + workDir,
			"-e", "PGHOST=127.0.0.1", "-e", "PGPORT=5432"}
		for _, e := range c.Env {
			switch {
			case e.Name == "PGUSER" && e.ValueFrom != nil:
				args = append(args, "-e", "PGUSER=postgres")
			case e.Name == "PGPASSWORD" && e.ValueFrom != nil:
				args = append(args, "-e", "PGPASSWORD="+livePostgresPassword)
			case e.ValueFrom == nil && e.Name != "PGSSLMODE":
				args = append(args, "-e", e.Name+"="+e.Value)
			}
		}
		args = append(args, kernel.DefaultPostgresProvisionerImage, c.Command[0], "-c", c.Args[0])
		out, err := exec.Command("docker", args...).CombinedOutput()
		all.Write(out)
		if err != nil {
			return all.String(), fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	return all.String(), nil
}

// asLoadLogin runs SQL as the login a prepare step left for the load.
func (p *livePostgres) asLoadLogin(database, sql string) (string, error) {
	cmd := exec.Command("docker", "run", "--rm", "-i", "--network", "container:"+p.server, "-v", p.work+":"+workDir,
		"-e", "PGHOST=127.0.0.1", "-e", "PGPORT=5432", "-e", "PGDATABASE="+database,
		kernel.DefaultPostgresProvisionerImage, "sh", "-c",
		`PGUSER="$(sed -n 1p `+restoreLoginFile+`)" PGPASSWORD="$(sed -n 2p `+restoreLoginFile+`)" psql -v ON_ERROR_STOP=1 -tA`)
	cmd.Stdin = strings.NewReader(sql)
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// inWork runs a script as a restore Job's loading container does: with the
// administrator's connection and the scratch directory.
func (p *livePostgres) inWork(script string) (string, error) {
	out, err := exec.Command("docker", "run", "--rm", "-i", "--network", "container:"+p.server, "-v", p.work+":"+workDir,
		"-e", "PGHOST=127.0.0.1", "-e", "PGPORT=5432", "-e", "PGUSER=postgres", "-e", "PGPASSWORD="+livePostgresPassword,
		kernel.DefaultPostgresProvisionerImage, "sh", "-c", script).CombinedOutput()
	return string(out), err
}

// The load of a restore runs the bundle's SQL with the app's rights and no
// more: not the server's administrator's, not another tenant's. What it does
// to the app's own login is undone. Run when asked for:
//
//	GENTIAN_LIVE_POSTGRES=1 go test ./internal/backup -run TestTheLoadOfARestore -v
func TestTheLoadOfARestoreHasTheAppsRightsAndNoMore(t *testing.T) {
	p := startLivePostgres(t)
	for _, tenant := range []string{"demo", "other"} {
		role, db := tenant+"_wiki", tenant+"_wiki"
		p.admin("postgres", fmt.Sprintf(`CREATE ROLE "%[1]s" LOGIN PASSWORD 'app-pw';
CREATE DATABASE %[2]s OWNER "%[1]s";`, role, db))
		if out, err := p.sql(role, "app-pw", db, "CREATE TABLE page (body text); INSERT INTO page VALUES ('"+tenant+"''s page')"); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if out, err := p.inWork("pg_dump --format=custom --no-owner --no-acl --dbname=demo_wiki --file=" + workDir + "/dump.pgc"); err != nil {
		t.Fatalf("dump: %v\n%s", err, out)
	}
	stored := func() string {
		return p.admin("postgres", "SELECT rolpassword FROM pg_authid WHERE rolname = 'demo_wiki'")
	}
	before := stored()
	ran := false
	out, err := p.restore(PostgresRestoreJob(JobParams{Role: "demo_wiki"}, recipientDecryption(), PostgresArtefact("demo_wiki"), "demo_wiki"), func() {
		ran = true
		for _, sql := range []string{
			"RESET ROLE; CREATE ROLE made SUPERUSER",
			"CREATE ROLE made",
			"COPY (SELECT 1) TO PROGRAM 'true'",
			"CREATE DATABASE made",
			"SET ROLE other_wiki",
		} {
			if got, err := p.asLoadLogin("demo_wiki", sql); err == nil {
				t.Errorf("the load's login could: %s\n%s", sql, got)
			}
		}
		if got, err := p.asLoadLogin("other_wiki", "SELECT body FROM page"); err == nil {
			t.Errorf("the load's login read another tenant's database: %s", got)
		}
		if got, err := p.asLoadLogin("demo_wiki", "SELECT body FROM page"); err != nil || got != "demo's page" {
			t.Errorf("the load's login cannot read the app's own database: %q %v", got, err)
		}
		if got, err := p.asLoadLogin("demo_wiki", `SET ROLE demo_wiki; ALTER ROLE demo_wiki PASSWORD 'chosen'`); err != nil || stored() == before {
			t.Errorf("as the app, the load's login could not do what the app can: %v\n%s", err, got)
		}
	})
	if err != nil || !ran {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	// (The server in docker trusts a connection from its own address, so the
	// password is compared as the server keeps it, not by signing in.)
	if stored() != before {
		t.Errorf("the app's login does not have the password it had before the restore\n%s", out)
	}
	if got, err := p.sql("demo_wiki", "app-pw", "demo_wiki", "SELECT body FROM page"); err != nil || got != "demo's page" {
		t.Errorf("the app reads %q after the restore (%v)", got, err)
	}
	if got := p.admin("postgres", "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'restore.%' OR rolname = 'made'"); got != "0" {
		t.Errorf("%s role(s) are left that the restore made", got)
	}
	if got := p.mustInWork("ls " + workDir); strings.Contains(got, "login") || strings.Contains(got, "account") || strings.Contains(got, "load-status") {
		t.Errorf("the scratch directory still holds: %s", got)
	}
}

func (p *livePostgres) mustInWork(script string) string {
	p.t.Helper()
	out, err := p.inWork(script)
	if err != nil {
		p.t.Fatalf("%v\n%s", err, out)
	}
	return out
}
