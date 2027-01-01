/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package liaison keeps a person's connections to services outside the
// cluster: the tool servers the tenant's agent bridges name with a sign-in,
// and the services the tenant's bridges to the home read a person's data at.
//
// A person connects on the liaison's own page: they are sent to the service,
// sign in there, and the liaison is handed a credential it may present for
// them afterwards. The lasting part of it is kept by the platform's
// confidant, under the person, and nowhere else: the liaison has no
// database. A consumer asks the liaison for a short credential when it
// acts for the person, and is never handed the lasting one.
//
// There are two kinds of consumer. The chaperone tells the liaison the tool
// servers of the agent bridges, and asks with the key of the contract
// between the two. A bridge to the home is written down by the platform
// (Consumer), with the one connection it has, and asks with its own key. A
// key opens the credentials of its own connections and no others.
package liaison

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Connection is an outside tool server people sign in at, as the chaperone
// tells the liaison of it.
type Connection struct {
	// Name is the agent bridge's name in the tenant.
	Name string `json:"name"`
	// URL is the tool server: what a credential is asked for.
	URL string `json:"url"`
	// Issuer is the authorization server people sign in at.
	Issuer string `json:"issuer"`
	// Scopes are asked for at sign-in.
	Scopes []string `json:"scopes,omitempty"`

	// The rest is the platform's to say, of a consumer's connection, and is
	// never read from what a caller tells.

	// Consumer is the bridge to the home whose connection this is: its
	// credentials are handed to that bridge's key alone. Empty for a
	// connection the chaperone told.
	Consumer string `json:"-"`
	// Profile is the profile the consumer runs: what a person is linked to
	// at the realm when they connect.
	Profile string `json:"-"`
	// Parameters are sent with the request that sends a person to the
	// service, beside those the sign-in sets.
	Parameters map[string]string `json:"-"`
	// Ways are what the connection keeps in step, as the person reads it.
	Ways []string `json:"-"`
	// Both are those of Ways that go both ways: what the person changes in
	// the home is written back at the service as well.
	Both []string `json:"-"`
}

var connectionName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,61}[a-z0-9])?$`)

func (c Connection) valid() bool {
	return connectionName.MatchString(c.Name) && secure(c.URL) && secure(c.Issuer)
}

// Consumer is a bridge to the home the platform wrote down for the liaison:
// the hash of the key it asks with, and its one connection, named as the
// bridge is installed. Such a connection names no tool server: the
// credential is for the service the authorization server stands in front
// of, and no resource is named at the sign-in.
type Consumer struct {
	// Profile is the profile the bridge runs.
	Profile string `json:"profile"`
	// KeyHash is the hex SHA-256 of the bridge's own key.
	KeyHash string `json:"keyHash"`
	// Issuer is the authorization server people sign in at.
	Issuer string `json:"issuer"`
	// Scopes are asked for at sign-in: those of the bridge's approved ways,
	// each in the direction it is approved to go.
	Scopes []string `json:"scopes"`
	// Parameters are sent with the request that sends a person there.
	Parameters map[string]string `json:"parameters"`
	// Ways are the bridge's approved ways.
	Ways []string `json:"ways"`
	// Both are those of Ways approved to go both ways: the bridge may write
	// back at the service what a person changes in the home, for these and
	// no others. It is told so with every credential, so a way that goes
	// one way again is written back for no longer, whatever the credential
	// a person gave still allows.
	Both []string `json:"both,omitempty"`
}

var keyHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

// reserved are the parameters of the sign-in itself: a consumer's may not
// replace one.
var reserved = map[string]bool{
	"response_type": true, "client_id": true, "redirect_uri": true, "state": true, "scope": true,
	"code_challenge": true, "code_challenge_method": true, "resource": true,
	"client_secret": true, "code": true, "code_verifier": true,
}

// ConsumersFrom reads the bridges to the home from raw: a JSON object of
// consumers by the name each is installed under. One that is not a name
// with an https authorization server and a key's hash is an error, as is a
// parameter of the sign-in itself, a way that goes both ways and is none of
// its ways, and two that share a key.
func ConsumersFrom(raw string) (map[string]Consumer, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var consumers map[string]Consumer
	if err := json.Unmarshal([]byte(raw), &consumers); err != nil {
		return nil, errors.New("the consumers are not a JSON object of entries")
	}
	keys := map[string]string{}
	for name, c := range consumers {
		if !connectionName.MatchString(name) || !connectionName.MatchString(c.Profile) || !secure(c.Issuer) || !keyHash.MatchString(c.KeyHash) {
			return nil, fmt.Errorf("the consumer %s needs a name, a profile, an https issuer and the hash of its key", name)
		}
		for parameter := range c.Parameters {
			if reserved[parameter] {
				return nil, fmt.Errorf("the consumer %s names the parameter %s, which the sign-in sets itself", name, parameter)
			}
		}
		for _, way := range c.Both {
			if !slices.Contains(c.Ways, way) {
				return nil, fmt.Errorf("the consumer %s names %s as going both ways, which is none of its ways", name, way)
			}
		}
		if other, twice := keys[c.KeyHash]; twice {
			return nil, fmt.Errorf("the consumers %s and %s share a key", other, name)
		}
		keys[c.KeyHash] = name
	}
	return consumers, nil
}

// connectionOf is a consumer's one connection.
func (c Consumer) connectionOf(name string) Connection {
	return Connection{
		Name: name, Issuer: c.Issuer, Scopes: append([]string(nil), c.Scopes...),
		Consumer: name, Profile: c.Profile, Parameters: c.Parameters, Ways: append([]string(nil), c.Ways...),
		Both: append([]string(nil), c.Both...),
	}
}

// Linker links a person to a component that vouches for them at the
// tenant's realm, on that person's own token: a bridge to the home writes to
// the home as the person from then on.
type Linker interface {
	Link(ctx context.Context, profile, personToken string) error
}

// kept is what the confidant keeps for one person and one connection.
type kept struct {
	Client     Client `json:"client"`
	Token      string `json:"token_endpoint"`
	Revocation string `json:"revocation_endpoint,omitempty"`
	Resource   string `json:"resource"`
	Refresh    string `json:"refresh_token,omitempty"`
	Access     string `json:"access_token"`
	// Asked are the scopes the sign-in asked for, and Granted what the
	// service said it gave, where it said.
	Asked   []string `json:"asked,omitempty"`
	Granted []string `json:"granted,omitempty"`
	// Expires is when Access runs out, in seconds since the epoch; 0 where
	// the service did not say.
	Expires int64 `json:"expires_at"`
}

// Confidant is where the lasting part of a connection is kept.
type Confidant interface {
	// Put keeps value for person under name. personToken is the person's
	// own token, needed for the first entry kept for them, or "".
	Put(ctx context.Context, person, name, value, personToken string) error
	// Get reads it; found is false where nothing is kept.
	Get(ctx context.Context, person, name string) (value string, found bool, err error)
	Delete(ctx context.Context, person, name string) error
}

// ErrNotConnected is a person who has no connection, or whose connection
// the service no longer honors: they have to connect again on the page.
var ErrNotConnected = errors.New("this person is not connected to the service")

// pending is a sign-in a person started and has not come back from.
type pending struct {
	person     string
	connection Connection
	server     Authority
	client     Client
	verifier   string
	redirect   string
	// desktop: the sign-in was started in the desktop, and the person goes
	// back there.
	desktop bool
	at      time.Time

	// A sign-in by device code has no verifier and no redirect, and these
	// in their place: the code the token endpoint is asked with, how long
	// to wait between two questions, when it was last asked, and when the
	// code runs out.
	device   string
	interval time.Duration
	asked    time.Time
	until    time.Time
}

// pendingFor is how long a person has to come back from the service.
const pendingFor = 10 * time.Minute

// Service is the liaison's logic.
type Service struct {
	OAuth     *OAuth
	Confidant Confidant
	// ClientName is the name the liaison registers under at a service.
	ClientName string
	// Clients are the clients registered by hand, by the authorization
	// server each is a client of (ClientsFrom). The liaison signs people in
	// as one of them where it has one, and registers itself where not.
	Clients map[string]Client
	// Consumers are the bridges to the home the platform wrote down, by the
	// name each is installed under (ConsumersFrom). Set before serving.
	Consumers map[string]Consumer
	// Linker links a person who connects a consumer's connection to that
	// consumer. Nil, such a connection cannot be made.
	Linker Linker
	Now    func() time.Time

	mu          sync.Mutex
	connections map[string]Connection
	waiting     map[string]pending
	// renewing serializes renewals per person and connection: a service
	// that rotates the lasting credential honors each one once.
	renewing map[string]*sync.Mutex
	// reports are what the consumers said of their last round, by connection
	// and person. Held in memory: a consumer says it again every round.
	reports map[string][]KindReport
	// answers are what a person answered for the deletions a consumer
	// holds, by connection and person, then by kind. Held in memory with
	// the reports they answer.
	answers map[string]map[string]HeldAnswer
}

// NewService returns a Service.
func NewService(oauth *OAuth, confidant Confidant, clientName string) *Service {
	return &Service{
		OAuth: oauth, Confidant: confidant, ClientName: clientName, Now: time.Now,
		connections: map[string]Connection{}, waiting: map[string]pending{}, renewing: map[string]*sync.Mutex{},
		reports: map[string][]KindReport{}, answers: map[string]map[string]HeldAnswer{},
	}
}

// Tell replaces the connections the chaperone told the liaison of. One that
// is not a name with two https addresses is left out, and so is one under
// the name of a consumer: that name is the platform's.
func (s *Service) Tell(connections []Connection) int {
	known := map[string]Connection{}
	for _, c := range connections {
		if _, taken := s.Consumers[c.Name]; c.valid() && !taken {
			// Only what a caller may say: the rest is the platform's.
			known[c.Name] = Connection{Name: c.Name, URL: c.URL, Issuer: c.Issuer, Scopes: c.Scopes}
		}
	}
	s.mu.Lock()
	s.connections = known
	s.mu.Unlock()
	return len(known)
}

// Connections are the known connections, by name: those the chaperone told,
// and each consumer's.
func (s *Service) Connections() []Connection {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := make([]Connection, 0, len(s.connections)+len(s.Consumers))
	for _, c := range s.connections {
		all = append(all, c)
	}
	for name, c := range s.Consumers {
		all = append(all, c.connectionOf(name))
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	return all
}

func (s *Service) connection(name string) (Connection, bool) {
	if c, ok := s.Consumers[name]; ok {
		return c.connectionOf(name), true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.connections[name]
	return c, ok
}

// BothOf are the ways of a consumer approved to go both ways now, as the
// platform wrote them down. Nil for the chaperone and for a consumer that
// has none.
func (s *Service) BothOf(consumer string) []string {
	return append([]string(nil), s.Consumers[consumer].Both...)
}

// ConsumerOf is the name of the consumer whose key hashes to hash, or "".
func (s *Service) ConsumerOf(hash string) string {
	for name, c := range s.Consumers {
		if subtle.ConstantTimeCompare([]byte(c.KeyHash), []byte(hash)) == 1 {
			return name
		}
	}
	return ""
}

// KindReport is what a consumer says of its last round for one person and
// one kind of data.
type KindReport struct {
	// Name is the way: files, calendars, contacts.
	Name string `json:"name"`
	// At is when the round ended, in seconds since the epoch.
	At int64 `json:"at"`
	// OK is false for a round that failed.
	OK bool `json:"ok"`
	// Detail is one sentence for the person, where there is something to
	// say.
	Detail string `json:"detail,omitempty"`
	// Items are how many items are kept in step.
	Items int64 `json:"items"`
	// Held are the deletions of this kind the consumer holds until the
	// person decides; nil where it holds none.
	Held *Held `json:"held,omitempty"`
}

// Held are deletions a consumer that writes back holds instead of carrying
// them out at the service, because they are many.
type Held struct {
	// Count is how many deletions are held.
	Count int64 `json:"count"`
	// Token stands for exactly that set of deletions. It is the consumer's
	// to say and is told to nobody but that consumer.
	Token string `json:"token,omitempty"`
	// Answer is what the person answered for that set, Release or Restore;
	// empty until they have. It is the liaison's to say.
	Answer string `json:"answer,omitempty"`
}

// What a person answers for held deletions.
const (
	// Release has the held items moved to the trash at the service.
	Release = "release"
	// Restore has the held items brought back into the home.
	Restore = "restore"
)

// maxHeldToken is the longest token a consumer may name held deletions by.
const maxHeldToken = 128

// Valid reports whether h is what a consumer may report: at least one
// deletion, under a token of a length the liaison keeps.
func (h *Held) Valid() bool {
	return h.Count > 0 && h.Token != "" && len(h.Token) <= maxHeldToken
}

// HeldAnswer is a person's answer for the deletions a consumer holds under
// Token.
type HeldAnswer struct {
	Token  string `json:"token"`
	Answer string `json:"answer"`
}

// ErrNothingHeld is returned for an answer where the consumer holds no
// deletions of that kind for the person.
var ErrNothingHeld = errors.New("nothing is held there")

// ErrHeldChanged is returned for an answer that names another count than is
// held now: the person answered for a set the consumer holds no longer.
var ErrHeldChanged = errors.New("what is held there changed")

// Report keeps what a consumer says of its last round for a person. Only
// the kinds the connection keeps in step are taken, each once, and a
// sentence is cut to a length a page shows. A person's answer for held
// deletions is kept only while the consumer names the same token: it is
// dropped where the kind holds nothing now, or holds another set.
func (s *Service) Report(connection, person string, kinds []KindReport) {
	c, ok := s.connection(connection)
	if !ok || c.Consumer == "" || person == "" {
		return
	}
	var kept []KindReport
	for _, way := range c.Ways {
		for _, k := range kinds {
			if k.Name != way {
				continue
			}
			if len(k.Detail) > 300 {
				k.Detail = k.Detail[:300]
			}
			if k.Held != nil {
				if !k.Held.Valid() {
					k.Held = nil
				} else {
					k.Held = &Held{Count: k.Held.Count, Token: k.Held.Token}
				}
			}
			kept = append(kept, k)
			break
		}
	}
	key := connection + "/" + person
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reports[key] = kept
	answered := map[string]HeldAnswer{}
	for _, k := range kept {
		if answer, ok := s.answers[key][k.Name]; ok && k.Held != nil && k.Held.Token == answer.Token {
			answered[k.Name] = answer
		}
	}
	if len(answered) == 0 {
		delete(s.answers, key)
		return
	}
	s.answers[key] = answered
}

// Answer keeps what person answers for the deletions of kind the consumer
// of connection holds for them: Release or Restore, with the token of the
// set held now. Count is how many deletions the person was shown: an answer
// is kept only for the set of that many, so that none reaches a set the
// person has not seen. A later answer for the same set replaces an earlier
// one.
func (s *Service) Answer(person, connection, kind, answer string, count int64) error {
	if answer != Release && answer != Restore {
		return errors.New("an answer is release or restore")
	}
	key := connection + "/" + person
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.reports[key] {
		if k.Name != kind || k.Held == nil {
			continue
		}
		if k.Held.Count != count {
			return ErrHeldChanged
		}
		if s.answers[key] == nil {
			s.answers[key] = map[string]HeldAnswer{}
		}
		s.answers[key][kind] = HeldAnswer{Token: k.Held.Token, Answer: answer}
		return nil
	}
	return ErrNothingHeld
}

// HeldOf are person's answers for the deletions the consumer of connection
// holds, by kind, each with the token it answers. Nil where there is none.
func (s *Service) HeldOf(connection, person string) map[string]HeldAnswer {
	s.mu.Lock()
	defer s.mu.Unlock()
	answers := s.answers[connection+"/"+person]
	if len(answers) == 0 {
		return nil
	}
	held := make(map[string]HeldAnswer, len(answers))
	for kind, answer := range answers {
		held[kind] = answer
	}
	return held
}

// Status is a person's connection as their page shows it.
type Status struct {
	Connected bool
	// Reconnect: the person was asked for other scopes than are asked for
	// now, so they sign in again: for what was added, or to give no more
	// than is still asked for.
	Reconnect bool
	// Rounds are what the consumer said of its last round. What it holds
	// is given without its token and with the person's answer.
	Rounds []KindReport
}

// StatusOf is person's connection as their page shows it.
func (s *Service) StatusOf(ctx context.Context, person string, connection Connection) (Status, error) {
	raw, found, err := s.Confidant.Get(ctx, person, connection.Name)
	if err != nil || !found {
		return Status{}, err
	}
	status := Status{Connected: true}
	if connection.Consumer == "" {
		return status, nil
	}
	var entry kept
	if json.Unmarshal([]byte(raw), &entry) == nil {
		asked := map[string]bool{}
		for _, scope := range entry.Asked {
			asked[scope] = true
		}
		wanted := map[string]bool{}
		for _, scope := range connection.Scopes {
			wanted[scope] = true
			status.Reconnect = status.Reconnect || !asked[scope]
		}
		// A way that goes one way again asks for less: the person holds
		// more at the service than the connection needs until they sign in
		// again.
		for _, scope := range entry.Asked {
			status.Reconnect = status.Reconnect || !wanted[scope]
		}
	}
	key := connection.Name + "/" + person
	s.mu.Lock()
	for _, k := range s.reports[key] {
		if k.Held != nil {
			k.Held = &Held{Count: k.Held.Count, Answer: s.answers[key][k.Name].Answer}
		}
		status.Rounds = append(status.Rounds, k)
	}
	s.mu.Unlock()
	return status, nil
}

// Connected reports whether something is kept for person at connection.
func (s *Service) Connected(ctx context.Context, person, connection string) (bool, error) {
	_, found, err := s.Confidant.Get(ctx, person, connection)
	return found, err
}

// Begin starts a sign-in of person at connection and answers where to send
// them. redirect is the liaison's own address a sign-in comes back to;
// desktop says the person started it in the desktop and goes back there.
func (s *Service) Begin(ctx context.Context, person, name, redirect string, desktop bool) (string, error) {
	connection, ok := s.connection(name)
	if !ok {
		return "", fmt.Errorf("no installed bridge is named %s, or it names no sign-in", name)
	}
	if connection.Consumer != "" && s.Linker == nil {
		return "", errors.New("this liaison cannot link a person to a bridge, so nobody can connect one")
	}
	server, err := s.OAuth.Discover(ctx, connection.Issuer)
	if err != nil {
		return "", err
	}
	client, configured := s.configured(connection.Issuer)
	if client.Device {
		return "", errors.New("people sign in at this service by device code, not by being sent there")
	}
	if !configured {
		if client, err = s.OAuth.Register(ctx, server, s.ClientName, redirect); err != nil {
			return "", err
		}
	}
	client = client.As(server)
	state, verifier := random(24), Verifier()
	s.wait(state, pending{person: person, connection: connection, server: server, client: client,
		verifier: verifier, redirect: redirect, desktop: desktop, at: s.Now()})
	return AuthorizeURL(server, client, redirect, state, verifier, connection.URL, connection.Scopes, connection.Parameters), nil
}

// wait keeps a sign-in a person started under state, and drops those nobody
// came back for.
func (s *Service) wait(state string, p pending) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for old, other := range s.waiting {
		if p.at.Sub(other.at) > pendingFor {
			delete(s.waiting, old)
		}
	}
	s.waiting[state] = p
}

// ByCode reports whether people sign in at connection by device code: the
// client configured for its authorization server is a public one made for
// that.
func (s *Service) ByCode(name string) bool {
	connection, ok := s.connection(name)
	if !ok {
		return false
	}
	client, _ := s.configured(connection.Issuer)
	return client.Device
}

// Shown is a sign-in by device code as the person who started it sees it.
type Shown struct {
	// State names the sign-in when the liaison is asked whether the person
	// has confirmed.
	State string `json:"state"`
	// Code is what the person enters at the service, and At where.
	Code string `json:"code"`
	At   string `json:"at"`
	// ExpiresIn is how long they have, and Interval how long to wait between
	// two questions, both in seconds.
	ExpiresIn int64 `json:"expires_in"`
	Interval  int64 `json:"interval"`
}

// BeginByCode starts a sign-in of person at a connection people sign in at
// by device code (ByCode), and answers the code they confirm at the service.
// The code is asked for the person who is signed in here and is shown to
// nobody else.
func (s *Service) BeginByCode(ctx context.Context, person, name string, desktop bool) (Shown, error) {
	connection, ok := s.connection(name)
	if !ok {
		return Shown{}, fmt.Errorf("no installed bridge is named %s, or it names no sign-in", name)
	}
	if connection.Consumer != "" && s.Linker == nil {
		return Shown{}, errors.New("this liaison cannot link a person to a bridge, so nobody can connect one")
	}
	client, _ := s.configured(connection.Issuer)
	if !client.Device {
		return Shown{}, errors.New("people do not sign in at this service by device code")
	}
	server, err := s.OAuth.Discover(ctx, connection.Issuer)
	if err != nil {
		return Shown{}, err
	}
	code, err := s.OAuth.AskDeviceCode(ctx, server, client, connection.URL, connection.Scopes)
	if err != nil {
		return Shown{}, err
	}
	now := s.Now()
	holds := time.Duration(code.ExpiresIn) * time.Second
	if holds > pendingFor {
		holds = pendingFor
	}
	state := random(24)
	s.wait(state, pending{person: person, connection: connection, server: server, client: client, desktop: desktop,
		at: now, device: code.Device, interval: time.Duration(code.Interval) * time.Second, asked: now, until: now.Add(holds)})
	return Shown{State: state, Code: code.User, At: code.At, ExpiresIn: int64(holds / time.Second), Interval: code.Interval}, nil
}

// slowDown is how much longer the liaison waits between two questions once
// a service asks to be asked less often (RFC 8628 §3.5).
const slowDown = 5 * time.Second

// Confirm asks whether the person has confirmed the device code of the
// sign-in state names, and finishes the sign-in where they have. Until
// then the answer is ErrPending, with how many seconds to wait before
// asking again: the service is asked no more often than it said, however
// often the liaison is. ErrDeclined says the person said no at the service.
func (s *Service) Confirm(ctx context.Context, person, personToken, state string) (name string, desktop bool, wait int64, err error) {
	now := s.Now()
	s.mu.Lock()
	p, ok := s.waiting[state]
	if !ok || p.device == "" || p.person != person || !now.Before(p.until) {
		if ok && p.person == person {
			delete(s.waiting, state)
		}
		s.mu.Unlock()
		return "", ok && p.person == person && p.desktop, 0, errors.New("this sign-in was not started here, or took too long: start it again")
	}
	if next := p.asked.Add(p.interval); now.Before(next) {
		s.mu.Unlock()
		return "", p.desktop, int64(next.Sub(now)/time.Second) + 1, ErrPending
	}
	p.asked = now
	s.waiting[state] = p
	s.mu.Unlock()

	grant, err := s.OAuth.Redeem(ctx, p.server.Token, p.client, p.device, p.connection.URL)
	switch {
	case errors.Is(err, ErrSlowDown):
		s.mu.Lock()
		if still, ok := s.waiting[state]; ok {
			still.interval += slowDown
			p = still
			s.waiting[state] = still
		}
		s.mu.Unlock()
		return "", p.desktop, int64(p.interval / time.Second), ErrPending
	case errors.Is(err, ErrPending):
		return "", p.desktop, int64(p.interval / time.Second), ErrPending
	case errors.Is(err, ErrDeclined), errors.Is(err, ErrGrantRefused):
		s.take1(state)
		return "", p.desktop, 0, err
	case err != nil:
		// The service could not be asked: the code still holds.
		return "", p.desktop, int64(p.interval / time.Second), err
	}
	// The code is spent: nobody confirms it twice.
	if _, mine := s.take1(state); !mine {
		return "", p.desktop, 0, errors.New("this sign-in was finished already")
	}
	if err := s.settle(ctx, p, grant, person, personToken); err != nil {
		return "", p.desktop, 0, err
	}
	return p.connection.Name, p.desktop, 0, nil
}

// Complete finishes the sign-in state names, for the person who came back
// with it. personToken is that person's own token: with it the confidant
// keeps the first entry for them. desktop says where the person goes back
// to, and is known whenever the sign-in was started here by this person.
func (s *Service) Complete(ctx context.Context, person, personToken, state, code string) (name string, desktop bool, err error) {
	p, ok := s.take1(state)
	if !ok || p.device != "" || s.Now().Sub(p.at) > pendingFor || code == "" {
		return "", false, errors.New("this sign-in was not started here, or took too long: start it again")
	}
	if p.person != person {
		return "", false, errors.New("this sign-in was started by somebody else")
	}
	grant, err := s.OAuth.Exchange(ctx, p.server.Token, p.client, code, p.verifier, p.redirect, p.connection.URL)
	if err != nil {
		return "", p.desktop, err
	}
	if err := s.settle(ctx, p, grant, person, personToken); err != nil {
		return "", p.desktop, err
	}
	return p.connection.Name, p.desktop, nil
}

// settle keeps what the service granted for the sign-in p, as person's.
func (s *Service) settle(ctx context.Context, p pending, grant Grant, person, personToken string) error {
	entry := kept{Client: p.client, Token: p.server.Token, Revocation: p.server.Revocation, Resource: p.connection.URL,
		Asked: p.connection.Scopes}
	s.take(&entry, grant)
	// A bridge to the home acts for the person while they are away: the
	// person is linked to it here, on their own token and by their own
	// sign-in at the service, before anything is kept for it.
	if p.connection.Consumer != "" {
		if s.Linker == nil {
			return errors.New("this liaison cannot link a person to a bridge")
		}
		if err := s.Linker.Link(ctx, p.connection.Profile, personToken); err != nil {
			return err
		}
	}
	return s.keep(ctx, person, p.connection.Name, entry, personToken)
}

// Forget drops the sign-in state names, which the service turned down, and
// says whether this person started it in the desktop.
func (s *Service) Forget(person, state string) (desktop bool) {
	p, ok := s.take1(state)
	return ok && p.person == person && p.desktop
}

// take1 removes and returns the sign-in state names.
func (s *Service) take1(state string) (pending, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.waiting[state]
	delete(s.waiting, state)
	return p, ok
}

// take puts what a token endpoint answered into entry. A service that hands
// no new lasting credential leaves the one held.
func (s *Service) take(entry *kept, grant Grant) {
	entry.Access = grant.AccessToken
	if grant.RefreshToken != "" {
		entry.Refresh = grant.RefreshToken
	}
	entry.Expires = 0
	if grant.ExpiresIn > 0 {
		entry.Expires = s.Now().Unix() + grant.ExpiresIn
	}
	if granted := strings.Fields(grant.Scope); len(granted) > 0 {
		entry.Granted = granted
	}
}

// issuerKey is an authorization server's address as clients are looked up by.
func issuerKey(issuer string) string { return strings.TrimRight(issuer, "/") }

// ClientsFrom reads the clients registered by hand from raw: a JSON object
// of entries, each with the authorization server (issuer), the client's id
// (client_id) and its secret (client_secret, absent for a public client).
// One marked device is a public client people sign in as by device code,
// and holds no secret. The entries' names are for whoever writes them. An
// entry without an https issuer or an id is an error, as are two for one
// server and a device client with a secret.
func ClientsFrom(raw string) (map[string]Client, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var entries map[string]struct {
		Issuer string `json:"issuer"`
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
		Device bool   `json:"device"`
	}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, errors.New("the registered clients are not a JSON object of entries")
	}
	clients := map[string]Client{}
	for name, e := range entries {
		// An entry nobody has filled in yet is no client.
		if e.Issuer == "" && e.ID == "" && e.Secret == "" && !e.Device {
			continue
		}
		if !secure(e.Issuer) || e.ID == "" {
			return nil, fmt.Errorf("the registered client %s needs an https issuer and a client_id", name)
		}
		key := issuerKey(e.Issuer)
		if _, twice := clients[key]; twice {
			return nil, fmt.Errorf("two registered clients name the authorization server %s", e.Issuer)
		}
		if e.Device && e.Secret != "" {
			return nil, fmt.Errorf("the registered client %s is one people sign in as by device code, which holds no secret", name)
		}
		clients[key] = Client{ID: e.ID, Secret: e.Secret, Configured: true, Device: e.Device}
	}
	return clients, nil
}

// configured is the client registered by hand at issuer, where there is one.
func (s *Service) configured(issuer string) (Client, bool) {
	client, ok := s.Clients[issuerKey(issuer)]
	return client, ok
}

// own puts the secret of a configured client back into what was kept
// without it. A client that is configured no longer, or under another id,
// cannot be signed in as: the person connects again.
func (s *Service) own(entry *kept, issuer string) error {
	if !entry.Client.Configured {
		return nil
	}
	client, ok := s.configured(issuer)
	if !ok || client.ID != entry.Client.ID || client.Device != entry.Client.Device {
		return ErrNotConnected
	}
	entry.Client.Secret = client.Secret
	return nil
}

func (s *Service) keep(ctx context.Context, person, name string, entry kept, personToken string) error {
	// A configured client's secret is the liaison's configuration: it is
	// not kept with each person, so replacing it there replaces it for all.
	if entry.Client.Configured {
		entry.Client.Secret = ""
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	return s.Confidant.Put(ctx, person, name, string(raw), personToken)
}

func (s *Service) read(ctx context.Context, person, name string) (kept, error) {
	var entry kept
	raw, found, err := s.Confidant.Get(ctx, person, name)
	if err != nil {
		return entry, err
	}
	if !found || json.Unmarshal([]byte(raw), &entry) != nil || entry.Access == "" {
		return entry, ErrNotConnected
	}
	return entry, nil
}

// renewEarly is how long before an access credential runs out it is
// renewed, so that one handed out lasts for the call it is for.
const renewEarly = 2 * time.Minute

// ErrNotYours is a consumer asking for a connection that is another's.
var ErrNotYours = errors.New("this connection is not this caller's")

// CredentialFor is Credential for one consumer: consumer is the bridge to
// the home that asks, or "" for the chaperone. Each is handed the
// credentials of its own connections and of no other, and with them the
// scopes the person gave at the service: what the service said it granted,
// or what was asked for where it did not say.
//
// Those scopes say what the person gave, not what the bridge may do with it:
// which of its ways go both ways is the platform's to say (BothOf), and is
// told beside them.
func (s *Service) CredentialFor(ctx context.Context, consumer, person, name string) (string, int64, []string, error) {
	connection, ok := s.connection(name)
	if ok && connection.Consumer != consumer {
		return "", 0, nil, ErrNotYours
	}
	credential, expires, err := s.Credential(ctx, person, name)
	if err != nil {
		return "", 0, nil, err
	}
	entry, err := s.read(ctx, person, name)
	if err != nil {
		return "", 0, nil, err
	}
	scopes := entry.Granted
	if len(scopes) == 0 {
		scopes = entry.Asked
	}
	return credential, expires, scopes, nil
}

// Credential is a short credential to call connection's service as
// person, and when it runs out (0 where the service did not say). The
// lasting credential never leaves the liaison.
func (s *Service) Credential(ctx context.Context, person, name string) (string, int64, error) {
	connection, ok := s.connection(name)
	if !ok {
		return "", 0, fmt.Errorf("no installed bridge is named %s, or it names no sign-in", name)
	}
	lock := s.lockFor(person + "/" + name)
	lock.Lock()
	defer lock.Unlock()

	entry, err := s.read(ctx, person, name)
	if err != nil {
		return "", 0, err
	}
	// What is kept is for the server it was obtained for: an entry whose
	// address changed since is not presented at the new one.
	if entry.Resource != connection.URL {
		return "", 0, ErrNotConnected
	}
	if entry.Expires == 0 || s.Now().Add(renewEarly).Unix() < entry.Expires {
		return entry.Access, entry.Expires, nil
	}
	if entry.Refresh == "" {
		return "", 0, ErrNotConnected
	}
	if err := s.own(&entry, connection.Issuer); err != nil {
		return "", 0, err
	}
	grant, err := s.OAuth.Refresh(ctx, entry.Token, entry.Client, entry.Refresh, entry.Resource)
	if errors.Is(err, ErrGrantRefused) {
		return "", 0, ErrNotConnected
	}
	if err != nil {
		return "", 0, err
	}
	s.take(&entry, grant)
	// The person is away: the entry is theirs already, and is replaced with
	// the liaison's key alone.
	if err := s.keep(ctx, person, name, entry, ""); err != nil {
		return "", 0, err
	}
	return entry.Access, entry.Expires, nil
}

func (s *Service) lockFor(key string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renewing[key] == nil {
		s.renewing[key] = &sync.Mutex{}
	}
	return s.renewing[key]
}

// Disconnect gives up person's connection: the service is told where it
// takes that, and what was kept is removed either way.
func (s *Service) Disconnect(ctx context.Context, person, name string) error {
	if !connectionName.MatchString(name) {
		return errors.New("that is not a connection's name")
	}
	if entry, err := s.read(ctx, person, name); err == nil {
		token := entry.Refresh
		if token == "" {
			token = entry.Access
		}
		// Best effort: a service that cannot be told must not keep the
		// person connected here.
		connection, _ := s.connection(name)
		if s.own(&entry, connection.Issuer) == nil {
			_ = s.OAuth.Revoke(ctx, entry.Revocation, entry.Client, token)
		}
	}
	s.mu.Lock()
	delete(s.reports, name+"/"+person)
	delete(s.answers, name+"/"+person)
	s.mu.Unlock()
	return s.Confidant.Delete(ctx, person, name)
}

// RegistrarLinker links people at the platform's registrar, with the token
// the front door handed the liaison's page for the person: the registrar
// takes it for a component whose profile names the liaison as the page that
// asks people (requires.services.vouching.consent).
type RegistrarLinker struct {
	base   string
	tenant string
	http   *http.Client
}

// NewRegistrarLinker links the people of tenant at the registrar at base.
func NewRegistrarLinker(base, tenant string, client *http.Client) *RegistrarLinker {
	if client == nil {
		client = &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &RegistrarLinker{base: strings.TrimRight(base, "/"), tenant: tenant, http: client}
}

// Link implements Linker.
func (l *RegistrarLinker) Link(ctx context.Context, profile, personToken string) error {
	if personToken == "" {
		return errors.New("a person is linked to a bridge on their own token, and none came with this sign-in")
	}
	address := l.base + "/v1/tenants/" + url.PathEscape(l.tenant) + "/vouching/" + url.PathEscape(profile) + "/link"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+personToken)
	resp, err := l.http.Do(req)
	if err != nil {
		return fmt.Errorf("the registrar could not be asked: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the registrar answered %d to linking the person to %s", resp.StatusCode, profile)
	}
	return nil
}

// ConfidantClient asks the platform's confidant, with the liaison's own
// component key.
type ConfidantClient struct {
	base string
	key  string
	http *http.Client
}

// NewConfidantClient asks the confidant at base with key.
func NewConfidantClient(base, key string, client *http.Client) *ConfidantClient {
	if client == nil {
		client = &http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	return &ConfidantClient{base: strings.TrimRight(base, "/"), key: key, http: client}
}

func (c *ConfidantClient) do(ctx context.Context, method, person, name string, body []byte, personToken string) (*http.Response, error) {
	address := c.base + "/v1/people/" + url.PathEscape(person) + "/secrets/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if personToken != "" {
		req.Header.Set("Gentian-Person-Token", personToken)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("the confidant could not be asked: %w", err)
	}
	return resp, nil
}

// Put implements Confidant.
func (c *ConfidantClient) Put(ctx context.Context, person, name, value, personToken string) error {
	body, _ := json.Marshal(map[string]string{"value": value})
	resp, err := c.do(ctx, http.MethodPut, person, name, body, personToken)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the confidant answered %d", resp.StatusCode)
	}
	return nil
}

// Get implements Confidant.
func (c *ConfidantClient) Get(ctx context.Context, person, name string) (string, bool, error) {
	resp, err := c.do(ctx, http.MethodGet, person, name, nil, "")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", false, fmt.Errorf("the confidant answered %d", resp.StatusCode)
	}
	var out struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", false, fmt.Errorf("the confidant's answer could not be read: %w", err)
	}
	return out.Value, out.Value != "", nil
}

// Delete implements Confidant.
func (c *ConfidantClient) Delete(ctx context.Context, person, name string) error {
	resp, err := c.do(ctx, http.MethodDelete, person, name, nil, "")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("the confidant answered %d", resp.StatusCode)
	}
	return nil
}

// NoConfidant stands in on a platform that keeps no secrets of people:
// nothing is kept and nothing is found, and every use says why.
type NoConfidant struct{}

var errNoConfidant = errors.New("this platform keeps no secrets of people: connections need a platform with the confidant")

// Put implements Confidant.
func (NoConfidant) Put(context.Context, string, string, string, string) error { return errNoConfidant }

// Get implements Confidant.
func (NoConfidant) Get(context.Context, string, string) (string, bool, error) {
	return "", false, errNoConfidant
}

// Delete implements Confidant.
func (NoConfidant) Delete(context.Context, string, string) error { return errNoConfidant }
