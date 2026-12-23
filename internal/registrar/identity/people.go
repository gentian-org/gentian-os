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
	"strconv"
	"strings"
)

// The three things a tenant administrator has to be able to do, and the reads
// the screens that offer them need. Nothing here decides anything: each one is
// reached only from a route that has already asked OpenFGA about the caller.

// ErrOutOfScope is a person this realm token may not touch. A tenant that has
// its own realm is confined by the credential; a tenant that shares a realm
// shares it with every other tenant in it, and there the confinement is the
// tenant's own people (Scoped).
var ErrOutOfScope = errors.New("person is outside this scope")

// Subjects answers the accounts a realm token is confined to, by subject.
// Asked on every call rather than read once: who the tenant's people are
// changes with every invitation.
type Subjects func(ctx context.Context) (map[string]bool, error)

// Scoped confines a realm token to the accounts subjects answers.
//
// A tenant with its own realm needs no scope: the credential is the boundary.
// A tenant that shares a realm shares it with the platform's own
// administrators and with any other tenant in it, and there the only
// boundary left is who the tenant's people are, which the rights store says
// (the holders of its position user) -- so it is stated rather than assumed.
//
// A person is listed and read only when they are among them, and written to
// only then (guard). Creating a person is let through: an invited person is
// nobody's until the invitation gives them the tenant's position.
func (r Realm) Scoped(subjects Subjects) Realm {
	r.subjects = subjects
	return r
}

// within reports whether an account is inside this realm token's scope.
// An unanswered question is an error and never "everybody".
func (r Realm) within(ctx context.Context, id string) (bool, error) {
	if r.subjects == nil {
		return true, nil
	}
	// The account this very call made: an invitation mails the person it
	// has just created, before anybody could have given them the tenant's
	// position.
	if made, _ := ctx.Value(madeKey{}).(string); made != "" && made == id {
		return true, nil
	}
	in, err := r.subjects(ctx)
	if err != nil {
		return false, fmt.Errorf("%w: the tenant's people could not be read: %v", ErrScopeUnavailable, err)
	}
	return in[id], nil
}

// madeKey carries the id of the account a call has just created.
type madeKey struct{}

// ErrScopeUnavailable means a shared realm's scope could not be read. The
// call is refused, because answering would be answering for the whole realm.
var ErrScopeUnavailable = errors.New("the scope of this realm could not be determined")

// maxPeople bounds one answer. A realm's whole membership is not what a
// screen opens with, and a search is how somebody finds one person.
const maxPeople = 200

// Person is somebody in a realm, as the console shows them.
type Person struct {
	ID string `json:"id"`
	// Username is Keycloak's login name. The platform creates it from the
	// address, so for anybody invited through here the two are the same.
	Username string `json:"username"`
	Email    string `json:"email"`
	// Name is the display name, empty until the person sets it.
	Name string `json:"name,omitempty"`
	// FirstName and LastName are the two halves, for a form that edits them.
	FirstName string `json:"firstName,omitempty"`
	LastName  string `json:"lastName,omitempty"`
	Enabled   bool   `json:"enabled"`
	// TOTPConfigured reports an authenticator the person has enrolled;
	// TOTPRequired one they must enrol at their next sign-in. Filled only by
	// the call that reads one person.
	TOTPConfigured bool `json:"totpConfigured"`
	TOTPRequired   bool `json:"totpRequired"`
	// Pending reports somebody who has been invited and has not finished:
	// the address is unverified or a required action is outstanding.
	Pending bool `json:"pending"`
	// Mailbox is the address this person has a mailbox under on the cluster's
	// own mail server, empty when they have none there. Filled by the
	// registrar from what the cluster says about the tenant, not read from
	// the realm: it is what tells a screen that removing this person comes
	// with a question about their mail.
	Mailbox string `json:"mailbox,omitempty"`
	// Service reports a service identity (services.go): an account that is
	// nobody's and cannot sign in. Filled by the call that reads one person.
	Service bool `json:"service,omitempty"`
}

// configureTOTP is Keycloak's required action for enrolling an authenticator.
const configureTOTP = "CONFIGURE_TOTP"

// inviteEmailAttribute mirrors the delivery address on the person, for
// whoever reads Keycloak's own console; the email field is what Keycloak
// actually mails.
const inviteEmailAttribute = "gentian.inviteEmail"

// People lists a realm's people, optionally filtered by a search string that
// Keycloak matches against username, address and name.
func (c *Client) People(ctx context.Context, r Realm, search string, limit int) ([]Person, error) {
	if limit <= 0 || limit > maxPeople {
		limit = maxPeople
	}
	q := url.Values{
		"max":                 {strconv.Itoa(limit)},
		"briefRepresentation": {"true"},
	}
	if search != "" {
		q.Set("search", search)
	}
	var raw []userRep
	err := c.call(ctx, r, http.MethodGet, "/users", q, nil, &raw)
	if err != nil {
		return nil, err
	}
	var in map[string]bool
	if r.subjects != nil {
		if in, err = r.subjects(ctx); err != nil {
			return nil, fmt.Errorf("%w: the tenant's people could not be read: %v", ErrScopeUnavailable, err)
		}
	}
	people := make([]Person, 0, len(raw))
	for _, u := range raw {
		// In a shared realm, only the tenant's own people.
		if r.subjects != nil && !in[u.ID] {
			continue
		}
		person := u.person()
		if err := c.notInvitedIfSignedInThrough(ctx, r, &person); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	sort.Slice(people, func(i, j int) bool { return people[i].Username < people[j].Username })
	return people, nil
}

// UserCount answers how many enabled accounts a realm holds, as Keycloak
// counts them. It is a number and nothing about anybody: no name leaves the
// realm to produce it.
func (c *Client) UserCount(ctx context.Context, r Realm) (int, error) {
	var n int
	if err := c.call(ctx, r, http.MethodGet, "/users/count", url.Values{"enabled": {"true"}}, nil, &n); err != nil {
		return 0, err
	}
	return n, nil
}

// Person reads one person.
func (c *Client) Person(ctx context.Context, r Realm, id string) (Person, error) {
	if !plainID(id) {
		return Person{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	// A person of a shared realm who is not this tenant's is not found
	// here: saying "outside your scope" would say that they exist.
	if in, err := r.within(ctx, id); err != nil {
		return Person{}, err
	} else if !in {
		return Person{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var u userRep
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id), nil, nil, &u); err != nil {
		return Person{}, err
	}
	p := u.person()
	if err := c.notInvitedIfSignedInThrough(ctx, r, &p); err != nil {
		return Person{}, err
	}
	p.Service = u.service()
	p.TOTPRequired = containsString(u.RequiredActions, configureTOTP)
	var creds []struct {
		Type string `json:"type"`
	}
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil, nil, &creds); err != nil {
		return Person{}, err
	}
	for _, cr := range creds {
		if cr.Type == "otp" {
			p.TOTPConfigured = true
		}
	}
	return p, nil
}

// ZoneLanding is where the realm's own zone client says a person should land.
//
// Read off the client rather than derived. The zone's domain is a custom one,
// or the kernel domain for the user tenant of a single-tenancy cluster, or the
// tenant's subdomain of it,
// and the composition already resolved which -- a second derivation here would
// be a second answer, and the one that disagreed would produce a redirect
// Keycloak refuses with "Invalid parameter: redirect_uri" on a page that says
// nothing about a list.
//
// Empty when the client has no rootUrl, which is what a realm composed before
// this looks like. An invitation then carries no redirect, which is the old
// behavior rather than a failure.
func (c *Client) ZoneLanding(ctx context.Context, r Realm, clientID string) string {
	var found []struct {
		ClientID string `json:"clientId"`
		RootURL  string `json:"rootUrl"`
		BaseURL  string `json:"baseUrl"`
	}
	q := url.Values{"clientId": {clientID}}
	if err := c.call(ctx, r, http.MethodGet, "/clients", q, nil, &found); err != nil {
		return ""
	}
	for _, f := range found {
		if f.ClientID != clientID {
			continue
		}
		base := f.RootURL
		if base == "" {
			base = f.BaseURL
		}
		if base == "" {
			return ""
		}
		// The list carries the root with its trailing slash; rootUrl is
		// conventionally written without one, and a redirect that differs from
		// the permitted URI by that slash is refused.
		return strings.TrimSuffix(base, "/") + "/"
	}
	return ""
}

// Invitation is what the caller asked for.
type Invitation struct {
	// Email is where the invitation goes, and later a password reset: the
	// address Keycloak mails. When Username is empty it is also the login.
	Email string
	// Username is the login, <local>@<tenant domain>, when it is not the
	// mailing address -- a workspace address the person does not yet read
	// mail at. The caller composes it; this package only checks its shape.
	Username string
	// FirstName and LastName are what the realm greets them with.
	FirstName, LastName string
	// RequireTOTP makes enrolling an authenticator part of accepting.
	RequireTOTP bool
	// RedirectURI is where the link lands once they have set a password, and
	// ClientID is the client that link is for -- Keycloak refuses an
	// action-token email that names neither.
	RedirectURI string
	ClientID    string
}

// Invite creates a person and sends them the link that lets them set a
// password.
//
// Created disabled-until-verified rather than with a password: the platform
// never holds one, and an invitation that carried a password would have to be
// transported somewhere. Keycloak's action token does the same job with a
// link that expires.
//
// Not idempotent, deliberately. A second invitation for an address that
// already exists is ErrConflict rather than a silent re-send, because the two
// have different answers: re-sending is a separate act against a person who
// is already there, and quietly doing it would make "invite" mean two things.
func (c *Client) Invite(ctx context.Context, r Realm, inv Invitation) (Person, error) {
	email := strings.TrimSpace(strings.ToLower(inv.Email))
	if !looksLikeAddress(email) {
		return Person{}, fmt.Errorf("not an address: %q", inv.Email)
	}
	username := strings.TrimSpace(strings.ToLower(inv.Username))
	if username == "" {
		username = email
	}
	if !looksLikeAddress(username) {
		return Person{}, fmt.Errorf("not an address: %q", inv.Username)
	}
	// What the person holds is not written here: the caller gives them the
	// tenant's positions once the account exists, and an account that holds
	// none may sign in and enter nothing.
	body := map[string]any{
		"username":      username,
		"email":         email,
		"firstName":     strings.TrimSpace(inv.FirstName),
		"lastName":      strings.TrimSpace(inv.LastName),
		"enabled":       true,
		"emailVerified": false,
	}
	if username != email {
		body["attributes"] = map[string][]string{inviteEmailAttribute: {email}}
	}
	resp, err := c.do(ctx, r, http.MethodPost, "/users", nil, body)
	if err != nil {
		return Person{}, err
	}
	location := resp.Header.Get("Location")
	_ = resp.Body.Close()
	if err := statusError(resp.StatusCode, http.MethodPost, "/users", nil); err != nil {
		return Person{}, err
	}
	id := location[strings.LastIndex(location, "/")+1:]
	if id == "" || !plainID(id) {
		return Person{}, fmt.Errorf("keycloak created a user and named no id")
	}

	ctx = context.WithValue(ctx, madeKey{}, id)

	// VERIFY_EMAIL proves the address reaches them, UPDATE_PASSWORD is what
	// they came to do. Both in one link, so an invitation is one mail.
	q := url.Values{}
	if inv.ClientID != "" {
		q.Set("client_id", inv.ClientID)
	}
	if inv.RedirectURI != "" {
		q.Set("redirect_uri", inv.RedirectURI)
	}
	actions := []string{"VERIFY_EMAIL", "UPDATE_PASSWORD"}
	if inv.RequireTOTP {
		actions = append(actions, configureTOTP)
	}
	if err := c.call(ctx, r, http.MethodPut,
		"/users/"+url.PathEscape(id)+"/execute-actions-email", q, actions, nil); err != nil {
		// The person exists and the mail did not go. Say exactly that: the
		// repair is to re-send, not to invite again, and an error that hid
		// the creation would send somebody to the wrong one.
		return Person{ID: id, Username: username, Email: email, Enabled: true, Pending: true},
			fmt.Errorf("invited %s but the mail was not sent: %w", username, err)
	}
	return Person{ID: id, Username: username, Email: email, Enabled: true, Pending: true,
		FirstName: strings.TrimSpace(inv.FirstName), LastName: strings.TrimSpace(inv.LastName),
		TOTPRequired: inv.RequireTOTP}, nil
}

// SendPasswordReset mails somebody a link that lets them set a new password.
//
// The administrator-initiated half, and the only half that belongs here. A
// person who has locked themselves out has no token, so there is no caller for
// OpenFGA to answer about and an endpoint for them would be an unauthenticated
// write into Keycloak -- which is the invariant this whole package exists to
// keep. Self-service reset is Keycloak's own login page, which sends the same
// mail and holds no credential of ours.
//
// What needs us is the case where an address no longer reaches them and an
// administrator has to act: that has a caller, it is checked, and it is
// recorded.
//
// The same action token as an invitation, with UPDATE_PASSWORD alone: the
// address was verified when they joined, and asking them to verify it again
// would be a second thing to explain.
func (c *Client) SendPasswordReset(ctx context.Context, r Realm, userID, clientID, redirectURI string) error {
	if !plainID(userID) {
		return fmt.Errorf("%w: user %q", ErrNotFound, userID)
	}
	q := url.Values{}
	if clientID != "" {
		q.Set("client_id", clientID)
	}
	if redirectURI != "" {
		q.Set("redirect_uri", redirectURI)
	}
	return c.call(ctx, r, http.MethodPut,
		"/users/"+url.PathEscape(userID)+"/execute-actions-email", q,
		[]string{"UPDATE_PASSWORD"}, nil)
}

// PersonUpdate names what to change; a nil field is left as it is.
type PersonUpdate struct {
	FirstName *string
	LastName  *string
	Enabled   *bool
	// Email is the delivery address: where a reset or a two-factor link goes.
	Email *string
}

// UpdatePerson changes a person's names, delivery address or whether they
// may sign in.
//
// Read-modify-write of the user, because Keycloak's user update replaces the
// attributes it is sent: a partial body would drop the ones it did not name.
func (c *Client) UpdatePerson(ctx context.Context, r Realm, id string, u PersonUpdate) (Person, error) {
	if !plainID(id) {
		return Person{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var cur map[string]any
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id), nil, nil, &cur); err != nil {
		return Person{}, err
	}
	if cur == nil {
		return Person{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	if u.FirstName != nil {
		cur["firstName"] = strings.TrimSpace(*u.FirstName)
	}
	if u.LastName != nil {
		cur["lastName"] = strings.TrimSpace(*u.LastName)
	}
	if u.Enabled != nil {
		cur["enabled"] = *u.Enabled
	}
	if u.Email != nil {
		email := strings.TrimSpace(strings.ToLower(*u.Email))
		if !looksLikeAddress(email) {
			return Person{}, fmt.Errorf("not an address: %q", *u.Email)
		}
		cur["email"] = email
		attrs, _ := cur["attributes"].(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
		}
		if username, _ := cur["username"].(string); username != email {
			attrs[inviteEmailAttribute] = []string{email}
		} else {
			delete(attrs, inviteEmailAttribute)
		}
		cur["attributes"] = attrs
	}
	if err := c.call(ctx, r, http.MethodPut, "/users/"+url.PathEscape(id), nil, cur, nil); err != nil {
		return Person{}, err
	}
	return c.Person(ctx, r, id)
}

// RemovePerson deletes somebody from the realm.
func (c *Client) RemovePerson(ctx context.Context, r Realm, id string) error {
	if !plainID(id) {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	return c.call(ctx, r, http.MethodDelete, "/users/"+url.PathEscape(id), nil, nil, nil)
}

// RequireTOTP makes a person enrol an authenticator at their next sign-in,
// and when mail is asked for, sends them the link to do it now.
func (c *Client) RequireTOTP(ctx context.Context, r Realm, id string, mail bool, clientID, redirectURI string) error {
	if !plainID(id) {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	if err := c.setRequiredAction(ctx, r, id, configureTOTP, true); err != nil {
		return err
	}
	if !mail {
		return nil
	}
	q := url.Values{}
	if clientID != "" {
		q.Set("client_id", clientID)
	}
	if redirectURI != "" {
		q.Set("redirect_uri", redirectURI)
	}
	return c.call(ctx, r, http.MethodPut,
		"/users/"+url.PathEscape(id)+"/execute-actions-email", q, []string{configureTOTP}, nil)
}

// RemoveTOTP deletes every authenticator a person enrolled and drops the
// requirement, for somebody who lost their device.
func (c *Client) RemoveTOTP(ctx context.Context, r Realm, id string) error {
	if !plainID(id) {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var creds []struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil, nil, &creds); err != nil {
		return err
	}
	for _, cr := range creds {
		if cr.Type != "otp" || !plainID(cr.ID) {
			continue
		}
		if err := c.call(ctx, r, http.MethodDelete,
			"/users/"+url.PathEscape(id)+"/credentials/"+url.PathEscape(cr.ID), nil, nil, nil); err != nil {
			return err
		}
	}
	return c.setRequiredAction(ctx, r, id, configureTOTP, false)
}

// setRequiredAction adds or removes one required action, keeping the others.
func (c *Client) setRequiredAction(ctx context.Context, r Realm, id, action string, on bool) error {
	var cur map[string]any
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id), nil, nil, &cur); err != nil {
		return err
	}
	if cur == nil {
		return fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var actions []string
	if raw, ok := cur["requiredActions"].([]any); ok {
		for _, a := range raw {
			if s, ok := a.(string); ok && s != action {
				actions = append(actions, s)
			}
		}
	}
	if on {
		actions = append(actions, action)
	}
	if actions == nil {
		actions = []string{}
	}
	cur["requiredActions"] = actions
	return c.call(ctx, r, http.MethodPut, "/users/"+url.PathEscape(id), nil, cur, nil)
}

// Activation is how an account was handed over: mailed to an address, or a
// link to show the person who asked, once.
type Activation struct {
	Mailed bool   `json:"mailed"`
	Email  string `json:"email,omitempty"`
	Link   string `json:"link,omitempty"`
	// ExpiresAt is the link's expiry, seconds since the epoch.
	ExpiresAt int64 `json:"expiresAt,omitempty"`
	// Actions are what the link asks the person to do.
	Actions []string `json:"actions"`
	// MailError says why a link meant for Email was not mailed: what the
	// realm answered, without an address or a link in it.
	MailError string `json:"mailError,omitempty"`
}

// FindUser finds one person by exact username.
func (c *Client) FindUser(ctx context.Context, r Realm, username string) (Person, error) {
	var raw []userRep
	q := url.Values{"username": {username}, "exact": {"true"}, "briefRepresentation": {"true"}}
	if err := c.call(ctx, r, http.MethodGet, "/users", q, nil, &raw); err != nil {
		return Person{}, err
	}
	for _, u := range raw {
		if strings.EqualFold(u.Username, username) {
			p := u.person()
			if err := c.notInvitedIfSignedInThrough(ctx, r, &p); err != nil {
				return Person{}, err
			}
			return p, nil
		}
	}
	return Person{}, fmt.Errorf("%w: user %q", ErrNotFound, username)
}

// What a reason passed on to a caller must not carry: an address, which is a
// person's, and a link, which is a way in.
var (
	addressLike = regexp.MustCompile(`[^\s<>()\[\],;:"']+@[^\s<>()\[\],;:"']+`)
	linkLike    = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://\S+`)
)

// mailFailureLimit bounds the reason: it is shown in a console and kept in a
// record, and a server's answer can be a page.
const mailFailureLimit = 240

// mailFailure is why Keycloak did not send a mail, in its own words: the
// status and the message of the failed call, on one line, bounded, with
// anything that looks like an address or a link taken out.
func mailFailure(err error) string {
	reason := err.Error()
	// "keycloak PUT /users/<id>/...: HTTP 500: <message>": the method and
	// the path say nothing a reader of the reason can use.
	if i := strings.Index(reason, "HTTP "); i >= 0 && strings.HasPrefix(reason, "keycloak ") {
		reason = reason[i:]
	}
	reason = linkLike.ReplaceAllString(reason, "<link>")
	reason = addressLike.ReplaceAllString(reason, "<address>")
	reason = strings.Join(strings.Fields(reason), " ")
	if runes := []rune(reason); len(runes) > mailFailureLimit {
		reason = string(runes[:mailFailureLimit]) + "…"
	}
	return reason
}

type mailOnlyKey struct{}

// WithMailOnly marks ctx as an activation nobody is waiting for: the link is
// mailed or it is not issued. ActivateAccount otherwise answers a link it
// could not mail, for whoever asked to show once; with nobody there to show
// it to, a link that exists is a link somebody has to keep, so none is made.
func WithMailOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, mailOnlyKey{}, true)
}

func mailOnly(ctx context.Context) bool {
	only, _ := ctx.Value(mailOnlyKey{}).(bool)
	return only
}

type shownOnlyKey struct{}

// WithShownOnly marks ctx as an activation whose link is shown and never
// mailed, whatever address the account has: one whose address is its login
// in a realm that delivers nothing there, where a mailed link would reach
// nobody. With no address given it is the link that comes back; with one,
// it is refused, since giving the account that address is what mailing
// would take.
func WithShownOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, shownOnlyKey{}, true)
}

func shownOnly(ctx context.Context) bool {
	only, _ := ctx.Value(shownOnlyKey{}).(bool)
	return only
}

// IsShownOnly reports a context marked by WithShownOnly.
func IsShownOnly(ctx context.Context) bool { return shownOnly(ctx) }

// ActivateAccount hands an account to its holder through a single-use,
// expiring link: set a password, and enrol a second factor when one is
// required and not yet enrolled.
//
// The platform's practice for every person it invites, now for administrators
// too. Mailed when an address is given now, which becomes the account's
// recovery address; with none given, returned for whoever asked to show
// once, and nothing is mailed -- not to the address the account already has
// either, which may be the one that never received the last link. Either way
// nobody but the holder ever knows the password. Issuing it again is how an
// administrator who lost access gets it back: a new link, not a lookup.
func (c *Client) ActivateAccount(ctx context.Context, r Realm, id, email string, requireMFA bool, clientID, redirectURI string) (Activation, error) {
	if !plainID(id) {
		return Activation{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var creds []struct {
		Type string `json:"type"`
	}
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil, nil, &creds); err != nil {
		return Activation{}, err
	}
	hasOTP := false
	for _, cr := range creds {
		hasOTP = hasOTP || cr.Type == "otp"
	}
	actions := []string{"UPDATE_PASSWORD"}
	if requireMFA && !hasOTP {
		actions = append(actions, configureTOTP)
	}

	var cur map[string]any
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id), nil, nil, &cur); err != nil {
		return Activation{}, err
	}
	if cur == nil {
		return Activation{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email != "" && shownOnly(ctx) {
		return Activation{}, fmt.Errorf("this account's link is shown, not mailed: no address is given to it")
	}
	if email != "" {
		if !looksLikeAddress(email) {
			return Activation{}, fmt.Errorf("not an address: %q", email)
		}
		cur["email"] = email
		attrs, _ := cur["attributes"].(map[string]any)
		if attrs == nil {
			attrs = map[string]any{}
		}
		attrs[inviteEmailAttribute] = []string{email}
		cur["attributes"] = attrs
	}
	// The steps stay required whatever happens to the link, so a session
	// opened some other way cannot skip them.
	required := map[string]bool{}
	if raw, ok := cur["requiredActions"].([]any); ok {
		for _, a := range raw {
			if s, ok := a.(string); ok {
				required[s] = true
			}
		}
	}
	for _, a := range actions {
		required[a] = true
	}
	list := make([]string, 0, len(required))
	for a := range required {
		list = append(list, a)
	}
	sort.Strings(list)
	cur["requiredActions"] = list
	if err := c.call(ctx, r, http.MethodPut, "/users/"+url.PathEscape(id), nil, cur, nil); err != nil {
		return Activation{}, err
	}

	// Only an address given now is mailed to. The account's own address is
	// left as it is.
	mailTo := email
	q := url.Values{}
	if clientID != "" {
		q.Set("client_id", clientID)
	}
	if redirectURI != "" {
		q.Set("redirect_uri", redirectURI)
	}
	// Mailed when the realm can send mail; shown otherwise. With an external
	// relay the credential arrives through the console, so a fresh cluster --
	// a tunnel one always -- has no mail server yet, and refusing the
	// activation over that would leave the administrator with no way in. The
	// address stays on the account for later resets either way.
	mailError := ""
	if mailTo != "" {
		// VERIFY_EMAIL rides in the mailed link only. Following a link that
		// arrived at the address is what proves the address, and Keycloak
		// (26.8 on) records that only when the link names the action; before,
		// any such link did. It adds no step: the link itself satisfies it.
		// It is not put on the account or in a link that is shown instead,
		// because nothing has reached the address then.
		mailed := append([]string{"VERIFY_EMAIL"}, actions...)
		err := c.call(ctx, r, http.MethodPut, "/users/"+url.PathEscape(id)+"/execute-actions-email", q, mailed, nil)
		if err == nil {
			return Activation{Mailed: true, Email: mailTo, Actions: actions}, nil
		}
		// A link names a client, and a realm that does not have it yet could
		// not issue one to show either. That is no mail failure: the caller
		// waits for the client.
		if errors.Is(err, ErrNoSuchClient) {
			return Activation{}, err
		}
		// What Keycloak answered, and not a guess at it: a realm with no
		// relay and a relay that refuses the login are repaired in different
		// places.
		mailError = mailFailure(err)
		c.log.WarnContext(ctx, "keycloak could not send the activation mail",
			"request_id", RequestIDFrom(ctx), "realm", r.name, "reason", mailError)
	}

	// Nobody is there to be shown a link: none is made. The address stays on
	// the account, as above.
	if mailOnly(ctx) {
		if mailError == "" {
			mailError = "no address was given to mail"
		}
		return Activation{Email: mailTo, Actions: actions, MailError: mailError}, nil
	}

	body := map[string]any{"actions": actions}
	if clientID != "" {
		body["clientId"] = clientID
	}
	if redirectURI != "" {
		body["redirectUri"] = redirectURI
	}
	link, expires, err := c.activationLink(ctx, r, id, body)
	if err != nil {
		return Activation{}, err
	}
	return Activation{Link: link, ExpiresAt: expires, Actions: actions, Email: mailTo, MailError: mailError}, nil
}

// ErrHasPassword refuses to show a link for an account whose holder has
// already set a password.
var ErrHasPassword = errors.New("the account already has a password")

// ShowInvitationLink is the invitation for a realm that cannot mail it: the
// same single-use, expiring link, returned to the administrator who invited
// the person, to hand over themselves.
//
// Only for somebody who has not set a password yet. Once they have, a link
// shown to an administrator would let the administrator choose the password
// of an account that is in use, which a mailed link never does.
func (c *Client) ShowInvitationLink(ctx context.Context, r Realm, id string, requireMFA bool, clientID, redirectURI string) (Activation, error) {
	if !plainID(id) {
		return Activation{}, fmt.Errorf("%w: user %q", ErrNotFound, id)
	}
	var creds []struct {
		Type string `json:"type"`
	}
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(id)+"/credentials", nil, nil, &creds); err != nil {
		return Activation{}, err
	}
	for _, cr := range creds {
		if cr.Type == "password" {
			return Activation{}, ErrHasPassword
		}
	}
	return c.ActivateAccount(WithShownOnly(ctx), r, id, "", requireMFA, clientID, redirectURI)
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// userRep is the part of Keycloak's representation this reads.
type userRep struct {
	ID              string   `json:"id"`
	Username        string   `json:"username"`
	Email           string   `json:"email"`
	FirstName       string   `json:"firstName"`
	LastName        string   `json:"lastName"`
	Enabled         bool     `json:"enabled"`
	EmailVerified   bool     `json:"emailVerified"`
	RequiredActions []string `json:"requiredActions"`
	// Attributes are read where the representation is not brief: the
	// account's kind (services.go) is one.
	Attributes map[string][]string `json:"attributes,omitempty"`
}

func (u userRep) person() Person {
	name := strings.TrimSpace(u.FirstName + " " + u.LastName)
	return Person{
		ID:        u.ID,
		Username:  u.Username,
		Email:     u.Email,
		Name:      name,
		FirstName: u.FirstName,
		LastName:  u.LastName,
		Enabled:   u.Enabled,
		// Pending is somebody who has not finished accepting: an unverified
		// address, or a password not yet set. A two-factor requirement added
		// later to a person who signs in already is not "pending".
		Pending:      !u.EmailVerified || containsString(u.RequiredActions, "UPDATE_PASSWORD"),
		TOTPRequired: containsString(u.RequiredActions, configureTOTP),
	}
}

// notInvitedIfSignedInThrough clears Pending on a person whose account a
// sign-in provider made: somebody who arrived from another realm, the
// cluster's administrators included, was never invited, and has neither a
// password of their own nor, always, an address the realm counts as
// verified. A link the registrar made for a profile's component to vouch for
// the person (vouching.go) is not a way they came in and does not count.
// Only a pending person is asked about, so a list costs one call for each of
// those and none for anybody else.
func (c *Client) notInvitedIfSignedInThrough(ctx context.Context, r Realm, p *Person) error {
	if !p.Pending {
		return nil
	}
	var links []federatedIdentityRep
	if err := c.call(ctx, r, http.MethodGet, "/users/"+url.PathEscape(p.ID)+"/federated-identity", nil, nil, &links); err != nil {
		return err
	}
	for _, l := range links {
		if !strings.HasPrefix(l.IdentityProvider, vouchingAliasPrefix) {
			p.Pending = false
			return nil
		}
	}
	return nil
}

// plainID rejects anything that is not a Keycloak id, before it reaches a
// URL. Keycloak's ids are UUIDs; what matters here is that nothing with a
// path separator or a query character can travel in a path segment.
func plainID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// LooksLikeAddress is the shape check an address passes before it is put on
// an account, for a caller that keeps one to use later.
func LooksLikeAddress(s string) bool { return looksLikeAddress(s) }

// looksLikeAddress is a shape check and not a validation: whether the address
// exists is settled by the invitation arriving, which is the only test that
// means anything.
func looksLikeAddress(s string) bool {
	at := strings.IndexByte(s, '@')
	if at <= 0 || at == len(s)-1 || strings.Count(s, "@") != 1 {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n/?#") {
		return false
	}
	return strings.Contains(s[at+1:], ".")
}
