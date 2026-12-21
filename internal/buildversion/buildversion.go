/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package buildversion reads the version of a profile build
// (spec.version) and the oldest one a build upgrades from
// (spec.upgrade.from), and puts versions in order.
//
// A profile version is MAJOR.MINOR.PATCH with an optional pre-release after
// a dash: 0.5.17, 0.5.17-dev. They are ordered as semantic versions order
// them: 0.5.17-dev comes before 0.5.17, which comes before 0.5.18-dev.
package buildversion

import (
	"fmt"
	"strconv"
	"strings"
)

// Version is one profile version.
type Version struct {
	nums [3]int
	pre  []string
	text string
}

// String is the version as it was written.
func (v Version) String() string { return v.text }

// Parse reads a profile version: "0.5.17", "v0.5.17", "0.5.17-dev". Build
// metadata after a plus is ignored, as it is in ordering.
func Parse(s string) (Version, error) {
	text := strings.TrimSpace(s)
	rest := strings.TrimPrefix(text, "v")
	if i := strings.IndexByte(rest, '+'); i >= 0 {
		rest = rest[:i]
	}
	core, pre, hasPre := strings.Cut(rest, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return Version{}, fmt.Errorf("version %q is not <major>.<minor>.<patch>", s)
	}
	out := Version{text: text}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p == "" {
			return Version{}, fmt.Errorf("version %q is not <major>.<minor>.<patch>", s)
		}
		out.nums[i] = n
	}
	if hasPre {
		if pre == "" {
			return Version{}, fmt.Errorf("version %q has an empty pre-release", s)
		}
		out.pre = strings.Split(pre, ".")
		for _, id := range out.pre {
			if id == "" {
				return Version{}, fmt.Errorf("version %q has an empty pre-release identifier", s)
			}
		}
	}
	return out, nil
}

// Compare is -1, 0 or 1 as v comes before, is the same as or comes after o.
func (v Version) Compare(o Version) int {
	for i := range v.nums {
		if c := cmpInt(v.nums[i], o.nums[i]); c != 0 {
			return c
		}
	}
	switch {
	case len(v.pre) == 0 && len(o.pre) == 0:
		return 0
	case len(v.pre) == 0:
		return 1
	case len(o.pre) == 0:
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(o.pre); i++ {
		if c := cmpIdentifier(v.pre[i], o.pre[i]); c != 0 {
			return c
		}
	}
	return cmpInt(len(v.pre), len(o.pre))
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// cmpIdentifier orders two pre-release identifiers: numbers by value and
// before words, words as text.
func cmpIdentifier(a, b string) int {
	an, aErr := strconv.Atoi(a)
	bn, bErr := strconv.Atoi(b)
	switch {
	case aErr == nil && bErr == nil:
		return cmpInt(an, bn)
	case aErr == nil:
		return -1
	case bErr == nil:
		return 1
	}
	return strings.Compare(a, b)
}

// From is spec.upgrade.from: the oldest version an install must have run
// before the build that states it may run.
type From struct {
	Min    Version
	Stated bool
}

// ParseFrom reads spec.upgrade.from: ">=0.5.17-dev". "" is a build that
// upgrades from every other.
func ParseFrom(s string) (From, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return From{}, nil
	}
	rest, ok := strings.CutPrefix(s, ">=")
	if !ok {
		return From{}, fmt.Errorf("upgrade.from %q is not \">=<version>\"", s)
	}
	min, err := Parse(rest)
	if err != nil {
		return From{}, fmt.Errorf("upgrade.from %q: %w", s, err)
	}
	return From{Min: min, Stated: true}, nil
}

// Admits answers whether an install that runs version v may move to the
// build this is the upgrade.from of.
func (f From) Admits(v Version) bool {
	return !f.Stated || f.Min.Compare(v) <= 0
}

// String is the bound as a profile writes it; "" for one that states
// nothing.
func (f From) String() string {
	if !f.Stated {
		return ""
	}
	return ">=" + f.Min.String()
}
