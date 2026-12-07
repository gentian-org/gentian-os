/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"net/http"
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

// The cluster's test alert is whoever configures the cluster's to send, a
// tenant's whoever administers the tenant's; each asks the operator once,
// as the person, and answers 202 with what was sent.
func TestATestAlertIsSentByWhoKeepsTheList(t *testing.T) {
	sent := `{"labels":{"alertname":"TestAlert","severity":"critical"},"annotations":{"summary":"Test alert"}}`
	for _, tc := range []struct {
		name, path, operatorPath string
		allowed, refused         []string
	}{
		{
			"the cluster's", "/v1/clusters/" + dt.Cluster + "/actions/send-test-alert", "/v1/actions/send-test-alert",
			[]string{"gentian/alice"}, []string{"gentian/audrey", "tenant-demo/tom", "tenant-demo/mia"},
		},
		{
			"a tenant's", "/v1/tenants/demo/actions/send-test-alert", "/v1/tenants/demo/actions/send-test-alert",
			[]string{"tenant-demo/tom"}, []string{"tenant-demo/mia", "gentian/audrey"},
		},
	} {
		op := &orphanOperator{status: http.StatusAccepted, body: sent}
		h := startWith(t, op)
		for _, who := range tc.refused {
			realm, sub, _ := strings.Cut(who, "/")
			if code, _ := h.do(t, "POST", tc.path, h.token(t, realm, sub), ""); code != http.StatusForbidden {
				t.Errorf("%s: %s sent one: %d", tc.name, who, code)
			}
		}
		if code, _ := h.do(t, "POST", tc.path, "", ""); code != http.StatusUnauthorized {
			t.Errorf("%s: nobody sent one: %d", tc.name, code)
		}
		if len(op.asked) != 0 {
			t.Fatalf("%s: the operator was asked %v", tc.name, op.asked)
		}
		for _, who := range tc.allowed {
			realm, sub, _ := strings.Cut(who, "/")
			code, body := h.do(t, "POST", tc.path, h.token(t, realm, sub), "")
			if code != http.StatusAccepted || body["labels"] == nil {
				t.Fatalf("%s: %s: %d %v", tc.name, who, code, body)
			}
		}
		if len(op.asked) != 1 || !strings.HasPrefix(op.asked[0], strings.SplitN(tc.allowed[0], "/", 2)[1]+"@") ||
			!strings.HasSuffix(op.asked[0], " "+tc.operatorPath) {
			t.Errorf("%s: the operator was asked %v", tc.name, op.asked)
		}
	}
}

// A cluster without monitoring is the operator's refusal, passed on.
func TestATestAlertWithoutMonitoringIsRefused(t *testing.T) {
	op := &orphanOperator{status: http.StatusConflict, body: `{"detail":"this cluster runs no monitoring (monitoring.enabled on the Cluster claim)"}`}
	h := startWith(t, op)
	code, body := h.do(t, "POST", "/v1/clusters/"+dt.Cluster+"/actions/send-test-alert", h.token(t, "gentian", "alice"), "")
	text, _ := body["detail"].(string)
	if text == "" {
		text, _ = body["error"].(string)
	}
	if code != http.StatusConflict || !strings.Contains(text, "runs no monitoring") {
		t.Fatalf("%d %v", code, body)
	}
}
