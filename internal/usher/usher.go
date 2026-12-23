/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package usher tells a signed-in person what is here and what they may open
// (control-plane.md §4.5).
//
// It changes nothing. Every answer is the operator's -- a projection it
// wrote, or what it says when asked -- given to a caller the authorization
// store allowed, asked with the caller's own identity. It holds no git
// credential, no signing key and no access to the Kubernetes API, which is
// why these reads are here and not in the director: a tenant's own people
// need them, and the process that answers them should have as little worth
// taking as can be arranged.
//
// What it does hold, beside the store's key, is its own ServiceAccount's
// token for the operator's listener, which admits that identity to reads
// only (state.go). With it the usher can read every tenant's live state; the
// guard below is what stands between that and a caller. It can issue no
// command with it.
//
// Its routes are lists, and a list is where one tenant's objects leak to
// another. So a route is registered only through guarded, which names the
// object and the relation before the handler runs; a route that filtered in
// its handler instead is the mistake to refuse in review. The one exception
// is a caller asking which verbs they hold on the cluster (identified): the
// answer is about nobody but them.
package usher

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/gentian-org/gentian-os/internal/openfga"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"github.com/gentian-org/gentian-os/internal/director/authn"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/director/lifecycle"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/platformversion"
	"github.com/gentian-org/gentian-os/internal/tilecatalogue"
)

// Authenticator says who presented a request.
type Authenticator interface {
	FromRequest(r *http.Request) (*authn.Identity, error)
}

// Config is what a Server needs.
type Config struct {
	Authn Authenticator
	Authz authz.Checker
	// Viewer reads who holds what on a tenant or the cluster, for the
	// console's read-only authorization view. Nil leaves that view
	// unregistered.
	Viewer authz.Viewer
	// Access reads what one person or one group holds in a tenant, for the
	// console's access page. It needs Viewer too, which answers for an app;
	// with either nil the page's routes are unregistered.
	Access authz.AccessReader
	// TilesPath is the file the operator's tile catalogue is mounted at.
	TilesPath string
	Log       *slog.Logger
	// Cluster is the id of the one cluster this usher serves: the object
	// cluster relations are asked about, and the only {c} a route accepts.
	// Empty leaves the cluster's routes unregistered.
	Cluster string
	// Lifecycle asks the operator what only the cluster knows. Nil leaves
	// the reads of live state unregistered: an usher with no operator to ask
	// has nothing to answer them with.
	Lifecycle Lifecycle
	// UsageStatisticsEnabled is whether this cluster reports what it runs. The App
	// Store is offered only where it does, and the tiles answer says which.
	UsageStatisticsEnabled bool
}

// Lifecycle is the operator's listener, as far as the usher may use it: two
// ways to read, and no way to ask for anything to be done.
type Lifecycle interface {
	Get(ctx context.Context, path string, query url.Values) (int, []byte, error)
	Plans(ctx context.Context, tenant string) ([]lifecycle.Plan, error)
}

// Server is the usher's HTTP surface.
type Server struct {
	cfg Config
	mux *http.ServeMux
}

// New builds a Server with its routes registered.
func New(cfg Config) *Server {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	s := &Server{cfg: cfg, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	// Whoever may enter a tenant may be told what is in it. Each tile is then
	// asked about on its own, so entering shows a person their tiles and not
	// the tenant's.
	s.guarded("GET /v1/tenants/{t}/tiles", "can_enter", tenantObject, s.tenantTiles)
	// Which verbs a person holds, so that a console shows what they may do.
	// Whoever may enter a tenant may ask about themselves in it; anyone signed
	// in may ask about themselves on the cluster, where most hold nothing.
	s.guarded("GET /v1/tenants/{t}/me", "can_enter", tenantObject, s.tenantMe)
	// The ways the tenant's door serves to apps the caller may use: what a
	// device password may be made for, in the person's own settings.
	s.guarded("GET /v1/tenants/{t}/door", "can_enter", tenantObject, s.tenantDoor)
	if cfg.Cluster != "" {
		s.identified("GET /v1/clusters/{c}/me", s.clusterMe)
	}
	// Who holds what, read-only: can_view on a tenant and can_audit on the
	// cluster, the relations that govern reading each object.
	if cfg.Viewer != nil {
		s.guarded("GET /v1/tenants/{t}/authorization", "can_view", tenantObject, s.tenantAuthorization)
		if cfg.Cluster != "" {
			s.guarded("GET /v1/clusters/{c}/authorization", "can_audit", clusterObject, s.clusterAuthorization)
		}
	}
	// What a person, a group or an app holds in a tenant, and through what:
	// for whoever manages the tenant's people, who already reads who is in
	// which group.
	if cfg.Viewer != nil && cfg.Access != nil {
		s.guarded("GET /v1/tenants/{t}/access/people/{id}", "can_manage_users", tenantObject, s.personAccess)
		s.guarded("GET /v1/tenants/{t}/access/positions/{name}", "can_manage_users", tenantObject, s.positionAccess)
		s.guarded("GET /v1/tenants/{t}/access/apps/{p}", "can_manage_users", tenantObject, s.appAccess)
	}
	if cfg.Lifecycle != nil {
		s.stateRoutes()
	}
	return s
}

// ServeHTTP implements http.Handler. Every request carries an id, answered
// in X-Request-Id and logged with each decision taken for it.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, guard.Identify(w, r))
}

// call is a request that has passed the guard.
type call struct {
	user string
	// holder is the caller as a role holder of their token's realm
	// (authz.HolderUser), asked when user is refused.
	holder string
	// tenant is the tenant a tenant route is about; empty on a cluster route.
	tenant string
}

// object names what a route's relation is asked about.
type object func(s *Server, r *http.Request) (string, error)

// tenantObject is the tenant in the path.
func tenantObject(_ *Server, r *http.Request) (string, error) {
	t := r.PathValue("t")
	if !gentianov1alpha1.ValidTenantName(t) {
		return "", errInvalidName
	}
	return authz.Tenant(t), nil
}

// clusterObject accepts only this usher's own cluster. Another id is not
// forbidden, it does not exist here.
func clusterObject(s *Server, r *http.Request) (string, error) {
	if c := r.PathValue("c"); c == "" || c != s.cfg.Cluster {
		return "", errInvalidName
	}
	return authz.Cluster(s.cfg.Cluster), nil
}

var errInvalidName = errors.New("invalid name")

// guarded registers a route with the relation it requires on the object it
// is about. There is no other way to register a route.
func (s *Server) guarded(pattern, relation string, obj object, h func(http.ResponseWriter, *http.Request, call)) {
	s.guardedAny(pattern, []string{relation}, obj, h)
}

// guardedAny is guarded for a route that two relations open, either one on
// the same object: a list that two offices read for two reasons. The
// relations are asked in order and the first held answers; a caller holding
// none is refused before anything is asked of the operator.
func (s *Server) guardedAny(pattern string, relations []string, obj object, h func(http.ResponseWriter, *http.Request, call)) {
	if len(relations) == 0 {
		panic("usher: a route needs a relation: " + pattern)
	}
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		object := func(r *http.Request) (string, error) { return obj(s, r) }
		g, ok := s.gate().Authorize(w, r, pattern, func(*authn.Identity) []string { return relations }, object)
		if !ok {
			return
		}
		h(w, r, call{user: g.User, holder: g.Holder, tenant: r.PathValue("t")})
	})
}

// identified registers a route that needs a caller and no relation: the
// caller asking about themselves. It lists nothing of anyone else's, which is
// why it is the one exception to guarded.
func (s *Server) identified(pattern string, h func(http.ResponseWriter, *http.Request, call)) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		c, ok := s.gate().Identify(w, r, pattern)
		if !ok {
			return
		}
		h(w, r, call{user: c.User, holder: c.Holder})
	})
}

// gate is the guard of this usher's routes.
func (s *Server) gate() *guard.Guard {
	return &guard.Guard{Authn: s.cfg.Authn, Authz: s.cfg.Authz, Realm: "gentian-usher", Scoped: true, Log: s.cfg.Log, Fail: fail}
}

type tileOut struct {
	Name         string            `json:"name"`
	DisplayName  string            `json:"displayName"`
	DisplayNames map[string]string `json:"displayNames,omitempty"`
	Description  string            `json:"description"`
	URL          string            `json:"url"`
	Icon         string            `json:"icon"`
	Preopen      bool              `json:"preopen,omitempty"`
	Companion    bool              `json:"companion,omitempty"`
}

// catalogue is what the operator projected.
//
// A catalog that cannot be read is a failure and is answered as one. An
// empty list in its place would show a person a desktop with nothing on it,
// which looks exactly like holding no rights and says nothing about the
// projection being missing.
func (s *Server) catalogue() (tilecatalogue.Catalogue, error) {
	data, err := os.ReadFile(s.cfg.TilesPath)
	if err != nil {
		return tilecatalogue.Catalogue{}, err
	}
	return tilecatalogue.Parse(data)
}

// inTenant reports whether a tile belongs on this tenant's desktop.
//
// A tile about another tenant, or about another tenant's app, is never this
// tenant's, whatever the caller holds there: it sits behind that tenant's own
// session. A tile about the cluster is the kernel's own console, shown to
// whoever holds its relation.
func inTenant(object, tenant string) bool {
	switch {
	case strings.HasPrefix(object, "tenant:"):
		return object == "tenant:"+tenant
	case strings.HasPrefix(object, "app:"):
		return strings.HasPrefix(object, "app:"+tenant+"/")
	case strings.HasPrefix(object, "cluster:"):
		return true
	}
	return false
}

// tenantTiles answers with the tiles of one tenant this caller may open. A
// tile the caller may not open is left out, because showing it and refusing
// the click tells a person about something they have no business knowing of.
func (s *Server) tenantTiles(w http.ResponseWriter, r *http.Request, c call) {
	// Tiles only show: their answers may come from OpenFGA's caches, a few
	// seconds behind. Opening an app is checked again, fresh, at its door.
	ctx := openfga.WithFastAnswer(r.Context())
	catalogue, err := s.catalogue()
	if err != nil {
		s.cfg.Log.ErrorContext(ctx, "the tile catalog cannot be read", "path", s.cfg.TilesPath, "error", err.Error())
		fail(w, r, http.StatusServiceUnavailable, "the tile catalog cannot be read")
		return
	}
	// Every question for every tile, asked together: a tile is the caller's
	// when any of its relations holds, as the caller or -- what CheckAs would
	// ask next -- as the role holder of the token's realm. Asking both at
	// once answers the same as asking the second only when the first is
	// refused.
	type asked struct{ tile, from, to int }
	var questions []authz.Question
	var spans []asked
	for i, t := range catalogue.Tiles {
		if !inTenant(t.Object, c.tenant) {
			continue
		}
		from := len(questions)
		for _, rel := range t.AnyOf {
			questions = append(questions, authz.Question{User: c.user, Relation: rel, Object: t.Object})
			if c.holder != "" {
				questions = append(questions, authz.Question{User: c.holder, Relation: rel, Object: t.Object})
			}
		}
		spans = append(spans, asked{tile: i, from: from, to: len(questions)})
	}
	allowed, err := authz.CheckAll(ctx, s.cfg.Authz, guard.ID(ctx), questions)
	if err != nil {
		// One unanswered question refuses the whole list, as it always did:
		// a list missing a tile it should have, or holding one it should
		// not, is worse than none.
		fail(w, r, http.StatusServiceUnavailable, "authorization unavailable")
		return
	}
	out := []tileOut{}
	for _, sp := range spans {
		if !slices.Contains(allowed[sp.from:sp.to], true) {
			continue
		}
		t := catalogue.Tiles[sp.tile]
		out = append(out, tileOut{
			Name: t.Name, DisplayName: t.DisplayName, DisplayNames: t.DisplayNames,
			Description: t.Description, URL: t.URL, Icon: t.Icon, Preopen: t.Preopen, Companion: t.Companion,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenant": c.tenant, "tiles": out, "appStore": s.appStore(catalogue.AppStore)})
}

// tenantDoor answers with the tenant's door and the ways at it that reach an
// app the caller may use. A way to an app the caller may not use is left
// out, as a tile is: a device password for it would open nothing. A tenant
// whose door serves nothing answers with no ways.
func (s *Server) tenantDoor(w http.ResponseWriter, r *http.Request, c call) {
	ctx := r.Context()
	catalogue, err := s.catalogue()
	if err != nil {
		s.cfg.Log.ErrorContext(ctx, "the tile catalog cannot be read", "path", s.cfg.TilesPath, "error", err.Error())
		fail(w, r, http.StatusServiceUnavailable, "the tile catalog cannot be read")
		return
	}
	type wayOut struct {
		Bridge   string `json:"bridge"`
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
		App      string `json:"app"`
	}
	out := map[string]any{"tenant": c.tenant, "host": "", "ways": []wayOut{}}
	for _, d := range catalogue.Doors {
		if d.Tenant != c.tenant {
			continue
		}
		var questions []authz.Question
		var asked []int
		for i, way := range d.Ways {
			if !inTenant(way.Object, c.tenant) {
				continue
			}
			from := len(questions)
			questions = append(questions, authz.Question{User: c.user, Relation: "can_use", Object: way.Object})
			if c.holder != "" {
				questions = append(questions, authz.Question{User: c.holder, Relation: "can_use", Object: way.Object})
			}
			asked = append(asked, i, from, len(questions))
		}
		allowed, err := authz.CheckAll(ctx, s.cfg.Authz, guard.ID(ctx), questions)
		if err != nil {
			fail(w, r, http.StatusServiceUnavailable, "authorization unavailable")
			return
		}
		ways := []wayOut{}
		for k := 0; k < len(asked); k += 3 {
			if way := d.Ways[asked[k]]; slices.Contains(allowed[asked[k+1]:asked[k+2]], true) {
				ways = append(ways, wayOut{Bridge: way.Bridge, Name: way.Name, Protocol: way.Protocol, App: way.App})
			}
		}
		out["host"], out["ways"] = d.Host, ways
	}
	writeJSON(w, http.StatusOK, out)
}

// tenantMe answers which tenant verbs the caller holds, all asked together.
func (s *Server) tenantMe(w http.ResponseWriter, r *http.Request, c call) {
	ctx := r.Context()
	relations, err := authz.Holds(ctx, s.cfg.Authz, guard.ID(ctx), c.user, c.holder,
		authz.Tenant(c.tenant), authz.TenantRelations)
	if err != nil {
		fail(w, r, http.StatusServiceUnavailable, "authorization unavailable")
		return
	}
	out := map[string]any{
		"tenant":    c.tenant,
		"subject":   strings.TrimPrefix(c.user, "user:"),
		"relations": relations,
		// The platform's version line, which is no secret and which a
		// tenant's administrator restoring a bundle of an older one needs to
		// know.
		"platformVersionLine": platformversion.Line,
	}
	// The positions the caller holds in the tenant, by name: what a notice
	// addressed to a position is shown by.
	if s.cfg.Access != nil {
		positions, err := s.cfg.Access.PositionsHeld(ctx, c.tenant, strings.TrimPrefix(c.user, "user:"))
		if err != nil {
			fail(w, r, http.StatusServiceUnavailable, "authorization unavailable")
			return
		}
		out["positions"] = positions
	}
	writeJSON(w, http.StatusOK, out)
}

// clusterMe answers which cluster verbs the caller holds, all asked together.
func (s *Server) clusterMe(w http.ResponseWriter, r *http.Request, c call) {
	ctx := r.Context()
	if _, err := clusterObject(s, r); err != nil {
		fail(w, r, http.StatusNotFound, "unknown cluster")
		return
	}
	relations, err := authz.Holds(ctx, s.cfg.Authz, guard.ID(ctx), c.user, c.holder,
		authz.Cluster(s.cfg.Cluster), authz.ClusterRelations)
	if err != nil {
		fail(w, r, http.StatusServiceUnavailable, "authorization unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cluster":   s.cfg.Cluster,
		"subject":   strings.TrimPrefix(c.user, "user:"),
		"relations": relations,
	})
}

// appStoreReasonNoUsageStatistics is why a cluster that does not report offers
// no App Store.
const appStoreReasonNoUsageStatistics = tilecatalogue.AppStoreReasonNoUsageStatistics

type appStoreOut struct {
	// Available is whether a desktop may offer the App Store at all.
	Available bool `json:"available"`
	// Reason says why not, for a console to put into words: the App Store
	// needs usage statistics, which are turned off on this cluster
	// (usage-statistics-disabled), the cluster names no store
	// (no-store-configured), or the address it names is the App Store app's
	// own host on this cluster (store-address-is-own-host).
	Reason string `json:"reason,omitempty"`
}

// appStore answers whether the App Store may be offered on this cluster.
//
// It is not a tile: whether a person may install is asked when they do. This
// is the one thing in front of that. An app installed through the store is
// what the usage statistics report lists, so a cluster that sends no report does not
// offer the store; and a cluster whose claim names no store has none to
// offer. Both are said here instead of leaving an App Store app to show a
// store that is merely absent.
//
// The second half is the operator's verdict, read from beside the tiles: the
// operator places the App Store app on tenants by that same verdict, so this
// answer and the app's presence agree. This process's own setting stands in
// front of it, so that an usher told reporting is off says so whatever it
// finds in the file.
func (s *Server) appStore(offer *tilecatalogue.AppStore) appStoreOut {
	if !s.cfg.UsageStatisticsEnabled {
		return appStoreOut{Available: false, Reason: appStoreReasonNoUsageStatistics}
	}
	if offer == nil {
		return appStoreOut{Available: false, Reason: tilecatalogue.AppStoreReasonNoStore}
	}
	if !offer.Offered {
		reason := offer.Reason
		if reason == "" {
			reason = tilecatalogue.AppStoreReasonNoStore
		}
		return appStoreOut{Available: false, Reason: reason}
	}
	return appStoreOut{Available: true}
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, r *http.Request, code int, message string) {
	writeJSON(w, code, map[string]string{"error": message, "request_id": guard.ID(r.Context())})
}
