/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/applifecycle"
)

// nodesOperator answers the nodes' architectures; nil answers unavailable,
// as an operator that does not read nodes does.
type nodesOperator struct {
	importingOperator
	nodes []string
}

func (o *nodesOperator) Get(ctx context.Context, path string, q url.Values) (int, []byte, error) {
	if path == applifecycle.ArchitecturesPath {
		if o.nodes == nil {
			return http.StatusServiceUnavailable, []byte(`{"error":"this operator does not read nodes"}`), nil
		}
		raw, _ := json.Marshal(applifecycle.ArchitecturesAnswer{Architectures: o.nodes})
		return http.StatusOK, raw, nil
	}
	return o.importingOperator.Get(ctx, path, q)
}

// On a cluster of arm64 nodes, a build the index says has images for amd64
// only is listed as not installable, with what it lacks, and refused when
// asked for anyway. A build for both installs, and so does one whose index
// does not say: unknown is not refused.
func TestABuildWithNoImageForTheNodesArchitectureIsListedAndRefused(t *testing.T) {
	amd := profileNamed("amdonly", "amdonly") + "# architectures: amd64\n"
	both := profileNamed("both", "both") + "# architectures: amd64,arm64\n"
	unsaid := profileNamed("unsaid", "unsaid")
	src := catalogues(t, served{"gentian": {"amdonly": amd, "both": both, "unsaid": unsaid}})
	h := startCatalogues(t, src, withOperator(&nodesOperator{nodes: []string{"arm64"}}))
	tom := h.token(t, "tenant-demo", "tom")

	code, out := h.do(t, "GET", "/v1/tenants/demo/catalogues/gentian/entries", tom, "")
	if code != http.StatusOK {
		t.Fatalf("entries = %d %v", code, out)
	}
	byName := map[string]map[string]any{}
	for _, raw := range out["entries"].([]any) {
		e := raw.(map[string]any)
		byName[e["name"].(string)] = e
	}
	if e := byName["amdonly"]; e["installable"] != false || fmt.Sprint(e["missingArchitectures"]) != "[arm64]" ||
		e["unmet"] != "has no build for arm64" {
		t.Fatalf("amdonly: %v", e)
	}
	for _, name := range []string{"both", "unsaid"} {
		if e := byName[name]; e["installable"] != true || e["missingArchitectures"] != nil {
			t.Fatalf("%s: %v", name, e)
		}
	}

	code, out = h.do(t, "GET", fmt.Sprintf("/v1/tenants/demo/catalogues/gentian/entries/amdonly/asks?digest=%s", sha(amd)), tom, "")
	if code != http.StatusOK || !strings.Contains(fmt.Sprint(out["unbuilt"]), "has no build for arm64") {
		t.Fatalf("asks for amdonly = %d %v", code, out)
	}

	code, out = h.do(t, "POST", "/v1/tenants/demo/apps/amdonly", tom,
		fmt.Sprintf(`{"coordinate":"gentian/amdonly","digest":%q}`, sha(amd)))
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]),
		"has no build for arm64: it is built for amd64, and this cluster's nodes are arm64") {
		t.Fatalf("install of an amd64-only build on arm64 = %d %v", code, out)
	}
	if catalogueHas(t, h, "amdonly.yaml") {
		t.Fatal("a refused build was materialized")
	}
	for _, name := range []string{"both", "unsaid"} {
		body := map[string]string{"both": both, "unsaid": unsaid}[name]
		code, out = h.do(t, "POST", "/v1/tenants/demo/apps/"+name, tom,
			fmt.Sprintf(`{"coordinate":"gentian/%s","digest":%q}`, name, sha(body)))
		if code != http.StatusAccepted {
			t.Fatalf("install of %s = %d %v", name, code, out)
		}
	}
}

// A cluster with nodes of two architectures needs a build for both; and an
// operator that cannot say refuses nothing.
func TestMixedNodesNeedEveryArchitectureAndAnUnknownClusterRefusesNothing(t *testing.T) {
	arm := profileNamed("armonly", "armonly") + "# architectures: arm64\n"
	src := catalogues(t, served{"gentian": {"armonly": arm}})

	h := startCatalogues(t, src, withOperator(&nodesOperator{nodes: []string{"amd64", "arm64"}}))
	code, out := h.do(t, "POST", "/v1/tenants/demo/apps/armonly", h.token(t, "tenant-demo", "tom"),
		fmt.Sprintf(`{"coordinate":"gentian/armonly","digest":%q}`, sha(arm)))
	if code != http.StatusUnprocessableEntity || !strings.Contains(fmt.Sprint(out["error"]), "has no build for amd64") {
		t.Fatalf("install of an arm64-only build on mixed nodes = %d %v", code, out)
	}

	h = startCatalogues(t, src, withOperator(&nodesOperator{}))
	code, out = h.do(t, "POST", "/v1/tenants/demo/apps/armonly", h.token(t, "tenant-demo", "tom"),
		fmt.Sprintf(`{"coordinate":"gentian/armonly","digest":%q}`, sha(arm)))
	if code != http.StatusAccepted {
		t.Fatalf("install while the nodes cannot be asked = %d %v", code, out)
	}
}
