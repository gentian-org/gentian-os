/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"errors"
	"net/http"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// A tenant's trust in its own builds (Tenant spec.builds): the key an action
// at trustTier workspace-built must be signed with, and the repository it
// comes from.
//
//	GET    /v1/tenants/{t}/builds                the trusted key and the proposed one
//	PUT    /v1/tenants/{t}/builds/proposed       propose a key: {"repository", "publicKey"}
//	POST   /v1/tenants/{t}/builds/approve        trust the proposed key: {"fingerprint"}
//	DELETE /v1/tenants/{t}/builds                trust no key
//
// A trusted key lets whatever it signs run as the tenant's actions, so it
// takes two answers: the administrator proposes (can_administer), and the
// perimeter approver approves exactly that key (can_approve_privilege), as
// for any privilege a tenant's installs ask for. Trusting less is the
// administrator's alone.

func (s *Server) tenantBuilds(w http.ResponseWriter, r *http.Request, _ call) {
	tenant := r.PathValue("t")
	have, err := s.cfg.Repo.TenantBuilds(r.Context(), tenant)
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	s.json(w, http.StatusOK, map[string]any{"tenant": tenant, "trusted": have.Trusted, "proposed": have.Proposed})
}

func (s *Server) proposeBuildKey(w http.ResponseWriter, r *http.Request, c call) {
	var body struct {
		Repository string `json:"repository"`
		PublicKey  string `json:"publicKey"`
	}
	if err := decode(r, &body); err != nil || body.Repository == "" || body.PublicKey == "" {
		s.fail(w, r, http.StatusBadRequest, `body must be {"repository": "<a repository declared for the workspace>", "publicKey": "-----BEGIN PUBLIC KEY-----..."}`)
		return
	}
	res, err := s.cfg.Repo.ProposeTenantBuildKey(r.Context(), r.PathValue("t"), body.Repository, body.PublicKey, c.meta)
	s.buildKeyWritten(w, r, res, err)
}

func (s *Server) approveBuildKey(w http.ResponseWriter, r *http.Request, c call) {
	var body struct {
		Fingerprint string `json:"fingerprint"`
	}
	if err := decode(r, &body); err != nil || body.Fingerprint == "" {
		s.fail(w, r, http.StatusBadRequest, `body must be {"fingerprint": "<the proposed key's fingerprint>"}`)
		return
	}
	res, err := s.cfg.Repo.ApproveTenantBuildKey(r.Context(), r.PathValue("t"), body.Fingerprint, c.meta)
	s.buildKeyWritten(w, r, res, err)
}

func (s *Server) removeBuildKeys(w http.ResponseWriter, r *http.Request, c call) {
	res, err := s.cfg.Repo.RemoveTenantBuildKeys(r.Context(), r.PathValue("t"), c.meta)
	s.buildKeyWritten(w, r, res, err)
}

func (s *Server) buildKeyWritten(w http.ResponseWriter, r *http.Request, res gitops.Result, err error) {
	switch {
	case errors.Is(err, gitops.ErrBuildKeyInvalid):
		s.fail(w, r, http.StatusUnprocessableEntity, firstLine(err)+
			": a build key is one PEM-encoded public key (ECDSA, Ed25519 or RSA), as cosign generate-key-pair writes cosign.pub; nothing was changed")
	case errors.Is(err, gitops.ErrRepositoryNotFound):
		s.fail(w, r, http.StatusUnprocessableEntity, "the build key names a repository that is not declared for "+ownerOf(r)+
			"; declare it first (kubectl gentian repositories declare <name> --url oci://<registry>/<path>"+tenantFlag(r)+"). Nothing was changed")
	case errors.Is(err, gitops.ErrRepositoryNotRegistry), errors.Is(err, catalogue.ErrRegistryRefused):
		s.fail(w, r, http.StatusUnprocessableEntity, "builds cannot come from this repository: "+firstLine(err)+". Nothing was changed")
	case errors.Is(err, gitops.ErrBuildKeyNotProposed):
		s.fail(w, r, http.StatusConflict, "no build key is proposed for this workspace; nothing was approved")
	case errors.Is(err, gitops.ErrBuildKeyChanged):
		s.fail(w, r, http.StatusConflict, "the proposed build key is not the one with this fingerprint: it was changed since; "+
			"read it again and approve what is proposed now. Nothing was approved")
	default:
		s.written(w, r, res, err)
	}
}
