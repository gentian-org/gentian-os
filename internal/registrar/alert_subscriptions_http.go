/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package registrar

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/guard"
	"github.com/gentian-org/gentian-os/internal/registrar/identity"
)

// The routes of the alert subscriptions, and who may be on a list.
//
// A list is written by whoever administers the tenant (can_administer) or,
// for the cluster's, configures the cluster (can_configure). Being allowed
// to write a list is not being allowed to put anybody on it: a person is
// told of alerts only while they hold a right over what the alerts are
// about --
//
//   - a tenant's list: a person of the tenant's realm who administers the
//     tenant (can_administer);
//   - the cluster's list: a person of the platform tenant who may audit the
//     cluster (can_audit, which its administrators hold too). The cluster's
//     list is told of every tenant's alerts as well.
//
// That is asked when a person is put on a list and again, for everybody on
// every list, every alertSubscriptionsEvery: a person who lost the right, or
// whose account is gone or switched off, is taken off, and an address that
// changed is followed. Asking again is what covers every way a right ends --
// a position taken, a role holder removed from the claim, an account removed
// at the identity provider -- without each of them having to remember this.

const alertSubscriptionsEvery = 10 * time.Minute

func (s *Server) alertSubscriptionRoutes() {
	s.guarded("GET /v1/tenants/{t}/alert-subscriptions", "can_administer", tenantObject, s.listAlertSubscriptions)
	s.action("POST /v1/tenants/{t}/actions/subscribe-alerts", "can_administer", tenantObject, s.subscribeAlerts)
	s.action("POST /v1/tenants/{t}/actions/unsubscribe-alerts", "can_administer", tenantObject, s.unsubscribeAlerts)
	s.guarded("GET /v1/clusters/{c}/alert-subscriptions", "can_configure", s.clusterObject, s.listAlertSubscriptions)
	s.action("POST /v1/clusters/{c}/actions/subscribe-alerts", "can_configure", s.clusterObject, s.subscribeAlerts)
	s.action("POST /v1/clusters/{c}/actions/unsubscribe-alerts", "can_configure", s.clusterObject, s.unsubscribeAlerts)
}

// WithAlertSubscriptions gives the registrar the store its lists are kept
// in. Called before Start.
func (s *Server) WithAlertSubscriptions(store AlertSubscriptions) { s.cfg.AlertSubscriptions = store }

// alertScope is the list a request is about and the realm its people live
// in: the tenant in the path, or the cluster and the platform tenant's realm.
func (s *Server) alertScope(w http.ResponseWriter, r *http.Request) (scope string, realm identity.Realm, ok bool) {
	if s.cfg.AlertSubscriptions == nil {
		s.fail(w, r, http.StatusServiceUnavailable, "this registrar keeps no alert subscriptions")
		return "", identity.Realm{}, false
	}
	if r.PathValue("t") != "" {
		realm, ok = s.realmFor(w, r)
		return r.PathValue("t"), realm, ok
	}
	realm, err := s.alertRealm(r.Context(), "")
	if err != nil {
		s.cfg.Log.WarnContext(r.Context(), "the kernel realm was not reached",
			"request_id", guard.ID(r.Context()), "error", err.Error())
		s.fail(w, r, http.StatusServiceUnavailable, "the platform tenant's realm could not be reached")
		return "", identity.Realm{}, false
	}
	return "", realm, true
}

// alertRealm is the realm the people of a scope's list live in.
func (s *Server) alertRealm(ctx context.Context, scope string) (identity.Realm, error) {
	name := scope
	if name == "" {
		name = platformTenant
	}
	t, err := s.cfg.Tenants.Tenant(ctx, name)
	if err != nil {
		return identity.Realm{}, err
	}
	return s.cfg.Identity.Realm(t.Realm)
}

// mayBeToldAlerts says whether the account id of realm holds the right a
// scope's list asks for.
func (s *Server) mayBeToldAlerts(ctx context.Context, requestID, scope string, realm identity.Realm, id string) (bool, error) {
	user, err := authz.User(id)
	if err != nil {
		return false, nil
	}
	if scope != "" {
		return s.cfg.Authz.Check(ctx, requestID, user, "can_administer", authz.Tenant(scope))
	}
	holder, err := authz.HolderUser(realm.Name(), id)
	if err != nil {
		holder = ""
	}
	return authz.CheckAs(ctx, s.cfg.Authz, requestID, user, holder, "can_audit", authz.Cluster(s.cfg.Cluster))
}

func (s *Server) alertStoreFailed(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNoMonitoring) {
		s.fail(w, r, http.StatusConflict, "this cluster runs no monitoring: there are no alerts to be told of (monitoring.enabled on the Cluster claim)")
		return
	}
	s.cfg.Log.ErrorContext(r.Context(), "alert subscriptions", "request_id", guard.ID(r.Context()), "error", err.Error())
	s.fail(w, r, http.StatusServiceUnavailable, "the alert subscriptions could not be read or written; nothing was changed")
}

func (s *Server) listAlertSubscriptions(w http.ResponseWriter, r *http.Request, _ call) {
	scope, _, ok := s.alertScope(w, r)
	if !ok {
		return
	}
	list, err := s.cfg.AlertSubscriptions.List(r.Context(), scope)
	if err != nil {
		s.alertStoreFailed(w, r, err)
		return
	}
	s.json(w, http.StatusOK, map[string]any{"subscriptions": list, "severities": alertSeverities})
}

func (s *Server) subscribeAlerts(w http.ResponseWriter, r *http.Request, c call) {
	scope, realm, ok := s.alertScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Person      string `json:"person"`
		MinSeverity string `json:"minSeverity"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	if body.MinSeverity == "" {
		body.MinSeverity = "warning"
	}
	if body.Person == "" || severityRank(body.MinSeverity) < 0 {
		s.fail(w, r, http.StatusBadRequest, "name the person by \"person\", the account's id, and \"minSeverity\" as critical, warning or info")
		return
	}
	person, err := s.cfg.Identity.Person(identityContext(r), realm, body.Person)
	if errors.Is(err, identity.ErrNotFound) {
		s.fail(w, r, http.StatusNotFound, "no such person here")
		return
	}
	if err != nil {
		s.cfg.Log.ErrorContext(r.Context(), "a person was not read", "request_id", guard.ID(r.Context()), "error", err.Error())
		s.fail(w, r, http.StatusBadGateway, "the identity provider did not answer")
		return
	}
	address := personAddress(person)
	if !person.Enabled || address == "" {
		s.fail(w, r, http.StatusConflict, "that account is switched off or has no address: there is nowhere to mail")
		return
	}
	allowed, err := s.mayBeToldAlerts(r.Context(), guard.ID(r.Context()), scope, realm, person.ID)
	if err != nil {
		s.cfg.Log.ErrorContext(r.Context(), "the rights store did not answer", "request_id", guard.ID(r.Context()), "error", err.Error())
		s.fail(w, r, http.StatusServiceUnavailable, "the rights store did not answer; nothing was changed")
		return
	}
	if !allowed {
		if scope == "" {
			s.fail(w, r, http.StatusForbidden, "only a person who may audit the cluster is told of its alerts")
		} else {
			s.fail(w, r, http.StatusForbidden, "only a person who administers the tenant is told of its alerts")
		}
		return
	}
	list, err := s.cfg.AlertSubscriptions.List(r.Context(), scope)
	if err != nil {
		s.alertStoreFailed(w, r, err)
		return
	}
	now := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	entry := AlertSubscription{
		Person: person.ID, Realm: realm.Name(), Address: address, Name: person.Name,
		MinSeverity: body.MinSeverity, By: c.name, At: &now,
	}
	replaced := false
	for i := range list {
		if list[i].Person == person.ID {
			list[i], replaced = entry, true
		}
	}
	if !replaced {
		list = append(list, entry)
	}
	if err := s.cfg.AlertSubscriptions.Replace(r.Context(), scope, list); err != nil {
		s.alertStoreFailed(w, r, err)
		return
	}
	s.recordIdentityAction(r, c, "subscribe-alerts", realm, person.ID)
	s.json(w, http.StatusOK, entry)
}

func (s *Server) unsubscribeAlerts(w http.ResponseWriter, r *http.Request, c call) {
	scope, realm, ok := s.alertScope(w, r)
	if !ok {
		return
	}
	var body struct {
		Person string `json:"person"`
	}
	if !s.decode(w, r, &body) {
		return
	}
	list, err := s.cfg.AlertSubscriptions.List(r.Context(), scope)
	if err != nil {
		s.alertStoreFailed(w, r, err)
		return
	}
	kept := list[:0]
	for _, sub := range list {
		if sub.Person != body.Person {
			kept = append(kept, sub)
		}
	}
	if len(kept) == len(list) {
		s.fail(w, r, http.StatusNotFound, "that person is not on the list")
		return
	}
	if err := s.cfg.AlertSubscriptions.Replace(r.Context(), scope, kept); err != nil {
		s.alertStoreFailed(w, r, err)
		return
	}
	s.recordIdentityAction(r, c, "unsubscribe-alerts", realm, body.Person)
	s.json(w, http.StatusOK, map[string]any{"person": body.Person, "subscribed": false})
}

// personAddress is where a person receives mail: the login, where it is an
// address -- what a realm creates its people with -- and otherwise the
// account's e-mail. The mail server reads it the same way
// (internal/controller/mail_apppassword.go, mailAddress): an account made
// with its address as the login may have no e-mail field at all, as the
// platform's administrator does.
func personAddress(p identity.Person) string {
	if strings.Contains(p.Username, "@") {
		return p.Username
	}
	if strings.Contains(p.Email, "@") {
		return p.Email
	}
	return ""
}

// keepAlertSubscriptions looks at every list now and then.
func (s *Server) keepAlertSubscriptions(ctx context.Context) {
	tick := time.NewTicker(alertSubscriptionsEvery)
	defer tick.Stop()
	for {
		s.ReviewAlertSubscriptions(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// ReviewAlertSubscriptions takes off every list whoever may no longer be
// told, and follows an address that changed. What it cannot find out it
// leaves: a store or an identity provider that does not answer takes nobody
// off a list.
func (s *Server) ReviewAlertSubscriptions(ctx context.Context) {
	if s.cfg.AlertSubscriptions == nil {
		return
	}
	log := s.cfg.Log
	scopes, err := s.cfg.AlertSubscriptions.Scopes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			log.WarnContext(ctx, "alert subscriptions not reviewed", "error", err.Error())
		}
		return
	}
	for _, scope := range scopes {
		list, err := s.cfg.AlertSubscriptions.List(ctx, scope)
		if err != nil {
			log.WarnContext(ctx, "alert subscriptions not reviewed", "scope", scope, "error", err.Error())
			continue
		}
		realm, err := s.alertRealm(ctx, scope)
		if errors.Is(err, ErrTenantNotFound) {
			// The tenant is gone, and its list with it.
			if err := s.cfg.AlertSubscriptions.Replace(ctx, scope, nil); err != nil {
				log.WarnContext(ctx, "a removed tenant's alert subscriptions were not removed", "scope", scope, "error", err.Error())
			}
			continue
		}
		if err != nil {
			log.WarnContext(ctx, "alert subscriptions not reviewed", "scope", scope, "error", err.Error())
			continue
		}
		kept := make([]AlertSubscription, 0, len(list))
		for _, sub := range list {
			person, err := s.cfg.Identity.Person(ctx, realm, sub.Person)
			if errors.Is(err, identity.ErrNotFound) && sub.Address != "" {
				// A list a restore put back may name accounts by the ids
				// they had where the bundle was taken: the account of that
				// address here is the person meant, and is asked about
				// like anybody.
				if found, ferr := s.cfg.Identity.FindUser(ctx, realm, sub.Address); ferr == nil && strings.EqualFold(personAddress(found), sub.Address) {
					person, err = found, nil
					sub.Person = found.ID
				}
			}
			if errors.Is(err, identity.ErrNotFound) || err == nil && (!person.Enabled || personAddress(person) == "") {
				log.InfoContext(ctx, "taken off the alert subscriptions: no such account, or one with nowhere to mail", "scope", scope, "person", sub.Person)
				continue
			}
			if err != nil {
				kept = append(kept, sub)
				continue
			}
			allowed, err := s.mayBeToldAlerts(ctx, "alert-subscriptions-review", scope, realm, sub.Person)
			if err == nil && !allowed {
				log.InfoContext(ctx, "taken off the alert subscriptions: the right is gone", "scope", scope, "person", sub.Person)
				continue
			}
			sub.Address, sub.Name = personAddress(person), person.Name
			kept = append(kept, sub)
		}
		// Written every time, changed or not: what Alertmanager reads is
		// rendered from the list here and nowhere else, so a list a restore
		// put back, or an object edited by hand, is set right by this.
		if err := s.cfg.AlertSubscriptions.Replace(ctx, scope, kept); err != nil {
			log.WarnContext(ctx, "reviewed alert subscriptions not written", "scope", scope, "error", err.Error())
		}
	}
}
