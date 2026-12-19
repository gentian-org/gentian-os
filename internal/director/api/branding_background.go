/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/branding"
	"github.com/gentian-org/gentian-os/internal/director/lifecycle"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/httpbody"
)

// The cluster's default desktop background. The image is the operator's to
// store, in the kernel's object store with the access it has; the director
// holds no key to the store. It relays the image, and commits the Branding
// that names what the operator stored: the brand in git says which image the
// desktops show, and the history says who chose it.

// backgroundUpload says whether r is PUT /v1/clusters/{c}/branding/background.
func backgroundUpload(r *http.Request) bool {
	if r.Method != http.MethodPut {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
	return len(parts) == 5 && parts[0] == "v1" && parts[1] == "clusters" && parts[2] != "" &&
		parts[3] == "branding" && parts[4] == "background"
}

// setClusterBackground stores the image the body is and makes it the brand's
// background. The operator reads the image's type from its bytes and bounds
// its size; the Content-Type the sender gives is not trusted for either.
func (s *Server) setClusterBackground(w http.ResponseWriter, r *http.Request, c call) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	// One byte past the limit is enough for the operator to refuse it as
	// too large; the rest is never sent on.
	image := io.LimitReader(r.Body, branding.MaxBackgroundBytes+1)
	status, body, err := s.cfg.Lifecycle.Upload(r.Context(), "/v1/branding/backgrounds", "application/octet-stream", image)
	if err != nil || status != http.StatusCreated {
		// Refused before the sender finished: what is left is read before
		// the answer, or the sender sees only a reset.
		drained, ended := httpbody.Drain(w, r, httpbody.DrainWindow)
		reason := lifecycle.ErrorMessage(body)
		if err != nil {
			reason = err.Error()
		}
		s.cfg.Log.WarnContext(r.Context(), "background upload refused", "request_id", guard.ID(r.Context()),
			"status", status, "reason", reason, "discarded", drained, "bodyEnded", ended)
	}
	if err != nil {
		s.fail(w, r, http.StatusBadGateway, "the operator's API did not answer")
		return
	}
	if status != http.StatusCreated {
		s.fail(w, r, status, lifecycle.ErrorMessage(body))
		return
	}
	var stored struct {
		Background *gentianov1alpha1.BrandBackground `json:"background"`
	}
	if err := json.Unmarshal(body, &stored); err != nil || stored.Background == nil {
		s.fail(w, r, http.StatusBadGateway, "the operator's API answered no background")
		return
	}
	res, err := s.cfg.Repo.SetClusterBackground(r.Context(), stored.Background, c.meta)
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	answer := map[string]any{"status": res.Status, "background": stored.Background}
	if !res.Changed {
		s.json(w, http.StatusOK, answer)
		return
	}
	answer["commit"] = res.Commit
	s.json(w, http.StatusAccepted, answer)
}

// removeClusterBackground commits the brand without a background; the
// operator deletes the image once no brand names it.
func (s *Server) removeClusterBackground(w http.ResponseWriter, r *http.Request, c call) {
	res, err := s.cfg.Repo.SetClusterBackground(r.Context(), nil, c.meta)
	s.written(w, r, res, err)
}

// clusterBackground answers the brand's background image, for a console's
// preview; 404 when the brand names none.
func (s *Server) clusterBackground(w http.ResponseWriter, r *http.Request, _ call) {
	spec, found, err := s.cfg.Repo.ClusterBranding(r.Context())
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	if !found || spec.Identity.Background == nil {
		s.fail(w, r, http.StatusNotFound, "the brand names no background")
		return
	}
	resp, err := s.cfg.Lifecycle.Stream(r.Context(), "/v1/branding/backgrounds/"+spec.Identity.Background.SHA256)
	if err != nil {
		s.cfg.Log.ErrorContext(r.Context(), "app-lifecycle API unreachable", "request_id", guard.ID(r.Context()), "error", err.Error())
		s.fail(w, r, http.StatusBadGateway, "the operator's API did not answer")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		answer, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		s.fail(w, r, resp.StatusCode, lifecycle.ErrorMessage(answer))
		return
	}
	for _, h := range []string{"Content-Type", "Content-Length"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-cache")
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, resp.Body)
}
