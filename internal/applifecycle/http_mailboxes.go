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
	"errors"
	"net/http"

	"k8s.io/apimachinery/pkg/util/validation"
)

// MailboxesPath is where the operator answers whether a tenant's people have
// mailboxes on this cluster's own mail server that a token of the tenant's
// realm can open.
const MailboxesPath = "/v1/tenants/{tenant}/mailboxes"

// MailboxesAnswer is the answer for one tenant.
type MailboxesAnswer struct {
	TokenMailboxes bool `json:"tokenMailboxes"`
}

// ErrNoSuchTenant is what TokenMailboxes answers for a tenant the cluster
// does not have.
var ErrNoSuchTenant = errors.New("this cluster has no such tenant")

// registerMailboxRoutes registers the one read of a tenant's mailboxes.
//
// The director asks it before it installs an agent bridge that opens a
// person's mailbox, so that one is refused where it could open none. It is
// answered here because where the mailboxes are is the operator's to say:
// the cluster's claim and the tenant's mail mode and realm.
func (h *HTTPServer) registerMailboxRoutes(mux router) {
	mux.Read("GET "+MailboxesPath, h.handleMailboxes)
}

func (h *HTTPServer) handleMailboxes(w http.ResponseWriter, r *http.Request) {
	tenant := r.PathValue("tenant")
	if len(validation.IsDNS1123Label(tenant)) > 0 {
		writeErr(w, http.StatusBadRequest, errors.New("a tenant is named by a DNS label"))
		return
	}
	if h.TokenMailboxes == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("this operator does not reconcile tenants"))
		return
	}
	has, err := h.TokenMailboxes(r.Context(), tenant)
	switch {
	case errors.Is(err, ErrNoSuchTenant):
		writeErr(w, http.StatusNotFound, err)
	case err != nil:
		writeErr(w, http.StatusServiceUnavailable, err)
	default:
		writeJSON(w, http.StatusOK, MailboxesAnswer{TokenMailboxes: has})
	}
}

// TokenMailboxesFunc is what answers the route: whether a tenant, by name,
// has mailboxes a token of its realm opens.
type TokenMailboxesFunc func(ctx context.Context, tenant string) (bool, error)
