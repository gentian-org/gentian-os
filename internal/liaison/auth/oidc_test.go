/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/liaison/auth"
)

const (
	own  = "liaison"
	edge = "gentian-edge"
)

func verifiers(t *testing.T, is *directortest.Issuer) (page, desktop *auth.OIDC) {
	t.Helper()
	vs, err := auth.NewOIDC(is.URL+"/realms/tenant-demo", "", nil, own, edge)
	if err != nil {
		t.Fatal(err)
	}
	return vs[0], vs[1]
}

func TestThePersonATokenNames(t *testing.T) {
	is := directortest.NewIssuer(t, "tenant-demo")
	page, desktop := verifiers(t, is)
	person, err := page.Verify(context.Background(), is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own}))
	if err != nil || person != "ada" {
		t.Fatalf("own audience: %q, %v", person, err)
	}
	person, err = desktop.Verify(context.Background(), is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: edge}))
	if err != nil || person != "ada" {
		t.Fatalf("edge audience: %q, %v", person, err)
	}
	if is.Served != 1 {
		t.Fatalf("the two audiences fetched the key set %d times; they share one cache", is.Served)
	}
}

func TestATokenThatDoesNotNameAPersonHereIsRefused(t *testing.T) {
	is := directortest.NewIssuer(t, "tenant-demo", "tenant-other")
	page, desktop := verifiers(t, is)
	for name, c := range map[string]struct {
		v     *auth.OIDC
		token string
	}{
		"made out to the edge, at the page":  {page, is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: edge})},
		"made out to the page, at the edge":  {desktop, is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own})},
		"of another realm of the provider":   {page, is.Token(t, directortest.Claims{Realm: "tenant-other", Subject: "ada", Audience: own})},
		"of another provider":                {page, is.Token(t, directortest.Claims{Issuer: "https://elsewhere.example/realms/tenant-demo", Subject: "ada", Audience: own})},
		"signed with a key nobody publishes": {page, is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own, Key: directortest.OtherKey(t)})},
		"expired":                            {page, is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own, Expiry: time.Now().Add(-time.Hour)})},
		"an ID token":                        {page, is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own, Type: "ID"})},
		"not a token":                        {page, "a.b.c"},
	} {
		if person, err := c.v.Verify(context.Background(), c.token); err == nil {
			t.Errorf("%s: accepted as %q", name, person)
		}
	}
}

func TestTheIssuerMustBeARealmsAddress(t *testing.T) {
	for _, issuer := range []string{"https://id.example", "https://id.example/realms/", "https://id.example/realms/a/b"} {
		if _, err := auth.NewOIDC(issuer, "", nil, own); err == nil {
			t.Errorf("%s: accepted", issuer)
		}
	}
	if _, err := auth.NewOIDC("https://id.example/realms/tenant-demo", "", nil); err == nil {
		t.Error("no audience: accepted")
	}
}

// The keys are fetched where the liaison is told they are; the issuer a
// token must name stays the public one.
func TestTheKeysAreFetchedAtTheirOwnAddress(t *testing.T) {
	is := directortest.NewIssuer(t, "tenant-demo")
	public := "https://id.example/realms/tenant-demo"
	vs, err := auth.NewOIDC(public, is.URL, nil, own)
	if err != nil {
		t.Fatal(err)
	}
	good := is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own, Issuer: public})
	if person, err := vs[0].Verify(context.Background(), good); err != nil || person == "" {
		t.Fatalf("a token of the public issuer: %q, %v", person, err)
	}
	other := is.Token(t, directortest.Claims{Realm: "tenant-demo", Subject: "ada", Audience: own})
	if _, err := vs[0].Verify(context.Background(), other); err == nil {
		t.Error("a token naming the address the keys came from was accepted")
	}
}
