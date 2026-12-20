/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/director/lifecycle"
	"github.com/gentian-org/gentian-os/internal/guard"
)

// An agent bridge that opens a person's mailbox with the token a call to it
// carries (spec.bridge with requires.services.mail.imap.tokenSignIn) does
// nothing else: where the tenant's people have no mailbox on the cluster's
// own mail server that a token of its realm opens, the platform hands it no
// mail server and every tool it has fails. So the director asks the operator,
// which knows where the mailboxes are, and refuses such a bridge there.
//
// An app that declares the same keeps its sign-in and the rest of what it
// does, and is installed as before. Not knowing -- the operator cannot be
// asked -- installs, as with the nodes' architectures: this keeps a tenant
// from a bridge that cannot work, it is not what keeps a mailbox safe.

// opensMailboxes says a profile is an agent bridge that opens mailboxes.
func opensMailboxes(definition *gentianov1alpha1.ComponentProfile) bool {
	if definition == nil || definition.Spec.Bridge == nil {
		return false
	}
	s := definition.Services()
	return s != nil && s.Mail != nil && s.Mail.IMAP != nil && s.Mail.IMAP.TokenSignIn
}

// tokenMailboxes asks the operator whether a tenant has mailboxes a token
// of its realm opens.
func (s *Server) tokenMailboxes(ctx context.Context, tenant string) (bool, error) {
	if s.cfg.Lifecycle == nil {
		return false, fmt.Errorf("no operator to ask")
	}
	path := strings.Replace(applifecycle.MailboxesPath, "{tenant}", tenant, 1)
	status, body, err := s.cfg.Lifecycle.Get(ctx, path, nil)
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("the operator answered %d: %s", status, lifecycle.ErrorMessage(body))
	}
	var answer applifecycle.MailboxesAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return false, fmt.Errorf("the operator's answer on mailboxes does not parse: %w", err)
	}
	return answer.TokenMailboxes, nil
}

// unservedFor says why a build would have nothing to work with in a tenant,
// or "" when it would or nobody can tell.
func (s *Server) unservedFor(ctx context.Context, tenant string, definition *gentianov1alpha1.ComponentProfile) string {
	if !opensMailboxes(definition) {
		return ""
	}
	has, err := s.tokenMailboxes(ctx, tenant)
	if err != nil {
		s.cfg.Log.WarnContext(ctx, "whether the tenant has mailboxes could not be asked; the install is not held to it",
			"request_id", guard.ID(ctx), "tenant", tenant, "profile", definition.Name, "error", err.Error())
		return ""
	}
	if has {
		return ""
	}
	return "opens the person's mailbox, and this workspace keeps no mailboxes on this cluster's mail server " +
		"that its sign-in opens"
}

// refusedByMailboxes refuses an agent bridge that opens mailboxes in a
// tenant that has none it could open, and reports that it did. Asked after
// the build is read and before anything is written.
func (s *Server) refusedByMailboxes(w http.ResponseWriter, r *http.Request, tenant string, definition *gentianov1alpha1.ComponentProfile, what string) bool {
	why := s.unservedFor(r.Context(), tenant, definition)
	if why == "" {
		return false
	}
	s.fail(w, r, http.StatusUnprocessableEntity, what+" "+why+". Nothing was installed")
	return true
}
