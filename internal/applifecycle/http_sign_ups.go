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
	"regexp"
	"strings"
	"time"
)

// The accounts of a sign-up tenant that wait to come in -- queued for a seat
// or pending an administrator's decision (spec.signUp.admission) -- and the
// addresses its administrators have approved. The director asks for them and
// relays its administrators' decisions; the operator decides nothing it is
// not asked.
//
//	GET  /v1/tenants/{tenant}/sign-ups                  the waiting accounts, the approved addresses
//	POST /v1/tenants/{tenant}/sign-ups/actions/approve  {"address": "..."}
//	POST /v1/tenants/{tenant}/sign-ups/actions/refuse   {"address": "..."}
//	POST /v1/tenants/{tenant}/sign-ups/actions/withdraw {"address": "..."}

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

// ApprovedSignUp is one approved address: an account made with it comes in
// at once.
type ApprovedSignUp struct {
	Address    string    `json:"address"`
	ApprovedAt time.Time `json:"approvedAt"`
	// By is who approved it.
	By string `json:"by,omitempty"`
}

// SignUpList is how a tenant admits its sign-ups, who waits and which
// addresses are approved.
type SignUpList struct {
	Admission string           `json:"admission"`
	SignUps   []WaitingSignUp  `json:"signUps"`
	Approved  []ApprovedSignUp `json:"approved"`
}

// SignUps lists and decides a tenant's sign-ups.
type SignUps interface {
	List(ctx context.Context, tenant string) (SignUpList, error)
	// Approve approves an address from now on, lets a pending account with
	// it in, and answers whether there was one.
	Approve(ctx context.Context, tenant, address, by string) (bool, error)
	// Refuse removes the waiting account with the address.
	Refuse(ctx context.Context, tenant, address string) error
	// Withdraw takes an address off the approved ones.
	Withdraw(ctx context.Context, tenant, address string) error
}

// ErrSignUpNotWaiting is what a SignUps answers, wrapped, for an address
// that does not wait: 404.
var ErrSignUpNotWaiting = errors.New("no account with that address is waiting")

// ErrSignUpNotApproved is the answer for an address to withdraw that is not
// approved: 404.
var ErrSignUpNotApproved = errors.New("that address is not approved")

// ErrApprovedSignUpsFull is the answer for one address too many: 409.
var ErrApprovedSignUpsFull = errors.New("the list of approved addresses is full")

// signUpAddress is what a decision may name: one address, as the Tenant
// definition takes them (spec.signUp.approval.notify).
var signUpAddress = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)

func (h *HTTPServer) registerSignUpRoutes(mux router) {
	// The director's alone, read too: the list names people by address.
	mux.HandleFunc("GET /v1/tenants/{tenant}/sign-ups", h.handleListSignUps)
	mux.HandleFunc("POST /v1/tenants/{tenant}/sign-ups/actions/approve", h.signUpAction(
		func(r *http.Request, tenant, address string) (map[string]any, error) {
			waited, err := h.SignUps.Approve(r.Context(), tenant, address, actorOf(r))
			return map[string]any{"approved": true, "waited": waited}, err
		}))
	mux.HandleFunc("POST /v1/tenants/{tenant}/sign-ups/actions/refuse", h.signUpAction(
		func(r *http.Request, tenant, address string) (map[string]any, error) {
			return map[string]any{"approved": false}, h.SignUps.Refuse(r.Context(), tenant, address)
		}))
	mux.HandleFunc("POST /v1/tenants/{tenant}/sign-ups/actions/withdraw", h.signUpAction(
		func(r *http.Request, tenant, address string) (map[string]any, error) {
			return map[string]any{"approved": false}, h.SignUps.Withdraw(r.Context(), tenant, address)
		}))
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
	writeJSON(w, http.StatusOK, list)
}

// signUpAction is one decision about one address.
func (h *HTTPServer) signUpAction(do func(r *http.Request, tenant, address string) (map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if h.SignUps == nil {
			writeErr(w, http.StatusServiceUnavailable, errors.New("this operator does not admit sign-ups"))
			return
		}
		var body struct {
			Address string `json:"address"`
		}
		err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&body)
		address := strings.TrimSpace(body.Address)
		if err != nil || len(address) > 254 || !signUpAddress.MatchString(address) {
			writeErr(w, http.StatusBadRequest, errors.New(`body must be {"address": "<an email address>"}`))
			return
		}
		answer, err := do(r, r.PathValue("tenant"), address)
		switch {
		case errors.Is(err, ErrSignUpNotWaiting), errors.Is(err, ErrSignUpNotApproved):
			writeErr(w, http.StatusNotFound, err)
		case errors.Is(err, ErrApprovedSignUpsFull):
			writeErr(w, http.StatusConflict, err)
		case err != nil:
			writeErr(w, http.StatusServiceUnavailable, err)
		default:
			answer["address"], answer["by"] = address, actorOf(r)
			writeJSON(w, http.StatusOK, answer)
		}
	}
}
