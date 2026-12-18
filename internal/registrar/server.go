/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package registrar keeps the list of people: it invites them, has the
// operator give them positions and roles, and removes them, at Keycloak,
// for the person entitled to ask
// (control-plane.md §4.4).
//
// It is a process of its own for the reason the director and the custodian
// are. The director holds the credential that pushes to git; while it also
// held a Keycloak credential for every realm, one process could rewrite what
// the cluster runs and who may sign in to it. The registrar holds the
// Keycloak credential and nothing else that stands: no git, no vault, and in
// the cluster only the right to read the tenants and the Cluster claim.
//
// Every route follows the director's four steps and none may skip one:
// establish who is calling from a verified token, name the relation the route
// requires, ask OpenFGA, and only then act. A route is registered together
// with its relation, so a handler that forgot to authorize is not something
// this package can express. The paths, the relations and the bodies are the
// ones the director served; a caller changes the address it calls and
// nothing else.
//
// Two callers are not a person, and present the key the operator gave them:
// a component that vouches for people, which may read and take away the
// links to itself (vouching.go), and a component a tenant lets give some of
// its positions, which may give and take exactly those (position_givers.go).
// A third, a component a tenant lets make accounts in its realm, may make
// one for an address it vouches for (accounts.go). Each on its own routes
// and no other.
//
// One thing it will not do for anybody: change who holds a platform role.
// That rule lives in internal/registrar/identity/guard.go, on the way every
// write leaves.
package registrar

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
	"github.com/gentian-org/gentian-os/internal/registrar/record"
)

// Authenticator establishes the caller's identity from a request.
type Authenticator interface {
	FromRequest(r *http.Request) (*authn.Identity, error)
}

// Identity is the part of the Keycloak client this API uses. An interface so
// the routes can be tested without a realm, and so nothing here can reach a
// method that was not meant to be reachable from a request.
type Identity interface {
	Realm(name string) (identity.Realm, error)
	People(ctx context.Context, r identity.Realm, search string, limit int) ([]identity.Person, error)
	Person(ctx context.Context, r identity.Realm, id string) (identity.Person, error)
	Invite(ctx context.Context, r identity.Realm, inv identity.Invitation) (identity.Person, error)
	ZoneLanding(ctx context.Context, r identity.Realm, clientID string) string
	SendPasswordReset(ctx context.Context, r identity.Realm, userID, clientID, redirectURI string) error
	UpdatePerson(ctx context.Context, r identity.Realm, id string, u identity.PersonUpdate) (identity.Person, error)
	RemovePerson(ctx context.Context, r identity.Realm, id string) error
	RequireTOTP(ctx context.Context, r identity.Realm, id string, mail bool, clientID, redirectURI string) error
	RemoveTOTP(ctx context.Context, r identity.Realm, id string) error
	FindUser(ctx context.Context, r identity.Realm, username string) (identity.Person, error)
	ActivateAccount(ctx context.Context, r identity.Realm, id, email string, requireMFA bool, clientID, redirectURI string) (identity.Activation, error)
	ShowInvitationLink(ctx context.Context, r identity.Realm, id string, requireMFA bool, clientID, redirectURI string) (identity.Activation, error)
	UserCount(ctx context.Context, r identity.Realm) (int, error)
	VouchingLinked(ctx context.Context, r identity.Realm, id, profile string) (bool, error)
	VouchingPeople(ctx context.Context, r identity.Realm, profile string) ([]string, error)
	LinkVouching(ctx context.Context, r identity.Realm, id, profile string) error
	UnlinkVouching(ctx context.Context, r identity.Realm, id, profile string) error
	DevicePasswords(ctx context.Context, r identity.Realm, id string) ([]identity.DevicePassword, error)
	CreateDevicePassword(ctx context.Context, r identity.Realm, id, name string, ways []string) (identity.NewDevicePassword, error)
	RevokeDevicePassword(ctx context.Context, r identity.Realm, id, passwordID string) error
	Sessions(ctx context.Context, r identity.Realm, id string) ([]identity.Session, error)
	EndSession(ctx context.Context, r identity.Realm, id, sessionID string) error
	CommissionAccount(ctx context.Context, r identity.Realm, req identity.Commission) (identity.Commissioned, error)
	CreateServiceIdentity(ctx context.Context, r identity.Realm, name, displayName string) (identity.ServiceIdentity, error)
	ServiceIdentities(ctx context.Context, r identity.Realm) ([]identity.ServiceIdentity, error)
}

// ConsentVerifier verifies a person's token that is made out to a component
// and not to this API: the one a consent page holds (vouching.go).
type ConsentVerifier interface {
	VerifyFor(ctx context.Context, raw, audience string) (*authn.Identity, error)
}

// Config assembles a Server.
type Config struct {
	Authn Authenticator
	// Consent verifies the token of a consent page, on the one route that
	// takes one. Nil accepts none.
	Consent ConsentVerifier
	Authz   authz.Checker
	// Tenants answers which realm a tenant's people live in. The director
	// read that from git; the registrar has no git and reads the cluster.
	Tenants Tenants
	// Identity is how the registrar speaks for Keycloak. It holds one
	// credential per realm and can name no other, so what it can reach is
	// decided by what the operator handed it rather than by what a handler
	// remembered to check.
	Identity Identity
	// Record is the durable record of who was allowed to ask for a change to
	// a person. Optional: a cluster whose database has not been provisioned
	// keeps the log line and nothing else, which is a worse record rather
	// than a registrar that does not start.
	Record *record.Store
	// Mailboxes is where what was decided about a removed person's mailbox
	// is written down for the operator, and read back. Optional: without it
	// a person who has a mailbox cannot be removed through here, because
	// the decision the removal requires could not be kept.
	Mailboxes Mailboxes
	// AlertSubscriptions is where who is mailed which alerts is kept
	// (alert_subscriptions.go). Optional: without it the routes answer that
	// this registrar keeps none.
	AlertSubscriptions AlertSubscriptions
	Log                *slog.Logger
	// Cluster is the id of the one cluster this registrar serves: the object
	// cluster verbs are checked against, and the only {c} the routes accept.
	Cluster string
	// InviteClientID overrides the client an invitation link names. Empty
	// derives it from the realm, which is right on every cluster but one --
	// see inviteClientID. InviteRedirectURI is where the link lands, and is
	// empty to read it off the zone client.
	InviteClientID    string
	InviteRedirectURI string
	// DesktopAPI is where a tenant's desktop API answers, with %s for the
	// tenant: the settings templates live there, and the registrar relays
	// the caller's own token to them. Empty means templates are not offered.
	DesktopAPI string
	// VouchingKeys is the list of components that vouch for people, each
	// with the hash of its own key, as the operator writes it. Optional:
	// with none, no component is recognized by its key, and the people who
	// may take a link away still can (vouching.go).
	VouchingKeys *VouchingKeys
	// PositionGivers is the list of components tenants let give some of
	// their positions, each with the hash of its own key and what it may
	// give where, as the operator writes it. Optional: with none, no
	// component gives a position here (position_givers.go).
	PositionGivers *PositionGivers
	// AccountCommissioners is the list of components tenants let make
	// accounts in their realm, each with the hash of its own key and the
	// tenants that name it, as the operator writes it. Optional: with none,
	// no component makes an account here (accounts.go).
	AccountCommissioners *AccountCommissioners
	// Invitations is where a request to invite a tenant's administrator is
	// kept until the tenant is ready (invitations.go). Optional: without it
	// such a request is refused, and the administrator is activated by
	// somebody who waits for the tenant, as before.
	Invitations Invitations
	// InvitationExpiry is how long a request waits for its tenant before it
	// is given up, and InvitationInterval how often the waiting ones are
	// tried. Zero means the defaults.
	InvitationExpiry   time.Duration
	InvitationInterval time.Duration
	// RoleHolders answers who holds a cluster role by name
	// (ClaimRoleHolders). Optional: without it the platform tenant's role
	// holders are not offered.
	RoleHolders func(ctx context.Context) ([]RoleHolder, error)
	// Rights is the way to the operator, which gives and takes what a
	// person holds in a tenant (assignments.go). Optional: without it
	// positions and roles cannot be given here, an invitation makes a
	// person who holds nothing, and a removal leaves what they held.
	Rights Rights
	// Now is the clock, for the tests. Nil means the real one.
	Now func() time.Time
}

// Server is the registrar's API.
type Server struct {
	cfg Config
	mux *http.ServeMux
	// Addr is what Start listens on.
	Addr string
	// retry wakes the loop that sends the waiting invitations.
	retry chan struct{}
	// mailFailing is when each waiting request's mail first failed, by
	// request id (invitations.go, InvitationMailRetry).
	mailMu      sync.Mutex
	mailFailing map[string]time.Time
}

// New returns a Server with every route registered.
func New(cfg Config) (*Server, error) {
	if cfg.Authn == nil || cfg.Authz == nil || cfg.Tenants == nil || cfg.Identity == nil {
		return nil, errors.New("registrar: authenticator, checker, tenants and identity are all required")
	}
	if cfg.Cluster == "" {
		return nil, errors.New("registrar: the cluster id is required: it is what cluster verbs are asked about")
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.InvitationExpiry <= 0 {
		cfg.InvitationExpiry = DefaultInvitationExpiry
	}
	if cfg.InvitationInterval <= 0 {
		cfg.InvitationInterval = defaultInvitationInterval
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux(), retry: make(chan struct{}, 1), mailFailing: map[string]time.Time{}}
	s.routes()
	return s, nil
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r = guard.Identify(w, r)
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	s.mux.ServeHTTP(w, r)
}

// Start serves until ctx is canceled. It satisfies manager.Runnable, so the
// server shares the lifecycle of the client it reads the tenants with.
func (s *Server) Start(ctx context.Context) error {
	srv := &http.Server{
		Addr:              s.Addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	if s.cfg.Invitations != nil {
		go s.sendInvitations(ctx)
	}
	if s.cfg.AlertSubscriptions != nil {
		go s.keepAlertSubscriptions(ctx)
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// call is what a handler receives once the caller is known and allowed.
type call struct {
	// subject is the caller's Keycloak subject. Empty for the one caller
	// that is not a person (component).
	subject string
	// name is how the caller is shown: their address, or their name. Never
	// used for a decision.
	name string
	// realm is the realm that issued the caller's token. No route decides by
	// it but the ones about a person's own link, which are that person's
	// only with a token of the tenant's realm.
	realm string
	// component names a component that was admitted by its own key, where a
	// route admits one (vouching.go), as "component:<tenant>/<profile>".
	component string
	// decision is the relation and object that permitted the call, in the
	// form the director's commit trailer uses: "can_manage_users tenant:demo".
	decision string
	// signedIn is when the caller last signed in with their realm, as their
	// token says, in Unix seconds; zero when it does not say. Read by an act
	// that asks for a sign-in moments before.
	signedIn int64
	// session is the realm's session the caller's token belongs to (sid);
	// empty when the token does not say. Read by the routes about the
	// caller's own sessions (account.go).
	session string
}

// object names what a route's relation is checked against.
type object func(r *http.Request) (string, error)

var errInvalidName = errors.New("invalid name")

// recordName is what the name of a record in the cluster looks like.
var recordName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,251}[a-z0-9])?$`)

// dnsLabel is what a profile's name must be: a DNS label.
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// clusterObject accepts only this registrar's own cluster. Another id is not
// forbidden, it does not exist here.
func (s *Server) clusterObject(r *http.Request) (string, error) {
	if c := r.PathValue("c"); c != s.cfg.Cluster || c == "" {
		return "", errInvalidName
	}
	return authz.Cluster(s.cfg.Cluster), nil
}

func tenantObject(r *http.Request) (string, error) {
	t := r.PathValue("t")
	if !gentianov1alpha1.ValidTenantName(t) {
		return "", errInvalidName
	}
	return authz.Tenant(t), nil
}

// authorize runs the steps every route shares: who is calling, may they do
// relation to the route's object. On refusal it has already answered, and ok
// is false. A store that does not answer is a refusal.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, pattern, relation string, obj object) (c call, ok bool) {
	return s.authorizeAs(w, r, pattern, func(*authn.Identity) string { return relation }, obj)
}

// authorizeAs is authorize for a route whose relation depends on who is
// calling: relation is asked once the caller is known, and names what that
// caller must hold. It is still one question to the store, and still asked
// before anything is done.
func (s *Server) authorizeAs(
	w http.ResponseWriter, r *http.Request, pattern string, relationFor func(*authn.Identity) string, obj object,
) (c call, ok bool) {
	relations := func(ident *authn.Identity) []string { return []string{relationFor(ident)} }
	return s.authorizeWith(s.gate(), w, r, pattern, relations, obj)
}

// authorizeWith is authorizeAs at a guard the caller made: the one route
// that reads its caller's token itself hands it over (vouching.go).
func (s *Server) authorizeWith(
	gate *guard.Guard, w http.ResponseWriter, r *http.Request, pattern string,
	relations func(*authn.Identity) []string, obj object,
) (c call, ok bool) {
	g, ok := gate.Authorize(w, r, pattern, relations, obj)
	if !ok {
		return call{}, false
	}
	name := g.Ident.Email
	if name == "" {
		name = g.Ident.Name
	}
	return call{subject: g.User[len("user:"):], name: name, realm: g.Ident.Realm, decision: g.Decision(), signedIn: g.Ident.AuthTime, session: g.Ident.SessionID}, true
}

// gate is the guard of this registrar's routes.
func (s *Server) gate() *guard.Guard {
	return &guard.Guard{Authn: s.cfg.Authn, Authz: s.cfg.Authz, Realm: "gentian-registrar", Log: s.cfg.Log, Fail: s.fail}
}

// guarded registers a route with the relation it requires. There is no other
// way to register a route a user can call.
func (s *Server) guarded(pattern, relation string, obj object, h func(http.ResponseWriter, *http.Request, call)) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		if c, ok := s.authorize(w, r, pattern, relation, obj); ok {
			h(w, r, c)
		}
	})
}

// action registers something that happens once. The pattern must be a POST
// under `/actions/`, which is checked here rather than trusted: a route that
// looked like a read and made something happen would be the one mistake this
// distinction exists to prevent.
func (s *Server) action(pattern, relation string, obj object, h func(http.ResponseWriter, *http.Request, call)) {
	if !strings.HasPrefix(pattern, "POST ") || !strings.Contains(pattern, "/actions/") {
		panic("registrar: an action must be a POST under /actions/: " + pattern)
	}
	s.guarded(pattern, relation, obj, h)
}

// routes registers what the registrar serves: people, what they hold and
// the realm's settings.
//
// Every write is an ACTION and none is a PUT. A commit says what should be
// true from now on and is reviewable in git for ever; inviting somebody
// happens once, and people do not belong in an append-only history.
// can_manage_users throughout, except a person's link to a component that
// vouches for them, which is theirs to make and so sits with can_enter.
func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	s.guarded("GET /v1/tenants/{t}/people", "can_manage_users", tenantObject, s.listPeople)
	s.guarded("GET /v1/tenants/{t}/people/{id}", "can_manage_users", tenantObject, s.getPerson)
	s.guarded("GET /v1/tenants/{t}/identity", "can_manage_users", tenantObject, s.tenantIdentitySettings)

	s.action("POST /v1/tenants/{t}/actions/invite-person", "can_manage_users", tenantObject, s.invitePerson)
	s.action("POST /v1/tenants/{t}/actions/send-password-reset", "can_manage_users", tenantObject, s.sendPasswordReset)
	s.action("POST /v1/tenants/{t}/actions/show-invitation-link", "can_manage_users", tenantObject, s.showInvitationLink)

	// What a person holds in the tenant: their positions, and the roles
	// beside (assignments.go). Read and changed by whoever manages the
	// tenant's people; the operator writes it.
	s.guarded("GET /v1/tenants/{t}/people/{id}/assignments", "can_manage_users", tenantObject, s.listAssignments)
	s.action("POST /v1/tenants/{t}/actions/give", "can_manage_users", tenantObject, s.give)
	s.action("POST /v1/tenants/{t}/actions/take", "can_manage_users", tenantObject, s.take)

	// A team's members, read and changed by its lead too (teams.go).
	s.teamRoutes()

	// Editing somebody. can_manage_users throughout, like the invitation
	// they extend.
	s.guarded("GET /v1/tenants/{t}/templates", "can_manage_users", tenantObject, s.listTemplates)
	s.action("POST /v1/tenants/{t}/actions/update-person", "can_manage_users", tenantObject, s.updatePerson)
	s.action("POST /v1/tenants/{t}/actions/remove-person", "can_manage_users", tenantObject, s.removePerson)
	s.action("POST /v1/tenants/{t}/actions/require-totp", "can_manage_users", tenantObject, s.requireTOTP)
	s.action("POST /v1/tenants/{t}/actions/remove-totp", "can_manage_users", tenantObject, s.removeTOTP)

	// What became of the mailboxes of the people removed from the tenant,
	// and the deletion of one that was archived. The relation that guards
	// removing a person guards these: whoever may decide about a person's
	// mail at their removal may see what was decided and delete the archive.
	// Who is mailed which alerts (alert_subscriptions_http.go).
	s.alertSubscriptionRoutes()

	s.guarded("GET /v1/tenants/{t}/removed-mailboxes", "can_manage_users", tenantObject, s.listRemovedMailboxes)
	s.action("POST /v1/tenants/{t}/actions/delete-archived-mailbox", "can_manage_users", tenantObject, s.deleteArchivedMailbox)

	// Handing a tenant's administrator account to its holder: whoever may
	// bring tenants on (can_configure on the cluster) issues the link.
	s.action("POST /v1/clusters/{c}/tenants/{t}/actions/activate-admin", "can_configure", s.clusterObject, s.activateAdmin)

	// The same, for a tenant that may not exist yet: the request is kept and
	// the invitation mailed when the tenant is ready (invitations.go). The
	// relation is the one above, on the cluster, which does not depend on
	// the tenant being there. So is reading what became of a request.
	s.action("POST /v1/clusters/{c}/tenants/{t}/actions/request-admin-invitation", "can_configure", s.clusterObject, s.requestAdminInvitation)
	s.guarded("GET /v1/clusters/{c}/tenants/{t}/admin-invitation", "can_configure", s.clusterObject, s.adminInvitation)
	s.guarded("GET /v1/clusters/{c}/admin-invitations", "can_configure", s.clusterObject, s.pendingAdminInvitations)

	// How many people hold an account on this cluster. A count and no
	// names, so it is can_audit like every other read of the cluster.
	s.guarded("GET /v1/clusters/{c}/people/count", "can_audit", s.clusterObject, s.clusterUserCount)

	// Who could be named a role holder: the platform tenant's people and
	// every other tenant's administrators, for whoever assigns the role
	// (role_candidates.go).
	s.guarded("GET /v1/clusters/{c}/role-candidates", "can_configure", s.clusterObject, s.listRoleCandidates)

	// Who of the platform tenant holds each cluster role, for whoever may
	// audit the cluster (platform_role_members.go).
	s.guarded("GET /v1/clusters/{c}/platform-role-members", "can_audit", s.clusterObject, s.listPlatformRoleMembers)

	// A person's link to a component that vouches for people, which is that
	// person's consent to it (vouching.go). Linking is open to whoever may
	// enter the tenant and links the caller and nobody else. The link is read
	// and taken away by that person, by whoever manages the tenant's people,
	// and by the component itself.
	s.linking("POST /v1/tenants/{t}/vouching/{profile}/link", s.linkVouching)
	s.linkHolders("GET /v1/tenants/{t}/vouching/{profile}/people", s.vouchingPeople)
	s.linkReaders("GET /v1/tenants/{t}/vouching/{profile}/people/{id}", s.vouchingLinked)
	s.linkHolders("DELETE /v1/tenants/{t}/vouching/{profile}/people/{id}", s.unlinkVouching)

	// A service identity (service_identities.go): made, given positions and
	// linked to the component that vouches for it, in one call, by whoever
	// manages the tenant's people, from this API or the component's consent
	// page. Listed for them. Removed like anybody's account.
	s.serviceLinking("POST /v1/tenants/{t}/vouching/{profile}/service-identities", s.createServiceIdentity)
	s.serviceLinking("GET /v1/tenants/{t}/vouching/{profile}/service-identities", s.vouchedServiceIdentities)
	s.serviceLinking("GET /v1/tenants/{t}/vouching/{profile}/service-identities/{id}", s.vouchedServiceIdentity)
	s.guarded("GET /v1/tenants/{t}/service-identities", "can_manage_users", tenantObject, s.listServiceIdentities)

	// Positions a tenant lets a component give its people and take again
	// (spec.positionGivers), by the component's own key and by nothing
	// else (position_givers.go).
	s.positionGiving("POST /v1/tenants/{t}/actions/give-position", true)
	s.positionGiving("POST /v1/tenants/{t}/actions/take-position", false)

	// An account a tenant lets a component make in its realm, for an
	// address the component vouches for (spec.accountCommissioners), by the
	// component's own key and by nothing else (accounts.go).
	s.accountCommissioning("POST /v1/tenants/{t}/accounts")

	// A person's own device passwords (devicepasswords.go). Open to whoever
	// may enter the tenant, about the caller and nobody else.
	s.guarded("GET /v1/tenants/{t}/device-passwords", "can_enter", tenantObject, s.listDevicePasswords)
	s.action("POST /v1/tenants/{t}/actions/create-device-password", "can_enter", tenantObject, s.createDevicePassword)
	s.action("POST /v1/tenants/{t}/actions/revoke-device-password", "can_enter", tenantObject, s.revokeDevicePassword)

	// A person's own account: names, sessions, second factor (account.go).
	// Open to whoever may enter the tenant, about the caller and nobody else.
	s.guarded("GET /v1/tenants/{t}/account", "can_enter", tenantObject, s.getOwnAccount)
	s.guarded("GET /v1/tenants/{t}/account/sessions", "can_enter", tenantObject, s.listOwnSessions)
	s.action("POST /v1/tenants/{t}/actions/update-own-profile", "can_enter", tenantObject, s.updateOwnProfile)
	s.action("POST /v1/tenants/{t}/actions/end-own-session", "can_enter", tenantObject, s.endOwnSession)
	s.action("POST /v1/tenants/{t}/actions/end-own-other-sessions", "can_enter", tenantObject, s.endOwnOtherSessions)
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	s.json(w, code, map[string]any{"error": msg, "request_id": guard.ID(r.Context())})
}

func (s *Server) json(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
