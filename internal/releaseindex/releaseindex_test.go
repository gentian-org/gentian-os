/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package releaseindex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const sample = `
releases:
  - version: v0.5.0
    line: "0.5"
    upgradesFrom: []
    ui: {desktop: 0.1.0-v0.5.0}
    catalogue: https://gentian-org.github.io/gentian-apps
  - version: v0.4.2
    line: "0.4"
    notes: https://example.org/v0.4.2
    upgradesFrom: ["0.4"]
  - version: v0.5.1
    line: "0.5"
    upgradesFrom: ["0.5"]
  - version: v0.6.0
    line: "0.6"
    upgradesFrom: ["0.5"]
  - version: v0.7.0
    line: "0.7"
    upgradesFrom: ["0.6"]
  - version: v0.7.1-rc.1
    line: "0.7"
    upgradesFrom: ["0.7"]
`

func TestTheIndexIsSortedAndChecked(t *testing.T) {
	idx, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if got := idx.Releases[0].Version; got != "v0.4.2" {
		t.Fatalf("oldest = %s", got)
	}
	newest, _ := idx.Newest()
	if newest.Version != "v0.7.0" {
		t.Fatalf("newest = %s, a prerelease must not count", newest.Version)
	}
	if r, ok := idx.Find("0.5.0"); !ok || r.UI["desktop"] != "0.1.0-v0.5.0" {
		t.Fatalf("Find(0.5.0) = %v %v", r, ok)
	}
	for _, bad := range []string{
		"releases: [{version: v0.5.0, line: \"0.4\"}]",
		"releases: [{version: v0.5.0}, {version: 0.5.0}]",
		"releases: [{version: five}]",
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("Parse(%q) passed", bad)
		}
	}
}

func TestTheCommittedIndexParses(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "docs", "releases", "index.yaml"))
	if err != nil {
		t.Skip(err)
	}
	idx, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := idx.Find("v0.5.0"); !ok || r.UI["adminConsole"] != "0.1.1-v0.5.0" || r.Catalogue == "" {
		t.Fatalf("v0.5.0 = %+v", r)
	}
}

// From v0.5.9 on every entry says whether the release needs a person: the
// key is there, empty or not. An entry without it would be taken by every
// cluster's mode with nobody having decided that it may be.
func TestEveryNewEntryStatesWhetherItNeedsAPerson(t *testing.T) {
	text, err := os.ReadFile(filepath.Join("..", "..", "docs", "releases", "index.yaml"))
	if err != nil {
		t.Skip(err)
	}
	var raw struct {
		Releases []map[string]any `json:"releases"`
	}
	if err := yaml.Unmarshal(text, &raw); err != nil {
		t.Fatal(err)
	}
	last, _ := ParseVersion("v0.5.8")
	for _, r := range raw.Releases {
		version, _ := r["version"].(string)
		v, err := ParseVersion(version)
		if err != nil {
			t.Fatal(err)
		}
		if v.Compare(last) <= 0 {
			continue
		}
		if _, ok := r["manual"].(string); !ok {
			t.Errorf(`%s does not state manual: write what a person does on a cluster that takes it in place, or manual: "" when nothing`, version)
		}
	}
	idx, err := Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"v0.5.6", "v0.5.7"} {
		if r, _ := idx.Find(version); r.Manual == "" || len(r.UpgradesFrom) != 0 {
			t.Errorf("%s needs an installer run: manual and an empty upgradesFrom, got %+v", version, r)
		}
	}
}

func TestWhatAModeTakes(t *testing.T) {
	idx, _ := Parse([]byte(sample))
	cases := []struct {
		current string
		mode    Mode
		take    string
		pending string
	}{
		{"0.5.0", ModeNone, "", "v0.7.0"},
		{"0.5.0", ModePatch, "v0.5.1", "v0.7.0"},
		{"0.5.0", ModeMinor, "v0.6.0", "v0.7.0"}, // one line at a time: v0.7.0 is in place from 0.6 only
		{"0.6.0", ModeMinor, "v0.7.0", ""},
		{"0.4.2", ModeMinor, "", "v0.7.0"}, // v0.5.0 is a fresh install
		{"0.4.2", ModePatch, "", "v0.7.0"},
		{"0.7.0", ModeMinor, "", ""}, // the rc is not a release
		{"0.5.1", ModePatch, "", "v0.7.0"},
		{"nonsense", ModePatch, "", ""},
	}
	for _, c := range cases {
		offer := idx.Offer(Cluster{Current: c.current, Mode: c.mode})
		take, pending := offer.Take, offer.Pending
		got := func(r *Release) string {
			if r == nil {
				return ""
			}
			return r.Version
		}
		if got(take) != c.take || got(pending) != c.pending {
			t.Errorf("Offer(%s, %s) = take %q pending %q, want %q %q", c.current, c.mode, got(take), got(pending), c.take, c.pending)
		}
	}
}

// held is an index with a release that needs a person in the middle of a
// line, as v0.5.6 and v0.5.7 are in the real one.
const held = `
releases:
  - {version: v0.5.5, upgradesFrom: ["0.5"]}
  - {version: v0.5.6, upgradesFrom: [], manual: "installer run"}
  - {version: v0.5.7, upgradesFrom: [], manual: "installer run, vault restart"}
  - {version: v0.5.8, upgradesFrom: ["0.5"]}
  - {version: v0.5.9, upgradesFrom: ["0.5"], manual: ""}
  - {version: v0.6.0, upgradesFrom: ["0.5"]}
`

func TestAReleaseThatNeedsAPersonHoldsTheMode(t *testing.T) {
	idx, err := Parse([]byte(held))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name               string
		current, confirmed string
		mode               Mode
		take, pending      string
		manual             string
		unconfirmed        string
	}{
		{name: "the mover stops before the first release that needs a person, whatever is newer",
			current: "v0.5.4", mode: ModePatch, take: "v0.5.5", pending: "v0.5.6", manual: "installer run"},
		{name: "right below it nothing is taken, and the reason is said",
			current: "v0.5.5", mode: ModePatch, pending: "v0.5.6", manual: "installer run"},
		{name: "minor is held by it as well",
			current: "v0.5.5", mode: ModeMinor, pending: "v0.5.6", manual: "installer run"},
		{name: "none is told of the newest release, as before",
			current: "v0.5.5", mode: ModeNone, pending: "v0.6.0"},
		{name: "set by a person and not confirmed, the next one is the barrier still",
			current: "v0.5.6", mode: ModePatch, pending: "v0.5.7", manual: "installer run, vault restart", unconfirmed: "v0.5.6"},
		{name: "past the barriers without a confirmation, nothing is taken",
			current: "v0.5.8", mode: ModePatch, pending: "v0.6.0", unconfirmed: "v0.5.7"},
		{name: "an older confirmation does not cover a later release's steps",
			current: "v0.5.8", confirmed: "v0.5.6", mode: ModePatch, pending: "v0.6.0", unconfirmed: "v0.5.7"},
		{name: "confirmed, the cluster takes patches again",
			current: "v0.5.7", confirmed: "v0.5.7", mode: ModePatch, take: "v0.5.9", pending: "v0.6.0"},
		{name: "a confirmation of a later release covers the earlier ones",
			current: "v0.5.8", confirmed: "v0.5.8", mode: ModeMinor, take: "v0.6.0"},
		{name: "none is not asked for a confirmation",
			current: "v0.5.8", mode: ModeNone, pending: "v0.6.0"},
	}
	got := func(r *Release) string {
		if r == nil {
			return ""
		}
		return r.Version
	}
	for _, c := range cases {
		o := idx.Offer(Cluster{Current: c.current, Mode: c.mode, Confirmed: c.confirmed})
		if got(o.Take) != c.take || got(o.Pending) != c.pending || o.PendingManual != c.manual || got(o.Unconfirmed) != c.unconfirmed {
			t.Errorf("%s: take %q pending %q (%q) unconfirmed %q, want %q %q (%q) %q", c.name,
				got(o.Take), got(o.Pending), o.PendingManual, got(o.Unconfirmed), c.take, c.pending, c.manual, c.unconfirmed)
		}
	}
}

func TestAReleaseIsTakenOnceTheClustersDelayHasPassed(t *testing.T) {
	idx, err := Parse([]byte(`
releases:
  - {version: v0.5.8, date: 2026-12-18, upgradesFrom: ["0.5"]}
  - {version: v0.5.9, date: 2026-12-20, upgradesFrom: ["0.5"]}
  - {version: v0.5.10, date: 2026-12-27, upgradesFrom: ["0.5"]}
  - {version: v0.5.11, upgradesFrom: ["0.5"]}
`))
	if err != nil {
		t.Fatal(err)
	}
	day := func(s string) time.Time {
		d, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	got := func(r *Release) string {
		if r == nil {
			return ""
		}
		return r.Version
	}
	cases := []struct {
		name                          string
		upTo                          string // the newest release the index lists in this case
		now                           string
		delay                         int
		mode                          Mode
		take, waiting, until, pending string
	}{
		{name: "inside its delay a release waits, for nobody",
			upTo: "v0.5.9", now: "2026-12-22T23:59:00Z", delay: 3, mode: ModePatch, waiting: "v0.5.9", until: "2026-12-23"},
		{name: "the delay ends with the start of the day",
			upTo: "v0.5.9", now: "2026-12-23T00:00:00Z", delay: 3, mode: ModePatch, take: "v0.5.9"},
		{name: "no delay takes it at once",
			upTo: "v0.5.9", now: "2026-12-20T00:00:00Z", delay: 0, mode: ModePatch, take: "v0.5.9"},
		{name: "the older one is taken while the newer one waits",
			upTo: "v0.5.10", now: "2026-12-28T12:00:00Z", delay: 3, mode: ModePatch, take: "v0.5.9", waiting: "v0.5.10", until: "2026-12-30"},
		{name: "a release without a date is taken at once",
			upTo: "v0.5.11", now: "2026-12-28T12:00:00Z", delay: 3, mode: ModePatch, take: "v0.5.11"},
		{name: "none waits for a person, not for a day",
			upTo: "v0.5.9", now: "2026-12-21T00:00:00Z", delay: 3, mode: ModeNone, pending: "v0.5.9"},
	}
	for _, c := range cases {
		cut := Index{}
		for _, r := range idx.Releases {
			cut.Releases = append(cut.Releases, r)
			if r.Version == c.upTo {
				break
			}
		}
		o := cut.Offer(Cluster{Current: "v0.5.8", Mode: c.mode, DelayDays: c.delay, Now: day(c.now)})
		until := ""
		if !o.WaitingUntil.IsZero() {
			until = o.WaitingUntil.Format("2006-01-02")
		}
		if got(o.Take) != c.take || got(o.Waiting) != c.waiting || until != c.until || got(o.Pending) != c.pending {
			t.Errorf("%s: take %q waiting %q until %q pending %q, want %q %q %q %q", c.name,
				got(o.Take), got(o.Waiting), until, got(o.Pending), c.take, c.waiting, c.until, c.pending)
		}
	}
}

func TestFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(sample))
	}))
	defer srv.Close()
	idx, err := Fetch(context.Background(), srv.Client(), srv.URL+"/index.yaml")
	if err != nil || len(idx.Releases) != 6 {
		t.Fatalf("Fetch: %v, %d releases", err, len(idx.Releases))
	}
	if _, err := Fetch(context.Background(), srv.Client(), srv.URL+"/missing"); err == nil {
		t.Fatal("a 404 must be an error")
	}
}
