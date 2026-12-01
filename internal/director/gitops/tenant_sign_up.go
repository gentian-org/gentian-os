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
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/director/authz"
)

// A sign-up tenant's options (Tenant spec.signUp), in its manifest, in two
// halves with two authorities. What grants something -- whether anybody may
// make an account, the positions such an account holds, the component told
// of every confirmed address -- is the cluster's administrators'
// (SignUpGrants). How the tenant receives the people who sign up -- its
// admission, seats, approvers, texts, consents, removal time, the form's
// password, where its people are sent -- is the tenant's administrators'
// (SignUpOptions). Each write replaces its own half and keeps the other.

// ErrInvalidSignUp is a sign-up option the manifest could not hold, or that
// the cluster would refuse.
var ErrInvalidSignUp = errors.New("invalid sign-up option")

// SignUpGrants is the cluster's administrators' half of spec.signUp.
type SignUpGrants struct {
	Enabled   bool                                 `json:"enabled"`
	Positions []string                             `json:"positions"`
	Notify    *gentianov1alpha1.TenantSignUpNotify `json:"notify"`
	// NightlyRemoval switches the nightly removal of the visitors on or off
	// (spec.signUp.expiry): while it is on the tenant takes no scheduled
	// backup. Its time of day is the tenant's administrators' (options).
	NightlyRemoval bool `json:"nightlyRemoval"`
	// AccountCommissioners are the components that make accounts in the
	// tenant (spec.accountCommissioners): a grant, as positions are.
	AccountCommissioners []gentianov1alpha1.TenantComponentRef `json:"accountCommissioners"`
}

// SignUpOptions is the tenant's administrators' half of spec.signUp.
type SignUpOptions struct {
	Admission      string                                 `json:"admission"`
	Seats          int32                                  `json:"seats"`
	Approval       *gentianov1alpha1.TenantSignUpApproval `json:"approval"`
	Texts          *gentianov1alpha1.TenantSignUpTexts    `json:"texts"`
	Consents       []gentianov1alpha1.TenantSignUpConsent `json:"consents"`
	// Expiry is the nightly removal's time of day; it is changed only
	// while the cluster's administrators have the removal on, and an
	// options document cannot switch it on or off.
	Expiry         *gentianov1alpha1.TenantSignUpExpiry   `json:"expiry"`
	PasswordByLink bool                                   `json:"passwordByLink"`
	Home           string                                 `json:"home"`
}

// SignUp is a tenant's spec.signUp as both halves read it back.
type SignUp struct {
	SignUpGrants
	SignUpOptions
}

// The limits the Tenant definition puts on spec.signUp, and the ones the
// director adds where it puts none: a text is at most signUpTextMax
// characters, a language a tag such as en or de-CH.
const (
	signUpPositionsMax = 16
	signUpSeatsMax     = 100000
	signUpApproversMax = 8
	signUpAddressMax   = 254
	signUpLanguagesMax = 16
	signUpConsentsMax  = 8
	signUpHomeMax      = 2048
	signUpTextMax      = 8000
	signUpComponentMax = 63
	// signUpCommissionersMax is the Tenant definition's limit on
	// spec.accountCommissioners.
	signUpCommissionersMax = 8
)

var (
	signUpNamePattern      = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	signUpHomePattern      = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?(/[^?#\s]*)?$`)
	signUpAddressPattern   = regexp.MustCompile(`^[^@\s]+@[^@\s]+$`)
	signUpConsentIDPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)
	signUpVersionPattern   = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	signUpAtPattern        = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)
	signUpLanguagePattern  = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{1,8})*$`)
)

func refuseSignUp(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidSignUp, fmt.Sprintf(format, args...))
}

// signUpDoc is what a tenant's manifest says of sign-up and of the
// positions it declares inline.
type signUpDoc struct {
	Spec struct {
		SignUp               *gentianov1alpha1.TenantSignUp         `json:"signUp"`
		Positions            []gentianov1alpha1.TenantPosition      `json:"positions"`
		AccountCommissioners []gentianov1alpha1.TenantComponentRef `json:"accountCommissioners"`
	} `json:"spec"`
}

func parseSignUp(text string) (signUpDoc, error) {
	var doc signUpDoc
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return doc, fmt.Errorf("parse tenant manifest: %w", err)
	}
	return doc, nil
}

// TenantSignUp reads a tenant's sign-up options back. A tenant that states
// none answers sign-up off, open admission and empty lists.
func (g *GitOps) TenantSignUp(ctx context.Context, tenant string) (SignUp, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return SignUp{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	g.mu.Lock()
	file, err := g.tenantFileRead(ctx, tenant)
	if err != nil {
		g.mu.Unlock()
		return SignUp{}, err
	}
	raw, err := os.ReadFile(file)
	g.mu.Unlock()
	if err != nil {
		return SignUp{}, err
	}
	doc, err := parseSignUp(string(raw))
	if err != nil {
		return SignUp{}, err
	}
	have := gentianov1alpha1.TenantSignUp{}
	if doc.Spec.SignUp != nil {
		have = *doc.Spec.SignUp
	}
	out := SignUp{
		SignUpGrants: SignUpGrants{Enabled: have.Enabled, Positions: have.Positions, Notify: have.Notify,
			NightlyRemoval: have.Expiry != nil, AccountCommissioners: doc.Spec.AccountCommissioners},
		SignUpOptions: SignUpOptions{
			Admission: have.Admission, Seats: have.Seats, Approval: have.Approval, Texts: have.Texts,
			Consents: have.Consents, Expiry: have.Expiry, PasswordByLink: have.PasswordByLink, Home: have.Home,
		},
	}
	if out.Admission == "" {
		out.Admission = gentianov1alpha1.SignUpAdmissionOpen
	}
	if out.Positions == nil {
		out.Positions = []string{}
	}
	if out.Consents == nil {
		out.Consents = []gentianov1alpha1.TenantSignUpConsent{}
	}
	if out.AccountCommissioners == nil {
		out.AccountCommissioners = []gentianov1alpha1.TenantComponentRef{}
	}
	return out, nil
}

// SetTenantSignUpGrants writes the cluster's administrators' half of a
// tenant's spec.signUp and keeps the rest. Refused: sign-up on the platform
// tenant or on a tenant that adopts another realm, a position the tenant
// does not have, and a position that administers the tenant or an app,
// itself or through one it includes -- what the Tenant webhook refuses.
func (g *GitOps) SetTenantSignUpGrants(ctx context.Context, tenant string, want SignUpGrants, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	want, err := normaliseSignUpGrants(want)
	if err != nil {
		return Result{}, err
	}
	if err := g.vetSignUpGrants(ctx, tenant, want); err != nil {
		return Result{}, err
	}
	msg := fmt.Sprintf("Close sign-up of tenant %s", tenant)
	if want.Enabled {
		given := "no position"
		if len(want.Positions) > 0 {
			given = strings.Join(want.Positions, ", ")
		}
		msg = fmt.Sprintf("Open sign-up of tenant %s, giving %s", tenant, given)
		if want.Notify != nil {
			msg += ", telling " + want.Notify.Component
		}
		if want.NightlyRemoval {
			msg += ", removing its visitors every night"
		}
	}
	return g.writeSignUp(ctx, tenant, msg, meta, func(s *gentianov1alpha1.TenantSignUp, commissioners *[]gentianov1alpha1.TenantComponentRef) error {
		s.Enabled, s.Positions, s.Notify = want.Enabled, want.Positions, want.Notify
		switch {
		case want.NightlyRemoval && s.Expiry == nil:
			s.Expiry = &gentianov1alpha1.TenantSignUpExpiry{}
		case !want.NightlyRemoval:
			s.Expiry = nil
		}
		*commissioners = want.AccountCommissioners
		return nil
	})
}

// SetTenantSignUpOptions writes the tenant's administrators' half of its
// spec.signUp and keeps the rest. They take effect while sign-up is on.
func (g *GitOps) SetTenantSignUpOptions(ctx context.Context, tenant string, want SignUpOptions, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	want, err := NormaliseSignUpOptions(want)
	if err != nil {
		return Result{}, err
	}
	return g.writeSignUp(ctx, tenant, fmt.Sprintf("Set the sign-up options of tenant %s", tenant), meta,
		func(s *gentianov1alpha1.TenantSignUp, _ *[]gentianov1alpha1.TenantComponentRef) error {
			// Switching the nightly removal on or off is the cluster's
			// administrators': here only its time changes.
			if (want.Expiry != nil) != (s.Expiry != nil) {
				if s.Expiry == nil {
					return refuseSignUp("expiry: the nightly removal is off; the cluster's administrators switch it on")
				}
				return refuseSignUp("expiry: the nightly removal is on; the cluster's administrators switch it off")
			}
			s.Admission, s.Seats, s.Approval, s.Texts = want.Admission, want.Seats, want.Approval, want.Texts
			s.Consents, s.PasswordByLink, s.Home = want.Consents, want.PasswordByLink, want.Home
			if want.Expiry != nil {
				s.Expiry = &gentianov1alpha1.TenantSignUpExpiry{At: want.Expiry.At}
			}
			return nil
		})
}

// vetSignUpGrants holds the grants to what the tenant is: the positions it
// has, none of them administering, and a realm of its own.
func (g *GitOps) vetSignUpGrants(ctx context.Context, tenant string, want SignUpGrants) error {
	if !want.Enabled && len(want.Positions) == 0 {
		return nil
	}
	if want.Enabled && tenant == platformTenant {
		return refuseSignUp("tenant %s holds the cluster's administrators: nobody signs up to it", tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	file, err := g.tenantFile(ctx, tenant)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	if want.Enabled && adoptsAnotherRealm(string(raw), tenant) {
		return refuseSignUp("tenant %s holds the cluster's administrators: nobody signs up to it", tenant)
	}
	doc, err := parseSignUp(string(raw))
	if err != nil {
		return err
	}
	patched, err := g.tenantPositionsLocked(ctx, tenant)
	if err != nil {
		return err
	}
	t := gentianov1alpha1.Tenant{}
	t.Name = tenant
	t.Spec.Positions = append(slices.Clone(doc.Spec.Positions), patched...)
	known := map[string]bool{authz.PositionUser: true, authz.PositionAllApps: true}
	for _, p := range t.Spec.Positions {
		known[p.Name] = true
	}
	for _, p := range want.Positions {
		if t.PositionAdministers(p) {
			return refuseSignUp("position %s administers the tenant or an app, itself or through a position it includes; "+
				"a sign-up never gives such a position", p)
		}
		if !known[p] {
			return refuseSignUp("tenant %s has no position %q; sign-up gives user, all-apps or a position the tenant declares", tenant, p)
		}
	}
	return nil
}

// writeSignUp applies change to the tenant's spec.signUp and commits it:
// one commit, or "unchanged" where the manifest says so already. A block
// that says nothing any more is taken out.
func (g *GitOps) writeSignUp(ctx context.Context, tenant, message string, meta Meta, change func(*gentianov1alpha1.TenantSignUp, *[]gentianov1alpha1.TenantComponentRef) error) (Result, error) {
	return g.apply(ctx, tenant, message, meta, func(text string) (string, string, bool, error) {
		doc, err := parseSignUp(text)
		if err != nil {
			return text, "", false, err
		}
		have := gentianov1alpha1.TenantSignUp{}
		if doc.Spec.SignUp != nil {
			have = *doc.Spec.SignUp
		}
		// What was written by hand is compared as it would be written here,
		// so saving what is there is no commit.
		haveOptions, err := NormaliseSignUpOptions(optionsOf(have))
		if err != nil {
			haveOptions = optionsOf(have)
		}
		haveGrants, err := normaliseSignUpGrants(grantsOf(have))
		if err != nil {
			haveGrants = grantsOf(have)
		}
		before := signUpOf(haveGrants, haveOptions)
		before.Expiry = have.Expiry
		if before.Expiry != nil {
			before.Expiry = &gentianov1alpha1.TenantSignUpExpiry{At: have.Expiry.At}
		}
		next := before
		commissioners := slices.Clone(doc.Spec.AccountCommissioners)
		if err := change(&next, &commissioners); err != nil {
			return text, "", false, err
		}
		sameCommissioners := reflect.DeepEqual(commissionersOrNil(commissioners), commissionersOrNil(doc.Spec.AccountCommissioners))
		if reflect.DeepEqual(before, next) && sameCommissioners {
			return text, "unchanged", false, nil
		}
		out, err := setTenantSignUp(text, next)
		if err != nil {
			return text, "", false, err
		}
		if !sameCommissioners {
			if out, err = setAccountCommissioners(out, commissioners); err != nil {
				return text, "", false, err
			}
		}
		return out, "updated", true, nil
	})
}

func grantsOf(s gentianov1alpha1.TenantSignUp) SignUpGrants {
	return SignUpGrants{Enabled: s.Enabled, Positions: s.Positions, Notify: s.Notify, NightlyRemoval: s.Expiry != nil}
}

func commissionersOrNil(c []gentianov1alpha1.TenantComponentRef) []gentianov1alpha1.TenantComponentRef {
	if len(c) == 0 {
		return nil
	}
	return c
}

// setAccountCommissioners writes spec.accountCommissioners into a tenant
// manifest's text, or takes it out when there are none, and checks that it
// reads back as written.
func setAccountCommissioners(text string, c []gentianov1alpha1.TenantComponentRef) (string, error) {
	var block []string
	if len(c) > 0 {
		block = []string{"  accountCommissioners:"}
		for _, r := range c {
			block = append(block, "    - tenant: "+r.Tenant, "      profile: "+r.Profile)
		}
	}
	out, err := setSpecBlock(text, []string{"accountCommissioners"}, block)
	if err != nil {
		return "", err
	}
	back, err := parseSignUp(out)
	if err != nil {
		return "", fmt.Errorf("the edited manifest is not valid YAML: %w", err)
	}
	if !reflect.DeepEqual(commissionersOrNil(back.Spec.AccountCommissioners), commissionersOrNil(c)) {
		return "", errors.New("the edited manifest does not read back as written")
	}
	return out, nil
}

func optionsOf(s gentianov1alpha1.TenantSignUp) SignUpOptions {
	return SignUpOptions{
		Admission: s.Admission, Seats: s.Seats, Approval: s.Approval, Texts: s.Texts,
		Consents: s.Consents, Expiry: s.Expiry, PasswordByLink: s.PasswordByLink, Home: s.Home,
	}
}

func signUpOf(g SignUpGrants, o SignUpOptions) gentianov1alpha1.TenantSignUp {
	return gentianov1alpha1.TenantSignUp{
		Enabled: g.Enabled, Positions: g.Positions, Notify: g.Notify,
		Admission: o.Admission, Seats: o.Seats, Approval: o.Approval, Texts: o.Texts,
		Consents: o.Consents, Expiry: o.Expiry, PasswordByLink: o.PasswordByLink, Home: o.Home,
	}
}

// setTenantSignUp writes spec.signUp into a tenant manifest's text, or takes
// it out when it says nothing, and checks that it reads back as written.
func setTenantSignUp(text string, s gentianov1alpha1.TenantSignUp) (string, error) {
	var block []string
	if !reflect.DeepEqual(s, gentianov1alpha1.TenantSignUp{}) {
		raw, err := yaml.Marshal(s)
		if err != nil {
			return "", err
		}
		block = []string{"  signUp:"}
		for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
			block = append(block, "    "+line)
		}
	}
	out, err := setSpecBlock(text, []string{"signUp"}, block)
	if err != nil {
		return "", err
	}
	back, err := parseSignUp(out)
	if err != nil {
		return "", fmt.Errorf("the edited manifest is not valid YAML: %w", err)
	}
	got := gentianov1alpha1.TenantSignUp{}
	if back.Spec.SignUp != nil {
		got = *back.Spec.SignUp
	}
	if !reflect.DeepEqual(got, s) {
		return "", errors.New("the edited manifest does not read back as written")
	}
	return out, nil
}

// normaliseSignUpGrants trims and de-duplicates the grants and checks them
// against what the Tenant definition accepts.
func normaliseSignUpGrants(in SignUpGrants) (SignUpGrants, error) {
	out := SignUpGrants{Enabled: in.Enabled}
	for _, p := range in.Positions {
		p = strings.TrimSpace(p)
		if p == "" || slices.Contains(out.Positions, p) {
			continue
		}
		if !signUpNamePattern.MatchString(p) || len(p) > 63 {
			return SignUpGrants{}, refuseSignUp("positions: %q is not a position's name", p)
		}
		if p == authz.PositionTenantAdministrator || p == authz.PositionAppAdministrator {
			return SignUpGrants{}, refuseSignUp("positions: an administrator's position (%s) is not given at sign-up", p)
		}
		out.Positions = append(out.Positions, p)
	}
	if len(out.Positions) > signUpPositionsMax {
		return SignUpGrants{}, refuseSignUp("positions: at most %d", signUpPositionsMax)
	}
	if in.Notify != nil {
		c := strings.TrimSpace(in.Notify.Component)
		if c != "" {
			if len(c) > signUpComponentMax || !signUpNamePattern.MatchString(c) {
				return SignUpGrants{}, refuseSignUp("notify.component: %q is not a component's name", c)
			}
			out.Notify = &gentianov1alpha1.TenantSignUpNotify{Component: c}
		}
	}
	out.NightlyRemoval = in.NightlyRemoval
	for _, r := range in.AccountCommissioners {
		r.Tenant, r.Profile = strings.TrimSpace(r.Tenant), strings.TrimSpace(r.Profile)
		if !signUpNamePattern.MatchString(r.Tenant) || len(r.Tenant) > 63 || !signUpNamePattern.MatchString(r.Profile) || len(r.Profile) > 63 {
			return SignUpGrants{}, refuseSignUp("accountCommissioners: %q/%q is not a tenant and a profile", r.Tenant, r.Profile)
		}
		if slices.Contains(out.AccountCommissioners, r) {
			continue
		}
		out.AccountCommissioners = append(out.AccountCommissioners, r)
	}
	if len(out.AccountCommissioners) > signUpCommissionersMax {
		return SignUpGrants{}, refuseSignUp("accountCommissioners: at most %d", signUpCommissionersMax)
	}
	return out, nil
}

// NormaliseSignUpOptions trims the options, drops what is empty and checks
// each against what the Tenant definition and the operator accept, naming
// the field it refuses. Open admission is written as no admission.
func NormaliseSignUpOptions(in SignUpOptions) (SignUpOptions, error) {
	out := SignUpOptions{PasswordByLink: in.PasswordByLink}

	switch a := strings.TrimSpace(in.Admission); a {
	case "", gentianov1alpha1.SignUpAdmissionOpen:
	case gentianov1alpha1.SignUpAdmissionCapped, gentianov1alpha1.SignUpAdmissionApproval:
		out.Admission = a
	default:
		return SignUpOptions{}, refuseSignUp("admission is open, capped or approval, not %q", a)
	}
	if in.Seats < 0 || in.Seats > signUpSeatsMax {
		return SignUpOptions{}, refuseSignUp("seats is 1 to %d", signUpSeatsMax)
	}
	out.Seats = in.Seats
	if out.Admission == gentianov1alpha1.SignUpAdmissionCapped && out.Seats == 0 {
		return SignUpOptions{}, refuseSignUp("capped admission needs seats: how many accounts hold the positions at once")
	}

	if in.Approval != nil {
		var notify []string
		for _, a := range in.Approval.Notify {
			a = strings.TrimSpace(a)
			if a == "" || slices.Contains(notify, a) {
				continue
			}
			if len(a) > signUpAddressMax || !signUpAddressPattern.MatchString(a) {
				return SignUpOptions{}, refuseSignUp("approval.notify: %q is not a mail address", a)
			}
			notify = append(notify, a)
		}
		if len(notify) > signUpApproversMax {
			return SignUpOptions{}, refuseSignUp("approval.notify: at most %d addresses", signUpApproversMax)
		}
		if len(notify) > 0 {
			out.Approval = &gentianov1alpha1.TenantSignUpApproval{Notify: notify}
		}
	}

	texts, err := normaliseSignUpTexts(in.Texts)
	if err != nil {
		return SignUpOptions{}, err
	}
	out.Texts = texts

	seen := map[string]bool{}
	for i, c := range in.Consents {
		field := fmt.Sprintf("consents[%d]", i)
		c.ID, c.Version = strings.TrimSpace(c.ID), strings.TrimSpace(c.Version)
		if !signUpConsentIDPattern.MatchString(c.ID) {
			return SignUpOptions{}, refuseSignUp("%s.id: %q is lower-case letters, digits and hyphens, at most 32", field, c.ID)
		}
		if seen[c.ID] {
			return SignUpOptions{}, refuseSignUp("%s.id: %s is named twice", field, c.ID)
		}
		seen[c.ID] = true
		if !signUpVersionPattern.MatchString(c.Version) {
			return SignUpOptions{}, refuseSignUp("%s.version: %q is letters, digits, dots, hyphens and underscores, at most 32, such as 2026-12", field, c.Version)
		}
		text, err := normaliseSignUpLanguages(field+".text", c.Text)
		if err != nil {
			return SignUpOptions{}, err
		}
		if len(text) == 0 {
			return SignUpOptions{}, refuseSignUp("%s.text: a consent has its wording in at least one language", field)
		}
		out.Consents = append(out.Consents, gentianov1alpha1.TenantSignUpConsent{ID: c.ID, Version: c.Version, Text: text})
	}
	if len(out.Consents) > signUpConsentsMax {
		return SignUpOptions{}, refuseSignUp("consents: at most %d", signUpConsentsMax)
	}

	if in.Expiry != nil {
		at := strings.TrimSpace(in.Expiry.At)
		if at != "" && !signUpAtPattern.MatchString(at) {
			return SignUpOptions{}, refuseSignUp("expiry.at is a time of day, HH:MM on a 24-hour clock, such as 03:00")
		}
		out.Expiry = &gentianov1alpha1.TenantSignUpExpiry{At: at}
	}

	out.Home = strings.TrimSpace(in.Home)
	if out.Home != "" && (len(out.Home) > signUpHomeMax || !signUpHomePattern.MatchString(out.Home)) {
		return SignUpOptions{}, refuseSignUp("home is an https address, such as https://shop.example.com/account")
	}
	return out, nil
}

func normaliseSignUpTexts(in *gentianov1alpha1.TenantSignUpTexts) (*gentianov1alpha1.TenantSignUpTexts, error) {
	if in == nil {
		return nil, nil
	}
	var out gentianov1alpha1.TenantSignUpTexts
	var err error
	if out.Queued, err = normaliseSignUpLanguages("texts.queued", in.Queued); err != nil {
		return nil, err
	}
	if out.Pending, err = normaliseSignUpLanguages("texts.pending", in.Pending); err != nil {
		return nil, err
	}
	for _, m := range []struct {
		field string
		in    *gentianov1alpha1.TenantSignUpMail
		out   **gentianov1alpha1.TenantSignUpMail
	}{
		{"texts.seatReady", in.SeatReady, &out.SeatReady},
		{"texts.toApprover", in.ToApprover, &out.ToApprover},
		{"texts.approved", in.Approved, &out.Approved},
	} {
		if m.in == nil {
			continue
		}
		subject, err := normaliseSignUpLanguages(m.field+".subject", m.in.Subject)
		if err != nil {
			return nil, err
		}
		body, err := normaliseSignUpLanguages(m.field+".body", m.in.Body)
		if err != nil {
			return nil, err
		}
		if subject != nil || body != nil {
			*m.out = &gentianov1alpha1.TenantSignUpMail{Subject: subject, Body: body}
		}
	}
	if reflect.DeepEqual(out, gentianov1alpha1.TenantSignUpTexts{}) {
		return nil, nil
	}
	return &out, nil
}

// normaliseSignUpLanguages trims a text per language and drops the empty
// ones; nil when none is left.
func normaliseSignUpLanguages(field string, in map[string]string) (map[string]string, error) {
	var out map[string]string
	for lang, text := range in {
		lang, text = strings.TrimSpace(lang), strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if !signUpLanguagePattern.MatchString(lang) {
			return nil, refuseSignUp("%s: %q is not a language, such as en or de", field, lang)
		}
		if utf8.RuneCountInString(text) > signUpTextMax {
			return nil, refuseSignUp("%s.%s is at most %d characters", field, lang, signUpTextMax)
		}
		if out == nil {
			out = map[string]string{}
		}
		out[lang] = text
	}
	if len(out) > signUpLanguagesMax {
		return nil, refuseSignUp("%s: at most %d languages", field, signUpLanguagesMax)
	}
	return out, nil
}
