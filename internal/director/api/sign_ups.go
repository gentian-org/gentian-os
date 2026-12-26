/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"net/http"
	"net/url"
	"strings"
)

// The waiting accounts and the approved addresses of a sign-up tenant
// (spec.signUp.admission), listed and decided by its administrators. The operator keeps them and does what
// is decided; the director checks who asks and relays.

func signUpsPath(r *http.Request, rest string) string {
	return "/v1/tenants/" + url.PathEscape(r.PathValue("t")) + "/sign-ups" + rest
}

func (s *Server) listSignUps(w http.ResponseWriter, r *http.Request, _ call) {
	status, body, err := s.cfg.Lifecycle.Get(r.Context(), signUpsPath(r, ""), nil)
	s.relay(w, r, status, body, err)
}

func (s *Server) approveSignUp(w http.ResponseWriter, r *http.Request, c call) {
	s.decideSignUp(w, r, c, "approve")
}

func (s *Server) refuseSignUp(w http.ResponseWriter, r *http.Request, c call) {
	s.decideSignUp(w, r, c, "refuse")
}

func (s *Server) withdrawSignUp(w http.ResponseWriter, r *http.Request, c call) {
	s.decideSignUp(w, r, c, "withdraw")
}

func (s *Server) decideSignUp(w http.ResponseWriter, r *http.Request, c call, verb string) {
	var body struct {
		Address string `json:"address"`
	}
	if err := decode(r, &body); err != nil || !strings.Contains(body.Address, "@") || len(body.Address) > 254 {
		s.fail(w, r, http.StatusBadRequest, `body must be {"address": "<an email address>"}`)
		return
	}
	status, answer, err := s.cfg.Lifecycle.Do(r.Context(), signUpsPath(r, "/actions/"+verb), c.meta.ActorName(),
		map[string]string{"address": body.Address})
	s.relay(w, r, status, answer, err)
}
