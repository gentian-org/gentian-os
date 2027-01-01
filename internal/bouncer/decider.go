/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package bouncer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/gentian-org/gentian-os/internal/audit"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	"github.com/gentian-org/gentian-os/internal/director/authz"
)

// Verifier checks a token against the platform's issuer.
type Verifier interface {
	// Verify checks an access token.
	Verify(ctx context.Context, raw string) (*authn.Identity, error)
	// VerifyFor checks an access token made out to the named audience.
	VerifyFor(ctx context.Context, raw, audience string) (*authn.Identity, error)
	// VerifyIDToken checks an ID token issued to the named client.
	VerifyIDToken(ctx context.Context, raw, client string) (*authn.Identity, error)
}

// Store is the part of the authorization store L2 needs: a decision, and the
// changelog that says when a decision may have changed.
type Store interface {
	Check(ctx context.Context, requestID, user, relation, object string) (bool, error)
	Changes(ctx context.Context, objectType, token string) ([]authz.Change, string, error)
}

// Request is what the Gateway tells the bouncer about a request.
//
// The session's cookies are the OAuth2 filter's: it encrypts them, and it
// alone decides whether they are a session. Who is asking is never taken
// from Cookie; what this service is given to decide on is what that filter
// made of them. The header is here for one purpose, which is to pass it on
// without the session's cookies in it (Route.SessionCookies).
type Request struct {
	ID            string
	Host          string
	Path          string
	Authorization string
	// IDToken is the value of HeaderIDToken.
	IDToken string
	// Cookie is the Cookie header as it arrived, never read for identity.
	Cookie string
	// Method and FetchMode (HeaderFetchMode) say whether the request is a
	// page the person opened. They decide only how a refusal is answered.
	Method    string
	FetchMode string
	// Source is the address the request came from, as the Gateway saw it.
	// It only counts failed device passwords.
	Source string
}

// Decision is the bouncer's answer.
type Decision struct {
	Allow bool
	// Status is the HTTP status to answer with when not allowed.
	Status int
	Reason string
	// Headers are set on the request to the backend, overriding what the
	// client sent; RemoveHeaders are stripped.
	Headers       map[string]string
	RemoveHeaders []string
	// Browser is true when a refusal will be read by a person rather than by
	// a program: an oidc route, where the caller followed a link. It decides
	// whether the denial carries a page or the bare status.
	Browser bool
	// Redirect makes this decision a 302 to that location instead of a
	// refusal with a body: the old sign-out path, and a refusal on a route
	// that sends refused browsers home (Route.DeniedRedirect). The request
	// is answered here and never reaches a backend.
	Redirect string
	// Challenge is the WWW-Authenticate header of a 401 on a route that
	// takes a token: what a program needs to find where to get one.
	Challenge string
	// PasswordChallenge is a second WWW-Authenticate header, on a 401 at a
	// door whose realm takes device passwords: what has a calendar or
	// contact program ask for a username and a password.
	PasswordChallenge string
	// SetCookies go out with a redirect as Set-Cookie headers: the edge's
	// cookies of an ended session, cleared, and RestartCookie.
	SetCookies []string

	// What the audit record names, set where it is known: the verified
	// subject, the store question, and whether a cached allow answered.
	subject, relation, object string
	cached                    bool
	// restart is a sign-in restarted for an ended session.
	restart bool
	// client is the client a token on a bearer route was issued to.
	client string
	// cause is why the session was not accepted, as a word (authn.Refusal),
	// and late how long ago its token expired, when that is the cause.
	cause string
	late  time.Duration
}

type identity struct {
	subject, realm, session, email, name string
}

// Decider answers L2.
type Decider struct {
	verify Verifier
	store  Store
	cache  *cache
	log    *slog.Logger
	now    func() time.Time

	exchange *exchangeCache
	devices  *devices

	mu    sync.RWMutex
	table *Table
}

// Options configure a Decider.
type Options struct {
	Verifier Verifier
	Store    Store
	Table    *Table
	// CacheTTL bounds a cached allow; eviction on the changelog is what
	// normally retires one.
	CacheTTL time.Duration
	Logger   *slog.Logger
	Now      func() time.Time
	// Exchanger obtains the app-bound token of a route that asks for one.
	// Without it such a route is refused: there is nothing to hand its
	// backend in place of the session's token.
	Exchanger Exchanger
	// Devices checks a device password presented at a door. Without it a
	// door takes tokens only.
	Devices DeviceRealm
}

// New returns a Decider.
func New(o Options) *Decider {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.CacheTTL <= 0 {
		o.CacheTTL = 5 * time.Minute
	}
	return &Decider{
		verify: o.Verifier, store: o.Store, cache: newCache(o.CacheTTL, o.Now), log: o.Logger, now: o.Now, table: o.Table,
		exchange: newExchangeCache(o.Exchanger, o.Now),
		devices:  newDevices(o.Devices, o.Now),
	}
}

// SetTable replaces the route table.
func (d *Decider) SetTable(t *Table) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.table = t
}

// Table returns the current route table.
func (d *Decider) Table() *Table {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.table
}

// TableHandler answers with the hash of the route table this process decides
// by (Table.Hash), and nothing else about it. The operator asks each replica
// before it says a component is ready: a table written is not a table loaded,
// and a host this process does not know yet is refused.
func (d *Decider) TableHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		hash := ""
		if t := d.Table(); t != nil {
			hash = t.Hash
		}
		_, _ = io.WriteString(w, hash)
	})
}

// Evict forgets every cached decision: the changelog moved.
func (d *Decider) Evict() int { return d.cache.evictAll() }

// LogoutPath is where the Gateway's OAuth2 filter ends a session: it drops
// the host's cookies and sends the browser to the realm's end-session
// endpoint with the session's ID token as the hint, so the realm ends its
// session too without asking, and returns to the host's front page. The
// filter answers it itself; a request to it never arrives here.
const LogoutPath = "/oauth2/logout"

// SignOutPath is the older name for signing out, kept as a redirect.
//
// It was answered here in full while the Gateway's own logout cleared the
// edge's cookies and nothing else: this service read the ID token from its
// cookie and sent the browser to the realm with it. The Gateway does all of
// that now, and the cookie is encrypted, so the path is only an alias. The
// consoles still navigate to it, and a link that worked yesterday should not
// be a 404 from a backend today.
const SignOutPath = "/oauth2/sign-out"

// HeaderFetchMode is the browser's own word for what a request is for. Only
// "navigate", a page the person opened, can follow a redirect to sign in.
const HeaderFetchMode = "sec-fetch-mode"

// RestartCookie marks a sign-in this service restarted on this host, for as
// long as restartWindow. A page that comes back with it and still no session
// is not sent round again: something other than an ended session is wrong,
// and a second round would be the first of a loop.
const RestartCookie = "gentian-edge-restart"

const restartWindow = 2 * time.Minute

// Identity headers the backend receives. The gateway strips whatever the
// client sent under these names by overriding them, so the app may trust
// one at all.
const (
	HeaderSubject = "x-gentian-subject"
	HeaderRealm   = "x-gentian-realm"
	HeaderSession = "x-gentian-session"
	HeaderEmail   = "x-gentian-email"
	HeaderName    = "x-gentian-name"
)

// HeaderIDToken is where the Gateway's OAuth2 filter puts the session's ID
// token on a route that keeps the caller's own Authorization header.
//
// The filter owns the header: it removes whatever the client sent under this
// name before it does anything else, and sets it only from a session it has
// just validated or just refreshed. It is for this service alone and is
// removed from every request that goes on to a backend.
const HeaderIDToken = "x-gentian-id-token"

// IdentityHeaders are every header of the front door's own: the five a
// backend is told the caller by, and the one the session's ID token travels
// to this service in.
//
// One list, because a route that asks this service nothing has nobody to
// overwrite them: whatever stands on such a route -- the publishing proxy of
// a tenant's DMZ, the sign-in route that takes no session -- removes exactly
// these, and reads them from here. A header added to the block above and not
// to this list fails a test (TestIdentityHeadersAreAllOfThem).
func IdentityHeaders() []string {
	return []string{HeaderSubject, HeaderRealm, HeaderSession, HeaderEmail, HeaderName, HeaderIDToken}
}

// Decide answers whether the request may reach its route.
//
// Fail closed, cached allows carry: a store that cannot be reached leaves
// decisions already cached valid until they expire and answers 503 to
// everything else. Nothing not previously allowed gets through, and nothing
// gets through without a token this service verified itself.
func (d *Decider) Decide(ctx context.Context, req Request) Decision {
	dec := d.decide(ctx, req)
	d.record(ctx, req, dec)
	return dec
}

// record writes the decision's audit line (docs/security/audit-events.md §3):
// every allow and every refusal, the reason as a code and not as the text a
// refusal carries, which can quote a verifier's error.
func (d *Decider) record(ctx context.Context, req Request, dec Decision) {
	outcome, reason := audit.Refused, reasonOf(dec)
	if dec.Allow {
		outcome = audit.Allowed
	}
	detail := map[string]any{"reason": reason, "status": dec.Status, "host": req.Host, "cached": dec.cached}
	// On a route that takes a token, which program presented it.
	if dec.client != "" {
		detail["client"] = dec.client
	}
	// Why a session was not accepted: the cause and not the verifier's text,
	// which can quote the token.
	if dec.cause != "" {
		detail["cause"] = dec.cause
	}
	if dec.late > 0 {
		detail["expired_by_ms"] = dec.late.Milliseconds()
	}
	audit.Write(ctx, d.log, audit.Record{
		Source: "bouncer", Kind: audit.KindDecision, RequestID: req.ID,
		Subject: dec.subject, Object: dec.object, Action: dec.relation, Outcome: outcome,
		Detail: detail,
	})
}

// reasonOf is a decision's reason as a code a reader can count.
func reasonOf(dec Decision) string {
	switch {
	case dec.Allow:
		return "allowed"
	case dec.Redirect == LogoutPath:
		return "sign-out"
	case dec.restart:
		return "session-ended"
	case dec.Redirect != "":
		return "refused"
	case dec.Status == http.StatusUnauthorized:
		return "unauthenticated"
	case dec.Status == http.StatusServiceUnavailable:
		return "unavailable"
	default:
		return "refused"
	}
}

func (d *Decider) decide(ctx context.Context, req Request) Decision {
	route := d.Table().Match(req.Host)
	if route == nil {
		return deny(http.StatusForbidden, "no route class for host "+req.Host)
	}
	// The old sign-out path, sent on to the Gateway's. Before anything is
	// asked about the caller: ending your own session is not a permission,
	// and a session that is refused everywhere must still be able to end
	// itself. The redirect grants nothing and reaches no backend.
	if route.AuthMode == AuthModeOIDC && pathOnly(req.Path) == SignOutPath {
		return Decision{Status: http.StatusFound, Redirect: LogoutPath, Reason: "sign out"}
	}
	// Deny wins, and it wins before identity is looked at: the profile said
	// this path is not published, so who is asking does not enter into it.
	if route.Denies(req.Path) {
		return about(route, "", deny(http.StatusForbidden, "path is not published on "+req.Host))
	}
	// A door serves the paths of its apps and nothing else, and which app a
	// request is for is settled before anybody is asked who is calling: from
	// here on the route is that app's.
	if len(route.Paths) > 0 {
		sub := route.forPath(req.Path)
		if sub == nil {
			return about(route, "", deny(http.StatusNotFound, "path is not served on "+req.Host))
		}
		route = sub
		// A discovery address sends a calendar or contact program to where
		// the app answers, and is answered before anybody is asked who is
		// calling: it names a path and grants nothing.
		if route.redirect != "" {
			return about(route, "", Decision{Status: http.StatusMovedPermanently, Redirect: route.redirect, Reason: "discovery"})
		}
		dec := d.atDoor(ctx, route, req)
		if dec.Status == http.StatusUnauthorized && d.devices != nil && d.devices.realm.Offers(route.Realm) {
			dec.PasswordChallenge = `Basic realm="` + route.Host + `", charset="UTF-8"`
		}
		return dec
	}
	return d.withSession(ctx, route, req)
}

// atDoor decides a request for one app of a door. A device password is
// turned into the person's token first, and the request is then decided as
// one that presented that token, provided the password covers a way that
// serves the path.
func (d *Decider) atDoor(ctx context.Context, route *Route, req Request) Decision {
	user, password, basic := basicAuth(req.Authorization)
	if !basic || d.devices == nil {
		return d.withSession(ctx, route, req)
	}
	if !d.devices.realm.Offers(route.Realm) {
		return about(route, "", challenge(route, req, deny(http.StatusUnauthorized, "device passwords are not taken here")))
	}
	t, err := d.devices.token(ctx, route.Realm, user, password, req.Source)
	switch {
	case errors.Is(err, errDeviceLimited):
		return about(route, "", deny(http.StatusTooManyRequests, err.Error()))
	case errors.Is(err, ErrDeviceRefused):
		return about(route, "", challenge(route, req, deny(http.StatusUnauthorized, err.Error())))
	case err != nil:
		d.log.WarnContext(ctx, "device password grant failed; failing closed", "host", req.Host, "realm", route.Realm, "error", err.Error())
		return about(route, "", deny(http.StatusServiceUnavailable, "the realm could not check the device password"))
	}
	if !covers(t.Ways, route.ways) {
		return about(route, "", deny(http.StatusForbidden, "the device password does not cover a way that serves "+pathOnly(req.Path)))
	}
	req.Authorization = "Bearer " + t.Token
	return d.withSession(ctx, route, req)
}

// withSession decides a request on the token its route calls for.
func (d *Decider) withSession(ctx context.Context, route *Route, req Request) Decision {
	id, err := d.session(ctx, route, req)
	if err != nil {
		// On an oidc route this is not "no session yet". The OAuth2 filter
		// runs first and would have sent such a request to sign in; one that
		// arrives here without a token it set is a request the filter did
		// not vouch for, and the only safe answer is no.
		//
		// Except that it does let one through: a session the realm has
		// ended, whose refresh the realm refuses, reaches this service with
		// the filter's cookies and no token. A page the person opens is
		// then signed in again rather than refused (restartSignIn).
		cause, late := causeOf(err)
		// Keycloak not answering for its keys says nothing about the
		// session: the token may well be good. Unavailable, then, which a
		// page and a program retry, and not a 401, which ends a session in
		// most apps and would here restart the sign-in.
		if cause == authn.CauseKeysUnavailable {
			dec := deny(http.StatusServiceUnavailable, "the realm's signing keys could not be fetched")
			dec.cause = cause
			return about(route, "", dec)
		}
		dec, ok := restartSignIn(route, req, err.Error())
		if !ok {
			dec = challenge(route, req, browserRefusal(route, deny(http.StatusUnauthorized, err.Error())))
		}
		dec.cause, dec.late = cause, late
		return about(route, "", dec)
	}
	if id.SessionID == "" {
		dec, ok := restartSignIn(route, req, "token names no session")
		if !ok {
			dec = challenge(route, req, browserRefusal(route, deny(http.StatusUnauthorized, "token names no session")))
		}
		dec.cause = causeNoSession
		return about(route, id.Subject, dec)
	}
	if route.AuthMode == AuthModeBearer {
		dec := d.decideFor(ctx, route, req, id)
		dec.client = id.Client
		return dec
	}
	return d.decideFor(ctx, route, req, id)
}

// decideFor asks the route's question for a verified caller.
func (d *Decider) decideFor(ctx context.Context, route *Route, req Request, id *authn.Identity) Decision {
	who := identity{subject: id.Subject, realm: id.Realm, session: id.SessionID, email: id.Email, name: id.Name}
	// One answer per question: behind a door a host has one per app.
	asked := route.Host + "\x00" + route.Relation + "\x00" + route.Object
	if cached, ok := d.cache.get(id.Subject, id.SessionID, asked); ok {
		dec := about(route, id.Subject, d.finish(ctx, route, req, cached))
		dec.cached = true
		return dec
	}
	user, err := authz.User(id.Subject)
	if err != nil {
		return about(route, id.Subject, deny(http.StatusUnauthorized, err.Error()))
	}
	// No revocation question. Ending the session at the realm is what ends
	// it: the edge holds a short-lived access token and refreshes it, and a
	// refresh against an ended session fails. The bound is the access token's
	// lifetime, which the realm sets.
	//
	// As the account, and, refused, as a role holder of the token's realm
	// (authz.CheckAs): a perimeter approver or security officer the Cluster
	// claim names reaches the console host as the director then lets them.
	holder, _ := authz.HolderUser(id.Realm, id.Subject)
	ok, err := authz.CheckAs(ctx, d.store, req.ID, user, holder, route.Relation, route.Object)
	if err != nil {
		d.log.WarnContext(ctx, "store unreachable; failing closed", "host", req.Host, "error", err.Error())
		return about(route, id.Subject, deny(http.StatusServiceUnavailable, "authorization store unreachable"))
	}
	if !ok {
		reason := "not " + route.Relation + " on " + route.Object
		// A tenant whose signed-up people have no desktop sends them home
		// rather than showing them a refusal they can do nothing about.
		if route.DeniedRedirect != "" && route.AuthMode == AuthModeOIDC {
			return about(route, id.Subject, Decision{Status: http.StatusFound, Redirect: route.DeniedRedirect, Reason: reason})
		}
		return about(route, id.Subject, browserRefusal(route, deny(http.StatusForbidden, reason)))
	}
	d.cache.put(id.Subject, id.SessionID, asked, who)
	return about(route, id.Subject, d.finish(ctx, route, req, who))
}

// about names, on a decision, the store question its route asks and the
// subject it was asked for, for the audit record.
func about(route *Route, subject string, dec Decision) Decision {
	dec.subject, dec.relation, dec.object = subject, route.Relation, route.Object
	return dec
}

// finish lets an allowed request through, and on a route that asks for it
// puts the app-bound token in place of the session's.
//
// Fail closed here too. A backend that verifies a token and is handed none
// would refuse the request anyway, with less to say about why; and handing
// it the session's token instead is exactly what the route asked not to get.
func (d *Decider) finish(ctx context.Context, route *Route, req Request, who identity) Decision {
	dec := allow(route, req, who)
	if route.ExchangeScope == "" {
		// The token a caller presents at a door is the door's. An app
		// behind it that asked for no token of its own is told who is
		// asking in the identity headers, as behind a session.
		if route.behindDoor {
			dec.RemoveHeaders = append(dec.RemoveHeaders, "authorization")
		}
		return dec
	}
	token, err := d.exchange.token(ctx, who, bearer(req.Authorization), route.ExchangeScope)
	if err != nil {
		d.log.WarnContext(ctx, "token exchange failed; failing closed", "host", req.Host, "realm", who.realm, "error", err.Error())
		return deny(http.StatusServiceUnavailable, "the app's token could not be obtained")
	}
	// The token is all this backend is told. The identity headers say the
	// same thing with nothing to check them against, and a backend that is
	// handed both can come to read the one it should not. So on this route
	// they are not set -- and are taken out, because not setting a header
	// leaves whatever the client sent under its name.
	headers := map[string]string{"authorization": "Bearer " + token}
	remove := make([]string, 0, len(dec.RemoveHeaders)+len(dec.Headers))
	for _, h := range dec.RemoveHeaders {
		if h != "authorization" {
			remove = append(remove, h)
		}
	}
	for name, value := range dec.Headers {
		if isIdentityHeader(name) {
			remove = append(remove, name)
			continue
		}
		headers[name] = value
	}
	sort.Strings(remove)
	dec.Headers, dec.RemoveHeaders = headers, remove
	return dec
}

func isIdentityHeader(name string) bool {
	for _, h := range IdentityHeaders() {
		if h == name {
			return true
		}
	}
	return false
}

// session verifies the one token the route's mode says proves who is asking.
//
// Exactly one place per mode, and never a fallback from one to another: a
// request that lacks the token its route calls for is refused, not searched
// for something else that might do.
//
//   - bearer: the caller's Authorization header, an access token made out to
//     this entry (Route.Audience) by the tenant's own realm (Route.Realm).
//   - oidc: the Authorization header, which on these routes the OAuth2
//     filter cleared and then set from the session it validated. A bearer the
//     client sent never reaches this service there.
//   - oidc with KeepClientToken: the Authorization header is the page's own
//     and is not read. The filter hands over the session's ID token in
//     HeaderIDToken instead, having removed any the client sent.
//   - oidc with IDTokenSession: the same proof, on a route whose policy
//     leaves the header alone for the sake of another host of the component.
//     The header is not read here either; allow removes it.
func (d *Decider) session(ctx context.Context, route *Route, req Request) (*authn.Identity, error) {
	if route.AuthMode == AuthModeOIDC && (route.KeepClientToken || route.IDTokenSession) {
		if route.IDTokenAudience == "" {
			return nil, &authn.Refusal{Cause: causeRoute, Err: errors.New("route names no client to hold its session against")}
		}
		if req.IDToken == "" {
			return nil, &authn.Refusal{Cause: authn.CauseNoToken, Err: errors.New("no session token")}
		}
		id, err := d.verify.VerifyIDToken(ctx, req.IDToken, route.IDTokenAudience)
		if err != nil {
			return nil, fmt.Errorf("session token refused: %w", err)
		}
		return id, nil
	}
	raw := bearer(req.Authorization)
	if raw == "" {
		return nil, &authn.Refusal{Cause: authn.CauseNoToken, Err: errors.New("no token")}
	}
	if route.AuthMode == AuthModeBearer {
		// A token made out to this entry, by the tenant's own realm. The
		// table refuses a bearer route that names neither, and so does this.
		if route.Audience == "" || route.Realm == "" {
			return nil, &authn.Refusal{Cause: causeRoute, Err: errors.New("route names nothing to hold a token against")}
		}
		id, err := d.verify.VerifyFor(ctx, raw, route.Audience)
		if err != nil {
			return nil, fmt.Errorf("token refused: %w", err)
		}
		if id.Realm != route.Realm {
			return nil, &authn.Refusal{Cause: authn.CauseIssuer, Err: errors.New("token refused: issued by another realm")}
		}
		return id, nil
	}
	id, err := d.verify.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("token refused: %w", err)
	}
	return id, nil
}

// The causes a session is not accepted for that are this service's own; the
// rest are the verifier's (authn.Cause*).
const (
	// causeNoSession is a verified token that names no session.
	causeNoSession = "no-session"
	// causeRoute is a route the table describes too little of to judge.
	causeRoute = "route"
)

// causeOf is the cause of a session that was not accepted, and how long ago
// its token expired when that is the cause. An error that carries none is
// "other": every refusal of a session has a cause in the log.
func causeOf(err error) (string, time.Duration) {
	var refusal *authn.Refusal
	if errors.As(err, &refusal) {
		return refusal.Cause, refusal.Late
	}
	return "other", 0
}

// EntryScope is the scope a program asks for when it signs a person in to
// reach a token entry: the challenge names it, and so does the entry's
// metadata. A program told no scope may ask the realm for every scope it has,
// and the realm refuses that for the entry's client. The token names the
// entry as its audience already, and what the person may do is asked per
// call, so nothing more is needed.
const EntryScope = "openid"

// challenge puts on a 401 of a route that takes a token what RFC 6750 and
// RFC 9728 have a program expect: that a bearer token is called for, the
// scope to ask for, where the entry's metadata is, and, when a token was
// presented, that it was not accepted. Why it was not is in the log and never
// in the answer.
func challenge(route *Route, req Request, dec Decision) Decision {
	if route == nil || route.AuthMode != AuthModeBearer || dec.Status != http.StatusUnauthorized {
		return dec
	}
	parts := []string{}
	if bearer(req.Authorization) != "" {
		parts = append(parts, `error="invalid_token"`)
	}
	if route.ResourceMetadata != "" {
		parts = append(parts, `scope="`+EntryScope+`"`, `resource_metadata="`+route.ResourceMetadata+`"`)
	}
	dec.Challenge = strings.TrimSpace("Bearer " + strings.Join(parts, ", "))
	return dec
}

func bearer(h string) string {
	const prefix = "bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

// pathOnly drops the query and the fragment.
func pathOnly(path string) string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		return path[:i]
	}
	return path
}

func deny(status int, reason string) Decision {
	return Decision{Allow: false, Status: status, Reason: reason}
}

// browserRefusal marks a denial that a person will see, so it can be answered
// with something they can act on.
func browserRefusal(route *Route, dec Decision) Decision {
	if route != nil && route.AuthMode == AuthModeOIDC {
		dec.Browser = true
	}
	return dec
}

// allow is the only way a request reaches a backend, and it is only reached
// with a verified identity: the identity headers are set on every allowed
// request, replacing whatever the client sent under those names.
//
// What the backend is left with of the session is those headers. The token
// goes out of the Authorization header unless the route forwards it, and the
// session's cookies go out of the Cookie header on every route that has a
// session, forwarded token or not.
func allow(route *Route, req Request, who identity) Decision {
	dec := Decision{
		Allow: true,
		Headers: map[string]string{
			HeaderSubject: who.subject,
			HeaderRealm:   who.realm,
			HeaderSession: who.session,
			HeaderEmail:   who.email,
			HeaderName:    who.name,
		},
		// The ID token header is this service's input and nobody's output.
		// Removed on every route, so one a client sent where the gateway
		// does not own the header goes no further either.
		RemoveHeaders: []string{HeaderIDToken},
	}
	// The edge token is valid at the director and at every sibling; a
	// backend gets it only where its exposure says forwardToken. A route
	// that keeps the caller's own token is not stripped either: its backend
	// authenticates the bearer the page already holds. On such a route the
	// header never held the edge's token, so nothing of the platform's goes
	// with it.
	//
	// A route that takes a token keeps it as well. The token was made out to
	// this entry and to nothing else, so its backend is the one place it is
	// for: the backend exchanges it for what it calls on the person's behalf,
	// and the director and every app refuse it.
	if !route.ForwardToken && !route.KeepClientToken && route.AuthMode != AuthModeBearer {
		dec.RemoveHeaders = append(dec.RemoveHeaders, "authorization")
	}
	// No cookie is a credential on a route that takes a token, and none goes
	// on to its backend: a browser that holds a session elsewhere on the
	// tenant's domain sends nothing of it through here.
	if route.AuthMode == AuthModeBearer {
		dec.RemoveHeaders = append(dec.RemoveHeaders, HeaderCookie)
	}
	// The Gateway's filter decrypted the session's token cookies into this
	// request, and the backend has no use for them: it is told who is asking
	// in the headers above. The only way to take one cookie out of a request
	// from here is to say what the whole header is to be, so the header is
	// rewritten to the cookies that are not the edge's, as they were, or
	// removed when none is left. A header with none of the edge's cookies in
	// it is not mentioned at all.
	if route.AuthMode == AuthModeOIDC {
		if rest, changed := route.withoutSessionCookies(req.Cookie); changed {
			if strings.Trim(rest, "; \t") == "" {
				dec.RemoveHeaders = append(dec.RemoveHeaders, HeaderCookie)
			} else {
				dec.Headers[HeaderCookie] = rest
			}
		}
	}
	return dec
}
