/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Command gitserver serves a cluster's deployments repository from inside
// the cluster (internal/gitserver). Not for production: plain HTTP.
//
// Settings, all from the environment:
//
//	GIT_ROOT        where the repository lives (a volume)
//	GIT_REPOSITORY  its directory name (default gentian-deployments.git)
//	GIT_BRANCH      the branch a new repository starts with (default main)
//	LOGIN_DIR       the mounted Secret: files username and token
//	LISTEN          where it listens (default :8080)
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/gentian-org/gentian-os/internal/gitserver"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("gitserver stopped", "error", err.Error())
		os.Exit(1)
	}
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func readFile(dir, name string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, name))
	return strings.TrimSpace(string(b)), err
}

func run(log *slog.Logger) error {
	loginDir := env("LOGIN_DIR", "/etc/gitserver/login")
	username, err := readFile(loginDir, "username")
	if err != nil {
		return err
	}
	token, err := readFile(loginDir, "token")
	if err != nil {
		return err
	}
	srv, err := gitserver.New(gitserver.Config{
		Root:     env("GIT_ROOT", "/data"),
		Name:     env("GIT_REPOSITORY", "gentian-deployments.git"),
		Branch:   env("GIT_BRANCH", "main"),
		Username: username,
		Token:    token,
		Log:      log,
	})
	if err != nil {
		return err
	}
	hs := &http.Server{
		Addr:              env("LISTEN", ":8080"),
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(shutdown)
	}()
	log.Info("serving the deployments repository", "listen", hs.Addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
