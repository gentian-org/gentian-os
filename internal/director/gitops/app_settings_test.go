/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// A setting is set, changed and put back to its default as one commit each,
// and what git holds is what is read.
func TestAppSettingsRoundTrip(t *testing.T) {
	remote := dt.Remote(t, "demo")
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()

	res, err := g.SetAppSettings(ctx, "demo", "nextcloud", map[string]string{"sharing": "true", "days": "90"}, nil, meta("u-ada"))
	if err != nil || res.Status != "updated" || !res.Changed {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if got := strings.TrimSpace(dt.Git(t, "", "--git-dir", remote, "log", "-1", "--format=%s", "main")); got != "feat(demo): set days=90, sharing=true of nextcloud (via ada@example.com)" {
		t.Fatalf("commit = %s", got)
	}
	settings := func() map[string]string {
		t.Helper()
		all, err := g.AppSettings(ctx, "demo")
		if err != nil || all["nextcloud"] == nil {
			t.Fatalf("settings = %v, %v", all, err)
		}
		return all["nextcloud"]
	}
	if got := settings(); !reflect.DeepEqual(got, map[string]string{"sharing": "true", "days": "90"}) {
		t.Fatalf("settings = %v", got)
	}

	// One changed and one removed; the third is left as it is.
	if _, err := g.SetAppSettings(ctx, "demo", "nextcloud", map[string]string{"size": "large"}, []string{"days"}, meta("u-ada")); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(dt.Git(t, "", "--git-dir", remote, "log", "-1", "--format=%s", "main")); got != "feat(demo): set days to its default, size=large of nextcloud (via ada@example.com)" {
		t.Fatalf("commit = %s", got)
	}
	if got := settings(); !reflect.DeepEqual(got, map[string]string{"sharing": "true", "size": "large"}) {
		t.Fatalf("settings = %v", got)
	}

	// The same again is no commit.
	tip := dt.Git(t, "", "--git-dir", remote, "rev-parse", "main")
	res, err = g.SetAppSettings(ctx, "demo", "nextcloud", map[string]string{"size": "large"}, []string{"days"}, meta("u-ada"))
	if err != nil || res.Status != "no_change" || res.Changed || dt.Git(t, "", "--git-dir", remote, "rev-parse", "main") != tip {
		t.Fatalf("result = %+v, %v", res, err)
	}

	// The entry's other keys survive, and another write to the entry keeps
	// the settings.
	if _, err := g.SetAddons(ctx, "demo", "nextcloud", []string{"calendar"}, meta("u-ada")); err != nil {
		t.Fatal(err)
	}
	apps, _ := g.Apps(ctx, "demo")
	if got := settings(); !reflect.DeepEqual(got, map[string]string{"sharing": "true", "size": "large"}) || len(apps) != 1 || len(apps[0].Addons) != 1 {
		t.Fatalf("settings = %v, apps = %+v\n%s", got, apps, dt.RemoteFile(t, remote, dt.TenantPath("demo")))
	}

	// All removed: the file is as before the first setting, the addons kept.
	if _, err := g.SetAppSettings(ctx, "demo", "nextcloud", nil, []string{"sharing", "size"}, meta("u-ada")); err != nil {
		t.Fatal(err)
	}
	if file := dt.RemoteFile(t, remote, dt.TenantPath("demo")); strings.Contains(file, "config") || strings.Contains(file, "settings") || !strings.Contains(file, "- calendar") {
		t.Fatalf("the manifest keeps a leftover:\n%s", file)
	}
}

func TestAppSettingsRefuseWhatIsNoSettingAndWhatIsNotInstalled(t *testing.T) {
	remote := dt.Remote(t, "demo")
	g := gitops.NewGitOps(dt.Clone(t, remote), remote, dt.Cluster, director)
	ctx := context.Background()
	tip := dt.Git(t, "", "--git-dir", remote, "rev-parse", "main")

	for _, c := range []struct {
		set   map[string]string
		unset []string
	}{
		{map[string]string{"Sharing": "true"}, nil},
		{map[string]string{"sharing": "true\"\n  admin: yes"}, nil},
		{map[string]string{"sharing": ""}, nil},
		{map[string]string{"sharing": "a b"}, nil},
		{nil, []string{"not a name"}},
		{map[string]string{"sharing": "true"}, []string{"sharing"}},
	} {
		if _, err := g.SetAppSettings(ctx, "demo", "nextcloud", c.set, c.unset, meta("u")); !errors.Is(err, gitops.ErrInvalidName) {
			t.Errorf("%v / %v: err = %v", c.set, c.unset, err)
		}
	}
	res, err := g.SetAppSettings(ctx, "demo", "element", map[string]string{"sharing": "true"}, nil, meta("u"))
	if err != nil || res.Status != "not_installed" || res.Changed {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if all, err := g.AppSettings(ctx, "demo"); err != nil || all["element"] != nil || all["nextcloud"] == nil || len(all["nextcloud"]) != 0 {
		t.Fatalf("settings = %v, %v", all, err)
	}
	if dt.Git(t, "", "--git-dir", remote, "rev-parse", "main") != tip {
		t.Fatal("a refused write was committed")
	}
}
