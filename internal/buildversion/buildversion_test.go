/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package buildversion

import "testing"

func mustParse(t *testing.T, s string) Version {
	t.Helper()
	v, err := Parse(s)
	if err != nil {
		t.Fatalf("Parse(%q): %v", s, err)
	}
	return v
}

func TestVersionsAreOrderedAsSemanticVersions(t *testing.T) {
	ordered := []string{"0.5.9", "0.5.17-dev", "0.5.17-dev.2", "0.5.17-rc.1", "0.5.17", "0.5.18-dev", "0.6.0", "1.0.0"}
	for i := range ordered {
		for j := range ordered {
			want := cmpInt(i, j)
			if got := mustParse(t, ordered[i]).Compare(mustParse(t, ordered[j])); got != want {
				t.Errorf("Compare(%s, %s) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
	if mustParse(t, "v0.5.17+build.3").Compare(mustParse(t, "0.5.17")) != 0 {
		t.Error("a leading v and build metadata are not part of the order")
	}
}

func TestParseRefusesWhatIsNotAVersion(t *testing.T) {
	for _, s := range []string{"", "0.5", "0.5.x", "0.5.17-", "0.5.17-dev..1", "1.2.3.4", "-1.0.0"} {
		if _, err := Parse(s); err == nil {
			t.Errorf("Parse(%q) took it", s)
		}
	}
}

func TestFromAdmitsItsVersionAndEveryLaterOne(t *testing.T) {
	from, err := ParseFrom(">=0.5.17-dev")
	if err != nil {
		t.Fatal(err)
	}
	for v, want := range map[string]bool{"0.5.16": false, "0.5.16-dev": false, "0.5.17-dev": true, "0.5.17": true, "0.6.0-dev": true} {
		if got := from.Admits(mustParse(t, v)); got != want {
			t.Errorf("%s admits %s = %v, want %v", from, v, got, want)
		}
	}
	none, err := ParseFrom("")
	if err != nil || none.Stated || !none.Admits(mustParse(t, "0.0.1")) {
		t.Errorf("an absent upgrade.from admits every version: %+v %v", none, err)
	}
	for _, s := range []string{"0.5.17", ">0.5.17", ">=0.5", "<=1.0.0"} {
		if _, err := ParseFrom(s); err == nil {
			t.Errorf("ParseFrom(%q) took it", s)
		}
	}
}
