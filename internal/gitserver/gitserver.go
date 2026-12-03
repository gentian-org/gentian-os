/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package gitserver serves one Git repository over HTTP: the deployments
// repository of a cluster that keeps it inside itself (--lite with
// GENTIAN_DEPLOYMENTS_REPO=in-cluster).
//
// It is git's own http-backend behind one login. Everything else a Git host
// does is left out on purpose: there is one repository, one account, and no
// page to look at. History is protected the way a branch rule protects it on
// a Git host: a push may not rewrite or delete a branch.
//
// Plain HTTP. The token crosses the pod network in the clear, which is why
// this is for a cluster on one machine and not for production, where the
// repository belongs on a proper Git host.
package gitserver

import (
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Config is what a Server serves.
type Config struct {
	// Root holds the repository, as <Root>/<Name>.
	Root string
	// Name is the repository's directory, ending in .git.
	Name string
	// Branch is the branch a new repository's HEAD names.
	Branch string
	// Username and Token are the one login.
	Username string
	Token    string
	// Git is the git binary; empty finds it on PATH.
	Git string
	Log *slog.Logger
}

// Server is an http.Handler for the repository.
type Server struct {
	cfg     Config
	backend http.Handler
}

// New makes the repository when it is not there yet and returns its server.
func New(cfg Config) (*Server, error) {
	if cfg.Username == "" || cfg.Token == "" {
		return nil, fmt.Errorf("a login is required: username and token")
	}
	if !strings.HasSuffix(cfg.Name, ".git") || strings.ContainsAny(cfg.Name, "/\\") || cfg.Name == ".git" {
		return nil, fmt.Errorf("the repository name %q is not one directory ending in .git", cfg.Name)
	}
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.Git == "" {
		path, err := exec.LookPath("git")
		if err != nil {
			return nil, fmt.Errorf("git is not installed: %w", err)
		}
		cfg.Git = path
	}
	if err := ensureRepository(cfg); err != nil {
		return nil, err
	}
	backend := &cgi.Handler{
		Path: cfg.Git,
		Args: []string{"http-backend"},
		Dir:  cfg.Root,
		Env: []string{
			"GIT_PROJECT_ROOT=" + cfg.Root,
			"GIT_HTTP_EXPORT_ALL=1",
			// git refuses a repository owned by another user unless told
			// otherwise; the volume's owner is not the pod's user on every
			// storage class.
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=safe.directory",
			"GIT_CONFIG_VALUE_0=*",
			"HOME=" + cfg.Root,
		},
		Logger: nil,
	}
	return &Server{cfg: cfg, backend: backend}, nil
}

// ensureRepository makes a bare repository that accepts pushes and refuses
// rewriting or deleting a branch.
func ensureRepository(cfg Config) error {
	dir := filepath.Join(cfg.Root, cfg.Name)
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		if err := os.MkdirAll(cfg.Root, 0o755); err != nil {
			return err
		}
		if out, err := exec.Command(cfg.Git, "init", "-q", "--bare", "--initial-branch="+cfg.Branch, dir).CombinedOutput(); err != nil {
			return fmt.Errorf("git init: %v: %s", err, out)
		}
		cfg.Log.Info("made the repository", "repository", cfg.Name, "branch", cfg.Branch)
	}
	for _, kv := range [][2]string{
		{"http.receivepack", "true"},
		{"receive.denyNonFastForwards", "true"},
		{"receive.denyDeletes", "true"},
	} {
		cmd := exec.Command(cfg.Git, "--git-dir", dir, "config", kv[0], kv[1])
		cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=safe.directory", "GIT_CONFIG_VALUE_0=*")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git config %s: %v: %s", kv[0], err, out)
		}
	}
	return nil
}

// ServeHTTP answers /healthz without a login, and the repository with one.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		w.WriteHeader(http.StatusOK)
		return
	}
	prefix := "/" + s.cfg.Name
	if r.URL.Path != prefix && !strings.HasPrefix(r.URL.Path, prefix+"/") {
		http.NotFound(w, r)
		return
	}
	user, token, ok := r.BasicAuth()
	if !ok || !equal(user, s.cfg.Username) || !equal(token, s.cfg.Token) {
		w.Header().Set("WWW-Authenticate", `Basic realm="gentian-deployments"`)
		http.Error(w, "a login is required", http.StatusUnauthorized)
		return
	}
	s.backend.ServeHTTP(w, r)
}

func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
