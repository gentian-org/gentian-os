/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitserver

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func start(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	srv, err := New(Config{Root: t.TempDir(), Name: "gentian-deployments.git", Branch: "main", Username: "x-access-token", Token: "s3cret"})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return ts, ts.URL + "/gentian-deployments.git"
}

func git(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir,
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func withLogin(raw, user, token string) string {
	u, _ := url.Parse(raw)
	u.User = url.UserPassword(user, token)
	return u.String()
}

// The empty repository is cloned, a commit is pushed and read back: what the
// installer does on a cluster's first run, and the director after it.
func TestCloneAndPushWithTheLogin(t *testing.T) {
	_, repo := start(t)
	work := t.TempDir()
	if out, err := git(t, work, "clone", "-q", withLogin(repo, "x-access-token", "s3cret"), "a"); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	a := filepath.Join(work, "a")
	if err := os.WriteFile(filepath.Join(a, "f"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "f"}, {"commit", "-qm", "one"}, {"push", "-q", "origin", "HEAD:main"}} {
		if out, err := git(t, a, args...); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	if out, err := git(t, work, "clone", "-q", withLogin(repo, "x-access-token", "s3cret"), "b"); err != nil {
		t.Fatalf("second clone: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(work, "b", "f")); err != nil || string(b) != "one\n" {
		t.Fatalf("read back %q %v", b, err)
	}
}

// Nothing is read or written without the login.
func TestEverythingTakesTheLogin(t *testing.T) {
	ts, repo := start(t)
	work := t.TempDir()
	if out, err := git(t, work, "clone", "-q", repo, "anon"); err == nil {
		t.Fatalf("cloned without a login: %s", out)
	}
	if out, err := git(t, work, "clone", "-q", withLogin(repo, "x-access-token", "wrong"), "bad"); err == nil {
		t.Fatalf("cloned with a wrong token: %s", out)
	}
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz: %v %v", resp, err)
	}
	resp, err = http.Get(ts.URL + "/other.git/info/refs?service=git-upload-pack")
	if err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("another repository: %v %v", resp, err)
	}
}

// A push may not rewrite or delete the branch: history is what Argo CD
// verifies, and a host that let it be replaced would let a signed commit be
// taken back.
func TestHistoryIsNotRewrittenOrDeleted(t *testing.T) {
	_, repo := start(t)
	work := t.TempDir()
	login := withLogin(repo, "x-access-token", "s3cret")
	if out, err := git(t, work, "clone", "-q", login, "a"); err != nil {
		t.Fatalf("clone: %v %s", err, out)
	}
	a := filepath.Join(work, "a")
	for _, args := range [][]string{
		{"commit", "-q", "--allow-empty", "-m", "one"}, {"push", "-q", "origin", "HEAD:main"},
		{"commit", "-q", "--allow-empty", "--amend", "-m", "rewritten"},
	} {
		if out, err := git(t, a, args...); err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
	if out, err := git(t, a, "push", "-q", "--force", "origin", "HEAD:main"); err == nil {
		t.Fatalf("a forced push was taken: %s", out)
	}
	if out, err := git(t, a, "push", "-q", "origin", ":main"); err == nil || !strings.Contains(out, "delet") {
		t.Fatalf("a deletion was taken or refused for another reason: %v %s", err, out)
	}
}

func TestALoginIsRequired(t *testing.T) {
	if _, err := New(Config{Root: t.TempDir(), Name: "r.git"}); err == nil {
		t.Fatal("a server without a login was made")
	}
	if _, err := New(Config{Root: t.TempDir(), Name: "../r.git", Username: "u", Token: "t"}); err == nil {
		t.Fatal("a name outside the root was taken")
	}
}
