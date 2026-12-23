/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package dispatcher

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// A long log is cut at its beginning, at a line: what a run says last is
// what its caller asked for.
func TestALogIsCutAtItsBeginning(t *testing.T) {
	const limit = 25
	for name, c := range map[string]struct{ log, want string }{
		"empty":                 {"", ""},
		"short":                 {"one\ntwo\n", "one\ntwo\n"},
		"exactly the limit":     {strings.Repeat("a", limit), strings.Repeat("a", limit)},
		"a line is not halved":  {"first line\nsecond line\nthird line\n", "second line\nthird line\n"},
		"cut between two lines": {"first\n" + strings.Repeat("b", limit-1) + "\n", strings.Repeat("b", limit-1) + "\n"},
		"one line, too long":    {strings.Repeat("x", 100) + "y", strings.Repeat("x", limit-1) + "y"},
		"long":                  {strings.Repeat("0123456789\n", 20000) + "the last line\n", "0123456789\nthe last line\n"},
	} {
		for _, r := range []io.Reader{strings.NewReader(c.log), iotest.HalfReader(strings.NewReader(c.log))} {
			if got, err := lastOf(r, limit); err != nil || got != c.want {
				t.Errorf("%s: %q, %v; want %q", name, got, err, c.want)
			}
		}
	}
	if _, err := lastOf(iotest.ErrReader(errors.New("cut off")), limit); err == nil {
		t.Error("a log that could not be read was answered")
	}
}
