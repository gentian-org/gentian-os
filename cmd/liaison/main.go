/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// The liaison: keeps a person's connections to services outside the cluster
// (internal/liaison).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gentian-org/gentian-os/internal/liaison"
	"github.com/gentian-org/gentian-os/internal/liaison/auth"
)

const address = ":8000"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "liaison")
	if err := run(log); err != nil {
		log.Error("liaison stopped", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// The confidant's address and the liaison's key for it are the
	// platform's, in the Secret it keeps for a component that declares
	// requires.services.personSecrets.
	confidantURL, key := os.Getenv("CONFIDANT_URL"), os.Getenv("RIGHTS_CHECK_KEY")
	var confidant liaison.Confidant = liaison.NoConfidant{}
	if confidantURL != "" && key != "" {
		confidant = liaison.NewConfidantClient(confidantURL, key, nil)
	} else {
		log.Warn("CONFIDANT_URL or RIGHTS_CHECK_KEY is not set: this platform keeps no secrets of people, so nobody can connect")
	}
	issuer, audience := os.Getenv("OIDC_ISSUER"), os.Getenv("OIDC_OWN_AUDIENCE")
	if issuer == "" || audience == "" {
		return errors.New("the liaison needs OIDC_ISSUER and OIDC_OWN_AUDIENCE to know who is at its page")
	}
	chaperoneKey := os.Getenv("CHAPERONE_KEY")
	if chaperoneKey == "" {
		log.Warn("CHAPERONE_KEY is not set: the chaperone is not accepted, so no connection is known and no credential is handed out")
	}
	name := os.Getenv("CLIENT_NAME")
	if name == "" {
		name = "Gentian workspace"
	}

	service := liaison.NewService(liaison.NewOAuth(nil), confidant, name)
	// The clients registered by hand, for the authorization servers that
	// register none themselves.
	clients, err := liaison.ClientsFrom(os.Getenv("REGISTERED_CLIENTS"))
	if err != nil {
		return fmt.Errorf("REGISTERED_CLIENTS: %w", err)
	}
	service.Clients = clients
	// The bridges to the home the platform wrote down, each with the hash of
	// the key it asks with, and where a person who connects one is linked to
	// it.
	consumers, err := liaison.ConsumersFrom(os.Getenv("CONSUMERS"))
	if err != nil {
		return fmt.Errorf("CONSUMERS: %w", err)
	}
	service.Consumers = consumers
	if registrar, tenant := os.Getenv("REGISTRAR_URL"), os.Getenv("TENANT_ID"); registrar != "" && tenant != "" {
		service.Linker = liaison.NewRegistrarLinker(registrar, tenant, nil)
	} else if len(consumers) > 0 {
		log.Warn("REGISTRAR_URL or TENANT_ID is not set: nobody can connect a bridge that keeps their data in step with the home")
	}
	// The desktop calls with the person's own token, made out to the edge
	// audience, and sends the person to the liaison's own host and back.
	audiences := []string{audience}
	edge := os.Getenv("OIDC_EDGE_AUDIENCE")
	if edge != "" {
		audiences = append(audiences, edge)
	}
	verifiers, err := auth.NewOIDC(issuer, os.Getenv("OIDC_JWKS_BASE_URL"), nil, audiences...)
	if err != nil {
		return fmt.Errorf("OIDC_ISSUER %q: %w", issuer, err)
	}
	server := liaison.NewServer(service, verifiers[0], chaperoneKey, log)
	if edge != "" {
		server.Edge = verifiers[1]
	}
	server.Host, server.DesktopHost = os.Getenv("LIAISON_HOST"), os.Getenv("DESKTOP_HOST")
	if server.Edge == nil || server.Host == "" || server.DesktopHost == "" {
		log.Warn("OIDC_EDGE_AUDIENCE, LIAISON_HOST or DESKTOP_HOST is not set: connections are managed on the liaison's own page only")
	}

	srv := &http.Server{Addr: address, Handler: server, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.ListenAndServe() }()
	log.Info("liaison listening", "addr", address)
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shut)
	case err := <-done:
		return err
	}
}
