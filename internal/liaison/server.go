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
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Two kinds of caller reach the liaison, on separate paths.
//
// A person, at the liaison's own address behind the tenant's sign-in: the
// front door hands every request under /connections/ and
// /api/v1/connections/ a token of that person made out to the liaison
// alone. No other path is published.
//
// The desktop's API, inside the tenant, under /api/v1/connections/ with the
// person's own token, the one the registrar and the usher accept too: a
// person manages their connections in the desktop's account panel. A sign-in
// started there comes back to the liaison's own address, as every sign-in
// does, and the person is then sent on to the desktop, at the address the
// platform told the liaison, never one a request names.
//
// The chaperone, inside the tenant, under /api/v1/internal/ with the key of
// the contract between the two: it tells the liaison which outside tool
// servers the tenant's agent bridges name, and asks for a short credential
// when it carries a call for a person.
//
// A bridge to the home, inside the tenant, under /api/v1/internal/ with its
// own key, which the platform told the liaison the hash of: it asks for the
// short credential of a person at its one connection, and says how its last
// round for that person went. It tells the liaison of no connection.

// People says which person a token names.
type People interface {
	Verify(ctx context.Context, token string) (string, error)
}

// Server answers the liaison's routes.
type Server struct {
	Service *Service
	People  People
	// Edge says which person the token the desktop calls with names: the
	// person's own token, made out to the platform's edge audience. Nil, the
	// desktop is not accepted.
	Edge People
	// Host is the liaison's own host, where a sign-in comes back to. Empty,
	// it is the host the request came to, which is right only at the page.
	Host string
	// DesktopHost is where the desktop answers. Empty, a sign-in cannot be
	// started for the desktop.
	DesktopHost string
	// ChaperoneKey is what the chaperone presents. Empty, nothing is
	// accepted from it.
	ChaperoneKey string
	Log          *slog.Logger

	mux *http.ServeMux
}

// requestHeader has to be on every request of the page that changes
// something. A page of another site cannot set it without the browser
// asking first, and the liaison answers no such question.
const requestHeader = "X-Liaison-Request"

//go:embed page.html
var page string

// NewServer builds the routes.
func NewServer(service *Service, people People, chaperoneKey string, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	s := &Server{Service: service, People: people, ChaperoneKey: chaperoneKey, Log: log, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })

	s.mux.HandleFunc("GET /connections/{$}", s.person(s.showPage))
	s.mux.HandleFunc("GET /connections/callback", s.person(s.callback))
	s.mux.HandleFunc("GET /api/v1/connections/{$}", s.personOrDesktop(s.list))
	s.mux.HandleFunc("POST /api/v1/connections/{name}/connect", s.personOrDesktop(s.changing(s.connect)))
	s.mux.HandleFunc("POST /api/v1/connections/{name}/confirm", s.personOrDesktop(s.changing(s.confirm)))
	s.mux.HandleFunc("POST /api/v1/connections/{name}/disconnect", s.personOrDesktop(s.changing(s.disconnect)))
	s.mux.HandleFunc("POST /api/v1/connections/{name}/held/{kind}", s.personOrDesktop(s.changing(s.held)))

	s.mux.HandleFunc("PUT /api/v1/internal/connections", s.consumer(false, s.tell))
	s.mux.HandleFunc("POST /api/v1/internal/credential", s.consumer(true, s.credential))
	s.mux.HandleFunc("POST /api/v1/internal/report", s.consumer(true, s.report))
	return s
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

func bearer(r *http.Request) string {
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") {
		return ""
	}
	return strings.TrimSpace(token)
}

func write(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, status int, detail string) {
	write(w, status, map[string]string{"detail": detail})
}

// caller is a person at the page: who they are, and the token that says so.
type caller struct {
	person string
	token  string
	// desktop: the token is the one the desktop calls with.
	desktop bool
}

// person accepts the token the front door hands the page: the person's,
// made out to the liaison.
func (s *Server) person(h func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return s.verified(false, h)
}

// personOrDesktop accepts that token, or the person's own token the desktop
// calls with.
func (s *Server) personOrDesktop(h func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return s.verified(true, h)
}

func (s *Server) verified(desktop bool, h func(http.ResponseWriter, *http.Request, caller)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		if token == "" || s.People == nil {
			fail(w, http.StatusUnauthorized, "Sign in to the workspace to manage your connections.")
			return
		}
		person, err := s.People.Verify(r.Context(), token)
		fromDesktop := false
		if err != nil && desktop && s.Edge != nil {
			person, err = s.Edge.Verify(r.Context(), token)
			fromDesktop = err == nil
		}
		if err != nil {
			fail(w, http.StatusUnauthorized, "Sign in to the workspace to manage your connections.")
			return
		}
		h(w, r, caller{person: person, token: token, desktop: fromDesktop})
	}
}

func (s *Server) changing(h func(http.ResponseWriter, *http.Request, caller)) func(http.ResponseWriter, *http.Request, caller) {
	return func(w http.ResponseWriter, r *http.Request, c caller) {
		if r.Header.Get(requestHeader) == "" {
			fail(w, http.StatusForbidden, "This request did not come from the connections page.")
			return
		}
		h(w, r, c)
	}
}

// consumer accepts the chaperone's key and, where bridges says so, the key
// of a bridge to the home. The handler is told which bridge asks, or "" for
// the chaperone.
func (s *Server) consumer(bridges bool, h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := bearer(r)
		if key != "" && s.ChaperoneKey != "" && subtle.ConstantTimeCompare([]byte(key), []byte(s.ChaperoneKey)) == 1 {
			h(w, r, "")
			return
		}
		if key != "" && bridges {
			sum := sha256.Sum256([]byte(key))
			if name := s.Service.ConsumerOf(hex.EncodeToString(sum[:])); name != "" {
				h(w, r, name)
				return
			}
		}
		fail(w, http.StatusUnauthorized, "A consumer's key is needed here.")
	}
}

func (s *Server) showPage(w http.ResponseWriter, _ *http.Request, _ caller) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, page)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, c caller) {
	type row struct {
		Name      string `json:"name"`
		Service   string `json:"service"`
		Connected bool   `json:"connected"`
		// Keeps are the kinds of data a bridge to the home keeps in step
		// through this connection; absent for a tool server's.
		Keeps []string `json:"keeps,omitempty"`
		// Both are those of Keeps that go both ways: what the person
		// changes in the home is written back at the service.
		Both []string `json:"both,omitempty"`
		// Reconnect: the person signs in again, because the connection asks
		// for other rights at the service than it did when they connected.
		Reconnect bool `json:"reconnect,omitempty"`
		// Rounds are how the last round went, per kind, each with the
		// deletions the bridge holds and what the person answered.
		Rounds []KindReport `json:"rounds,omitempty"`
	}
	rows := []row{}
	for _, connection := range s.Service.Connections() {
		status, err := s.Service.StatusOf(r.Context(), c.person, connection)
		if err != nil {
			s.Log.ErrorContext(r.Context(), "the confidant could not be asked", "error", err.Error())
			fail(w, http.StatusBadGateway, "Your connections could not be read. Try again.")
			return
		}
		// Whom the person signs in at: the tool server, or, for a
		// connection that names none, the authorization server.
		address := connection.URL
		if address == "" {
			address = connection.Issuer
		}
		host := address
		if u, err := url.Parse(address); err == nil {
			host = u.Host
		}
		rows = append(rows, row{Name: connection.Name, Service: host, Connected: status.Connected,
			Keeps: connection.Ways, Both: connection.Both, Reconnect: status.Reconnect, Rounds: status.Rounds})
	}
	write(w, http.StatusOK, map[string]any{"connections": rows})
}

// redirect is the liaison's own address a sign-in comes back to: the host
// the front door routed this request by.
func (s *Server) redirect(r *http.Request) string {
	host := s.Host
	if host == "" {
		host = r.Host
	}
	return "https://" + host + "/connections/callback"
}

// desktopPage is the desktop's account panel at its Connections tab, with
// what happened.
func (s *Server) desktopPage(outcome string) string {
	return "https://" + s.DesktopHost + "/?account=connections&" + outcome
}

func (s *Server) connect(w http.ResponseWriter, r *http.Request, c caller) {
	// The desktop's call: the person goes back to the desktop, which the
	// liaison can only send them to where the platform told it the desktop
	// is.
	if c.desktop && (s.DesktopHost == "" || s.Host == "") {
		fail(w, http.StatusServiceUnavailable, "This liaison does not know where the desktop is, so a sign-in cannot be started from it.")
		return
	}
	name := r.PathValue("name")
	if s.Service.ByCode(name) {
		s.connectByCode(w, r, c, name)
		return
	}
	address, err := s.Service.Begin(r.Context(), c.person, name, s.redirect(r), c.desktop)
	if err != nil {
		s.Log.WarnContext(r.Context(), "a sign-in could not be started", "connection", r.PathValue("name"), "error", err.Error())
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "begin", "person", c.person, "connection", r.PathValue("name"))
	write(w, http.StatusOK, map[string]string{"url": address})
}

// connectByCode starts a sign-in by device code. The code is shown on the
// liaison's own page and nowhere else, so the desktop is answered that page's
// address, where the sign-in is started for the person; from there they go
// back to the desktop, as after any sign-in.
func (s *Server) connectByCode(w http.ResponseWriter, r *http.Request, c caller, name string) {
	if c.desktop {
		write(w, http.StatusOK, map[string]string{
			"url": "https://" + s.Host + "/connections/?connect=" + url.QueryEscape(name) + "&from=desktop",
		})
		return
	}
	// The page says the person came from the desktop; where they go back to
	// is the address the platform told the liaison, whatever the page says.
	desktop := r.URL.Query().Get("from") == "desktop" && s.DesktopHost != ""
	shown, err := s.Service.BeginByCode(r.Context(), c.person, name, desktop)
	if err != nil {
		s.Log.WarnContext(r.Context(), "a sign-in could not be started", "connection", name, "error", err.Error())
		fail(w, http.StatusBadGateway, err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "begin", "by", "device code", "person", c.person, "connection", name)
	write(w, http.StatusOK, map[string]any{"device": shown})
}

// confirm answers whether the person has confirmed the device code of the
// sign-in they started: 200 with the connection once they have, 202 with how
// long to wait before asking again until then, and 409 where the sign-in is
// over without a connection.
func (s *Server) confirm(w http.ResponseWriter, r *http.Request, c caller) {
	var body struct {
		State string `json:"state"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.State == "" {
		fail(w, http.StatusUnprocessableEntity, "Send {\"state\": ...}, as the sign-in was answered with.")
		return
	}
	name, desktop, wait, err := s.Service.Confirm(r.Context(), c.person, c.token, body.State)
	back := func(outcome string) string {
		if desktop && s.DesktopHost != "" {
			return s.desktopPage(outcome)
		}
		return ""
	}
	switch {
	case err == nil:
		s.Log.InfoContext(r.Context(), "connection", "action", "connected", "person", c.person, "connection", name)
		write(w, http.StatusOK, map[string]string{"connected": name, "back": back("connected=" + url.QueryEscape(name))})
	case errors.Is(err, ErrPending):
		write(w, http.StatusAccepted, map[string]int64{"wait": wait})
	case errors.Is(err, ErrDeclined):
		write(w, http.StatusConflict, map[string]string{"failed": "declined", "back": back("failed=declined")})
	case wait > 0:
		// The service could not be asked this time: the code still holds.
		s.Log.WarnContext(r.Context(), "a device code could not be asked about", "person", c.person, "error", err.Error())
		write(w, http.StatusAccepted, map[string]int64{"wait": wait})
	default:
		s.Log.WarnContext(r.Context(), "a sign-in could not be completed", "person", c.person, "error", err.Error())
		write(w, http.StatusConflict, map[string]string{"failed": "1", "back": back("failed=1")})
	}
}

func (s *Server) callback(w http.ResponseWriter, r *http.Request, c caller) {
	q := r.URL.Query()
	back := func(desktop bool, outcome string) {
		to := "/connections/?" + outcome
		if desktop && s.DesktopHost != "" {
			to = s.desktopPage(outcome)
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
	if q.Get("error") != "" {
		back(s.Service.Forget(c.person, q.Get("state")), "failed=declined")
		return
	}
	name, desktop, err := s.Service.Complete(r.Context(), c.person, c.token, q.Get("state"), q.Get("code"))
	if err != nil {
		s.Log.WarnContext(r.Context(), "a sign-in could not be completed", "person", c.person, "error", err.Error())
		back(desktop, "failed=1")
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "connected", "person", c.person, "connection", name)
	back(desktop, "connected="+url.QueryEscape(name))
}

func (s *Server) disconnect(w http.ResponseWriter, r *http.Request, c caller) {
	if err := s.Service.Disconnect(r.Context(), c.person, r.PathValue("name")); err != nil {
		s.Log.ErrorContext(r.Context(), "a connection could not be removed", "person", c.person, "error", err.Error())
		fail(w, http.StatusBadGateway, "The connection could not be removed. Try again.")
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "disconnected", "person", c.person, "connection", r.PathValue("name"))
	w.WriteHeader(http.StatusNoContent)
}

// held takes the person's answer for the deletions a bridge to the home
// holds of one kind: release has them moved to the trash at the service,
// restore has the items brought back into the home. The answer names how
// many deletions the person was shown, and is kept only while that many are
// held. The bridge reads the answer with its next credential.
func (s *Server) held(w http.ResponseWriter, r *http.Request, c caller) {
	name, kind := r.PathValue("name"), r.PathValue("kind")
	var body struct {
		Answer string `json:"answer"`
		Count  int64  `json:"count"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil ||
		(body.Answer != Release && body.Answer != Restore) || body.Count < 1 {
		fail(w, http.StatusUnprocessableEntity, "Send {\"answer\": \"release\" or \"restore\", \"count\": ...}, with the count of held deletions the answer is for.")
		return
	}
	connection, ok := s.Service.connection(name)
	if !ok || !slices.Contains(connection.Ways, kind) {
		fail(w, http.StatusNotFound, "There is no such connection, or it does not keep that kind of data.")
		return
	}
	switch err := s.Service.Answer(c.person, name, kind, body.Answer, body.Count); {
	case errors.Is(err, ErrHeldChanged):
		fail(w, http.StatusConflict, "The held deletions changed since they were shown. Look at the connection again, then answer.")
		return
	case err != nil:
		fail(w, http.StatusConflict, "Nothing is held for that kind of data now.")
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "held", "answer", body.Answer, "person", c.person,
		"connection", name, "kind", kind)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) tell(w http.ResponseWriter, r *http.Request, _ string) {
	var body struct {
		Connections []Connection `json:"connections"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
		fail(w, http.StatusUnprocessableEntity, "Send {\"connections\": [...]}.")
		return
	}
	write(w, http.StatusOK, map[string]int{"connections": s.Service.Tell(body.Connections)})
}

func (s *Server) credential(w http.ResponseWriter, r *http.Request, consumer string) {
	var body struct {
		Person     string `json:"person"`
		Connection string `json:"connection"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.Person == "" || body.Connection == "" {
		fail(w, http.StatusUnprocessableEntity, "Send {\"person\": ..., \"connection\": ...}.")
		return
	}
	credential, expires, scopes, err := s.Service.CredentialFor(r.Context(), consumer, body.Person, body.Connection)
	switch {
	case errors.Is(err, ErrNotYours):
		s.Log.WarnContext(r.Context(), "refused: a consumer asked for a connection that is another's",
			"consumer", consumer, "connection", body.Connection)
		fail(w, http.StatusForbidden, "A consumer is handed the credentials of its own connections, and no others.")
		return
	case errors.Is(err, ErrNotConnected):
		s.Log.InfoContext(r.Context(), "connection", "action", "credential", "outcome", "not connected",
			"person", body.Person, "connection", body.Connection)
		fail(w, http.StatusConflict, s.notConnected())
		return
	case err != nil:
		s.Log.ErrorContext(r.Context(), "a credential could not be obtained", "person", body.Person,
			"connection", body.Connection, "error", err.Error())
		fail(w, http.StatusBadGateway, "The service could not be asked for a credential.")
		return
	}
	s.Log.InfoContext(r.Context(), "connection", "action", "credential", "outcome", "handed",
		"person", body.Person, "connection", body.Connection)
	if scopes == nil {
		scopes = []string{}
	}
	answer := map[string]any{"credential": credential, "expires_at": expires, "scopes": scopes}
	// Which of the bridge's ways go both ways now, from what the platform
	// wrote down and never from what the credential allows: a way that is
	// not named here is not written back for.
	if both := s.Service.BothOf(consumer); len(both) > 0 {
		answer["both"] = both
	}
	// What the person answered for the deletions the bridge holds, each
	// with the token it answers.
	if held := s.Service.HeldOf(body.Connection, body.Person); len(held) > 0 {
		answer["held"] = held
	}
	write(w, http.StatusOK, answer)
}

// report takes what a bridge to the home says of its last round for a
// person: what the person reads beside the connection.
func (s *Server) report(w http.ResponseWriter, r *http.Request, consumer string) {
	var body struct {
		Person     string       `json:"person"`
		Connection string       `json:"connection"`
		Kinds      []KindReport `json:"kinds"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body); err != nil || body.Person == "" || body.Connection == "" {
		fail(w, http.StatusUnprocessableEntity, "Send {\"person\": ..., \"connection\": ..., \"kinds\": [...]}.")
		return
	}
	// A consumer's connection is named as the consumer is.
	if consumer == "" || body.Connection != consumer {
		fail(w, http.StatusForbidden, "A bridge reports on its own connection, and no other.")
		return
	}
	for _, k := range body.Kinds {
		if k.Held != nil && !k.Held.Valid() {
			fail(w, http.StatusUnprocessableEntity, "Held deletions are reported as {\"count\": ..., \"token\": ...}: a count above zero and a token of at most 128 characters.")
			return
		}
	}
	s.Service.Report(body.Connection, body.Person, body.Kinds)
	w.WriteHeader(http.StatusNoContent)
}

// notConnected says where a person who is not connected connects: the
// desktop's account panel, at its address where the liaison knows it.
func (s *Server) notConnected() string {
	if s.DesktopHost == "" {
		return "This person is not connected to the service: they connect in the desktop, under Account, Connections."
	}
	return "This person is not connected to the service: they connect in the desktop, under Account, Connections (" +
		"https://" + s.DesktopHost + "/?account=connections)."
}
