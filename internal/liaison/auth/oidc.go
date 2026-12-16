/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package auth says which person a token names, with the platform's verifier
// (internal/director/authn): signature, issuer, audience, lifetime and token
// type are checked there, as for every other service.
package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gentian-org/gentian-os/internal/director/authn"
)

// OIDC verifies tokens of one realm, made out to one audience.
type OIDC struct {
	verifier *authn.Verifier
	realm    string
	audience string
}

// NewOIDC returns the verifiers for issuer's tokens, one per audience, sharing
// one key cache. The issuer is the realm's full address,
// <base>/realms/<realm>; a token of another realm of the same provider is
// refused. keysBase is the provider's base address where its keys are
// fetched, for a provider reached at another address than the one its tokens
// name; empty is the issuer's own. A nil client is one that waits ten seconds
// and follows no redirect.
func NewOIDC(issuer, keysBase string, client *http.Client, audiences ...string) ([]*OIDC, error) {
	base, realm, ok := strings.Cut(strings.TrimRight(issuer, "/"), "/realms/")
	if !ok || base == "" || realm == "" || strings.Contains(realm, "/") {
		return nil, errors.New("the issuer is not a realm's address, <base>/realms/<realm>")
	}
	if len(audiences) == 0 {
		return nil, errors.New("no audience to hold tokens against")
	}
	if client == nil {
		client = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	v, err := authn.NewVerifier(authn.Config{IssuerBase: base, JWKSBase: keysBase, Audience: audiences[0], HTTPClient: client})
	if err != nil {
		return nil, err
	}
	out := make([]*OIDC, len(audiences))
	for i, audience := range audiences {
		if audience == "" {
			return nil, errors.New("an audience is empty")
		}
		out[i] = &OIDC{verifier: v, realm: realm, audience: audience}
	}
	return out, nil
}

// Verify returns the person a token names.
func (o *OIDC) Verify(ctx context.Context, token string) (string, error) {
	id, err := o.verifier.VerifyFor(ctx, token, o.audience)
	if err != nil {
		return "", err
	}
	if id.Realm != o.realm {
		return "", errors.New("the token is of another realm")
	}
	return id.Subject, nil
}
