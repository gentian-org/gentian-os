/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// notesAt is a build of the profile notes at a version, upgrading from the
// versions from admits ("" for every one).
func notesAt(version, from string) string {
	body := strings.Replace(profileNamed("notes", "one"), "  version: \"1.0.0\"\n  package:",
		"  version: \""+version+"\"\n  package:", 1)
	if from != "" {
		body += "  upgrade:\n    from: \"" + from + "\"\n"
	}
	return body
}

// stepCatalogue serves the catalog gentian with one entry, notes: its
// current build, and the earlier builds it keeps as steps.
type stepCatalogue struct {
	mu      sync.Mutex
	current string
	steps   []string
}

func (c *stepCatalogue) set(current string, steps ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current, c.steps = current, steps
}

func versionOf(body string) string {
	_, rest, _ := strings.Cut(body, "  version: \"")
	v, _, _ := strings.Cut(rest, "\"")
	return v
}

func fromOf(body string) string {
	_, rest, ok := strings.Cut(body, "    from: \"")
	if !ok {
		return ""
	}
	v, _, _ := strings.Cut(rest, "\"")
	return v
}

func (c *stepCatalogue) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		files := map[string]string{"/gentian/profiles/notes.yaml": c.current}
		index := fmt.Sprintf("entries:\n  - name: notes\n    version: %q\n    edition: ie\n    digest: %s\n", versionOf(c.current), sha(c.current))
		if from := fromOf(c.current); from != "" {
			index += fmt.Sprintf("    upgradeFrom: %q\n", from)
		}
		if len(c.steps) > 0 {
			index += "    steps:\n"
		}
		for _, step := range c.steps {
			index += fmt.Sprintf("      - version: %q\n        digest: %s\n", versionOf(step), sha(step))
			if from := fromOf(step); from != "" {
				index += fmt.Sprintf("        upgradeFrom: %q\n", from)
			}
			files["/gentian/profiles/notes/"+strings.TrimPrefix(sha(step), "sha256:")+".yaml"] = step
		}
		files["/gentian/index.yaml"] = index
		body, ok := files[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func notesRollout(tenant, pinned, running, phase string) map[string]any {
	return map[string]any{"tenant": tenant, "profile": "notes", "pinned": pinned, "running": running, "target": pinned, "phase": phase, "ready": true}
}

// An install two builds behind a build that upgrades only from the one in
// between is moved there first, and on to the newest by the next move. The
// report says so; the canary rule holds for each step; and nothing moves an
// app on before it runs the step.
func TestTheMoverTakesAnAppThroughTheBuildItCannotSkip(t *testing.T) {
	v1, v2, v3 := notesAt("1.0.0", ""), notesAt("2.0.0", ""), notesAt("3.0.0", ">=2.0.0")
	cat := &stepCatalogue{}
	cat.set(v1)
	src := cat.serve(t)
	op := &rolloutsOperator{}
	h := startCatalogues(t, src, withOperator(op))
	tom, tina, alice := h.token(t, "tenant-demo", "tom"), h.token(t, "tenant-solo", "tina"), h.token(t, "gentian", "alice")
	for tenant, token := range map[string]string{"demo": tom, "solo": tina} {
		if code, out := h.do(t, "POST", "/v1/tenants/"+tenant+"/apps/notes", token, fmt.Sprintf(`{"coordinate":"gentian/notes","digest":%q}`, sha(v1))); code != http.StatusAccepted {
			t.Fatalf("%s: install = %d %v", tenant, code, out)
		}
	}
	op.set([]map[string]any{notesRollout("demo", sha(v1), sha(v1), "Done"), notesRollout("solo", sha(v1), sha(v1), "Done")})
	cat.set(v3, v2)
	srv := h.server()
	g := gitops.NewGitOps(dt.Clone(t, h.remote), h.remote, dt.Cluster, gitops.Person{})
	pinned := func(tenant string) string { return appNamed(t, g, tenant, "notes").Digest }

	_, out := h.do(t, "GET", "/v1/clusters/"+dt.Cluster+"/updates", alice, "")
	e := updateEntryOf(t, out, "demo", "notes")
	if e["outdated"] != true || e["newest"] != sha(v2) || e["newestVersion"] != "2.0.0" || e["latest"] != sha(v3) ||
		e["latestVersion"] != "3.0.0" || !strings.Contains(fmt.Sprint(e["step"]), "moves to 2.0.0 first") || e["held"] != nil {
		t.Fatalf("entry = %v", e)
	}

	// The canary takes the step.
	if moved := srv.RunLatestMoves(context.Background()); moved != 1 || pinned("demo") != sha(v2) || pinned("solo") != sha(v1) {
		t.Fatalf("moved %d; demo %s, solo %s", moved, pinned("demo"), pinned("solo"))
	}
	// While it rolls, it is not moved on and nobody else takes the step.
	op.set([]map[string]any{notesRollout("demo", sha(v2), sha(v1), "Rolling"), notesRollout("solo", sha(v1), sha(v1), "Done")})
	_, out = h.do(t, "GET", "/v1/clusters/"+dt.Cluster+"/updates", alice, "")
	if e := updateEntryOf(t, out, "demo", "notes"); e["newest"] != sha(v3) || !strings.Contains(fmt.Sprint(e["held"]), "does not run the build it is pinned to yet") {
		t.Fatalf("while the step rolls: %v", e)
	}
	if moved := srv.RunLatestMoves(context.Background()); moved != 0 {
		t.Fatalf("moved %d while the step rolls", moved)
	}
	// Rolled back: still nobody moves.
	op.set([]map[string]any{notesRollout("demo", sha(v2), sha(v1), "RolledBack"), notesRollout("solo", sha(v1), sha(v1), "Done")})
	if moved := srv.RunLatestMoves(context.Background()); moved != 0 {
		t.Fatalf("moved %d after the step was rolled back", moved)
	}
	// It runs the step: it moves on to the newest, and the other tenant
	// takes the step.
	op.set([]map[string]any{notesRollout("demo", sha(v2), sha(v2), "Done"), notesRollout("solo", sha(v1), sha(v1), "Done")})
	if moved := srv.RunLatestMoves(context.Background()); moved != 2 || pinned("demo") != sha(v3) || pinned("solo") != sha(v2) {
		t.Fatalf("moved %d; demo %s, solo %s", moved, pinned("demo"), pinned("solo"))
	}
}

// An install behind the oldest version the newest build upgrades from, with
// no build in between its catalog serves, is not moved, and the report
// says why.
func TestAnAppWithNoBuildToStepThroughIsNotMoved(t *testing.T) {
	v1, v3 := notesAt("1.0.0", ""), notesAt("3.0.0", ">=2.0.0")
	cat := &stepCatalogue{}
	cat.set(v1)
	src := cat.serve(t)
	op := &rolloutsOperator{}
	h := startCatalogues(t, src, withOperator(op))
	tom, alice := h.token(t, "tenant-demo", "tom"), h.token(t, "gentian", "alice")
	if code, out := h.do(t, "POST", "/v1/tenants/demo/apps/notes", tom, fmt.Sprintf(`{"coordinate":"gentian/notes","digest":%q}`, sha(v1))); code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	op.set([]map[string]any{notesRollout("demo", sha(v1), sha(v1), "Done")})
	cat.set(v3)

	_, out := h.do(t, "GET", "/v1/clusters/"+dt.Cluster+"/updates", alice, "")
	e := updateEntryOf(t, out, "demo", "notes")
	if e["outdated"] != false || !strings.Contains(fmt.Sprint(e["unmet"]), "serves no build between them") {
		t.Fatalf("entry = %v", e)
	}
	if moved := h.server().RunLatestMoves(context.Background()); moved != 0 {
		t.Fatalf("moved %d with no path", moved)
	}
}

// A tenant woken two builds behind has its app moved to the step before the
// wake is written, outside the window, and nothing else: the move to the
// newest waits for the window.
func TestATenantWokenBehindAStepIsMovedToItFirst(t *testing.T) {
	v1, v2, v3 := notesAt("1.0.0", ""), notesAt("2.0.0", ""), notesAt("3.0.0", ">=2.0.0")
	cat := &stepCatalogue{}
	cat.set(v1)
	src := cat.serve(t)
	op := &rolloutsOperator{}
	h := startCatalogues(t, src, withOperator(op))
	tom, alice := h.token(t, "tenant-demo", "tom"), h.token(t, "gentian", "alice")
	if code, out := h.do(t, "POST", "/v1/tenants/demo/apps/notes", tom, fmt.Sprintf(`{"coordinate":"gentian/notes","digest":%q}`, sha(v1))); code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	op.set([]map[string]any{notesRollout("demo", sha(v1), sha(v1), "Done")})
	if code, out := h.do(t, "POST", sleepRoute("demo", "hibernate"), alice, ""); code != http.StatusAccepted {
		t.Fatalf("hibernate = %d %v", code, out)
	}
	cat.set(v3, v2)
	g := gitops.NewGitOps(dt.Clone(t, h.remote), h.remote, dt.Cluster, gitops.Person{})
	pinned := func() string { return appNamed(t, g, "demo", "notes").Digest }
	if moved := h.server().RunLatestMoves(context.Background()); moved != 0 || pinned() != sha(v1) {
		t.Fatalf("asleep: moved %d; pinned %s", moved, pinned())
	}

	code, out := h.do(t, "POST", sleepRoute("demo", "wake"), alice, "")
	if code != http.StatusAccepted || out["asleep"] != false {
		t.Fatalf("wake = %d %v", code, out)
	}
	steps, _ := out["steps"].([]any)
	if len(steps) != 1 || steps[0].(map[string]any)["to"] != sha(v2) || steps[0].(map[string]any)["status"] != "updated" {
		t.Fatalf("steps = %v", out["steps"])
	}
	if pinned() != sha(v2) {
		t.Fatalf("pinned %s after the wake, want the step", pinned())
	}
	// The step was committed before the wake: the operator finds the pin
	// in place when it wakes the tenant.
	log := dt.Git(t, "", "--git-dir", h.remote, "log", "-2", "--format=%s", "main")
	if lines := strings.Split(strings.TrimSpace(log), "\n"); len(lines) != 2 || !strings.Contains(lines[0], "wake") || strings.Contains(lines[1], "wake") {
		t.Fatalf("the last two commits:\n%s", log)
	}
}
