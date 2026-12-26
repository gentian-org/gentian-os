/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// Publishing a surface to the internet (AD-6), and the one other thing a
// perimeter approver decides for an app's entry (AD-13).
//
// A profile declares that it COULD publish something; a perimeter approver
// decides that it DOES, and when it is looked at again. These are that decision,
// and the read is the registry of everything this tenant has on the internet.
//
// The same routes carry the approval of an entry behind sign-in that asks to
// keep the app's own Authorization header. It is no public address and is
// never published; it is decided by the same person, recorded in the same
// registry with its kind, reviewed and withdrawn the same way.

// maxReview is the longest anything public goes without somebody looking at
// it again.
//
// A year. What this bounds is the surface nobody remembers: published for a
// reason that stopped being true, still answering because removing it was
// never anybody's task. The answer to that is knowing what is public and
// revisiting it -- not an expiry, which makes the forgotten surface go away
// and takes a tenant's website with it the day nobody renewed.
const maxReview = 365 * 24 * time.Hour

// defaultReview is the review date a caller gets for naming none: a year,
// which is also the longest. Once a year is the regular look this asks for.
const defaultReview = maxReview

type publishExposureRequest struct {
	// ReviewAt is when it is looked at again, RFC 3339. Empty means a year
	// from now, and it is never later than that.
	ReviewAt string `json:"reviewAt,omitempty"`
	// ExpiresAt ends it, RFC 3339, for a surface published for a while.
	// Empty means it stays until somebody withdraws it.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// Reason is why this is public, in the approver's words.
	Reason string `json:"reason,omitempty"`
	// Apex asks for the tenant's bare name: the cluster's main address for
	// the tenant the cluster administrator names for it, the tenant's own
	// domain (its zone, or a domain bound to it) for any other. One surface
	// per tenant at a time. The profile's entry has to be one declared for it
	// (apex: true); the operator checks that and says so on the Component.
	Apex bool `json:"apex,omitempty"`
	// AcknowledgeMainAddressRule is the approver saying they were told what
	// a script on a bare name can do to people's sign-in, and that the
	// site is one whose scripts their organization controls. Required with
	// apex, on a first publication and on every review; refused without
	// (mainAddressWarning). It means nothing on any other surface.
	AcknowledgeMainAddressRule bool `json:"acknowledgeMainAddressRule,omitempty"`
	// Kind is the kind of entry the approver was shown and means to
	// approve, as the read gave it. Optional. Where it is sent and the
	// app's catalog entry now declares another kind -- the profile
	// changed between the look and the yes -- the approval is refused,
	// so nobody approves a credential passed on having been shown a plain
	// public address. What is recorded is always what the entry declares.
	Kind string `json:"kind,omitempty"`
	// ClientRedirectURIs are, on a token entry, further addresses a program
	// may be sent back to after the person signed in, beside those the
	// profile's entry declares: exact https addresses, for a program that
	// runs as a website. They replace the ones approved before, like every
	// term of an approval; none sent approves none. Refused on any other
	// kind of entry.
	ClientRedirectURIs []string `json:"clientRedirectURIs,omitempty"`
	// Direction is, on a way of a bridge to the home, which way the approver
	// has a person's data go: oneWay from the service outside into the home,
	// or twoWay, where the bridge also writes back to the service what the
	// person changes in the home. It replaces the one approved before, like
	// every term of an approval; none sent approves oneWay. twoWay is refused
	// on a way whose profile names no rights to write with
	// (scopesBothWays), and any direction on another kind of entry.
	Direction string `json:"direction,omitempty"`
}

// tenantExposures answers what this tenant publishes and what its apps ask to
// have published.
//
// live, expired and reviewDue are the registry, as they always were. entries
// is the same registry seen from the apps: every entry an installed app
// declares for the internet with what approving it would publish and its
// state, and every registry entry that matches none (exposure_requests.go).
func (s *Server) tenantExposures(w http.ResponseWriter, r *http.Request, _ call) {
	view, err := s.readExposureView(r.Context(), r.PathValue("t"))
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	published := view.published
	if published == nil {
		published = []gitops.Exposure{}
	}
	// Live and expired are different answers, and a screen that showed them
	// the same would report a tenant as publishing something it no longer is.
	// reviewDue is the live ones whose review date has passed: still
	// published, and somebody owes them a look.
	live, expired, due := sortExposures(published, time.Now())
	s.json(w, http.StatusOK, map[string]any{
		"tenant":    r.PathValue("t"),
		"live":      live,
		"expired":   expired,
		"reviewDue": due,
		"entries":   view.entries(),
		// The kinds an entry of the registry may name, in a few words: for
		// whoever lists live, expired and reviewDue, whose entries carry
		// the kind and not its wording.
		"kinds": kindLabels,
	})
}

// sortExposures splits a tenant's registry by what is true of each entry now.
func sortExposures(published []gitops.Exposure, now time.Time) (live, expired, reviewDue []gitops.Exposure) {
	live, expired, reviewDue = []gitops.Exposure{}, []gitops.Exposure{}, []gitops.Exposure{}
	for _, e := range published {
		if e.ExpiresAt != "" {
			if at, err := time.Parse(time.RFC3339, e.ExpiresAt); err == nil && !now.Before(at) {
				expired = append(expired, e)
				continue
			}
		}
		live = append(live, e)
		if at, err := time.Parse(time.RFC3339, e.ReviewAt); err != nil || !now.Before(at) {
			reviewDue = append(reviewDue, e)
		}
	}
	return live, expired, reviewDue
}

// publishExposure records that a perimeter approver put one surface on the
// internet.
func (s *Server) publishExposure(w http.ResponseWriter, r *http.Request, c call) {
	install, exposure := r.PathValue("inst"), r.PathValue("name")
	if install == "" || exposure == "" {
		s.fail(w, r, http.StatusBadRequest, "the path must name an install and an exposure")
		return
	}
	var body publishExposureRequest
	if err := decode(r, &body); err != nil {
		s.fail(w, r, http.StatusBadRequest,
			`body must be {"reviewAt": "<RFC 3339>", "expiresAt": "<RFC 3339>", "reason": "...", "direction": "oneWay|twoWay"}; all optional`)
		return
	}

	// What does not exist is not approved: the app instance has to be one
	// the tenant has installed, and the entry one its profile declares for
	// the internet. Recording anything else would list as published
	// something the operator publishes nothing for.
	// Nor is an approval that the operator would publish nothing for: one
	// whose word on the main address is not the profile's.
	kind, why, err := s.nothingToPublish(r.Context(), r.PathValue("t"), install, exposure, body.Apex)
	if err != nil {
		s.repoError(w, r, err)
		return
	}
	if why != "" {
		s.fail(w, r, http.StatusUnprocessableEntity, why+". Nothing was changed")
		return
	}
	// What the approver was shown has to be what is approved.
	if shown := strings.TrimSpace(body.Kind); shown != "" && normalKind(shown) != normalKind(kind) {
		s.fail(w, r, http.StatusConflict, fmt.Sprintf(
			"the request approves entry %s of %s as %q, and the app's catalog entry declares %q (%s). "+
				"Read the tenant's requests again and approve what is shown there. Nothing was changed",
			exposure, install, shown, normalKind(kind), kindLabels[normalKind(kind)]))
		return
	}

	if body.Apex {
		// A bare name is the most visible page of its domain and nobody is
		// signed in on it. Which one a tenant has is the addresses rule's:
		// the cluster's main address only for the tenant the cluster
		// administrator names, the tenant's own domain for everyone else.
		host, err := s.bareNameOf(r.Context(), r.PathValue("t"))
		if err != nil {
			s.repoError(w, r, err)
			return
		}
		if host == "" {
			s.fail(w, r, http.StatusConflict, bareNameRefused)
			return
		}
		// Asked after the bare name, so nobody is told to acknowledge a rule
		// for something this cluster would refuse anyway.
		if !body.AcknowledgeMainAddressRule {
			s.fail(w, r, http.StatusBadRequest, mainAddressWarning)
			return
		}
	}

	now := time.Now()
	review := now.Add(defaultReview)
	if v := strings.TrimSpace(body.ReviewAt); v != "" {
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "reviewAt must be an RFC 3339 timestamp")
			return
		}
		if !at.After(now) {
			s.fail(w, r, http.StatusBadRequest, "reviewAt is in the past; a review date is when to look again")
			return
		}
		if at.After(now.Add(maxReview)) {
			// Refused rather than clamped: somebody asking for ten years
			// should be told no, not quietly given one.
			s.fail(w, r, http.StatusBadRequest, "a public surface is reviewed at least once a year")
			return
		}
		review = at
	}
	expires := ""
	if v := strings.TrimSpace(body.ExpiresAt); v != "" {
		at, err := time.Parse(time.RFC3339, v)
		if err != nil {
			s.fail(w, r, http.StatusBadRequest, "expiresAt must be an RFC 3339 timestamp")
			return
		}
		if !at.After(now) {
			s.fail(w, r, http.StatusBadRequest, "expiresAt is in the past; that publishes nothing")
			return
		}
		// Something that ends before its review is reviewed by ending.
		if at.Before(review) {
			review = at
		}
		expires = at.UTC().Format(time.RFC3339)
	}

	e := gitops.Exposure{
		Install:      install,
		ExposureName: exposure,
		// From the token, never the body: an enablement that could name its
		// own owner records nobody.
		Owner:     c.meta.Subject,
		ReviewAt:  review.UTC().Format(time.RFC3339),
		ExpiresAt: expires,
		Reason:    strings.TrimSpace(body.Reason),
		Apex:      body.Apex,
		// What the profile's entry declares, never the body's word for it.
		Kind: kind,
	}
	if kind == kindPublicAppSignIn || kind == kindPublicAppSession {
		// So are the cookies: what the approver was shown with the kind.
		cookies, err := s.declaredSignInCookies(r.Context(), r.PathValue("t"), install, exposure)
		if err != nil {
			s.repoError(w, r, err)
			return
		}
		if cookies == nil {
			s.fail(w, r, http.StatusConflict, fmt.Sprintf(
				"entry %s of %s names no cookies of its own that could be recorded. Nothing was changed", exposure, install))
			return
		}
		e.SignInCookies = cookies
	}
	if len(body.ClientRedirectURIs) > 0 {
		if kind != kindTokenEntry {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"entry %s of %s is no token entry: redirect addresses are approved with one. Nothing was changed", exposure, install))
			return
		}
		// The approver's own word, and the one thing of an approval that is:
		// recorded as sent, once each, and held to the schema's shape.
		seen := map[string]bool{}
		for _, uri := range body.ClientRedirectURIs {
			uri = strings.TrimSpace(uri)
			if !gentianov1alpha1.ValidApprovedRedirectURI(uri) {
				s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
					"%q is no redirect address an approval can carry: an exact https address with a path, "+
						"no wildcard, query or fragment. Nothing was changed", uri))
				return
			}
			if !seen[uri] {
				seen[uri] = true
				e.ClientRedirectURIs = append(e.ClientRedirectURIs, uri)
			}
		}
		if len(e.ClientRedirectURIs) > gentianov1alpha1.MaxApprovedRedirectURIs {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"an approval carries at most %d further redirect addresses. Nothing was changed", gentianov1alpha1.MaxApprovedRedirectURIs))
			return
		}
	}
	if direction := strings.TrimSpace(body.Direction); direction != "" {
		if direction != gitops.DirectionOneWay && direction != gitops.DirectionTwoWay {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"%q is no direction: a way to the home goes %s or %s. Nothing was changed", direction, gitops.DirectionOneWay, gitops.DirectionTwoWay))
			return
		}
		if kind != kindBridgeWay {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"entry %s of %s is no way of a bridge: a direction is approved with a way to the home. Nothing was changed", exposure, install))
			return
		}
		way, err := s.bridgeWayOf(r.Context(), r.PathValue("t"), install, exposure)
		if err != nil {
			s.repoError(w, r, err)
			return
		}
		home := way != nil && way.HomeWay()
		if direction == gitops.DirectionTwoWay && !home {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"way %s of %s is no way to the home: only a way that copies a person's data into the home can also write it back. Nothing was changed", exposure, install))
			return
		}
		if direction == gitops.DirectionTwoWay && !way.BothWays() {
			s.fail(w, r, http.StatusBadRequest, fmt.Sprintf(
				"way %s of %s can only go one way: its catalog entry names no rights to write at the service outside with (scopesBothWays). Nothing was changed", exposure, install))
			return
		}
		// The approver's own word, recorded for a way that has a direction.
		if home {
			e.Direction = direction
		}
	}
	if body.Apex {
		// Who acknowledged is the caller, from the token like the owner.
		e.ApexAcknowledgedBy = c.meta.Subject
	}
	res, err := s.cfg.Repo.PublishExposure(r.Context(), r.PathValue("t"), e, c.meta)
	if err != nil && errors.Is(err, gitops.ErrInvalidName) {
		// A name that is not a name is the caller's mistake, and the message
		// names the value rather than arriving as a rejected commit.
		s.fail(w, r, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil && errors.Is(err, gitops.ErrMainAddressNotAcknowledged) {
		s.fail(w, r, http.StatusBadRequest, mainAddressWarning)
		return
	}
	if err != nil && errors.Is(err, gitops.ErrMainAddressHeld) {
		// The message names the holder, which is what the approver needs.
		s.fail(w, r, http.StatusConflict, err.Error())
		return
	}
	s.written(w, r, res, err)
}

// bareNameRefused is the answer to apex: true from a tenant with no bare name
// of its own (addresses.Inputs.BareName).
const bareNameRefused = "this tenant has no bare name a website could take: its address is the cluster's own domain, " +
	"and the cluster's main address is for the one tenant the cluster administrator names (mainAddress.tenant on the Cluster claim), " +
	"or, where it names none, the user tenant of a single-tenancy cluster. " +
	"Nothing was changed"

// bareNameOf is the bare name a tenant's apex entry would answer on, from
// what git says (addresses.Inputs.BareName), or "" where it has none.
func (s *Server) bareNameOf(ctx context.Context, tenant string) (string, error) {
	view, err := s.readExposureView(ctx, tenant)
	if err != nil {
		return "", err
	}
	in := view.inputs
	in.Tenants = []gentianov1alpha1.Tenant{*view.subject}
	return in.BareName(&in.Tenants[0]), nil
}

// mainAddressTenantSetting is the Cluster claim's word on who may hold the
// main address, as ClusterSettingValues keys it.
const mainAddressTenantSetting = "mainAddress.tenant"

// mainAddressRule is what the approver has to know before a website goes on
// a bare name. The platform cannot check what a website loads, so the
// rule is the approver's to keep, and they are told it: in the refusal of a
// request without the acknowledgement, and with the entry in the read, so
// that whatever asks for the approval can show it first.
const mainAddressRule = "Any script that runs in a page on a bare name can set cookies for the whole domain, " +
	"and browsers send those cookies to every host under it: the desktop, the consoles and sign-in as well. " +
	"Such a script cannot read anybody's session. " +
	"It can stop people from signing in until they clear their cookies, " +
	"and it can sign a person in to an account its author chose, without the person noticing, so that what they do there ends up in that account. " +
	"The platform cannot check what a website loads. " +
	"The rule: publish here only a site whose scripts your organization itself controls -- " +
	"no third-party scripts (analytics, embeds, widgets, anything loaded from another host) and no pages uploaded by users."

// mainAddressWarning is the answer to apex: true without the acknowledgement:
// the rule, and the field that says the approver knows it.
const mainAddressWarning = "a website on a bare name needs your acknowledgement (\"acknowledgeMainAddressRule\": true). " +
	mainAddressRule + " " +
	"If that is true of this site, send the request again with \"acknowledgeMainAddressRule\": true; your name and the time are recorded with the entry. " +
	"Nothing was changed"

// nothingToPublish is why an approval names nothing this tenant can publish,
// or "". apex is what the approval says of the main address.
//
// One exception, and it creates nothing. A component the platform's own
// chart ships has no profile in the repository, so what it declares cannot
// be read here; the installer publishes the platform tenant's page that way.
// Such an entry can be reviewed where the registry already holds it, on the
// main-address setting it has, and cannot be published where it does not.
//
// kind is what an approval of the entry records: what the profile's entry
// declares, or for the exception what the registry already holds.
func (s *Server) nothingToPublish(ctx context.Context, tenant, install, exposure string, apex bool) (kind, why string, err error) {
	if !gentianov1alpha1.ValidTenantName(tenant) || !gitops.ValidName(install) || !gitops.ValidName(exposure) {
		// The write names the value that is not a name; this has nothing to
		// add to that.
		return "", "", nil
	}
	view, err := s.readExposureView(ctx, tenant)
	if err != nil {
		return "", "", err
	}
	if view.unknownToTheRepository(install) != "" {
		want := gitops.Exposure{Install: install, ExposureName: exposure}.Key()
		for _, have := range view.published {
			if have.Key() != want {
				continue
			}
			if have.Apex != apex {
				// What the profile says of the main address cannot be read,
				// so a review is not where the registry's word on it changes.
				return "", fmt.Sprintf(
					"%s is a component the platform itself ships, and its profile is not in the repository, so whether entry %s is one for the cluster's main address cannot be checked. "+
						"A review keeps the setting the entry has (\"apex\": %t), and this request says \"apex\": %t",
					install, exposure, have.Apex, apex), nil
			}
			// Nor its kind: a review keeps the one recorded.
			return have.Kind, "", nil
		}
		return "", fmt.Sprintf(
			"%s is a component the platform itself ships, and its profile is not in the repository, so what it declares cannot be checked. "+
				"An entry of it that is already published can be reviewed; a new one cannot be published here", install), nil
	}
	if why := view.unmatched(install, exposure); why != "" {
		return "", why, nil
	}
	if why := view.mainAddressMismatch(install, exposure, apex); why != "" {
		return "", why, nil
	}
	entry, _, _ := approvableEntry(view.profiles[install], exposure)
	return string(entry.RequestKind()), "", nil
}

// declaredSignInCookies are the cookies of the app's own sign-in an entry
// declares, or, for a component the platform ships whose profile the
// repository does not hold, the ones its approval already records.
func (s *Server) declaredSignInCookies(ctx context.Context, tenant, install, exposure string) (*gentianov1alpha1.SignInCookies, error) {
	view, err := s.readExposureView(ctx, tenant)
	if err != nil {
		return nil, err
	}
	if entry, _, _ := approvableEntry(view.profiles[install], exposure); entry != nil {
		return entry.SignInCookies.DeepCopy(), nil
	}
	want := gitops.Exposure{Install: install, ExposureName: exposure}.Key()
	for _, have := range view.published {
		if have.Key() == want {
			return have.SignInCookies.DeepCopy(), nil
		}
	}
	return nil, nil
}

// bridgeWayOf is the way of a bridge an entry of an install names, as the
// profile in the repository declares it, or nil: for an entry that is no
// way, and for a component whose profile the repository does not hold.
func (s *Server) bridgeWayOf(ctx context.Context, tenant, install, exposure string) (*gentianov1alpha1.BridgeWay, error) {
	view, err := s.readExposureView(ctx, tenant)
	if err != nil {
		return nil, err
	}
	return view.profiles[install].BridgeWay(exposure), nil
}

// withdrawExposure takes one down.
func (s *Server) withdrawExposure(w http.ResponseWriter, r *http.Request, c call) {
	res, err := s.cfg.Repo.WithdrawExposure(
		r.Context(), r.PathValue("t"), r.PathValue("inst"), r.PathValue("name"), c.meta)
	s.written(w, r, res, err)
}
