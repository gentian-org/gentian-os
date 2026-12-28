/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package liaison

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A person signs in at an outside service by OAuth 2.0 authorization code
// with PKCE (RFC 7636). The service's authorization server is found by its
// metadata (RFC 8414, or OpenID Connect discovery where the server publishes
// only that), and the liaison registers itself there as a client
// when a person connects (RFC 7591): a public client, which holds no secret
// of its own unless the server hands it one. A server that registers no
// clients is signed in at as a client somebody registered there by hand,
// whose id and secret the liaison is configured with.
//
// Where such a client is a public one made for it, people sign in by device
// code (RFC 8628): the liaison asks the server for a code, the person
// confirms it at the server, and the liaison asks the token endpoint until
// they have. No secret takes part, and nothing comes back by redirect.

// Authority is what an authorization server says of itself, as far as the
// liaison asks.
type Authority struct {
	Issuer        string `json:"issuer"`
	Authorization string `json:"authorization_endpoint"`
	Token         string `json:"token_endpoint"`
	Registration  string `json:"registration_endpoint"`
	Revocation    string `json:"revocation_endpoint"`
	// Device is where a code is asked for a person to confirm (RFC 8628);
	// empty where the server offers none.
	Device string `json:"device_authorization_endpoint"`
	// Methods are the ways a client shows its secret at the token endpoint;
	// empty where the server does not say.
	Methods []string `json:"token_endpoint_auth_methods_supported"`
}

// Client is the liaison as an authorization server knows it.
type Client struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret,omitempty"`
	// Configured marks a client registered by hand: its secret is the
	// liaison's configuration, and is not kept with a person's connection.
	Configured bool `json:"configured,omitempty"`
	// Device marks a public client people sign in as by device code.
	Device bool `json:"device,omitempty"`
	// SecretInBody: the secret goes in the request's form
	// (client_secret_post), not in its Authorization header.
	SecretInBody bool `json:"secret_in_body,omitempty"`
}

// As is client as it signs in at server. A server that says how it takes a
// secret is shown it that way; one that does not is shown a configured
// client's secret in the form, which is where servers that register no
// clients read it, and a registered client's in the header (RFC 6749 §2.3.1).
func (c Client) As(server Authority) Client {
	basic, post := false, false
	for _, m := range server.Methods {
		basic = basic || m == "client_secret_basic"
		post = post || m == "client_secret_post"
	}
	c.SecretInBody = (post && !basic) || (len(server.Methods) == 0 && c.Configured)
	return c
}

// authenticate puts client's secret, where it has one, on a request to its
// authorization server.
func (c Client) authenticate(req *http.Request, form url.Values) {
	if c.Secret == "" {
		return
	}
	if c.SecretInBody {
		form.Set("client_secret", c.Secret)
		return
	}
	req.SetBasicAuth(url.QueryEscape(c.ID), url.QueryEscape(c.Secret))
}

// Grant is what a token endpoint answers.
type Grant struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

// ErrGrantRefused is a token endpoint saying no to what it was shown: the
// person has to sign in again.
var ErrGrantRefused = errors.New("the service refused the credential")

// OAuth speaks to authorization servers.
type OAuth struct {
	// HTTP follows no redirect: an endpoint answers where it was named.
	HTTP *http.Client
}

// NewOAuth returns an OAuth with a client that waits fifteen seconds.
func NewOAuth(client *http.Client) *OAuth {
	if client == nil {
		client = &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &OAuth{HTTP: client}
}

// secure reports whether address is an https address with a host and
// nothing that hides one.
func secure(address string) bool {
	u, err := url.Parse(address)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// Discover reads the metadata of the authorization server at issuer. Every
// endpoint it names has to be https, and the two the sign-in needs have to
// be there.
func (o *OAuth) Discover(ctx context.Context, issuer string) (Authority, error) {
	var server Authority
	if !secure(issuer) {
		return server, fmt.Errorf("the authorization server %q is not an https address", issuer)
	}
	u, _ := url.Parse(issuer)
	path := strings.TrimRight(u.Path, "/")
	// RFC 8414 §3: the well-known segment goes between the host and the
	// issuer's path. A server that publishes no such document may publish
	// OpenID Connect discovery, which names the same endpoints and puts the
	// segment after the issuer's path (OpenID Connect Discovery 1.0 §4).
	addresses := []string{
		u.Scheme + "://" + u.Host + "/.well-known/oauth-authorization-server" + path,
		u.Scheme + "://" + u.Host + path + "/.well-known/openid-configuration",
	}
	var err error
	for _, address := range addresses {
		var found bool
		if server, found, err = o.metadata(ctx, address); err != nil || found {
			break
		}
		err = errors.New("the authorization server publishes no metadata: neither RFC 8414's nor OpenID Connect discovery")
	}
	if err != nil {
		return Authority{}, err
	}
	if !secure(server.Authorization) || !secure(server.Token) {
		return server, errors.New("the authorization server names no https endpoints for sign-in and tokens")
	}
	for _, optional := range []*string{&server.Registration, &server.Revocation, &server.Device} {
		if *optional != "" && !secure(*optional) {
			*optional = ""
		}
	}
	return server, nil
}

// metadata reads one metadata document. found is false where the server has
// none at that address.
func (o *OAuth) metadata(ctx context.Context, address string) (server Authority, found bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return server, false, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return server, false, fmt.Errorf("the authorization server could not be asked: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return server, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return server, false, fmt.Errorf("the authorization server answered %d for its metadata", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&server); err != nil {
		return server, false, fmt.Errorf("the authorization server's metadata could not be read: %w", err)
	}
	return server, true, nil
}

// ErrNoClient is a server the liaison cannot sign anybody in at: it registers
// no clients, and the liaison is configured with none for it.
var ErrNoClient = errors.New("the authorization server registers no clients, and none is configured for it")

// Register makes the liaison a client of server, with the one address a
// sign-in comes back to.
func (o *OAuth) Register(ctx context.Context, server Authority, name, redirect string) (Client, error) {
	var client Client
	if server.Registration == "" {
		return client, ErrNoClient
	}
	body, _ := json.Marshal(map[string]any{
		"client_name":                name,
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.Registration, strings.NewReader(string(body)))
	if err != nil {
		return client, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return client, fmt.Errorf("the authorization server could not be asked: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return client, fmt.Errorf("the authorization server answered %d to the registration", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&client); err != nil || client.ID == "" {
		return client, errors.New("the authorization server's registration could not be read")
	}
	return client, nil
}

// Verifier is a fresh PKCE code verifier, and Challenge what is sent of it.
func Verifier() string { return random(32) }

// Challenge is the S256 challenge of a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func random(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// AuthorizeURL is where the person is sent to sign in. resource is the tool
// server the credential is for (RFC 8707), and empty for a service that is
// not one: no resource is named then. parameters are what the service asks
// for beside, and never replace one of the sign-in's own.
func AuthorizeURL(server Authority, client Client, redirect, state, verifier, resource string, scopes []string, parameters map[string]string) string {
	q := url.Values{}
	for name, value := range parameters {
		q.Set(name, value)
	}
	for name, value := range map[string]string{
		"response_type":         "code",
		"client_id":             client.ID,
		"redirect_uri":          redirect,
		"state":                 state,
		"code_challenge":        Challenge(verifier),
		"code_challenge_method": "S256",
	} {
		q.Set(name, value)
	}
	q.Del("resource")
	if resource != "" {
		q.Set("resource", resource)
	}
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	separator := "?"
	if strings.Contains(server.Authorization, "?") {
		separator = "&"
	}
	return server.Authorization + separator + q.Encode()
}

// token posts form to the token endpoint as client.
func (o *OAuth) token(ctx context.Context, endpoint string, client Client, form url.Values) (Grant, error) {
	var grant Grant
	if !secure(endpoint) {
		return grant, errors.New("the token endpoint is not an https address")
	}
	form.Set("client_id", client.ID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return grant, err
	}
	client.authenticate(req, form)
	req.Body = io.NopCloser(strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return grant, fmt.Errorf("the service could not be asked for a token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized {
		return grant, ErrGrantRefused
	}
	if resp.StatusCode != http.StatusOK {
		return grant, fmt.Errorf("the service answered %d for a token", resp.StatusCode)
	}
	var answer struct {
		Grant
		// Error is a refusal: some services answer one with 200.
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return grant, errors.New("the service's token answer could not be read")
	}
	if answer.Error != "" {
		return grant, ErrGrantRefused
	}
	if answer.AccessToken == "" {
		return grant, errors.New("the service's token answer could not be read")
	}
	return answer.Grant, nil
}

// DeviceCode is a code a person confirms at the service (RFC 8628 §3.2).
type DeviceCode struct {
	// Device is what the liaison asks the token endpoint with, and tells
	// nobody.
	Device string `json:"device_code"`
	// User is the code the person enters, and At the address they enter it
	// at.
	User string `json:"user_code"`
	At   string `json:"verification_uri"`
	// ExpiresIn is how long the code holds, and Interval how long to wait
	// between two questions, both in seconds.
	ExpiresIn int64 `json:"expires_in"`
	Interval  int64 `json:"interval"`
}

// ErrNoDeviceCodes is a server that hands out no device codes.
var ErrNoDeviceCodes = errors.New("the authorization server offers no sign-in by device code")

// AskDeviceCode asks server for a code a person confirms there.
func (o *OAuth) AskDeviceCode(ctx context.Context, server Authority, client Client, resource string, scopes []string) (DeviceCode, error) {
	var code DeviceCode
	if server.Device == "" {
		return code, ErrNoDeviceCodes
	}
	form := resourced(url.Values{"client_id": {client.ID}}, resource)
	if len(scopes) > 0 {
		form.Set("scope", strings.Join(scopes, " "))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.Device, strings.NewReader(form.Encode()))
	if err != nil {
		return code, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return code, fmt.Errorf("the authorization server could not be asked: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return code, fmt.Errorf("the authorization server answered %d to the request for a device code", resp.StatusCode)
	}
	var answer struct {
		DeviceCode
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return code, errors.New("the authorization server's device code could not be read")
	}
	if answer.Error != "" {
		return code, fmt.Errorf("the authorization server hands this client no device code: %s", printable(answer.Error))
	}
	code = answer.DeviceCode
	// The person is sent to the address: it has to be the server's own kind.
	if code.Device == "" || code.User == "" || !secure(code.At) || code.ExpiresIn <= 0 {
		return code, errors.New("the authorization server's device code could not be read")
	}
	if code.Interval <= 0 {
		code.Interval = 5 // RFC 8628 §3.2
	}
	return code, nil
}

// printable is an error code a server named, as far as it is one (RFC 6749
// §5.2), cut to a length a page shows.
func printable(code string) string {
	out := []rune{}
	for _, r := range code {
		if r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && len(out) < 64 {
			out = append(out, r)
		}
	}
	return string(out)
}

// What a token endpoint says of a device code nobody has a grant for yet.
var (
	// ErrPending: the person has not confirmed the code yet.
	ErrPending = errors.New("the person has not confirmed the code yet")
	// ErrSlowDown: as ErrPending, and the liaison waits longer between two
	// questions from now on.
	ErrSlowDown = errors.New("the service asks to be asked less often")
	// ErrDeclined: the person said no at the service.
	ErrDeclined = errors.New("the person declined at the service")
)

// Redeem asks the token endpoint for the grant of a device code. Until the
// person has confirmed it, the answer is ErrPending or ErrSlowDown; where
// they declined, ErrDeclined; and ErrGrantRefused for a code that ran out
// or that the server turns down for another reason.
func (o *OAuth) Redeem(ctx context.Context, endpoint string, client Client, device, resource string) (Grant, error) {
	var grant Grant
	if !secure(endpoint) {
		return grant, errors.New("the token endpoint is not an https address")
	}
	form := resourced(url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {device},
		"client_id":   {client.ID},
	}, resource)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return grant, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return grant, fmt.Errorf("the service could not be asked for a token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// A server says "not yet" with 400 (RFC 8628 §3.5); some say it with 200.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnauthorized {
		return grant, fmt.Errorf("the service answered %d for a token", resp.StatusCode)
	}
	var answer struct {
		Grant
		Error string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return grant, errors.New("the service's token answer could not be read")
	}
	switch answer.Error {
	case "":
	case "authorization_pending":
		return grant, ErrPending
	case "slow_down":
		return grant, ErrSlowDown
	case "access_denied":
		return grant, ErrDeclined
	default:
		return grant, ErrGrantRefused
	}
	if resp.StatusCode != http.StatusOK || answer.AccessToken == "" {
		return grant, errors.New("the service's token answer could not be read")
	}
	return answer.Grant, nil
}

// Exchange turns the code a sign-in came back with into a grant.
func (o *OAuth) Exchange(ctx context.Context, endpoint string, client Client, code, verifier, redirect, resource string) (Grant, error) {
	return o.token(ctx, endpoint, client, resourced(url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirect},
	}, resource))
}

// Refresh asks for a new access token with the lasting one.
func (o *OAuth) Refresh(ctx context.Context, endpoint string, client Client, refresh, resource string) (Grant, error) {
	return o.token(ctx, endpoint, client, resourced(url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
	}, resource))
}

// resourced is form with the resource the credential is for, where there is
// one.
func resourced(form url.Values, resource string) url.Values {
	if resource != "" {
		form.Set("resource", resource)
	}
	return form
}

// Revoke tells the service the lasting credential is given up (RFC 7009).
// A service that names no endpoint for it is not told.
func (o *OAuth) Revoke(ctx context.Context, endpoint string, client Client, token string) error {
	if endpoint == "" || token == "" {
		return nil
	}
	if !secure(endpoint) {
		return errors.New("the revocation endpoint is not an https address")
	}
	form := url.Values{"token": {token}, "client_id": {client.ID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	client.authenticate(req, form)
	req.Body = io.NopCloser(strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := o.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the service answered %d to the revocation", resp.StatusCode)
	}
	return nil
}
