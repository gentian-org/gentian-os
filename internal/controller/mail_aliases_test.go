/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"reflect"
	"strings"
	"testing"
)

// A configured alias is written only when Postfix would ever ask about it (its
// domain is hosted) and only to an address that has a reader (off the
// cluster). Everything else is refused with a reason, never written half-right.
func TestParseMailAliases(t *testing.T) {
	t.Parallel()

	hosted := map[string]bool{
		"gentian.cloud":        true,
		"finnor.gentian.cloud": true,
	}
	// ada has a mailbox on the cluster; whether carl has one cannot be found
	// out (his domain's people could not be listed); nobody else is known.
	person := func(address string) (bool, bool) {
		switch address {
		case "ada@gentian.cloud":
			return true, true
		case "carl@finnor.gentian.cloud":
			return false, false
		}
		return false, true
	}

	byDomain, refused := parseMailAliases(
		" hello@gentian.cloud=someone@example.net , Sales@Finnor.gentian.cloud=sales@example.net,"+
			"hello@gentian.cloud=other@example.net,"+ // a second target of the same address
			"hello@gentian.cloud=Someone@example.net,"+ // the same target again counts once
			"security@gentian.cloud=ada@gentian.cloud,"+ // a person on the cluster
			"security@gentian.cloud=archive@example.net,"+ // and somebody off it
			"sales@finnor.gentian.cloud=carl@finnor.gentian.cloud,"+ // could not be checked: let through
			"info@elsewhere.example=someone@example.net,"+ // not hosted
			"ops@gentian.cloud=admin@gentian.cloud,"+ // on the cluster, and no person's
			"ada@gentian.cloud=ada@gentian.cloud,"+ // to itself
			"nonsense,"+ // no pair
			"=someone@example.net,"+ // no address
			"hello@gentian.cloud=,"+ // no target
			"bare=someone@example.net", // not an address
		hosted, person,
	)

	want := map[string][]mailAlias{
		"gentian.cloud": {
			{address: "hello@gentian.cloud", to: []string{"someone@example.net", "other@example.net"}},
			{address: "security@gentian.cloud", to: []string{"ada@gentian.cloud", "archive@example.net"}},
		},
		"finnor.gentian.cloud": {
			{address: "sales@finnor.gentian.cloud", to: []string{"sales@example.net", "carl@finnor.gentian.cloud"}},
		},
	}
	if !reflect.DeepEqual(byDomain, want) {
		t.Errorf("aliases = %+v\nwant      %+v", byDomain, want)
	}

	wantRefused := []string{
		"does not accept mail for elsewhere.example",
		"is no person's address there",
		"an address is not forwarded to itself",
		`"nonsense" is not address=target`,
		`"=someone@example.net" is not address=target`,
		`"hello@gentian.cloud=" is not address=target`,
		"the address is not an e-mail address",
	}
	if len(refused) != len(wantRefused) {
		t.Fatalf("refused %d entries, want %d:\n%s", len(refused), len(wantRefused), strings.Join(refused, "\n"))
	}
	for i, want := range wantRefused {
		if !strings.Contains(refused[i], want) {
			t.Errorf("refused[%d] = %q, want it to say %q", i, refused[i], want)
		}
	}

	// With nobody known, as for the admin contact: every target on the
	// cluster is refused.
	_, refused = parseMailAliases("security@gentian.cloud=ada@gentian.cloud", hosted, nil)
	if len(refused) != 1 || !strings.Contains(refused[0], "set it to an address off this cluster") {
		t.Errorf("with nobody known: %v", refused)
	}
}

func TestParseMailAliasesEmpty(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", " ", ",", " , "} {
		byDomain, refused := parseMailAliases(raw, map[string]bool{"gentian.cloud": true}, nil)
		if len(byDomain) != 0 || len(refused) != 0 {
			t.Errorf("parseMailAliases(%q) = %v, %v; want nothing and no complaint", raw, byDomain, refused)
		}
	}
}
