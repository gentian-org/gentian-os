/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignInAfterLink is the realm's required action that ends a link's flow
// signed in rather than on Keycloak's "account updated" page
// (kernel/extensions/keycloak-event-listener, SignInAfterLinkFactory). A
// link that names it works once.
const SignInAfterLink = "gentian-sign-in-after-link"

// Commission is an account a component asks for, for an address it vouches
// for.
type Commission struct {
	// Email is the address. It becomes the login and is recorded as
	// confirmed.
	Email string
	// ClientID and RedirectURI are the client the link is for and where it
	// lands, as for an invitation.
	ClientID, RedirectURI string
	// Lifespan is how long the link works. The realm never makes it longer
	// than its own lifespan for links an administrator issues.
	Lifespan time.Duration
}

// Commissioned is the account made, and its link.
type Commissioned struct {
	Person Person
	// Link sets the password and signs the person in, once.
	Link string
	// ExpiresAt is the link's expiry, seconds since the epoch.
	ExpiresAt int64
}

// CommissionAccount makes an account for an address a component vouches
// for, and the single-use link that sets its password.
//
// The address is the login and is recorded as confirmed: the component
// vouches for it, and the person is shown it on the link's page, not asked
// for it. The account has no password and is required to set one. The link
// is the action token an invitation mails, with two actions: set the
// password, then SignInAfterLink, which ends the flow signed in and makes
// the link one that works once.
//
// An address that has an account in the realm, as its address or its
// login, is ErrConflict and nothing is made. What the account holds in the
// tenant is not written here: the caller gives it the tenant's positions.
// A link that cannot be made takes the account away again, so a caller
// that is told of a failure can ask again.
func (c *Client) CommissionAccount(ctx context.Context, r Realm, req Commission) (Commissioned, error) {
	email := strings.TrimSpace(strings.ToLower(req.Email))
	if !looksLikeAddress(email) {
		return Commissioned{}, fmt.Errorf("not an address: %q", req.Email)
	}
	taken, err := c.addressTaken(ctx, r, email)
	if err != nil {
		return Commissioned{}, err
	}
	if taken {
		return Commissioned{}, fmt.Errorf("%w: an account with that address exists", ErrConflict)
	}
	resp, err := c.do(ctx, r, http.MethodPost, "/users", nil, map[string]any{
		"username":        email,
		"email":           email,
		"enabled":         true,
		"emailVerified":   true,
		"requiredActions": []string{"UPDATE_PASSWORD"},
	})
	if err != nil {
		return Commissioned{}, err
	}
	location := resp.Header.Get("Location")
	_ = resp.Body.Close()
	if err := statusError(resp.StatusCode, http.MethodPost, "/users", nil); err != nil {
		return Commissioned{}, err
	}
	id := location[strings.LastIndex(location, "/")+1:]
	if id == "" || !plainID(id) {
		return Commissioned{}, fmt.Errorf("keycloak created a user and named no id")
	}
	ctx = context.WithValue(ctx, madeKey{}, id)
	person := Person{ID: id, Username: email, Email: email, Enabled: true, Pending: true}

	body := map[string]any{"actions": []string{"UPDATE_PASSWORD", SignInAfterLink}}
	if req.Lifespan > 0 {
		body["lifespan"] = int(req.Lifespan / time.Second)
	}
	if req.ClientID != "" {
		body["clientId"] = req.ClientID
	}
	if req.RedirectURI != "" {
		body["redirectUri"] = req.RedirectURI
	}
	link, expires, err := c.activationLink(ctx, r, id, body)
	if err != nil {
		if rmErr := c.RemovePerson(ctx, r, id); rmErr != nil {
			return Commissioned{Person: person}, fmt.Errorf("made %s, but no link (%w), and the account could not be removed again: %v", email, err, rmErr)
		}
		return Commissioned{}, err
	}
	return Commissioned{Person: person, Link: link, ExpiresAt: expires}, nil
}

// addressTaken reports whether an account of the realm has the address, as
// its address or as its login.
func (c *Client) addressTaken(ctx context.Context, r Realm, email string) (bool, error) {
	for _, field := range []string{"email", "username"} {
		var raw []userRep
		q := url.Values{field: {email}, "exact": {"true"}, "briefRepresentation": {"true"}}
		if err := c.call(ctx, r, http.MethodGet, "/users", q, nil, &raw); err != nil {
			return false, err
		}
		for _, u := range raw {
			if strings.EqualFold(u.Email, email) || strings.EqualFold(u.Username, email) {
				return true, nil
			}
		}
	}
	return false, nil
}

// activationLink asks the realm's activation endpoint for a link.
func (c *Client) activationLink(ctx context.Context, r Realm, id string, body map[string]any) (string, int64, error) {
	rel := "/realms/" + url.PathEscape(r.name) + "/gentian-activation/users/" + url.PathEscape(id) + "/link"
	resp, err := c.doAt(ctx, r, http.MethodPost, rel, "/gentian-activation/users/{id}/link", nil, body)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := statusError(resp.StatusCode, http.MethodPost, "/gentian-activation/users/{id}/link", raw); err != nil {
		return "", 0, err
	}
	var out struct {
		Link      string `json:"link"`
		ExpiresAt int64  `json:"expiresAt"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Link == "" {
		return "", 0, fmt.Errorf("the realm answered no activation link")
	}
	return out.Link, out.ExpiresAt, nil
}
