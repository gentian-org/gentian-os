/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package releaseindex reads the platform's release index,
// docs/releases/index.yaml as published on main: one entry per release, and
// what a cluster needs to decide whether its mode may take it. The operator
// reads it to say which release is newest and to resolve a release to the
// UI charts and the catalog that belong to it; the director reads it to move
// a cluster by its autoUpgrade mode.
package releaseindex

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/gentian-org/gentian-os/internal/envvar"
)

// Release is one entry of the index.
type Release struct {
	// Version is the tag, "v0.5.1".
	Version string `json:"version"`
	// Line is the version line, "0.5".
	Line string `json:"line"`
	// Date is the day the release was cut, "2026-11-13".
	Date string `json:"date,omitempty"`
	// Notes is where the release notes are.
	Notes string `json:"notes,omitempty"`
	// UpgradesFrom lists the version lines a cluster moves from in place.
	// Empty: the release is installed fresh and never taken automatically.
	UpgradesFrom []string `json:"upgradesFrom"`
	// UI names the gentian-ui chart versions of this release by component:
	// desktop, adminConsole, concierge. Absent before gentian-ui published
	// charts under its tags.
	UI map[string]string `json:"ui,omitempty"`
	// Catalogue is the catalog a cluster on this release reads.
	Catalogue string `json:"catalogue,omitempty"`
	// Manual says what a person does on a cluster that takes this release in
	// place, "installer run, vault restart"; "" when the release needs
	// nothing by hand. A release with it is never taken by a mode, and none
	// beyond it is until a person has set it and confirmed its steps.
	Manual string `json:"manual,omitempty"`
}

// Index is the release index.
type Index struct {
	Releases []Release `json:"releases"`
}

// Mode is a cluster's autoUpgrade mode.
type Mode string

const (
	// ModeNone takes nothing by itself.
	ModeNone Mode = "none"
	// ModePatch takes the next patch of the cluster's line.
	ModePatch Mode = "patch"
	// ModeMinor also takes the next minor, where the release is applied in place.
	ModeMinor Mode = "minor"
)

// Version is a parsed release number.
type Version struct {
	Major, Minor, Patch int
	// Prerelease is what follows the first "-", "" for a release.
	Prerelease string
}

var versionRE = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$`)

// ParseVersion reads "v0.5.1", "0.5.1" or "0.6.0-dev".
func ParseVersion(s string) (Version, error) {
	m := versionRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return Version{}, fmt.Errorf("%q is not a version of the form vMAJOR.MINOR.PATCH", s)
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	return Version{Major: major, Minor: minor, Patch: patch, Prerelease: m[4]}, nil
}

// Line is the version line, "0.5".
func (v Version) Line() string { return fmt.Sprintf("%d.%d", v.Major, v.Minor) }

// Compare orders two versions; a prerelease sorts before the release of the
// same number.
func (v Version) Compare(o Version) int {
	switch {
	case v.Major != o.Major:
		return sign(v.Major - o.Major)
	case v.Minor != o.Minor:
		return sign(v.Minor - o.Minor)
	case v.Patch != o.Patch:
		return sign(v.Patch - o.Patch)
	case v.Prerelease == o.Prerelease:
		return 0
	case v.Prerelease == "":
		return 1
	case o.Prerelease == "":
		return -1
	default:
		return strings.Compare(v.Prerelease, o.Prerelease)
	}
}

func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// Parse reads the index and checks every entry: a version of the right
// form, a line that is the version's, no duplicate. The order in the file
// does not matter; Releases comes back sorted, newest last.
func Parse(text []byte) (Index, error) {
	var idx Index
	if err := yaml.Unmarshal(text, &idx); err != nil {
		return Index{}, fmt.Errorf("release index: %w", err)
	}
	seen := map[string]bool{}
	for i := range idx.Releases {
		r := &idx.Releases[i]
		v, err := ParseVersion(r.Version)
		if err != nil {
			return Index{}, fmt.Errorf("release index: %w", err)
		}
		if r.Line == "" {
			r.Line = v.Line()
		} else if r.Line != v.Line() {
			return Index{}, fmt.Errorf("release index: %s states line %q, its version's is %q", r.Version, r.Line, v.Line())
		}
		if !strings.HasPrefix(r.Version, "v") {
			r.Version = "v" + r.Version
		}
		if seen[r.Version] {
			return Index{}, fmt.Errorf("release index: %s is listed twice", r.Version)
		}
		seen[r.Version] = true
		if r.UpgradesFrom == nil {
			r.UpgradesFrom = []string{}
		}
	}
	sort.SliceStable(idx.Releases, func(i, j int) bool {
		a, _ := ParseVersion(idx.Releases[i].Version)
		b, _ := ParseVersion(idx.Releases[j].Version)
		return a.Compare(b) < 0
	})
	return idx, nil
}

// DefaultFeed is the index as published on gentian-os's main.
const DefaultFeed = "https://raw.githubusercontent.com/gentian-org/gentian-os/main/docs/releases/index.yaml"

// FeedFromEnv is where the operator reads the release index from:
// GENTIAN_RELEASE_FEED_URL, DefaultFeed when unset, and nothing ("") for
// "none", an air-gapped cluster.
func FeedFromEnv() string {
	feed := envvar.Or("GENTIAN_RELEASE_FEED_URL", DefaultFeed)
	if feed == "none" {
		return ""
	}
	return feed
}

// Fetch reads the index from its address. The body is capped at one MiB.
func Fetch(ctx context.Context, client *http.Client, url string) (Index, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Index{}, err
	}
	res, err := client.Do(req)
	if err != nil {
		return Index{}, fmt.Errorf("read the release index at %s: %w", url, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return Index{}, fmt.Errorf("read the release index at %s: HTTP %d", url, res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return Index{}, fmt.Errorf("read the release index at %s: %w", url, err)
	}
	return Parse(body)
}

// Find returns the entry of a version, with or without its "v".
func (idx Index) Find(version string) (Release, bool) {
	want, err := ParseVersion(version)
	if err != nil {
		return Release{}, false
	}
	for _, r := range idx.Releases {
		if v, _ := ParseVersion(r.Version); v.Compare(want) == 0 {
			return r, true
		}
	}
	return Release{}, false
}

// Newest is the newest release of the index; prereleases do not count.
func (idx Index) Newest() (Release, bool) {
	for i := len(idx.Releases) - 1; i >= 0; i-- {
		if v, _ := ParseVersion(idx.Releases[i].Version); v.Prerelease == "" {
			return idx.Releases[i], true
		}
	}
	return Release{}, false
}

// InPlaceFrom says whether a cluster on the given line may move to this
// release in place.
func (r Release) InPlaceFrom(line string) bool {
	for _, l := range r.UpgradesFrom {
		if l == line {
			return true
		}
	}
	return false
}

// Cluster is what a cluster brings to the index: the release it runs, its
// autoUpgrade mode, and the newest release whose steps by hand a person has
// confirmed as done (spec.release.confirmed), "" when none was.
type Cluster struct {
	Current   string
	Mode      Mode
	Confirmed string
	// DelayDays is how many days after a release's date the mode takes it
	// (spec.release.delayDays); 0 takes it at once. Now is the clock the
	// delay is counted against; the zero time counts no delay.
	DelayDays int
	Now       time.Time
}

// DefaultDelayDays is the delay of a claim that names none.
const DefaultDelayDays = 3

// TakenFrom is the first moment a cluster with this delay takes the release
// by itself: the start of the day, in UTC, that many days after its date. A
// release without a readable date is taken at once.
func (r Release) TakenFrom(delayDays int) time.Time {
	day, err := time.Parse("2006-01-02", strings.TrimSpace(r.Date))
	if err != nil {
		return time.Time{}
	}
	return day.AddDate(0, 0, delayDays)
}

// Offer is what the index offers a cluster.
type Offer struct {
	// Take is the release the mode moves to by itself, if any.
	Take *Release
	// Pending is the release a person has to decide about: the first newer
	// release that needs a person where the mode would otherwise move, else
	// the newest release the mode does not take.
	Pending *Release
	// PendingManual is that release's Manual where it is what holds the mode.
	PendingManual string
	// Unconfirmed is the newest release with steps by hand, at or below the
	// one the cluster runs, that nobody has confirmed. While it is set a mode
	// takes nothing: the cluster may be half upgraded.
	Unconfirmed *Release
	// Waiting is a release the mode takes once the cluster's delay has
	// passed, newer than Take; WaitingUntil is when. It waits for nobody.
	Waiting      *Release
	WaitingUntil time.Time
}

// Offer decides what a cluster does under its mode. A release that is not
// applied in place from the cluster's line is never taken; a prerelease
// never counts; a release older than or equal to the current one is nothing.
// A release that needs a person (Manual) is a barrier: it is not taken, and
// neither is any release beyond it, so its steps are never skipped. A
// cluster that runs such a release, or one beyond it, takes nothing until a
// person has confirmed the steps. A release younger than the cluster's delay
// is not taken yet: the newest one that is old enough is, and the newest of
// the younger ones is reported as waiting.
//
// Under ModeMinor a cluster two lines behind moves one line at a time: to
// the newest release that is in place from its line, then on from there.
func (idx Index) Offer(c Cluster) Offer {
	var offer Offer
	cur, err := ParseVersion(c.Current)
	if err != nil {
		return offer
	}
	moves := c.Mode == ModePatch || c.Mode == ModeMinor
	confirmed, confirmedErr := ParseVersion(c.Confirmed)
	line := cur.Line()
	var newer []Release
	for _, r := range idx.Releases {
		v, _ := ParseVersion(r.Version)
		if v.Prerelease != "" {
			continue
		}
		if v.Compare(cur) > 0 {
			newer = append(newer, r)
			continue
		}
		if moves && r.Manual != "" && (confirmedErr != nil || v.Compare(confirmed) > 0) {
			held := r
			offer.Unconfirmed = &held
		}
	}
	if len(newer) == 0 {
		return offer
	}
	var barrier *Release
	for i := range newer {
		r := newer[i]
		if r.Manual != "" {
			barrier = &newer[i]
			break
		}
		if offer.Unconfirmed != nil {
			continue
		}
		v, _ := ParseVersion(r.Version)
		allowed := false
		switch c.Mode {
		case ModePatch:
			allowed = v.Line() == line && r.InPlaceFrom(line)
		case ModeMinor:
			allowed = v.Major == cur.Major && r.InPlaceFrom(line)
		}
		if !allowed {
			continue
		}
		if from := r.TakenFrom(c.DelayDays); !c.Now.IsZero() && c.Now.Before(from) {
			offer.Waiting, offer.WaitingUntil = &newer[i], from
			continue
		}
		offer.Take, offer.Waiting, offer.WaitingUntil = &newer[i], nil, time.Time{}
	}
	newest := &newer[len(newer)-1]
	switch {
	case offer.Take != nil && offer.Take.Version == newest.Version:
	case offer.Waiting != nil && offer.Waiting.Version == newest.Version:
	case moves && barrier != nil:
		offer.Pending, offer.PendingManual = barrier, barrier.Manual
	default:
		offer.Pending = newest
	}
	return offer
}
