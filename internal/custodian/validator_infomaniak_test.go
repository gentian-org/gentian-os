/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package custodian

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// infomaniakAPI answers GET /2/zones/<name>/exists as Infomaniak does: true
// for a zone of the account, the error object_not_found for any other name.
// asked records the names in the order they were asked about.
func infomaniakAPI(zone string, asked *[]string) roundTripFunc {
	return func(r *http.Request) (*http.Response, error) {
		name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/2/zones/"), "/exists")
		*asked = append(*asked, name)
		status, body := 404, `{"result":"error","error":{"code":"object_not_found","description":"Object not found"}}`
		if name == zone {
			status, body = 200, `{"result":"success","data":true}`
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Request:    r,
		}, nil
	}
}

func infomaniakCheck(domain string, rt http.RoundTripper) error {
	v := &EndpointValidator{HTTP: &http.Client{Transport: rt}, KernelDomain: domain}
	return v.Validate(context.Background(), "infomaniak-dns", "", map[string]string{"api-token": "t"})
}

// The kernel domain is a hostname and the zone a registrable domain: the walk
// up the labels is what finds it, and it stops at the zone.
func TestInfomaniakProbeWalksUpToTheZone(t *testing.T) {
	var asked []string
	if err := infomaniakCheck("demo.cluster.example.com", infomaniakAPI("example.com", &asked)); err != nil {
		t.Fatalf("rejected a token whose zone covers the domain: %v", err)
	}
	if got, want := strings.Join(asked, " "), "demo.cluster.example.com cluster.example.com example.com"; got != want {
		t.Errorf("asked about %q, want %q", got, want)
	}
}

// A valid token of another account sees no zone here, and the public suffix
// is never asked about.
func TestInfomaniakProbeRejectsTokenWithoutTheZone(t *testing.T) {
	var asked []string
	err := infomaniakCheck("cluster.example.com", infomaniakAPI("elsewhere.org", &asked))
	if err == nil || !strings.Contains(err.Error(), "no zone of its account covers cluster.example.com") {
		t.Fatalf("got %v, want the zone named as not covered", err)
	}
	if got, want := strings.Join(asked, " "), "cluster.example.com example.com"; got != want {
		t.Errorf("asked about %q, want %q (not the public suffix)", got, want)
	}
}

// A missing scope is the same refusal for every name: said once, with what the
// API said and what the token needs.
func TestInfomaniakProbeNamesAMissingScope(t *testing.T) {
	calls := 0
	err := infomaniakCheck("cluster.example.com", roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return zoneJSON(403, `{"result":"error","error":{"code":"all_scopes","description":"This method require this specific scope: \"dns:read\""}}`)(r)
	}))
	if err == nil || !strings.Contains(err.Error(), "all_scopes") || !strings.Contains(err.Error(), "dns:write") {
		t.Fatalf("got %v, want the API's refusal and the scopes needed", err)
	}
	if calls != 1 {
		t.Errorf("asked %d times, want 1: a refusal is not a missing zone", calls)
	}
}

func TestInfomaniakProbeReportsRejectedToken(t *testing.T) {
	err := infomaniakCheck("example.com", zoneJSON(401, `{"result":"error","error":{"code":"not_authorized"}}`))
	if err == nil || !strings.Contains(err.Error(), "rejected the api-token") {
		t.Fatalf("got %v, want the token named as rejected", err)
	}
}

func TestInfomaniakProbeRefusesWithoutKernelDomain(t *testing.T) {
	if err := infomaniakCheck("", zoneJSON(200, `{"result":"success","data":true}`)); err == nil {
		t.Fatal("passed without a kernel domain to check the token against")
	}
}
