/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package bouncer is the ext-auth bouncer: L2 of the edge.
//
// The Gateway has established who the caller is (L1: a session or a bearer
// token). This answers one question per request -- may this person reach
// this host at all -- by asking the authorization store the relation the
// route declares, over the stored membership projection, and caching the
// answer per (subject, session, route). It decides reachability; the app
// behind the route decides everything finer.
package bouncer

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"

	"sigs.k8s.io/yaml"
)

// Route is one entry of the table the operator writes beside the routes it
// reconciles: the host, and what must hold for a caller to reach it.
type Route struct {
	// Host is the hostname the route serves, exactly.
	Host string `json:"host"`
	// Relation and Object are the store question: user:<sub> Relation Object.
	Relation string `json:"relation"`
	Object   string `json:"object"`
	// AuthMode is the route's L1: "oidc", a session the Gateway's OAuth2
	// filter establishes, or "bearer", a token the caller presents and this
	// service verifies (Audience, Realm). No filter runs ahead of it there.
	//
	// On an oidc route the OAuth2 filter runs ahead of this service. It
	// answers its own callback and logout paths, sends a request with no
	// session to sign in, refreshes a session whose access token has run out,
	// and only then lets a request through -- carrying the session's current
	// token, which it put there itself after removing whatever the client
	// sent in that place. So every request that arrives here on such a route
	// carries a token this service can verify, and one that does not is
	// refused: there is no "no session yet" to be lenient about.
	AuthMode string `json:"authMode"`
	// Audience and Realm are what a token on a bearer route must say beside
	// being valid: that it was made out to this entry (its address, as the
	// realm's audience mapper writes it) and that the tenant's own realm
	// issued it. Both are required there. The edge's session token names
	// another audience and is refused; so is a token another tenant's realm
	// made out to the same words.
	Audience string `json:"audience,omitempty"`
	Realm    string `json:"realm,omitempty"`
	// ResourceMetadata is the address of the entry's protected resource
	// metadata (RFC 9728), named in the challenge a bearer route answers a
	// request without a valid token with. A program reads there which realm
	// issues the token this entry takes.
	ResourceMetadata string `json:"resourceMetadata,omitempty"`
	// KeepClientToken says the Authorization header on this route is the
	// page's own and not the edge's: the gateway does not put the session's
	// access token there and this service neither reads it nor removes it.
	//
	// Not the same as ForwardToken, and conflating them broke the Keycloak
	// console: that page mints a token with its own code flow and calls the
	// Admin REST API with it. Stripping the header is a 401; replacing it
	// with the edge's is "Token issued for an application that is not the
	// admin console". It needs neither -- only to be left alone.
	//
	// The session is then proved by its ID token, which the gateway hands
	// over in HeaderIDToken, and IDTokenAudience says whose it must be.
	KeepClientToken bool `json:"keepClientToken,omitempty"`
	// IDTokenSession says the session on this route is proved by its ID
	// token in HeaderIDToken, as on a KeepClientToken route, while the
	// Authorization header is NOT the page's to keep: it is not read, and it
	// is removed before the backend.
	//
	// One policy carries the session for every host of a component, so when
	// one of its hosts keeps the app's own header the gateway stops putting
	// the edge's token in that header on all of them. A host of the same
	// component that did not ask, or whose request was not approved, is this:
	// same proof of the session, and the header still removed as on any
	// route.
	IDTokenSession bool `json:"idTokenSession,omitempty"`
	// IDTokenAudience is the zone's client, the one an ID token on a
	// KeepClientToken or IDTokenSession route must have been issued to.
	// Without it such a route has nothing to hold a token against and
	// refuses everybody.
	IDTokenAudience string `json:"idTokenAudience,omitempty"`
	// ForwardToken keeps the Authorization header for the backend. Only a
	// route whose exposure declares it -- the desktop, which relays to the
	// director -- has it; every other backend gets identity headers instead.
	ForwardToken bool `json:"forwardToken,omitempty"`
	// ExchangeScope makes the backend's Authorization header a token of the
	// person that is valid at this app alone: the session's token exchanged
	// at the realm, asking for this one scope, which names the app as the
	// audience (exchange.go). Empty on every route that did not ask for it.
	ExchangeScope string `json:"exchangeScope,omitempty"`
	// DenyPaths are refused before anything else is asked, whoever is
	// calling. It is what lets a component publish a UI without publishing
	// its own administrative endpoints, and the alternative is every app
	// carrying that logic itself.
	//
	// Enforced here rather than by leaving the path unrouted, because a
	// gateway route is a prefix and the more specific rule would still need
	// somewhere to send the request. Refusing at L2 is the one place that
	// already sees every request to the host.
	//
	// Unioned across a host's exposures: an entry that denies a path denies
	// it for the host, because deny wins.
	DenyPaths []string `json:"denyPaths,omitempty"`
	// SessionCookies and SessionCookiePrefixes name the cookies the Gateway's
	// OAuth2 filter keeps the session in on this route, so they can be taken
	// out of the request before it goes on to the backend.
	//
	// The filter decrypts the token cookies into the request it passes on,
	// so without this the backend would be handed the person's access token
	// and ID token in the Cookie header, whatever ForwardToken says about
	// the Authorization header. SessionCookies are exact names: the two the
	// route's policy gives the token cookies. SessionCookiePrefixes are the
	// cookies the filter names itself, a fixed word followed by a suffix it
	// derives from the policy and, for the two that carry a sign-in in
	// progress, from that sign-in.
	//
	// The operator states both; this service guesses at neither. A session
	// route that names none keeps its Cookie header as it came. A bearer
	// route names none and keeps no cookie at all: there is no session there,
	// and nothing in that header is its backend's to read.
	SessionCookies        []string `json:"sessionCookies,omitempty"`
	SessionCookiePrefixes []string `json:"sessionCookiePrefixes,omitempty"`
	// DeniedRedirect is where a browser refused by the store on this route
	// is sent instead of the refusal page: the home of a tenant whose
	// signed-up people have no desktop, on that desktop's route. It grants
	// nothing -- the request is answered here and reaches no backend -- and
	// only a person with a valid session is refused that way; one without
	// is answered as on any route.
	DeniedRedirect string `json:"deniedRedirect,omitempty"`
	// Paths make a route that takes a token a door: one host that serves
	// several apps, each under path prefixes of its own, and nothing
	// outside them. A request is asked the question of the prefix its path
	// falls under (PathRoute), and one that falls under none is refused
	// before anybody is asked who is calling.
	//
	// Relation and Object of the route itself are then asked of nobody:
	// they name the door in the record of a request that reached no app.
	Paths []PathRoute `json:"paths,omitempty"`

	// behindDoor marks the route forPath returns: one app's, reached through
	// a door. Its token was made out to the door, never to the app.
	behindDoor bool
	// ways are the ways that serve the path forPath matched, and redirect
	// its discovery redirect.
	ways     []string
	redirect string
}

// PathRoute is one app behind a door (Route.Paths): the path prefix it is
// reached under, the question its callers are asked, and the scope the
// caller's token is exchanged for before the app sees the request.
type PathRoute struct {
	// Prefix is matched on segment boundaries, as DenyPaths are: "/dav"
	// serves "/dav" and "/dav/files" and not "/davx". Never the root.
	Prefix string `json:"prefix"`
	// Relation and Object are the store question for a request under the
	// prefix: user:<sub> Relation Object.
	Relation string `json:"relation"`
	Object   string `json:"object"`
	// ExchangeScope makes the app's Authorization header a token of the
	// person that is valid at that app alone: the token the caller
	// presented at the door, exchanged at the realm for this one scope.
	// The door's token is made out to the door and is no app's to read, so
	// a prefix without a scope hands its app the identity headers and no
	// token.
	ExchangeScope string `json:"exchangeScope,omitempty"`
	// Ways are the ways of the bridge that serve the prefix. A caller with
	// a device password reaches it only if the password covers one of them;
	// a caller with a token of the door's own sign-in is not asked.
	Ways []string `json:"ways,omitempty"`
	// Redirect makes the prefix a discovery address (RFC 6764): a request
	// under it is answered with a redirect to this path, before anybody is
	// asked who is calling. It names where the app answers and grants
	// nothing.
	Redirect string `json:"redirect,omitempty"`
}

// forPath is the route a request to a door is decided as: the door's own,
// with the question and the exchange of the prefix the path falls under. The
// longest prefix wins. Nil for a path under none, and for a path that could
// be read two ways (ambiguousPath): what the Gateway routes and what is
// decided here must be the same path.
func (r *Route) forPath(path string) *Route {
	path = pathOnly(path)
	if ambiguousPath(path) {
		return nil
	}
	var best *PathRoute
	for i := range r.Paths {
		p := &r.Paths[i]
		if path != p.Prefix && !strings.HasPrefix(path, p.Prefix+"/") {
			continue
		}
		if best == nil || len(p.Prefix) > len(best.Prefix) {
			best = p
		}
	}
	if best == nil {
		return nil
	}
	sub := *r
	sub.Paths, sub.behindDoor, sub.ways, sub.redirect = nil, true, best.Ways, best.Redirect
	sub.Relation, sub.Object, sub.ExchangeScope = best.Relation, best.Object, best.ExchangeScope
	return &sub
}

// ambiguousPath reports a path whose prefix is not settled by reading it
// once: a segment that climbs or stands still, an encoded slash, backslash
// or dot, or an empty segment. The Gateway normalizes a path before it
// routes and before it asks here, so none of these arrives from it; one
// that does is refused and never guessed at.
func ambiguousPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "\\") {
		return true
	}
	lower := strings.ToLower(path)
	for _, enc := range []string{"%2f", "%5c", "%2e"} {
		if strings.Contains(lower, enc) {
			return true
		}
	}
	segments := strings.Split(path[1:], "/")
	for i, seg := range segments {
		if seg == "." || seg == ".." {
			return true
		}
		// A trailing slash leaves one empty segment at the end.
		if seg == "" && i != len(segments)-1 {
			return true
		}
	}
	return false
}

// Denies reports whether a path is one the route refuses outright.
//
// Prefix semantics are the Gateway API's, on segment boundaries: "/admin"
// denies "/admin" and "/admin/users" and does not deny "/administrators".
// Matching on the raw string instead would refuse paths nobody meant to name,
// which for a deny rule is a silent outage rather than a silent hole -- but
// still not what the profile said.
func (r *Route) Denies(path string) bool {
	if r == nil || len(r.DenyPaths) == 0 {
		return false
	}
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	for _, d := range r.DenyPaths {
		if d == "" {
			continue
		}
		if d == "/" {
			return true
		}
		d = strings.TrimSuffix(d, "/")
		if path == d || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}

// The two L1 modes a route with an L2 question can have.
const (
	AuthModeOIDC   = "oidc"
	AuthModeBearer = "bearer"
)

// Table is the route table.
type Table struct {
	// Hash names the table by its bytes (TableHash): what this process says
	// it has loaded, so that whoever wrote a table can tell when it is the
	// one deciding. Empty for a table no file was read for.
	Hash   string  `json:"-"`
	Routes []Route `json:"routes"`
	// Checkers are the components that may ask whether a person may use an
	// app of their tenant (check.go). None by default.
	Checkers []Checker `json:"checkers,omitempty"`
}

// LoadTable reads a table from a file the operator's ConfigMap is mounted at.
func LoadTable(path string) (*Table, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseTable(b)
}

// TableHash names a table by its bytes, as written: the operator takes it of
// what it put in the ConfigMap, this service of the file it read.
func TableHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ParseTable parses a table and refuses one that names a route incompletely:
// a host with no relation is a route nothing decides, which is not a route.
func ParseTable(b []byte) (*Table, error) {
	var t Table
	if err := yaml.Unmarshal(b, &t); err != nil {
		return nil, fmt.Errorf("route table: %w", err)
	}
	t.Hash = TableHash(b)
	seen := map[string]bool{}
	for i, r := range t.Routes {
		host := strings.ToLower(strings.TrimSpace(r.Host))
		if host == "" || r.Relation == "" || r.Object == "" {
			return nil, fmt.Errorf("route table: entry %d (%q) needs host, relation and object", i, r.Host)
		}
		if r.AuthMode != AuthModeOIDC && r.AuthMode != AuthModeBearer {
			return nil, fmt.Errorf("route table: entry %d (%q) needs authMode oidc or bearer", i, r.Host)
		}
		// A bearer route with nothing to hold a token against would take any
		// access token of the platform, the edge's own included.
		if r.AuthMode == AuthModeBearer {
			if strings.TrimSpace(r.Audience) == "" || strings.TrimSpace(r.Realm) == "" {
				return nil, fmt.Errorf("route table: entry %d (%q) takes a token and needs the audience and the realm to hold it against", i, r.Host)
			}
			if r.ForwardToken || r.KeepClientToken || r.IDTokenSession || r.IDTokenAudience != "" {
				return nil, fmt.Errorf("route table: entry %d (%q) takes a token: there is no session to forward, keep or prove", i, r.Host)
			}
			if r.ResourceMetadata != "" {
				u, err := url.Parse(r.ResourceMetadata)
				if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || strings.ContainsAny(r.ResourceMetadata, "\"\\ \r\n") {
					return nil, fmt.Errorf("route table: entry %d (%q) names its resource metadata by an https address", i, r.Host)
				}
			}
		} else if r.Audience != "" || r.Realm != "" || r.ResourceMetadata != "" {
			return nil, fmt.Errorf("route table: entry %d (%q) names an audience, a realm or resource metadata only where it takes a token", i, r.Host)
		}
		if r.ExchangeScope != "" && (r.AuthMode != AuthModeOIDC || r.ForwardToken || r.KeepClientToken || r.IDTokenSession) {
			return nil, fmt.Errorf("route table: entry %d (%q) exchanges a token only behind a session, and hands on one token", i, r.Host)
		}
		// A door is a route that takes a token, and each of its prefixes is
		// a whole question. One that is not would be a path anybody with a
		// token of the realm reaches.
		if len(r.Paths) > 0 {
			if r.AuthMode != AuthModeBearer {
				return nil, fmt.Errorf("route table: entry %d (%q) serves paths of several apps only where it takes a token", i, r.Host)
			}
			prefixes := map[string]bool{}
			for j, p := range r.Paths {
				prefix := strings.TrimSuffix(strings.TrimSpace(p.Prefix), "/")
				if prefix == "" || ambiguousPath(prefix) || strings.ContainsAny(prefix, "?#") {
					return nil, fmt.Errorf("route table: entry %d (%q) path %d (%q) needs a prefix below the root that reads one way", i, r.Host, j, p.Prefix)
				}
				if p.Relation == "" || p.Object == "" {
					return nil, fmt.Errorf("route table: entry %d (%q) path %q needs relation and object", i, r.Host, prefix)
				}
				if strings.ContainsAny(p.ExchangeScope, " \t") {
					return nil, fmt.Errorf("route table: entry %d (%q) path %q exchanges for exactly one scope", i, r.Host, prefix)
				}
				if prefixes[prefix] {
					return nil, fmt.Errorf("route table: entry %d (%q) lists path %q twice", i, r.Host, prefix)
				}
				prefixes[prefix] = true
				t.Routes[i].Paths[j].Prefix = prefix
			}
		}
		if seen[host] {
			return nil, fmt.Errorf("route table: host %q listed twice", host)
		}
		seen[host] = true
		t.Routes[i].Host = host
		t.Routes[i].DenyPaths = normalisePaths(r.DenyPaths)
		// An empty name would own nothing and an empty prefix everything;
		// neither is a name the operator wrote on purpose.
		for _, n := range append(append([]string{}, r.SessionCookies...), r.SessionCookiePrefixes...) {
			if strings.TrimSpace(n) == "" {
				return nil, fmt.Errorf("route table: entry %d (%q) names an empty session cookie", i, r.Host)
			}
		}
		// A refusal sent elsewhere is a browser's, and only to an https
		// address: never a path of this host, never a script.
		if r.DeniedRedirect != "" {
			u, err := url.Parse(r.DeniedRedirect)
			if r.AuthMode != AuthModeOIDC || err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				return nil, fmt.Errorf("route table: entry %d (%q) sends a refusal only from a session route to an https address", i, r.Host)
			}
		}
	}
	if err := validateCheckers(t.Checkers); err != nil {
		return nil, err
	}
	return &t, nil
}

// Match returns the route for a host, or nil. A host with no route is not
// routable: nothing is reachable without a class.
func (t *Table) Match(host string) *Route {
	if t == nil {
		return nil
	}
	host = strings.ToLower(host)
	if i := strings.LastIndex(host, ":"); i > 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	for i := range t.Routes {
		if t.Routes[i].Host == host {
			return &t.Routes[i]
		}
	}
	return nil
}

// normalisePaths trims each entry and gives it a leading slash, so a profile
// that wrote "admin" denies the same thing one that wrote "/admin" does.
// Empty entries are dropped rather than treated as "/", which would refuse
// the whole host on a typo.
func normalisePaths(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
