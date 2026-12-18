/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package custodian

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	neturl "net/url"
	"strings"
	"time"
)

// EndpointValidator probes a credential against its target before it is stored.
//
// This is the service's justification. A form that tests a token against its
// endpoint turns a class of latent failure — "tenant provisioning stalled, the
// path exists, the password was pasted with a trailing newline" — into a red
// field, minutes after the mistake rather than hours.
//
// It covers the same types as the installer's shell validators plus the ones
// shell cannot reach. Where both implement a type they must agree; the shell
// set is deliberately tiny so that overlap stays small.
type EndpointValidator struct {
	HTTP *http.Client

	// Relay resolves the SMTP relay endpoint. Nil means smtp validation cannot
	// run, and says so rather than passing.
	Relay RelayResolver

	// KernelDomain is the domain DNS-01 challenges are answered for. Empty
	// means cloudflare-dns validation cannot run, and says so rather than
	// passing: a token that reaches Cloudflare but not this cluster's zone
	// would satisfy a check that only asked "is this a valid token".
	KernelDomain string
}

// NewEndpointValidator builds a validator with a bounded timeout, so an
// unreachable endpoint fails the form rather than hanging the request.
func NewEndpointValidator() *EndpointValidator {
	return &EndpointValidator{HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// RelayResolver reports the upstream SMTP relay this cluster sends through.
//
// The smtp-relay requirement carries a username and a password and no endpoint,
// because the endpoint is not a credential: it is on the Cluster claim, next to
// the mail mode that decides whether a relay is used at all. Asking the person
// entering a password to also retype the host would invite them to enter a
// different one from the one Postfix actually dials, and the validation would
// then pass against a server nothing uses.
type RelayResolver func(ctx context.Context) (host, port string, err error)

// relayKey carries a relay named in the request that sets the credential.
type relayKey struct{}

type namedRelay struct{ host, port string }

// WithRelay names the relay the smtp check dials, in place of the claim's:
// the request that stores the credential also sets the relay endpoint, which
// the claim does not have yet. The relay checked is the one the caller then
// writes to the claim, so the check is still against what Postfix will dial.
func WithRelay(ctx context.Context, host, port string) context.Context {
	return context.WithValue(ctx, relayKey{}, namedRelay{host: host, port: port})
}

// Validate dispatches on spec.validate.type.
//
// An unknown type is an ERROR, not a pass. Silently accepting a credential the
// catalog asked to have checked is the failure this exists to prevent.
//
// host is spec.validate.host — the endpoint to probe, when the requirement
// declares one. It is not a submitted field: the declared schema for these
// types is username/password (or token), and asking the operator to also
// retype the registry or repository address would invite them to enter one
// that disagrees with what the requirement actually points at. A requirement
// with a validator that needs a host and none declared cannot be checked, and
// says so rather than skipping the probe.
func (v *EndpointValidator) Validate(ctx context.Context, kind, host string, fields map[string]string) error {
	switch kind {
	case "", "noop":
		return nil
	case "oci-registry":
		return v.basicAuthProbe(ctx, host, "/v2/", fields["username"], fields["password"], "username", "password")
	case "git-https":
		repo := strings.TrimSuffix(host, ".git")
		return v.basicAuthProbe(ctx, repo, ".git/info/refs?service=git-upload-pack",
			fields["username"], fields["token"], "username", "token")
	case "oidc-discovery":
		return v.bearerProbe(ctx, host, fields["api-token"], "api-token")
	case "smtp":
		return v.smtpProbe(ctx, fields)
	case "cloudflare-dns":
		return v.cloudflareZoneProbe(ctx, fields["api-token"])
	case "tsig-secret":
		return tsigSecretShape(fields["tsig-secret"])
	case "infomaniak-dns":
		return v.infomaniakZoneProbe(ctx, fields["api-token"])
	default:
		return fmt.Errorf("unknown validator type %q", kind)
	}
}

// ErrNoEndpoint is "there is nothing to probe", which is a gap in the
// requirement's declaration and not a fact about the credential.
//
// It has to be distinguishable, because validation runs before the write and a
// failure refuses it. Refusing to STORE a credential because it could not be
// CHECKED is the wrong way round: the credential is still needed, the
// declaration is what is incomplete, and blocking the write blocks whatever
// was waiting on the credential. The deployments token could not be set at
// all for exactly this reason -- its catalog entry asks for a git-https
// probe and names no host.
var ErrNoEndpoint = errors.New("no endpoint to probe")

func (v *EndpointValidator) basicAuthProbe(ctx context.Context, base, suffix, user, pass, userField, passField string) error {
	if base == "" {
		return fmt.Errorf("%w: the requirement declares no host or url", ErrNoEndpoint)
	}
	url := strings.TrimSuffix(base, "/") + suffix
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	// Only send credentials when there are some: an empty password makes a
	// public endpoint answer 401, reporting a good source as a bad credential.
	if pass != "" {
		req.SetBasicAuth(user, pass)
	}
	return v.classify(url, req, userField, passField)
}

func (v *EndpointValidator) bearerProbe(ctx context.Context, url, token, tokenField string) error {
	if url == "" {
		return fmt.Errorf("%w: the requirement declares no url", ErrNoEndpoint)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return v.classify(url, req, tokenField)
}

// classify separates UNREACHABLE from REJECTED, because they need different
// fixes and an operator shown the wrong one looks in the wrong place.
//
// rejectedFields names which declared fields a REJECTED verdict is attributed
// to. Basic auth's 401 does not say which half of a username/password pair
// was wrong, so every field passed here is marked suspect — honester than
// guessing one and leaving the other looking cleared when it might not be.
// UNREACHABLE and 404 are never attributed: they are endpoint problems, not a
// claim about what the operator typed.
func (v *EndpointValidator) classify(url string, req *http.Request, rejectedFields ...string) error {
	resp, err := v.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("%s is unreachable: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		msg := fmt.Sprintf("%s rejected the credential (HTTP %d)", url, resp.StatusCode)
		errs := make(FieldErrors, len(rejectedFields))
		for i, f := range rejectedFields {
			errs[i] = FieldError{Field: f, Message: msg}
		}
		return errs
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%s returned 404 — a private resource also 404s when the credential cannot see it", url)
	default:
		return fmt.Errorf("%s returned an unexpected HTTP %d", url, resp.StatusCode)
	}
}

// smtpProbe authenticates against the relay the cluster is configured to use.
//
// This used to refuse outright — "not reachable over HTTP", which is true of
// the HTTP client and not of the process. The consequence was that smtp-relay
// could not be stored at all: handleSet validates before writing, so a
// validator that always errors makes the credential unsettable, and the only
// documented way to supply it returned 422 forever. A validator that cannot
// run must not be the reason a credential cannot exist.
//
// Mirrors the shell validator: STARTTLS, then AUTH, and success is the server
// accepting the credentials. Implicit TLS on 465 is handled too, because a
// relay on that port never offers STARTTLS and would otherwise read as one
// that refused to secure the connection.
func (v *EndpointValidator) smtpProbe(ctx context.Context, fields map[string]string) error {
	user := fields["relay_username"]
	pass := fields["relay_password"]
	if user == "" || pass == "" {
		return fmt.Errorf("relay_username and relay_password are both required")
	}
	var host, port string
	var err error
	if named, ok := ctx.Value(relayKey{}).(namedRelay); ok {
		host, port = named.host, named.port
	} else {
		if v.Relay == nil {
			return fmt.Errorf("cannot check these credentials: this cluster's relay endpoint is unknown")
		}
		host, port, err = v.Relay(ctx)
		if err != nil {
			return fmt.Errorf("cannot check these credentials: %w", err)
		}
	}
	if host == "" {
		return fmt.Errorf("cannot check these credentials: no relay host is set on the Cluster claim " +
			"(spec.mail.host). Name the relay with the credentials, or set it first; otherwise they " +
			"would be checked against nothing")
	}
	if port == "" {
		port = "587"
	}
	addr := net.JoinHostPort(host, port)

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var conn net.Conn
	if port == "465" {
		// Implicit TLS. No STARTTLS is offered on this port.
		// tls.Dialer, not tls.DialWithDialer: the latter takes no context, so
		// this branch ignored cancellation while the STARTTLS branch below
		// honored it. The dialer's own timeout still applies.
		td := &tls.Dialer{NetDialer: dialer, Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		conn, err = td.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("%s is unreachable: %w", addr, err)
	}
	defer func() { _ = conn.Close() }()

	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return fmt.Errorf("%s did not answer as an SMTP server: %w", addr, err)
	}
	defer func() { _ = client.Quit() }()

	if port != "465" {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			// Refused rather than downgraded: AUTH on a cleartext connection
			// puts the password on the wire, and a validator is not the place
			// to decide that is acceptable.
			return fmt.Errorf("%s does not offer STARTTLS; refusing to send credentials in the clear", addr)
		}
		if err := client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("STARTTLS with %s failed: %w", addr, err)
		}
	}

	// PLAIN first, LOGIN second: most relays take PLAIN, and the ones that
	// insist on LOGIN — which the shell validator uses — refuse PLAIN with a
	// 504 rather than treating it as a bad password.
	if err := client.Auth(smtp.PlainAuth("", user, pass, host)); err != nil {
		if lerr := client.Auth(loginAuth{user: user, pass: pass, host: host}); lerr != nil {
			// AUTH's rejection does not say which half of the pair was wrong,
			// same as an HTTP basic-auth 401 — both fields are marked suspect.
			msg := fmt.Sprintf("%s rejected these credentials: %v", addr, err)
			return FieldErrors{
				{Field: "relay_username", Message: msg},
				{Field: "relay_password", Message: msg},
			}
		}
	}
	return nil
}

// loginAuth implements the AUTH LOGIN exchange, which Go's net/smtp does not
// ship. Some relays offer only this one.
type loginAuth struct{ user, pass, host string }

func (a loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS {
		return "", nil, fmt.Errorf("refusing AUTH LOGIN on an unencrypted connection")
	}
	return "LOGIN", nil, nil
}

func (a loginAuth) Next(fromServer []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch strings.ToLower(strings.TrimSpace(string(fromServer))) {
	case "username:":
		return []byte(a.user), nil
	case "password:":
		return []byte(a.pass), nil
	default:
		return nil, fmt.Errorf("unexpected AUTH LOGIN challenge %q", string(fromServer))
	}
}

// tsigSecretMinBytes is the shortest key accepted: 128 bits, below which an
// HMAC key is weaker than any algorithm it would be used with.
const tsigSecretMinBytes = 16

// tsigSecretShape checks that a TSIG secret is what a nameserver prints for
// one: standard base64 of a key at least tsigSecretMinBytes long.
//
// The shape and nothing more, the same check the installer makes
// (validate_tsig_secret in scripts/lib/validators.sh). It catches a key name
// pasted where the key belongs and a secret cut short in copying; whether the
// nameserver accepts the key is not asked here.
func tsigSecretShape(secret string) error {
	if secret == "" {
		return fmt.Errorf("the tsig-secret is empty")
	}
	key, err := base64.StdEncoding.DecodeString(secret)
	if err != nil {
		return fmt.Errorf("the tsig-secret is not base64: a TSIG key is entered as the nameserver prints it, not as its name")
	}
	if len(key) < tsigSecretMinBytes {
		return fmt.Errorf("the tsig-secret decodes to %d bytes; a TSIG key is at least %d", len(key), tsigSecretMinBytes)
	}
	return nil
}

// cloudflareZoneProbe checks that the token can reach the zone DNS-01 has to
// write into, which is a different question from whether the token is valid.
//
// A token can authenticate to Cloudflare and still carry no rights on this
// cluster's zone — scoped to another account, or to zones that do not include
// this one. Accepting it would move the failure to the first certificate
// renewal, where it appears as an ACME timeout with no mention of a credential.
//
// The zone list is matched by suffix because the kernel domain is routinely a
// subdomain of the zone: a cluster on cluster.example.com is served by the
// example.com zone, and asking Cloudflare for a zone named after the full
// domain would find nothing and report a working token as broken.
func (v *EndpointValidator) cloudflareZoneProbe(ctx context.Context, token string) error {
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("api-token is required")
	}
	if v.KernelDomain == "" {
		return fmt.Errorf("cannot check the token: this cluster's kernel domain is not known to the custodian")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://api.cloudflare.com/client/v4/zones?per_page=50", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(token))
	req.Header.Set("Accept", "application/json")

	resp, err := v.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("could not reach the Cloudflare API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("the Cloudflare API rejected the api-token (HTTP %d)", resp.StatusCode)
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("the Cloudflare API answered HTTP %d listing zones", resp.StatusCode)
	}

	var payload struct {
		Success bool `json:"success"`
		Result  []struct {
			Name string `json:"name"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return fmt.Errorf("could not read the Cloudflare zone list: %w", err)
	}
	if !payload.Success {
		return fmt.Errorf("the Cloudflare API reported the zone listing as unsuccessful")
	}

	domain := strings.ToLower(strings.TrimSuffix(v.KernelDomain, "."))
	for _, zone := range payload.Result {
		zoneName := strings.ToLower(strings.TrimSuffix(zone.Name, "."))
		if zoneName == "" {
			continue
		}
		if domain == zoneName || strings.HasSuffix(domain, "."+zoneName) {
			return nil
		}
	}
	// The zone names are not repeated back: the operator is being told their
	// token is scoped elsewhere, and listing another account's zones in a
	// validation error would disclose them to whoever pasted the token.
	return fmt.Errorf("the api-token reaches Cloudflare but carries no zone covering %s (%d zone(s) visible to it)",
		domain, len(payload.Result))
}

// infomaniakZoneProbe checks that the token sees the zone the kernel domain
// lies in: the question cert-manager's Infomaniak webhook asks before every
// challenge (GET /2/zones/<name>/exists, scope dns:read), walked up the labels
// because the kernel domain is routinely a subdomain of the zone.
//
// The API answers in one envelope, {"result", "data", "error": {"code",
// "description"}}: a name that is no zone is the error object_not_found, and
// anything else it refuses (a missing scope) is the same for every name, so
// the walk stops there and says what the API said.
func (v *EndpointValidator) infomaniakZoneProbe(ctx context.Context, token string) error {
	token = strings.TrimSpace(token)
	if token == "" {
		return fmt.Errorf("api-token is required")
	}
	if v.KernelDomain == "" {
		return fmt.Errorf("cannot check the token: this cluster's kernel domain is not known to the custodian")
	}

	domain := strings.ToLower(strings.TrimSuffix(v.KernelDomain, "."))
	for candidate := domain; strings.Contains(candidate, "."); {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"https://api.infomaniak.com/2/zones/"+neturl.PathEscape(candidate)+"/exists", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")

		resp, err := v.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("could not reach the Infomaniak API: %w", err)
		}
		var payload struct {
			Result string `json:"result"`
			Data   bool   `json:"data"`
			Error  struct {
				Code        string `json:"code"`
				Description string `json:"description"`
			} `json:"error"`
		}
		decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload)
		_ = resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("the Infomaniak API rejected the api-token (HTTP %d)", resp.StatusCode)
		}
		if decodeErr != nil {
			return fmt.Errorf("could not read the Infomaniak API's answer (HTTP %d): %w", resp.StatusCode, decodeErr)
		}
		switch {
		case payload.Result == "success" && payload.Data:
			return nil
		case payload.Result == "success" || payload.Error.Code == "object_not_found":
			// Not a zone of this account; the parent may be.
		default:
			return fmt.Errorf("the Infomaniak API refused the api-token (HTTP %d %s: %s); it needs the scopes domain:read, dns:read and dns:write",
				resp.StatusCode, payload.Error.Code, payload.Error.Description)
		}

		// Two labels left: the next strip would be a public suffix.
		if strings.Count(candidate, ".") < 2 {
			break
		}
		candidate = candidate[strings.Index(candidate, ".")+1:]
	}
	return fmt.Errorf("the api-token reaches Infomaniak but no zone of its account covers %s", domain)
}
