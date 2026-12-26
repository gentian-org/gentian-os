/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"

	"sigs.k8s.io/yaml"
)

// What a tenant publishes to the internet, as a commit.
//
// A profile DECLARES that it could publish something — Nextcloud's shared
// links, its CalDAV endpoints — and that publishes nothing. A perimeter
// approver ENABLES it, for a host, until a date, and that is this file
// (AD-6). The relation asked is can_expose and never admin, so publishing is
// always its own audit line rather than something an administrator does
// incidentally while doing everything else.
//
// Not every entry here is a public address. An app may also ask that, behind
// sign-in, the Authorization header be left as its own page sent it; the
// same approver decides that, it is recorded here the same way, and Kind
// says which of the two an entry is. Only a perimeter entry of a profile is
// ever published, whatever is recorded.
//
// A review date is required and an expiry is not. A surface meant to stay may
// have no end, but none goes unlooked-at: the date is when its owner and the
// approver see it again, and an overdue one is reported.
//
// This file is also the REGISTRY. Every URL a tenant has ever published is
// here with who published it and until when, and a perimeter approver reads
// it back through the director — which is the answer to "what of ours is on
// the internet", asked of the thing that put it there rather than of a scan.

// ExposuresFile is the patch a tenant's published surfaces are written to.
const ExposuresFile = "exposures.yaml"

// Exposure is one published surface, shaped like the CRD's own entry.
type Exposure struct {
	// Install is the Component this publishes from.
	Install string `json:"install"`
	// ExposureName is the entry of that component's profile, whose surface is
	// perimeter.
	ExposureName string `json:"exposureName"`
	// Kind is what was approved, as the profile's entry declared it when the
	// approver said yes: "public" (a public address, no credential passed
	// on), "publicAppCredential" (a public address that passes the caller's
	// Authorization header to the app), "insideAppCredential" (no public
	// address: an address only the cluster's pods reach, that passes the
	// caller's Authorization header to the app) or "signInAppAuthorization"
	// (no public address: an entry behind sign-in whose Authorization header
	// is the app's own). Empty is "public". The operator acts on an approval
	// only while the entry still declares the kind recorded here.
	Kind string `json:"kind,omitempty"`
	// SignInCookies are, for "publicAppSignIn" (a public address that passes
	// the caller's Authorization header and, on the paths of the app's own
	// sign-in, the cookies it names) and "publicAppSession" (a public address
	// that passes no credential and, on the paths of a guest's session, the
	// app's cookies it names), those cookies and paths as the entry declared
	// them when the approver said yes.
	SignInCookies *gentianov1alpha1.SignInCookies `json:"signInCookies,omitempty"`
	// ClientRedirectURIs are, for "tokenEntry", further addresses a program
	// may be sent back to after the person signed in, beside the profile's:
	// the approver's own word, each an exact https address. New terms
	// replace them like every other term of the entry.
	ClientRedirectURIs []string `json:"clientRedirectURIs,omitempty"`
	// Direction is, for "bridgeWay" on a way of a bridge to the home, which
	// way the approver has a person's data go: "oneWay" from the service
	// outside into the home, or "twoWay", where the bridge also writes back
	// to the service what the person changes in the home. The approver's own
	// word. Empty is "oneWay". New terms replace it like every other term of
	// the entry.
	Direction string `json:"direction,omitempty"`
	// Owner is the subject that enabled it, from the caller's token.
	Owner string `json:"owner"`
	// ExpiresAt is when it stops answering, RFC 3339. Empty for a surface
	// meant to stay.
	ExpiresAt string `json:"expiresAt,omitempty"`
	// ReviewAt is when the owner and the approver look at it again, RFC 3339.
	// Always set.
	ReviewAt string `json:"reviewAt"`
	// Reason is why this is public, in the approver's words.
	Reason string `json:"reason,omitempty"`
	// PublishedAt is when it was first published, RFC 3339. Set once.
	PublishedAt string `json:"publishedAt,omitempty"`
	// LastReviewedBy and LastReviewedAt are who last confirmed it should stay
	// public, and when. Publishing is the first review.
	LastReviewedBy string `json:"lastReviewedBy,omitempty"`
	LastReviewedAt string `json:"lastReviewedAt,omitempty"`
	// Apex says this surface is for the tenant's bare name: the cluster's
	// main address for the tenant the cluster names for it, the tenant's own
	// domain for any other (addresses.Inputs.BareName). The approver's own
	// word, which the profile's entry must match. One surface per tenant
	// holds it at a time.
	Apex bool `json:"apex,omitempty"`
	// ApexAcknowledgedBy and ApexAcknowledgedAt are who acknowledged the rule
	// for a website on a bare name -- only a site whose scripts the
	// organization itself controls -- and when. The approver's, from the
	// caller's token, on every publication and every review of an apex
	// entry. Empty on an entry approved before the rule was asked.
	ApexAcknowledgedBy string `json:"apexAcknowledgedBy,omitempty"`
	ApexAcknowledgedAt string `json:"apexAcknowledgedAt,omitempty"`
	// Alias is the label of a second address for this surface directly under
	// the cluster's own domain, with who set it and when. The cluster
	// administrator's, not the approver's (SetExposureAlias): a review keeps
	// it, and withdrawing the surface takes it away.
	Alias      string `json:"alias,omitempty"`
	AliasSetBy string `json:"aliasSetBy,omitempty"`
	AliasSetAt string `json:"aliasSetAt,omitempty"`
}

// The kinds of approval, by the names the Tenant's schema has for them
// (api/v1alpha1, ExposureKind).
const (
	KindPublic                 = "public"
	KindPublicAppCredential    = "publicAppCredential"
	KindPublicAppSignIn        = "publicAppSignIn"
	KindPublicAppSession       = "publicAppSession"
	KindInsideAppCredential    = "insideAppCredential"
	KindSignInAppAuthorization = "signInAppAuthorization"
	KindTokenEntry             = "tokenEntry"
	KindBridgeWay              = "bridgeWay"
)

// The directions of an approved way to the home, by the names the Tenant's
// schema has for them (api/v1alpha1, ExposureDirection).
const (
	DirectionOneWay = string(gentianov1alpha1.ExposureDirectionOneWay)
	DirectionTwoWay = string(gentianov1alpha1.ExposureDirectionTwoWay)
)

// validDirection reports a direction the registry records; empty is one way.
func validDirection(d string) bool {
	return d == "" || d == DirectionOneWay || d == DirectionTwoWay
}

// validKind reports a kind the registry records; empty is a public address.
func validKind(k string) bool {
	switch k {
	case "", KindPublic, KindPublicAppCredential, KindPublicAppSignIn, KindPublicAppSession, KindInsideAppCredential, KindSignInAppAuthorization, KindTokenEntry, KindBridgeWay:
		return true
	}
	return false
}

// signInCookieName and signInCookiePath are what the Tenant's schema admits
// for the cookies of an app's own sign-in, held here too because the
// registry is written line by line.
var (
	signInCookieName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)
	signInCookiePath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]{0,511}$`)
)

// validSignInCookies reports a set the registry can record as written.
func validSignInCookies(c *gentianov1alpha1.SignInCookies) bool {
	if len(c.Names) == 0 || len(c.Names) > 4 || len(c.Paths) == 0 || len(c.Paths) > 16 {
		return false
	}
	for _, n := range c.Names {
		if !signInCookieName.MatchString(n) {
			return false
		}
	}
	for _, p := range c.Paths {
		if !signInCookiePath.MatchString(p) {
			return false
		}
	}
	return true
}

// ErrMainAddressHeld is a second surface asked for the cluster's main
// address while another holds it.
var ErrMainAddressHeld = errors.New("the tenant's bare name is already held")

// ErrMainAddressNotAcknowledged is a surface asked for the cluster's main
// address without the approver's acknowledgement of the rule for it.
var ErrMainAddressNotAcknowledged = errors.New(
	"a website on a bare name needs the approver's acknowledgement of the rule for it")

// live reports an entry that has not expired.
func (e Exposure) live(now time.Time) bool {
	if e.ExpiresAt == "" {
		return true
	}
	at, err := time.Parse(time.RFC3339, e.ExpiresAt)
	return err != nil || now.Before(at)
}

// Key is what makes one unique: a component's entry, published once.
func (e Exposure) Key() string { return e.Install + " " + e.ExposureName }

// TenantExposures reads what a tenant publishes, for the console's view of
// its own perimeter.
func (g *GitOps) TenantExposures(ctx context.Context, tenant string) ([]Exposure, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return nil, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tenantExposures(ctx, tenant)
}

func (g *GitOps) tenantExposures(ctx context.Context, tenant string) ([]Exposure, error) {
	manifest, err := g.tenantFileRead(ctx, tenant)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(manifest), ExposuresFile))
	if errors.Is(err, os.ErrNotExist) {
		// Nothing published, which is the answer most tenants have and the
		// one they should have until somebody decides otherwise.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc struct {
		Spec struct {
			Exposures []Exposure `json:"exposures"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc.Spec.Exposures, nil
}

// PublishExposure records that a perimeter approver enabled one surface, or
// looked again at one already published.
//
// New terms -- a later review date, an expiry, another reason -- REPLACE the
// old entry's, because two enablements of one surface would leave the
// question of which applies, and the answer would decide how long something
// is on the internet. Two things of the old entry are kept: who published it
// and when. Publishing again is a review, and a review is recorded as one --
// the caller becomes the last reviewer, not the owner -- so the registry can
// answer both who put this on the internet and who last said it should stay.
func (g *GitOps) PublishExposure(ctx context.Context, tenant string, e Exposure, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	if !ValidName(e.Install) {
		return Result{}, fmt.Errorf("%w: install %q", ErrInvalidName, e.Install)
	}
	if !ValidName(e.ExposureName) {
		return Result{}, fmt.Errorf("%w: exposure %q", ErrInvalidName, e.ExposureName)
	}
	if e.Owner == "" {
		return Result{}, fmt.Errorf("an exposure needs an owner")
	}
	if !validKind(e.Kind) {
		return Result{}, fmt.Errorf("%w: kind %q", ErrInvalidName, e.Kind)
	}
	if (e.Kind == KindPublicAppSignIn || e.Kind == KindPublicAppSession) != (e.SignInCookies != nil) {
		return Result{}, fmt.Errorf("the cookies of an app's own are recorded with an approval of kind %s or %s, and only with one", KindPublicAppSignIn, KindPublicAppSession)
	}
	if e.SignInCookies != nil && !validSignInCookies(e.SignInCookies) {
		return Result{}, fmt.Errorf("%w: signInCookies", ErrInvalidName)
	}
	if len(e.ClientRedirectURIs) > 0 && e.Kind != KindTokenEntry {
		return Result{}, fmt.Errorf("further redirect addresses are recorded with an approval of kind %s, and only with one", KindTokenEntry)
	}
	if len(e.ClientRedirectURIs) > gentianov1alpha1.MaxApprovedRedirectURIs {
		return Result{}, fmt.Errorf("%w: an approval carries at most %d further redirect addresses", ErrInvalidName, gentianov1alpha1.MaxApprovedRedirectURIs)
	}
	seenRedirect := map[string]bool{}
	for _, uri := range e.ClientRedirectURIs {
		if !gentianov1alpha1.ValidApprovedRedirectURI(uri) || seenRedirect[uri] {
			return Result{}, fmt.Errorf("%w: redirect address %q (an exact https address, each once)", ErrInvalidName, uri)
		}
		seenRedirect[uri] = true
	}
	if !validDirection(e.Direction) {
		return Result{}, fmt.Errorf("%w: direction %q (%s or %s)", ErrInvalidName, e.Direction, DirectionOneWay, DirectionTwoWay)
	}
	if e.Direction != "" && e.Kind != KindBridgeWay {
		return Result{}, fmt.Errorf("a direction is recorded with an approval of kind %s, and only with one", KindBridgeWay)
	}
	if e.Apex && e.Kind != "" && e.Kind != KindPublic {
		return Result{}, fmt.Errorf("a bare name is for a public address that passes no credential on")
	}
	if e.ReviewAt == "" {
		return Result{}, fmt.Errorf("an exposure needs a review date: what is public is looked at again")
	}
	if _, err := time.Parse(time.RFC3339, e.ReviewAt); err != nil {
		return Result{}, fmt.Errorf("reviewAt must be an RFC 3339 timestamp")
	}
	if e.ExpiresAt != "" {
		if _, err := time.Parse(time.RFC3339, e.ExpiresAt); err != nil {
			return Result{}, fmt.Errorf("expiresAt must be an RFC 3339 timestamp")
		}
	}

	if e.Apex && e.ApexAcknowledgedBy == "" {
		// The API asks first and explains; this is the same rule where the
		// entry is written, so no caller of this package can skip it.
		return Result{}, ErrMainAddressNotAcknowledged
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	have, err := g.tenantExposures(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	if e.Apex {
		// One surface holds the tenant's bare name at a time. Refused here, with
		// the holder's name, rather than committed and left for the operator
		// to ignore: the approver should hear it when they ask.
		for _, h := range have {
			if h.Apex && h.Key() != e.Key() && h.live(time.Now()) {
				return Result{}, fmt.Errorf(
					"%w by %s/%s, published by %s. One surface holds it at a time: withdraw that one first",
					ErrMainAddressHeld, h.Install, h.ExposureName, h.Owner)
			}
		}
	}
	next := make([]Exposure, 0, len(have)+1)
	replaced := false
	now := time.Now().UTC().Format(time.RFC3339)
	e.LastReviewedBy, e.LastReviewedAt = e.Owner, now
	// An alias is never the approver's to state: it comes from the entry
	// being reviewed, below, or not at all.
	e.Alias, e.AliasSetBy, e.AliasSetAt = "", "", ""
	// The acknowledgement is dated here, like the review, and is never carried
	// over from the old entry: what is recorded is always somebody who was
	// told, for this publication or this review. Only an apex entry has one.
	if e.Apex {
		e.ApexAcknowledgedAt = now
	} else {
		e.ApexAcknowledgedBy, e.ApexAcknowledgedAt = "", ""
	}
	verb := "Publish"
	for _, h := range have {
		if h.Key() == e.Key() {
			// The reviewer is whoever is calling; the owner and the date it
			// was first published are the entry's own. So is its alias: the
			// cluster administrator gave it, and an approver's review is not
			// what takes it away. Only a surface that stays a public address
			// off a bare name keeps one.
			e.Owner, e.PublishedAt = h.Owner, h.PublishedAt
			if e.Kind != KindSignInAppAuthorization && e.Kind != KindTokenEntry && e.Kind != KindInsideAppCredential && e.Kind != KindBridgeWay && !e.Apex {
				e.Alias, e.AliasSetBy, e.AliasSetAt = h.Alias, h.AliasSetBy, h.AliasSetAt
			}
			next = append(next, e)
			replaced = true
			verb = "Review"
			continue
		}
		next = append(next, h)
	}
	if !replaced {
		e.PublishedAt = now
		next = append(next, e)
	}
	what := e.Install + "/" + e.ExposureName
	if e.Apex {
		what += " on the tenant's bare name"
	}
	// The commit says what was approved: a reviewer of the history should
	// not have to open the file to learn that a credential is passed on.
	switch e.Kind {
	case KindPublicAppCredential:
		what += " (public address that passes the caller's credential to the app)"
	case KindPublicAppSignIn:
		what += fmt.Sprintf(" (public address that passes the caller's credential to the app, and the cookies %s on %s)",
			strings.Join(e.SignInCookies.Names, ", "), strings.Join(e.SignInCookies.Paths, ", "))
	case KindPublicAppSession:
		what += fmt.Sprintf(" (public address that passes the app's own cookies %s on %s)",
			strings.Join(e.SignInCookies.Names, ", "), strings.Join(e.SignInCookies.Paths, ", "))
	case KindInsideAppCredential:
		if verb == "Publish" {
			verb = "Approve"
		}
		what += " (inside the cluster only, passing the caller's credential to the app; not a public address)"
	case KindSignInAppAuthorization:
		if verb == "Publish" {
			verb = "Approve"
		}
		what += " (behind sign-in, keeping the app's own Authorization header; not a public address)"
	case KindTokenEntry:
		if verb == "Publish" {
			verb = "Approve"
		}
		what += " (takes a token of the tenant's realm in place of a session; not a public address)"
		if len(e.ClientRedirectURIs) > 0 {
			// The one thing here that is the approver's own word and not
			// the profile's, so the history names it.
			what += fmt.Sprintf(", with the further redirect addresses %s", strings.Join(e.ClientRedirectURIs, ", "))
		}
	case KindBridgeWay:
		if verb == "Publish" {
			verb = "Approve"
		}
		what += " (a way of a bridge to the outside; not a public address)"
		if e.Direction == DirectionTwoWay {
			// The approver's own word, and the one that lets the bridge
			// write at the service outside, so the history names it.
			what += ", going both ways: the bridge also writes back to the service outside"
		}
	}
	return g.writeTenantFileLocked(ctx, tenant, ExposuresFile, renderExposures(tenant, next), listPatch,
		fmt.Sprintf("%s %s for tenant %s", verb, what, tenant), meta)
}

// WithdrawExposure takes one down. The operator removes the proxy, the route
// and the policies on its next reconcile, and the URL stops answering.
func (g *GitOps) WithdrawExposure(ctx context.Context, tenant, install, exposure string, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	have, err := g.tenantExposures(ctx, tenant)
	if err != nil {
		return Result{}, err
	}
	want := Exposure{Install: install, ExposureName: exposure}.Key()
	next := make([]Exposure, 0, len(have))
	for _, h := range have {
		if h.Key() == want {
			continue
		}
		next = append(next, h)
	}
	if len(next) == len(have) {
		return Result{Status: "unchanged"}, nil
	}
	body := ""
	if len(next) > 0 {
		body = renderExposures(tenant, next)
	}
	return g.writeTenantFileLocked(ctx, tenant, ExposuresFile, body, listPatch,
		fmt.Sprintf("Withdraw %s/%s for tenant %s", install, exposure, tenant), meta)
}

// renderExposures writes the patch a reviewer reads in the commit.
func renderExposures(tenant string, exposures []Exposure) string {
	sorted := make([]Exposure, len(exposures))
	copy(sorted, exposures)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key() < sorted[j].Key() })

	var b strings.Builder
	b.WriteString("# Managed by the director: what this tenant publishes to the internet,\n")
	b.WriteString("# and what else its perimeter approver approved for an app's entry.\n")
	b.WriteString("#\n")
	b.WriteString("# Each entry is a surface a profile declared and a perimeter approver\n")
	b.WriteString("# enabled, for a host, until a date. The operator stands a proxy in the\n")
	b.WriteString("# tenant's DMZ for each one, forwarding only the paths the profile\n")
	b.WriteString("# declared, with no session and no identity of ours attached.\n")
	b.WriteString("#\n")
	b.WriteString("# Removing an entry, or letting it expire, takes the surface down: the\n")
	b.WriteString("# proxy goes and the URL stops answering. The entry stays in the history\n")
	b.WriteString("# either way, because what a tenant once published is the question an\n")
	b.WriteString("# audit asks.\n")
	b.WriteString("#\n")
	b.WriteString("# kind says what was approved. None, or public: a public address that\n")
	b.WriteString("# passes no credential on. publicAppCredential: a public address that\n")
	b.WriteString("# passes the caller's Authorization header to the app, which alone\n")
	b.WriteString("# checks it. publicAppSignIn: the same, and on the paths of the app's\n")
	b.WriteString("# own sign-in the cookies it names (signInCookies), both ways.\n")
	b.WriteString("# publicAppSession: a public address that passes no credential, and\n")
	b.WriteString("# on the paths of a guest's session the app's cookies it names\n")
	b.WriteString("# (signInCookies), both ways.\n")
	b.WriteString("# insideAppCredential: NOT a public address -- the same for\n")
	b.WriteString("# callers inside the cluster alone, at a name only the cluster's DNS\n")
	b.WriteString("# knows. signInAppAuthorization: NOT a public address -- an entry\n")
	b.WriteString("# behind sign-in on which the Authorization header is left as the\n")
	b.WriteString("# app's own page sent it. tokenEntry: NOT a public address -- an entry\n")
	b.WriteString("# on a host of its own that takes a token the tenant's realm made out\n")
	b.WriteString("# to it, in place of a session. An approval holds only while the app's\n")
	b.WriteString("# catalogue entry still declares that kind.\n")
	b.WriteString("apiVersion: gentianos.io/v1alpha1\n")
	b.WriteString("kind: Tenant\n")
	b.WriteString("metadata:\n")
	b.WriteString("  name: " + tenant + "\n")
	b.WriteString("spec:\n")
	b.WriteString("  exposures:\n")
	for _, e := range sorted {
		b.WriteString("    - install: " + e.Install + "\n")
		b.WriteString("      exposureName: " + e.ExposureName + "\n")
		if e.Kind != "" {
			b.WriteString("      kind: " + e.Kind + "\n")
		}
		if c := e.SignInCookies; c != nil {
			b.WriteString("      # The app's own cookies, and the paths they pass on.\n")
			b.WriteString("      signInCookies:\n")
			b.WriteString("        names: [" + strings.Join(c.Names, ", ") + "]\n")
			b.WriteString("        paths: [" + strings.Join(c.Paths, ", ") + "]\n")
		}
		if len(e.ClientRedirectURIs) > 0 {
			b.WriteString("      # Further addresses a program may be sent back to after sign-in,\n")
			b.WriteString("      # beside the profile's: the approver's own word.\n")
			b.WriteString("      clientRedirectURIs:\n")
			for _, uri := range e.ClientRedirectURIs {
				// Quoted: the address holds colons.
				b.WriteString("        - \"" + uri + "\"\n")
			}
		}
		if e.Direction != "" {
			b.WriteString("      # Which way a person's data goes on a way to the home: oneWay into\n")
			b.WriteString("      # the home, twoWay also back to the service outside. The approver's\n")
			b.WriteString("      # own word.\n")
			b.WriteString("      direction: " + e.Direction + "\n")
		}
		b.WriteString("      owner: " + e.Owner + "\n")
		b.WriteString("      reviewAt: " + e.ReviewAt + "\n")
		if e.Apex {
			b.WriteString("      # For the tenant's bare name: the cluster's main address, or its own domain.\n")
			b.WriteString("      apex: true\n")
		}
		if e.ApexAcknowledgedBy != "" {
			b.WriteString("      # Who acknowledged the rule for a bare name (only a site whose\n")
			b.WriteString("      # scripts the organization itself controls), and when.\n")
			b.WriteString("      apexAcknowledgedBy: " + e.ApexAcknowledgedBy + "\n")
			b.WriteString("      apexAcknowledgedAt: " + e.ApexAcknowledgedAt + "\n")
		}
		if e.ExpiresAt != "" {
			b.WriteString("      expiresAt: " + e.ExpiresAt + "\n")
		}
		if e.Reason != "" {
			b.WriteString("      reason: " + yamlScalar(e.Reason) + "\n")
		}
		if e.PublishedAt != "" {
			b.WriteString("      publishedAt: " + e.PublishedAt + "\n")
		}
		if e.LastReviewedBy != "" {
			b.WriteString("      lastReviewedBy: " + e.LastReviewedBy + "\n")
		}
		if e.LastReviewedAt != "" {
			b.WriteString("      lastReviewedAt: " + e.LastReviewedAt + "\n")
		}
		if e.Alias != "" {
			b.WriteString("      # A second address directly under the cluster's domain, given by the\n")
			b.WriteString("      # cluster's administrator: <alias>.<cluster's domain>.\n")
			b.WriteString("      alias: " + e.Alias + "\n")
			if e.AliasSetBy != "" {
				b.WriteString("      aliasSetBy: " + e.AliasSetBy + "\n")
			}
			if e.AliasSetAt != "" {
				b.WriteString("      aliasSetAt: " + e.AliasSetAt + "\n")
			}
		}
	}
	return b.String()
}
