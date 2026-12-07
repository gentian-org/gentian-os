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
	"net/url"
	"regexp"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/gentian-org/gentian-os/internal/layout"
)

// The alerts that fire now, read for a console.
//
// Alertmanager holds them: Prometheus posts every alert a rule raises, and
// Alertmanager is what groups, silences and sends them. A console shows the
// same list by asking, not by being told -- nothing is stored a second time,
// and an alert that resolved is gone from the answer without anybody taking
// it away. The operator asks because it is the one program the kernel's
// network rules admit to Alertmanager's API from outside its namespace; the
// usher hands the answer to a signed-in person who may see it.
//
// Only what is active is answered: an alert somebody silenced, or one
// another alert inhibits, is not shown as firing. Alerts of severity "none"
// are the stack's own signals (its always-firing heartbeat) and are left out.

const (
	// alertmanagerService is the chart's Service for Alertmanager under the
	// release name the Cluster Composition gives it, and alertmanagerPort
	// its API.
	alertmanagerService = "monitoring-alertmanager"
	alertmanagerPort    = "9093"
	// alertsBodyLimit bounds what is read of Alertmanager's answer.
	alertsBodyLimit = 8 << 20
)

// Alert is one firing alert as a console shows it.
type Alert struct {
	Name        string            `json:"name"`
	Severity    string            `json:"severity"`
	Tenant      string            `json:"tenant,omitempty"`
	Summary     string            `json:"summary,omitempty"`
	Description string            `json:"description,omitempty"`
	RunbookURL  string            `json:"runbookUrl,omitempty"`
	StartsAt    time.Time         `json:"startsAt"`
	Labels      map[string]string `json:"labels"`
}

// AlertsView is the answer: whether the cluster runs monitoring at all, and
// what fires. Monitoring false with no alerts is "nobody is watching", which
// a console must not show as "all is well".
type AlertsView struct {
	Monitoring bool    `json:"monitoring"`
	Tenant     string  `json:"tenant,omitempty"`
	Alerts     []Alert `json:"alerts"`
}

// alertTenantName is what a tenant's name may be in a label filter.
var alertTenantName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// ErrAlertTenant is a tenant name no tenant has.
var ErrAlertTenant = fmt.Errorf("not a tenant's name")

// ErrNoMonitoring is a cluster that runs no Alertmanager.
var ErrNoMonitoring = errors.New("this cluster runs no monitoring (monitoring.enabled on the Cluster claim)")

// alertmanager answers the address of Alertmanager's API, or ErrNoMonitoring
// on a cluster whose observability namespace has no Alertmanager Service.
func (s *Service) alertmanager(ctx context.Context) (string, error) {
	namespace := layout.Namespace(layout.Observability)
	err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: alertmanagerService}, &corev1.Service{})
	if apierrors.IsNotFound(err) {
		return "", ErrNoMonitoring
	}
	if err != nil {
		return "", fmt.Errorf("look for Alertmanager: %w", err)
	}
	if s.opts.AlertmanagerURL != "" {
		return s.opts.AlertmanagerURL, nil
	}
	return "http://" + alertmanagerService + "." + namespace + ".svc:" + alertmanagerPort, nil
}

// Alerts answers with the alerts firing now: a tenant's (those labeled with
// it), or with tenant empty every one.
func (s *Service) Alerts(ctx context.Context, tenant string) (*AlertsView, error) {
	if tenant != "" && !alertTenantName.MatchString(tenant) {
		return nil, ErrAlertTenant
	}
	view := &AlertsView{Tenant: tenant, Alerts: []Alert{}}
	base, err := s.alertmanager(ctx)
	if errors.Is(err, ErrNoMonitoring) {
		return view, nil
	}
	if err != nil {
		return nil, err
	}
	view.Monitoring = true

	query := url.Values{"active": {"true"}, "silenced": {"false"}, "inhibited": {"false"}, "unprocessed": {"false"}}
	if tenant != "" {
		query.Set("filter", `tenant="`+tenant+`"`)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v2/alerts?"+query.Encode(), nil)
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
		Labels      map[string]string `json:"labels"`
		Annotations map[string]string `json:"annotations"`
		StartsAt    time.Time         `json:"startsAt"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, alertsBodyLimit)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("read Alertmanager's answer: %w", err)
	}
	for _, a := range raw {
		if a.Labels["severity"] == "none" || a.Labels["severity"] == "" {
			continue
		}
		view.Alerts = append(view.Alerts, Alert{
			Name:        a.Labels["alertname"],
			Severity:    a.Labels["severity"],
			Tenant:      a.Labels["tenant"],
			Summary:     a.Annotations["summary"],
			Description: a.Annotations["description"],
			RunbookURL:  a.Annotations["runbook_url"],
			StartsAt:    a.StartsAt,
			Labels:      a.Labels,
		})
	}
	sort.SliceStable(view.Alerts, func(i, j int) bool {
		a, b := view.Alerts[i], view.Alerts[j]
		if ra, rb := severityRank(a.Severity), severityRank(b.Severity); ra != rb {
			return ra < rb
		}
		if !a.StartsAt.Equal(b.StartsAt) {
			return a.StartsAt.Before(b.StartsAt)
		}
		return a.Name < b.Name
	})
	return view, nil
}

// severityRank orders the platform's three severities, most urgent first;
// one it does not know comes last.
func severityRank(severity string) int {
	switch severity {
	case "critical":
		return 0
	case "warning":
		return 1
	case "info":
		return 2
	}
	return 3
}

func (h *HTTPServer) registerAlertRoutes(mux router) {
	mux.Read("GET /v1/alerts", h.handleAlerts)
	mux.Read("GET /v1/tenants/{tenant}/alerts", h.handleAlerts)
	mux.Read("GET /v1/silences", h.handleSilences)
	mux.Read("GET /v1/tenants/{tenant}/silences", h.handleSilences)
	// Sending a test alert is a command: the director's alone.
	mux.HandleFunc("POST /v1/actions/send-test-alert", h.handleSendTestAlert)
	mux.HandleFunc("POST /v1/tenants/{tenant}/actions/send-test-alert", h.handleSendTestAlert)
}

func (h *HTTPServer) handleAlerts(w http.ResponseWriter, r *http.Request) {
	view, err := h.Service.Alerts(r.Context(), r.PathValue("tenant"))
	switch {
	case errors.Is(err, ErrAlertTenant):
		writeErr(w, http.StatusBadRequest, err)
	case err != nil:
		writeErr(w, http.StatusBadGateway, err)
	default:
		writeJSON(w, http.StatusOK, view)
	}
}
