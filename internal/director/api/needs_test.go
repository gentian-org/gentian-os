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
	"net/http"
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

// bridging is a profile on the cluster of a bridge that connects app.
func bridging(name, app string) string {
	return dt.ProfileYAML(name) + "  bridge:\n    app:\n      profile: " + app + "\n"
}

// providing is a profile on the cluster that provides contract.
func providing(name, contract string) string {
	return dt.ProfileYAML(name) + "  provides:\n    - name: " + contract + "\n"
}

// needing is a profile on the cluster that needs contract.
func needing(name, contract string) string {
	return dt.ProfileYAML(name) + "  needs:\n    - contract: " + contract + "\n"
}

// startNeeding is a director whose cluster holds a bridge of the wiki, a
// harness that comes with a caller providing tool-calls, a second provider
// of it, and a plug-in that needs it; the tenant demo has the apps named in
// installed, written into its manifest as a person's install would.
func startNeeding(t *testing.T, installed ...string) *harness {
	t.Helper()
	return startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.CataloguePath("wiki-sync.yaml"):  bridging("wiki-sync", "wiki"),
			dt.CataloguePath("harness.yaml"):    comingWith("harness", "caller"),
			dt.CataloguePath("caller.yaml"):     providing("caller", "tool-calls"),
			dt.CataloguePath("caller-two.yaml"): providing("caller-two", "tool-calls"),
			dt.CataloguePath("plugin.yaml"):     needing("plugin", "tool-calls"),
		})
		if len(installed) == 0 {
			return
		}
		tenant := strings.TrimRight(dt.RemoteFile(t, remote, dt.TenantPath("demo")), "\n")
		for _, name := range installed {
			tenant += "\n  - profile: " + name
		}
		dt.Commit(t, remote, map[string]string{dt.TenantPath("demo"): tenant + "\n"})
	})
}

func uninstall(t *testing.T, h *harness, profile string) {
	t.Helper()
	tom := h.token(t, "tenant-demo", "tom")
	if code, out := h.do(t, "DELETE", "/v1/tenants/demo/apps/"+profile, tom, ""); code != http.StatusAccepted {
		t.Fatalf("uninstall %s = %d %v", profile, code, out)
	}
}

// A bridge stays while the app it connects is installed, and goes with the
// pass after the app was uninstalled, whoever uninstalled it.
func TestABridgeGoesOnceItsAppIsGone(t *testing.T) {
	h := startNeeding(t, "wiki", "wiki-sync")
	srv := h.server()
	before := h.tip(t)
	srv.RunComesWith(context.Background())
	if appEntryOf(t, h, "demo", "wiki-sync") == "" || h.tip(t) != before {
		t.Fatal("the bridge went, or the repository moved, while its app is installed")
	}

	uninstall(t, h, "wiki")
	srv.RunComesWith(context.Background())
	if entry := appEntryOf(t, h, "demo", "wiki-sync"); entry != "" {
		t.Fatalf("the bridge outlived its app:\n%q", entry)
	}
	if by := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%an|%b", "main"); !strings.Contains(by, "platform:needs") {
		t.Errorf("the pass's commit does not name it:\n%s", by)
	}
	if appEntryOf(t, h, "demo", "nextcloud") == "" {
		t.Error("the tenant's Nextcloud went with the bridge")
	}
}

// A chain unwinds: the harness goes, the caller that came with it goes
// with it, and the plug-in that needed the caller's contract goes next.
func TestWhatNeedsAContractGoesWithItsLastProvider(t *testing.T) {
	h := startNeeding(t, "plugin")
	tom := h.token(t, "tenant-demo", "tom")
	if code, out := h.do(t, "POST", "/v1/tenants/demo/apps/harness", tom, ""); code != http.StatusAccepted {
		t.Fatalf("install harness = %d %v", code, out)
	}
	srv := h.server()
	srv.RunComesWith(context.Background())
	if appEntryOf(t, h, "demo", "plugin") == "" {
		t.Fatal("the plug-in went while the caller provides what it needs")
	}

	uninstall(t, h, "harness")
	srv.RunComesWith(context.Background())
	for _, name := range []string{"harness", "caller", "plugin"} {
		if entry := appEntryOf(t, h, "demo", name); entry != "" {
			t.Errorf("%s is still installed:\n%q", name, entry)
		}
	}
}

// Any provider will do: a plug-in stays while another component provides
// what it needs, and a component never provides its own need.
func TestAnotherProviderKeepsWhatNeedsTheContract(t *testing.T) {
	h := startNeeding(t, "caller", "caller-two", "plugin")
	srv := h.server()
	uninstall(t, h, "caller")
	srv.RunComesWith(context.Background())
	if appEntryOf(t, h, "demo", "plugin") == "" {
		t.Fatal("the plug-in went though the second caller provides what it needs")
	}
	uninstall(t, h, "caller-two")
	srv.RunComesWith(context.Background())
	if entry := appEntryOf(t, h, "demo", "plugin"); entry != "" {
		t.Fatalf("the plug-in outlived the last provider of its need:\n%q", entry)
	}
}

// Nothing goes for a missing contract while a profile that might provide it
// cannot be read.
func TestNothingGoesForAContractAnUnreadableProfileMightProvide(t *testing.T) {
	h := startNeeding(t, "plugin", "nobody-knows")
	before := h.tip(t)
	h.server().RunComesWith(context.Background())
	if appEntryOf(t, h, "demo", "plugin") == "" || h.tip(t) != before {
		t.Fatal("the plug-in went though an installed profile could not be read")
	}
}
