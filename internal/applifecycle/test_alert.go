/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// A test alert: one synthetic critical alert, posted to Alertmanager so that
// whoever is told of the cluster's or a tenant's alerts sees what an alert
// mail looks like, and that it arrives.
//
// It is posted where Prometheus posts a real one, so it takes the same
// route, template and channels. The registrar's AlertmanagerConfig objects
// match on an alert's own labels (internal/registrar/alert_subscriptions.go):
// the cluster's matches every alert and mails the critical ones, a tenant's
// matches tenant="<t>" and mails the critical ones. A cluster's test alert
// carries severity=critical and no tenant, so it reaches the cluster's list
// alone; a tenant's carries tenant="<t>" as well, so it reaches the tenant's
// list and the cluster's, as a real alert about the tenant does.
//
// It ends on its own: Alertmanager resolves an alert at the endsAt it was
// given, and those who are told of resolved alerts are told of that too.
// Nothing is kept here.

const (
	// testAlertName is the alertname a test alert carries.
	testAlertName = "TestAlert"
	// testAlertFor is how long a test alert fires.
	testAlertFor = 5 * time.Minute
)

// TestAlert is the alert sent, as Alertmanager was given it.
type TestAlert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// SendTestAlert posts one test alert to Alertmanager: the tenant's, or with
// tenant empty the cluster's. actor is who asked, named in its description.
// A cluster that runs no Alertmanager is ErrNoMonitoring.
func (s *Service) SendTestAlert(ctx context.Context, tenant, actor string) (*TestAlert, error) {
	if tenant != "" && !alertTenantName.MatchString(tenant) {
		return nil, ErrAlertTenant
	}
	base, err := s.alertmanager(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	alert := TestAlert{
		Labels: map[string]string{"alertname": testAlertName, "severity": "critical"},
		Annotations: map[string]string{
			"summary": "Test alert",
			"description": fmt.Sprintf("Sent from a console by %s to check that alerts are delivered. "+
				"Nothing is wrong; it resolves on its own after %d minutes.", actor, int(testAlertFor.Minutes())),
		},
		StartsAt: now,
		EndsAt:   now.Add(testAlertFor),
	}
	if tenant != "" {
		alert.Labels["tenant"] = tenant
	}
	payload, err := json.Marshal([]TestAlert{alert})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/alerts", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tell Alertmanager: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, alertsBodyLimit))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tell Alertmanager: it answered %d", res.StatusCode)
	}
	return &alert, nil
}

func (h *HTTPServer) handleSendTestAlert(w http.ResponseWriter, r *http.Request) {
	alert, err := h.Service.SendTestAlert(r.Context(), r.PathValue("tenant"), actorOf(r))
	switch {
	case errors.Is(err, ErrAlertTenant):
		writeErr(w, http.StatusBadRequest, err)
	case errors.Is(err, ErrNoMonitoring):
		writeErr(w, http.StatusConflict, err)
	case err != nil:
		writeErr(w, http.StatusBadGateway, err)
	default:
		writeJSON(w, http.StatusAccepted, alert)
	}
}
