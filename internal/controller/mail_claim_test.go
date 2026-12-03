/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The role addresses come from the Cluster claim, where they are set
// through the director; the chart's values are read beside them while a
// cluster still carries them there, and the claim wins for an address both
// name and for the contact.
func TestTheClaimsMailRoutingWinsOverTheChartsValues(t *testing.T) {
	claim := clusterClaim("")
	_ = unstructured.SetNestedField(claim.Object, "team@example.net", "spec", "mail", "adminContact")
	_ = unstructured.SetNestedStringSlice(claim.Object, []string{
		"hello@demo.k.example=desk@example.net",
		"privacy@demo.k.example=privacy@example.net",
	}, "spec", "mail", "aliases")
	w := newMailboxWorld(t, selfhosted("demo"), mailRegistry(map[string]string{"demo": "demo.k.example"}), claim)
	w.tr.MailAdminContact = "old@example.net"
	w.tr.MailAliases = "hello@demo.k.example=old@example.net,info@demo.k.example=info@example.net"

	aliases := w.postfixMaps()[postfixVirtualAliasKey]
	for _, want := range []string{
		"hello@demo.k.example desk@example.net\n",      // the claim's target wins
		"privacy@demo.k.example privacy@example.net\n", // the claim's alone
		"info@demo.k.example info@example.net\n",       // the chart's alone, still delivered
		"abuse@demo.k.example team@example.net\n",      // the claim's contact
	} {
		if !strings.Contains(aliases, want) {
			t.Errorf("the alias map lacks %q:\n%s", want, aliases)
		}
	}
	if strings.Contains(aliases, "old@example.net") {
		t.Errorf("the chart's values won over the claim's:\n%s", aliases)
	}

	// Without a claim, the chart's values as before.
	w2 := newMailboxWorld(t, selfhosted("demo"), mailRegistry(map[string]string{"demo": "demo.k.example"}))
	w2.tr.MailAdminContact = "old@example.net"
	w2.tr.MailAliases = "info@demo.k.example=info@example.net"
	aliases = w2.postfixMaps()[postfixVirtualAliasKey]
	if !strings.Contains(aliases, "abuse@demo.k.example old@example.net\n") || !strings.Contains(aliases, "info@demo.k.example info@example.net\n") {
		t.Errorf("without a claim:\n%s", aliases)
	}
}

// A forward is delivered to every target given for its address, and a target
// may be a person who has a mailbox on the cluster. A role address named in
// a forward follows the forward and not the admin contact, and a target on
// the cluster that is no person's is not written.
func TestAForwardReachesAPersonOnTheClusterAndSeveralTargets(t *testing.T) {
	claim := clusterClaim("")
	_ = unstructured.SetNestedField(claim.Object, "contact@example.net", "spec", "mail", "adminContact")
	_ = unstructured.SetNestedStringSlice(claim.Object, []string{
		"security@demo.k.example=ada@demo.k.example",
		"security@demo.k.example=archive@example.net",
		"postmaster@demo.k.example=ada@demo.k.example",
		"info@demo.k.example=nobody@demo.k.example",
	}, "spec", "mail", "aliases")
	w := newMailboxWorld(t, selfhosted("demo"), mailRegistry(map[string]string{"demo": "demo.k.example"}), claim)
	w.people.realms["demo"] = []realmPerson{{ID: "u1", Username: "ada@demo.k.example", Email: "ada@demo.k.example", Enabled: true}}

	aliases := w.postfixMaps()[postfixVirtualAliasKey]
	for _, want := range []string{
		"security@demo.k.example ada@demo.k.example, archive@example.net\n", // a person here, and somebody outside
		"postmaster@demo.k.example ada@demo.k.example\n",                    // the forward, not the contact
		"abuse@demo.k.example contact@example.net\n",                        // no forward: the contact
	} {
		if !strings.Contains(aliases, want) {
			t.Errorf("the alias map lacks %q:\n%s", want, aliases)
		}
	}
	if strings.Contains(aliases, "postmaster@demo.k.example contact@example.net") {
		t.Errorf("a role address with a forward kept the admin contact:\n%s", aliases)
	}
	if strings.Contains(aliases, "nobody@demo.k.example") {
		t.Errorf("a target on the cluster that is no person's was written:\n%s", aliases)
	}
}
