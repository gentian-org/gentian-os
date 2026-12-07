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
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// Service identities.
//
// A service identity is an account of the realm that is nobody's: an agent
// graph that runs for the tenant itself, with nobody present, acts as it.
// What it may use is what its positions give it, as for anybody, and the
// tenant's administrator gives them. It cannot sign in. It has no password,
// no address, no second factor and no device password, and guard refuses
// every write that would give it one, or a link to an identity provider
// people sign in with. Its tokens come only from a component that vouches
// for it, by exchange, once the administrator linked it to that component.
//
// The account carries the mark AccountKindAttribute = ServiceKind, written
// when it is made and never afterwards: guard refuses a write that adds the
// mark to a person's account or takes it off a service identity's.

// AccountKindAttribute is the attribute that marks an account's kind. The
// realm's user profile declares it, viewed and edited by administrators of
// the realm only; the registrar writes it once, at creation.
const AccountKindAttribute = "gentianAccount"

// ServiceKind is the mark's value for a service identity.
const ServiceKind = "service"

// servicePrefix starts a service identity's login. A person's login is an
// address or a name at the tenant's login domain, so it always holds an
// "@", and this one never does.
const servicePrefix = "service-"

// serviceName is the part after the prefix: a DNS label.
var serviceName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,40}[a-z0-9])?$`)

// ErrNotService is an account that is not a service identity, where only
// one may be named.
var ErrNotService = errors.New("this account is a person's, not a service identity")

// ServiceIdentity is a service identity as a console lists it.
type ServiceIdentity struct {
	ID string `json:"id"`
	// Name is what the administrator named it; the login is service-<name>.
	Name        string `json:"name"`
	Username    string `json:"username"`
	DisplayName string `json:"displayName,omitempty"`
	Enabled     bool   `json:"enabled"`
}

// ServiceLogin is the login of the service identity of that name.
func ServiceLogin(name string) string { return servicePrefix + name }

// CreateServiceIdentity makes a service identity: an account with the mark,
// no address, no password and nothing required of it. What it holds in the
// tenant is not written here: the caller gives it the tenant's positions.
// A name that is taken is ErrConflict.
func (c *Client) CreateServiceIdentity(ctx context.Context, r Realm, name, displayName string) (ServiceIdentity, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !serviceName.MatchString(name) {
		return ServiceIdentity{}, fmt.Errorf("a service identity's name is lower-case letters, digits and dashes: %q", name)
	}
	displayName = strings.TrimSpace(displayName)
	if len(displayName) > 255 {
		return ServiceIdentity{}, fmt.Errorf("a display name is at most 255 characters")
	}
	login := ServiceLogin(name)
	body := map[string]any{
		"username":      login,
		"firstName":     displayName,
		"enabled":       true,
		"emailVerified": false,
		"attributes":    map[string][]string{AccountKindAttribute: {ServiceKind}},
	}
	resp, err := c.do(ctx, r, http.MethodPost, "/users", nil, body)
	if err != nil {
		return ServiceIdentity{}, err
	}
	location := resp.Header.Get("Location")
	_ = resp.Body.Close()
	if err := statusError(resp.StatusCode, http.MethodPost, "/users", nil); err != nil {
		return ServiceIdentity{}, err
	}
	id := location[strings.LastIndex(location, "/")+1:]
	if id == "" || !plainID(id) {
		return ServiceIdentity{}, fmt.Errorf("keycloak created a user and named no id")
	}
	return ServiceIdentity{ID: id, Name: name, Username: login, DisplayName: displayName, Enabled: true}, nil
}

// IsServiceIdentity answers whether an account carries the mark.
// ErrNotFound is an account the realm does not have.
func (c *Client) IsServiceIdentity(ctx context.Context, r Realm, id string) (bool, error) {
	if !plainID(id) {
		return false, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var u userRep
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id), nil, nil, &u); err != nil {
		return false, err
	}
	return u.service(), nil
}

// ServiceIdentities lists the realm's service identities, of the tenant
// alone in a realm several tenants share.
func (c *Client) ServiceIdentities(ctx context.Context, r Realm) ([]ServiceIdentity, error) {
	q := url.Values{
		"q":                   {AccountKindAttribute + ":" + ServiceKind},
		"max":                 {fmt.Sprint(maxPeople)},
		"briefRepresentation": {"false"},
	}
	var raw []userRep
	if err := c.call(ctx, r, http.MethodGet, "/users", q, nil, &raw); err != nil {
		return nil, err
	}
	var in map[string]bool
	if r.subjects != nil {
		var err error
		if in, err = r.subjects(ctx); err != nil {
			return nil, fmt.Errorf("%w: the tenant's people could not be read: %v", ErrScopeUnavailable, err)
		}
	}
	out := []ServiceIdentity{}
	for _, u := range raw {
		// The search matches on the attribute; the mark is checked again,
		// so that nothing else Keycloak finds is listed as one.
		if !u.service() || (r.subjects != nil && !in[u.ID]) {
			continue
		}
		out = append(out, ServiceIdentity{
			ID: u.ID, Name: strings.TrimPrefix(u.Username, servicePrefix), Username: u.Username,
			DisplayName: strings.TrimSpace(u.FirstName), Enabled: u.Enabled,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// service reads the mark.
func (u userRep) service() bool {
	for _, v := range u.Attributes[AccountKindAttribute] {
		if v == ServiceKind {
			return true
		}
	}
	return false
}
