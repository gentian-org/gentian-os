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
)

// The accounts of a sign-up tenant that wait to come in: queued for a seat
// or pending an administrator's decision (spec.signUp.admission). The
// director asks for them and relays its administrators' decisions; the
// operator decides nothing it is not asked.
//
//	GET  /v1/tenants/{tenant}/sign-ups                 the waiting accounts
//	POST /v1/tenants/{tenant}/sign-ups/actions/approve {"address": "..."}
//	POST /v1/tenants/{tenant}/sign-ups/actions/refuse  {"address": "..."}

// WaitingSignUp is one waiting account.
type WaitingSignUp struct {
	Address    string    `json:"address"`
	Account    string    `json:"account"`
	State      string    `json:"state"`
	SignedUpAt time.Time `json:"signedUpAt"`
	// Place and SeatAt are a queued account's: its place in line, counted
	// with the seats, and when it should get its seat.
	Place  int        `json:"place,omitempty"`
	SeatAt *time.Time `json:"seatAt,omitempty"`
}

// SignUps lists and decides a tenant's waiting accounts.
type SignUps interface {
	List(ctx context.Context, tenant string) ([]WaitingSignUp, error)
	Decide(ctx context.Context, tenant, address string, approve bool) error
}

// ErrSignUpNotWaiting is what a SignUps answers, wrapped, for an address
// that does not wait: 404.
var ErrSignUpNotWaiting = errors.New("no account with that address is waiting")

func (h *HTTPServer) registerSignUpRoutes(mux router) {
	// The director's alone, read too: the list names people by address.
	mux.HandleFunc("GET /v1/tenants/{tenant}/sign-ups", h.handleListSignUps)
	mux.HandleFunc("POST /v1/tenants/{tenant}/sign-ups/actions/approve", func(w http.ResponseWriter, r *http.Request) {
		h.handleDecideSignUp(w, r, true)
	})
	mux.HandleFunc("POST /v1/tenants/{tenant}/sign-ups/actions/refuse", func(w http.ResponseWriter, r *http.Request) {
		h.handleDecideSignUp(w, r, false)
	})
}

func (h *HTTPServer) handleListSignUps(w http.ResponseWriter, r *http.Request) {
	if h.SignUps == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("this operator does not admit sign-ups"))
		return
	}
	list, err := h.SignUps.List(r.Context(), r.PathValue("tenant"))
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"signUps": list})
}

func (h *HTTPServer) handleDecideSignUp(w http.ResponseWriter, r *http.Request, approve bool) {
	if h.SignUps == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("this operator does not admit sign-ups"))
		return
	}
	var body struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body); err != nil || !strings.Contains(body.Address, "@") {
		writeErr(w, http.StatusBadRequest, errors.New(`body must be {"address": "<the account's address>"}`))
		return
	}
	err := h.SignUps.Decide(r.Context(), r.PathValue("tenant"), body.Address, approve)
	switch {
	case errors.Is(err, ErrSignUpNotWaiting):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusServiceUnavailable, err)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"address": body.Address, "approved": approve, "by": actorOf(r)})
	}
}
