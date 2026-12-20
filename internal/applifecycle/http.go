/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/placement"
	"github.com/gentian-org/gentian-os/internal/schemacheck"
	"github.com/gentian-org/gentian-os/internal/tokenreview"
)

// router is what the route registrars take, so the guard cannot be forgotten
// by registering against the bare mux: the only implementation here wraps
// every handler.
//
// It has three ways to register and a route says which it is. HandleFunc is
// the director's alone: every command, and the reads only the director's own
// commands need. Read is a read of state the usher answers a person with; the
// director's identity admits it and so does the usher's. People is who holds
// what in a tenant, given and taken by the registrar for whoever manages the
// tenant's people; the registrar's identity admits it, and it admits the
// registrar to nothing else.
type router interface {
	HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request))
	Read(pattern string, h func(http.ResponseWriter, *http.Request))
	People(pattern string, h func(http.ResponseWriter, *http.Request))
}

// Whom a route admits besides the director, who is admitted to all of them.
type admits int

const (
	admitsDirector admits = iota
	admitsReader
	admitsRegistrar
)

// guardedMux registers every handler behind the caller check.
type guardedMux struct {
	mux *http.ServeMux
	// auth wraps a handler; who says which identity besides the director's
	// admits it.
	auth func(next http.HandlerFunc, who admits) http.HandlerFunc
}

func (g *guardedMux) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	g.mux.HandleFunc(pattern, g.auth(h, admitsDirector))
}

// People registers a route the registrar's identity admits.
func (g *guardedMux) People(pattern string, h func(http.ResponseWriter, *http.Request)) {
	g.mux.HandleFunc(pattern, g.auth(h, admitsRegistrar))
}

// Read registers a route the reader's identity admits. Only a GET can be one,
// which is checked here rather than trusted: a route that made something
// happen and was open to the reader would hand the usher a command.
func (g *guardedMux) Read(pattern string, h func(http.ResponseWriter, *http.Request)) {
	if !strings.HasPrefix(pattern, "GET ") {
		panic("applifecycle: only a GET can be open to the reader: " + pattern)
	}
	g.mux.HandleFunc(pattern, g.auth(h, admitsReader))
}

// HTTPServer exposes app lifecycle operations over HTTP.
type HTTPServer struct {
	Service *Service
	Addr    string
	// Auth says who is calling. Every request except /healthz must carry a
	// ServiceAccount token issued for this listener's audience, and is
	// admitted by the identity the API server reports for it (auth.go): the
	// director's for every route, the usher's for the routes registered with
	// Read and for nothing else -- no command, no bundle, and not the reads
	// the director's own commands make -- and the registrar's for the routes
	// registered with People and for nothing else.
	//
	// This API takes and deletes backups and purges an app's data, and each
	// command records the actor named in an X-Gentian-Actor header. That
	// header is a claim; what makes it worth recording is that only the
	// director's identity is admitted to a route that reads it. The operator
	// verifies no person here: that is the director's job and the usher's,
	// done before either calls.
	//
	// Nil, or configured with nobody to admit, refuses every request rather
	// than serving any: a deployment that lost its configuration must not
	// become an open API.
	Auth *CallerAuth
	// Definitions is what the operator found the cluster serves of the
	// resource definitions it was built with (internal/schemacheck). Nil on
	// an operator that runs no check, which the route then says.
	Definitions *schemacheck.Gate
	// Placements answers which placeable components the platform puts in
	// which tenants (internal/placement). Nil on an operator that does not
	// reconcile tenants, which the route then answers as unavailable.
	Placements func(ctx context.Context) (placement.Answer, error)
	// Architectures answers which CPU architectures the cluster's nodes
	// have (NodeArchitectures). Nil on an operator that does not read nodes,
	// which the route then answers as unavailable.
	Architectures func(ctx context.Context) ([]string, error)
	// TokenMailboxes answers whether a tenant's people have mailboxes on
	// the cluster's own mail server that a token of its realm opens. Nil on
	// an operator that does not reconcile tenants, which the route then
	// answers as unavailable.
	TokenMailboxes TokenMailboxesFunc
	// SignUps lists and decides the waiting accounts of sign-up tenants.
	// Nil on an operator that does not admit them, which the routes then
	// answer as unavailable.
	SignUps SignUps
	// Rights is the rights store, for who holds what in a tenant: the
	// operator is its one writer, and this is where a position or a role is
	// given and taken. Nil on a cluster that runs no rights store, which the
	// routes then say.
	Rights authz.Store
	// RightsChanged is told after what a person holds in a tenant changed:
	// taken says something was taken away. Whatever follows from a change
	// outside the store -- apps that are told their people, sessions that
	// carry roles no longer held -- follows here. Nil does nothing. A
	// failure is logged and does not undo the change: the store is what
	// decides, and what follows is brought up by the next reconcile or
	// sign-in.
	RightsChanged func(ctx context.Context, tenant, subject string, taken bool) error
}

// bearer returns the token a request presents, or "".
func bearer(r *http.Request) string {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(token)
}

// authenticated wraps a handler so it is reached only by a caller whose
// identity admits it: the director's for every route, the reader's for a
// route registered with Read, the registrar's for one registered with
// People.
func (h *HTTPServer) authenticated(next http.HandlerFunc, who admits) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.Auth.configured() {
			writeErr(w, http.StatusServiceUnavailable, errors.New(
				"this API has no caller configured and refuses every request; set appLifecycle.audience and enable the director"))
			return
		}
		presented := bearer(r)
		if presented == "" {
			writeErr(w, http.StatusUnauthorized, errors.New("this API is the director's and the usher's; present a ServiceAccount token of theirs"))
			return
		}
		username, err := h.Auth.review.Identify(r.Context(), presented)
		callers := h.Auth.callers
		switch {
		case errors.Is(err, tokenreview.ErrNotAuthenticated):
			writeErr(w, http.StatusUnauthorized, errors.New("this API is the director's and the usher's; the token presented is not a valid one for it"))
			return
		case err != nil:
			// The API server could not be asked. Refused, not admitted: the
			// alternative is a listener that opens when the control plane is
			// unwell. The error names no token; Identify never puts one in.
			ctrllog.FromContext(r.Context()).WithName("app-lifecycle").Error(err, "a caller could not be identified and was refused")
			writeErr(w, http.StatusServiceUnavailable, errors.New("the caller could not be identified: the API server did not answer"))
			return
		case username == "":
			// No identity admits a caller the API server gave no name.
			writeErr(w, http.StatusForbidden, errors.New("this API is the director's, the usher's and the registrar's; this identity is none of them"))
			return
		case username == callers.Director:
		case username == callers.Reader && who == admitsReader && r.Method == http.MethodGet:
		case username == callers.Reader:
			writeErr(w, http.StatusForbidden, errors.New("this identity reads state; this route is the director's"))
			return
		case username == callers.Registrar && who == admitsRegistrar:
		case username == callers.Registrar:
			writeErr(w, http.StatusForbidden, errors.New("this identity gives and takes what people hold; this route is the director's"))
			return
		default:
			writeErr(w, http.StatusForbidden, errors.New("this API is the director's and the usher's; this identity is neither"))
			return
		}
		next(w, r)
	}
}

// routes is everything this listener serves.
//
// Installing an app, removing one and choosing its addons are not here. They
// are changes to what a tenant is meant to have, the director makes them as
// commits, and the operator learns of them from git like everything else. The
// routes that once did them here, and the checkout and push credential they
// needed, are gone.
func (h *HTTPServer) routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// Nothing below /v1 is open: a tenant's installed apps, its usage and
	// its backups are its own business. Each registrar says which of its
	// routes the reader's identity admits as well.
	guarded := &guardedMux{mux: mux, auth: h.authenticated}
	h.registerAppRoutes(guarded)
	h.registerResourceRoutes(guarded)
	h.registerPerimeterRoutes(guarded)
	h.registerBackupRoutes(guarded)
	h.registerPlatformRoutes(guarded)
	h.registerNotificationRoutes(guarded)
	h.registerAlertRoutes(guarded)
	h.registerTenantRoutes(guarded)
	h.registerTenantAdmissionRoutes(guarded)
	h.registerImportRoutes(guarded)
	h.registerBrandingRoutes(guarded)
	h.registerSourceRoutes(guarded)
	h.registerAPIExtensionRoutes(guarded)
	h.registerExtensionObjectRoutes(guarded)
	h.registerDefinitionRoutes(guarded)
	h.registerPlacementRoutes(guarded)
	h.registerArchitectureRoutes(guarded)
	h.registerMailboxRoutes(guarded)
	h.registerRolloutRoutes(guarded)
	h.registerResidueRoutes(guarded)
	h.registerApprovalRoutes(guarded)
	h.registerRefreshRoutes(guarded)
	h.registerAssignmentRoutes(guarded)
	h.registerSignUpRoutes(guarded)
	return mux
}

// Start runs the HTTP server until ctx is canceled.
func (h *HTTPServer) Start(ctx context.Context) error {
	if h.Service == nil {
		return errors.New("applifecycle service is nil")
	}
	mux := h.routes()

	srv := &http.Server{Addr: h.Addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return nil
	case err := <-errCh:
		return err
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"detail": strings.TrimSpace(err.Error())})
}
