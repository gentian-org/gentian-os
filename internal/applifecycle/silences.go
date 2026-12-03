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
	"fmt"
	"io"
	"net/http"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/gentian-org/gentian-os/internal/layout"
)

// The silences in force, read for a console, as Alertmanager holds them.
//
// A silence keeps matching alerts from being sent until it ends. Like the
// alerts, they are read here and kept nowhere else. Only silences that are
// active or pending are answered; an expired one is history Alertmanager
// drops on its own. A tenant's read answers the silences that match that
// tenant's alerts alone: those with the equality matcher tenant="<t>".

// SilenceMatcher is one condition of a silence.
type SilenceMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex bool   `json:"isRegex"`
	IsEqual bool   `json:"isEqual"`
}

// Silence is one silence as a console shows it.
type Silence struct {
	ID        string           `json:"id"`
	State     string           `json:"state"`
	Matchers  []SilenceMatcher `json:"matchers"`
	StartsAt  time.Time        `json:"startsAt"`
	EndsAt    time.Time        `json:"endsAt"`
	CreatedBy string           `json:"createdBy,omitempty"`
	Comment   string           `json:"comment,omitempty"`
}

// SilencesView is the answer, with monitoring false on a cluster that runs
// none.
type SilencesView struct {
	Monitoring bool      `json:"monitoring"`
	Tenant     string    `json:"tenant,omitempty"`
	Silences   []Silence `json:"silences"`
}

// Silences answers the silences active or pending: a tenant's, or with
// tenant empty every one.
func (s *Service) Silences(ctx context.Context, tenant string) (*SilencesView, error) {
	if tenant != "" && !alertTenantName.MatchString(tenant) {
		return nil, ErrAlertTenant
	}
	view := &SilencesView{Tenant: tenant, Silences: []Silence{}}
	namespace := layout.Namespace(layout.Observability)
	err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: alertmanagerService}, &corev1.Service{})
	if apierrors.IsNotFound(err) {
		return view, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look for Alertmanager: %w", err)
	}
	view.Monitoring = true

	base := s.opts.AlertmanagerURL
	if base == "" {
		base = "http://" + alertmanagerService + "." + namespace + ".svc:" + alertmanagerPort
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v2/silences", nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ask Alertmanager: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ask Alertmanager: it answered %d", res.StatusCode)
	}
	var raw []struct {
		ID       string                 `json:"id"`
		Status   struct{ State string } `json:"status"`
		Matchers []SilenceMatcher       `json:"matchers"`
		StartsAt time.Time              `json:"startsAt"`
		EndsAt   time.Time              `json:"endsAt"`
		By       string                 `json:"createdBy"`
		Comment  string                 `json:"comment"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, alertsBodyLimit)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("read Alertmanager's answer: %w", err)
	}
	for _, x := range raw {
		if x.Status.State != "active" && x.Status.State != "pending" {
			continue
		}
		if tenant != "" && !silencesTenant(x.Matchers, tenant) {
			continue
		}
		view.Silences = append(view.Silences, Silence{
			ID: x.ID, State: x.Status.State, Matchers: x.Matchers,
			StartsAt: x.StartsAt, EndsAt: x.EndsAt, CreatedBy: x.By, Comment: x.Comment,
		})
	}
	sort.SliceStable(view.Silences, func(i, j int) bool {
		return view.Silences[i].EndsAt.Before(view.Silences[j].EndsAt)
	})
	return view, nil
}

// silencesTenant says whether a silence matches only the tenant's alerts.
func silencesTenant(matchers []SilenceMatcher, tenant string) bool {
	for _, m := range matchers {
		if m.Name == "tenant" && m.IsEqual && !m.IsRegex && m.Value == tenant {
			return true
		}
	}
	return false
}

func (h *HTTPServer) handleSilences(w http.ResponseWriter, r *http.Request) {
	view, err := h.Service.Silences(r.Context(), r.PathValue("tenant"))
	switch {
	case errors.Is(err, ErrAlertTenant):
		writeErr(w, http.StatusBadRequest, err)
	case err != nil:
		writeErr(w, http.StatusBadGateway, err)
	default:
		writeJSON(w, http.StatusOK, view)
	}
}
