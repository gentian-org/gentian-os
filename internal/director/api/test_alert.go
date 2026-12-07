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
)

// Sending a test alert: one synthetic critical alert, which the operator
// posts to Alertmanager, so that whoever is told of the cluster's or a
// tenant's alerts sees one arrive by the route, template and channels a real
// one takes. An action: it happens once, nothing reconciles it, and it
// resolves on its own after a few minutes. The operator names the person who
// asked in the alert's description.

// sendTestAlert asks the operator to send the cluster's test alert.
func (s *Server) sendTestAlert(w http.ResponseWriter, r *http.Request, c call) {
	s.askTestAlert(w, r, c, "/v1/actions/send-test-alert")
}

// sendTenantTestAlert asks the operator to send the tenant's test alert.
func (s *Server) sendTenantTestAlert(w http.ResponseWriter, r *http.Request, c call) {
	s.askTestAlert(w, r, c, "/v1/tenants/"+url.PathEscape(r.PathValue("t"))+"/actions/send-test-alert")
}

func (s *Server) askTestAlert(w http.ResponseWriter, r *http.Request, c call, path string) {
	status, answer, err := s.cfg.Lifecycle.Do(r.Context(), path, c.meta.ActorName(), struct{}{})
	if err != nil {
		s.lifecycleError(w, r, err)
		return
	}
	s.started(w, r, status, answer)
}
