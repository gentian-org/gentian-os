/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"fmt"
	"sort"

	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// What the cluster knows for the console's remaining screens: which apps
// consume which contracts, what the platform permits to escape the default
// posture, and how much customization the cluster is carrying.
//
// Reads, like the backup and resources reads beside them. Each of these is
// computed from CRs the operator already reconciles, and computing them here
// rather than in a console is what keeps one answer to each question.

// ── Integrations ────────────────────────────────────────────────────────────

// IntegrationOverview is what one tenant's apps consume and provide.
type IntegrationOverview struct {
	Bindings        []IntegrationBindingInfo `json:"bindings"`
	Grants          []AppGrantInfo           `json:"grants"`
	Summary         IntegrationSummary       `json:"summary"`
	EffectiveAccess []EffectiveAccessRow     `json:"effectiveAccess"`
}

// IntegrationBindingInfo is one contract between two apps.
type IntegrationBindingInfo struct {
	Name         string   `json:"name"`
	Contract     string   `json:"contract"`
	Provider     string   `json:"provider"`
	Consumer     string   `json:"consumer"`
	Capabilities []string `json:"capabilities"`
	State        string   `json:"state"`
}

// AppGrantInfo is what one app has been permitted.
type AppGrantInfo struct {
	Name           string              `json:"name"`
	App            string              `json:"app"`
	Consume        []ConsumeGrantInfo  `json:"consume"`
	AllowConsumers []AllowConsumerInfo `json:"allowConsumers"`
	Phase          string              `json:"phase"`
}

// ConsumeGrantInfo is one contract an app may consume, and how much of it.
type ConsumeGrantInfo struct {
	Contract string   `json:"contract"`
	Granted  []string `json:"granted"`
}

// AllowConsumerInfo is one app permitted to consume from this one.
type AllowConsumerInfo struct {
	App      string   `json:"app"`
	Contract string   `json:"contract"`
	Scope    []string `json:"scope"`
}

// IntegrationSummary counts what the screen leads with.
type IntegrationSummary struct {
	BindingCount    int `json:"bindingCount"`
	GrantCount      int `json:"grantCount"`
	GrantReadyCount int `json:"grantReadyCount"`
}

// EffectiveAccessRow is the join a person actually wants: for one contract
// between two apps, what the binding asks for and what the grant permits.
//
// Computed here rather than left to the screen. A binding that asks for more
// than its grant allows is the interesting row, and spotting it means holding
// both objects at once — which is the operator's job, not a renderer's.
type EffectiveAccessRow struct {
	Contract            string   `json:"contract"`
	Consumer            string   `json:"consumer"`
	Provider            string   `json:"provider"`
	BindingCapabilities []string `json:"bindingCapabilities"`
	GrantedCapabilities []string `json:"grantedCapabilities"`
	GrantPhase          string   `json:"grantPhase"`
	// Ungranted are the capabilities the binding asks for and the grant does
	// not permit. Empty is the ordinary case; anything here is a binding that
	// will not do what its author expected.
	Ungranted []string `json:"ungranted"`
}

// Integrations reports one tenant's bindings and grants.
//
// A component the platform places (TenantApp.Placed) is the platform's, not
// the administrator's: its binding is left out wherever the administrator has
// nothing to decide on it, that is wherever it asks for nothing its grant does
// not already permit.
func (s *Service) Integrations(ctx context.Context, tenantName string) (*IntegrationOverview, error) {
	tenant, err := s.getTenant(ctx, tenantName)
	if err != nil {
		return nil, err
	}
	placed := map[string]bool{}
	for _, app := range tenant.Spec.Apps {
		if app.Placed {
			placed[app.Profile] = true
		}
	}
	ns := client.InNamespace(layout.Tenant(tenantName))

	var bindings gentianov1alpha1.IntegrationBindingList
	if err := s.client.List(ctx, &bindings, ns); err != nil {
		return nil, fmt.Errorf("list bindings for %s: %w", tenantName, err)
	}
	var grants gentianov1alpha1.AppGrantList
	if err := s.client.List(ctx, &grants, ns); err != nil {
		return nil, fmt.Errorf("list grants for %s: %w", tenantName, err)
	}

	out := &IntegrationOverview{
		Bindings:        []IntegrationBindingInfo{},
		Grants:          []AppGrantInfo{},
		EffectiveAccess: []EffectiveAccessRow{},
	}
	// granted[app][contract] is what that app may consume.
	granted := map[string]map[string][]string{}
	phase := map[string]string{}

	for i := range grants.Items {
		g := &grants.Items[i]
		info := AppGrantInfo{
			Name: g.Name, App: g.Spec.App, Phase: string(g.Status.Phase),
			Consume: []ConsumeGrantInfo{}, AllowConsumers: []AllowConsumerInfo{},
		}
		phase[g.Spec.App] = string(g.Status.Phase)
		for _, c := range g.Spec.Consume {
			info.Consume = append(info.Consume, ConsumeGrantInfo{Contract: c.Contract, Granted: c.Granted})
			if granted[g.Spec.App] == nil {
				granted[g.Spec.App] = map[string][]string{}
			}
			granted[g.Spec.App][c.Contract] = c.Granted
		}
		for _, a := range g.Spec.AllowConsumers {
			info.AllowConsumers = append(info.AllowConsumers, AllowConsumerInfo{App: a.App, Contract: a.Contract, Scope: a.Scope})
		}
		if g.Status.Phase == gentianov1alpha1.AppGrantPhaseReady {
			out.Summary.GrantReadyCount++
		}
		out.Grants = append(out.Grants, info)
	}

	for i := range bindings.Items {
		b := &bindings.Items[i]
		info := IntegrationBindingInfo{
			Name: b.Name, Contract: b.Spec.Contract,
			Provider: b.Spec.Provider.App, Consumer: b.Spec.Consumer.App,
			Capabilities: b.Spec.Capabilities, State: string(b.Status.State),
		}
		if info.Capabilities == nil {
			info.Capabilities = []string{}
		}

		allowed := granted[b.Spec.Consumer.App][b.Spec.Contract]
		row := EffectiveAccessRow{
			Contract: b.Spec.Contract, Consumer: b.Spec.Consumer.App, Provider: b.Spec.Provider.App,
			BindingCapabilities: info.Capabilities, GrantedCapabilities: allowed,
			GrantPhase: phase[b.Spec.Consumer.App], Ungranted: []string{},
		}
		if row.GrantedCapabilities == nil {
			row.GrantedCapabilities = []string{}
		}
		row.Ungranted = append(row.Ungranted, ungranted(info.Capabilities, allowed)...)
		if placed[b.Spec.Consumer.App] && len(row.Ungranted) == 0 {
			continue
		}
		out.Bindings = append(out.Bindings, info)
		out.EffectiveAccess = append(out.EffectiveAccess, row)
	}

	out.Summary.BindingCount = len(out.Bindings)
	out.Summary.GrantCount = len(out.Grants)
	sort.Slice(out.Bindings, func(i, j int) bool { return out.Bindings[i].Name < out.Bindings[j].Name })
	sort.Slice(out.Grants, func(i, j int) bool { return out.Grants[i].Name < out.Grants[j].Name })
	return out, nil
}

// ungranted is what a binding asks for and a grant does not permit.
func ungranted(asked, granted []string) []string {
	permitted := map[string]bool{}
	for _, c := range granted {
		permitted[c] = true
	}
	var out []string
	for _, want := range asked {
		if !permitted[want] {
			out = append(out, want)
		}
	}
	return out
}

// awaitedIntegrations are the tenant's bindings whose consumer may not
// consume all the binding asks for, by consumer: what an app waits for
// somebody to grant. The same two objects the integrations overview joins,
// read the same way, so the two answers cannot disagree.
func (s *Service) awaitedIntegrations(ctx context.Context, tenantName string) (map[string][]AwaitedIntegration, error) {
	ns := client.InNamespace(layout.Tenant(tenantName))
	var bindings gentianov1alpha1.IntegrationBindingList
	if err := s.client.List(ctx, &bindings, ns); err != nil {
		return nil, fmt.Errorf("list bindings for %s: %w", tenantName, err)
	}
	if len(bindings.Items) == 0 {
		return nil, nil
	}
	var grants gentianov1alpha1.AppGrantList
	if err := s.client.List(ctx, &grants, ns); err != nil {
		return nil, fmt.Errorf("list grants for %s: %w", tenantName, err)
	}
	granted := map[string]map[string][]string{}
	for i := range grants.Items {
		g := &grants.Items[i]
		for _, c := range g.Spec.Consume {
			if granted[g.Spec.App] == nil {
				granted[g.Spec.App] = map[string][]string{}
			}
			granted[g.Spec.App][c.Contract] = c.Granted
		}
	}
	out := map[string][]AwaitedIntegration{}
	for i := range bindings.Items {
		b := &bindings.Items[i]
		consumer := b.Spec.Consumer.App
		missing := ungranted(b.Spec.Capabilities, granted[consumer][b.Spec.Contract])
		if len(missing) == 0 {
			continue
		}
		out[consumer] = append(out[consumer], AwaitedIntegration{
			Contract: b.Spec.Contract, Provider: b.Spec.Provider.App, Ungranted: missing,
		})
	}
	for consumer := range out {
		list := out[consumer]
		sort.Slice(list, func(i, j int) bool {
			if list[i].Contract != list[j].Contract {
				return list[i].Contract < list[j].Contract
			}
			return list[i].Provider < list[j].Provider
		})
	}
	return out, nil
}

// ── Platform security ───────────────────────────────────────────────────────

// PlatformSecurityResult is what the cluster permits to escape the default
// posture, and what the catalog asks for.
type PlatformSecurityResult struct {
	AllowedMacWaivers []MacWaiverInfo `json:"allowedMacWaivers"`
	// CatalogueRequests are the waivers profiles ask for, whether or not the
	// cluster permits them. The difference between the two lists is the
	// screen's whole point: a profile asking for something not allowed will
	// be refused at deploy time, and seeing that before installing beats
	// finding out afterwards.
	CatalogueRequests []MacWaiverCatalogueInfo `json:"catalogueRequests"`
}

// MacWaiverInfo is one permitted escape.
type MacWaiverInfo struct {
	Profile string `json:"profile"`
	Policy  string `json:"policy"`
	Scope   string `json:"scope"`
}

// MacWaiverCatalogueInfo is what one profile asks for.
type MacWaiverCatalogueInfo struct {
	Name        string         `json:"name"`
	DisplayName string         `json:"displayName"`
	MacWaivers  []MacWaiverAsk `json:"macWaivers"`
	Allowed     []MacWaiverAsk `json:"allowed"`
	Refused     []MacWaiverAsk `json:"refused"`
}

// MacWaiverAsk is one policy and scope a profile asks to escape.
type MacWaiverAsk struct {
	Policy string `json:"policy"`
	Scope  string `json:"scope"`
}

// PlatformSecurity reports the policy and what the catalog asks of it.
func (s *Service) PlatformSecurity(ctx context.Context) (*PlatformSecurityResult, error) {
	out := &PlatformSecurityResult{AllowedMacWaivers: []MacWaiverInfo{}, CatalogueRequests: []MacWaiverCatalogueInfo{}}

	var policies gentianov1alpha1.PlatformSecurityPolicyList
	if err := s.client.List(ctx, &policies); err != nil {
		return nil, fmt.Errorf("list platform security policies: %w", err)
	}
	allowed := map[string]bool{}
	for i := range policies.Items {
		for _, w := range policies.Items[i].Spec.AllowedMacWaivers {
			out.AllowedMacWaivers = append(out.AllowedMacWaivers, MacWaiverInfo{Profile: w.Profile, Policy: w.Policy, Scope: w.Scope})
			allowed[w.Profile+"\x1f"+w.Policy+"\x1f"+w.Scope] = true
		}
	}

	var profiles gentianov1alpha1.ComponentProfileList
	if err := s.client.List(ctx, &profiles); err != nil {
		return nil, fmt.Errorf("list app profiles: %w", err)
	}
	for i := range profiles.Items {
		p := &profiles.Items[i]
		asks := macWaiverAsks(p.Privileges())
		if len(asks) == 0 {
			continue
		}
		entry := MacWaiverCatalogueInfo{
			// No DisplayName from the profile: presentation moved to the
			// store's listing (AD-3). The object's own name is what the
			// cluster knows this entry by, and it is what an operator
			// looking at a waiver needs to find it again.
			Name: p.Name, DisplayName: p.Name,
			MacWaivers: asks, Allowed: []MacWaiverAsk{}, Refused: []MacWaiverAsk{},
		}
		for _, ask := range asks {
			if allowed[p.Name+"\x1f"+ask.Policy+"\x1f"+ask.Scope] {
				entry.Allowed = append(entry.Allowed, ask)
			} else {
				entry.Refused = append(entry.Refused, ask)
			}
		}
		out.CatalogueRequests = append(out.CatalogueRequests, entry)
	}
	sort.Slice(out.CatalogueRequests, func(i, j int) bool {
		return out.CatalogueRequests[i].Name < out.CatalogueRequests[j].Name
	})
	return out, nil
}

// ── Customization debt ──────────────────────────────────────────────────────

// CustomizationRecord is one carried change, with what the reconciler
// computed about it.
type CustomizationRecord struct {
	Name          string `json:"name"`
	Namespace     string `json:"namespace"`
	Summary       string `json:"summary"`
	TargetProfile string `json:"targetProfile"`
	Rung          string `json:"rung"`
	Scope         string `json:"scope"`
	// Tenants is the list a tenant-scoped record names; empty for one of
	// profile or platform scope, which applies to every tenant.
	Tenants []string `json:"tenants,omitempty"`
	// UpgradeRisk is the record's own estimate of what the next upstream
	// version costs; what makes an app default to a manual move.
	UpgradeRisk string `json:"upgradeRisk,omitempty"`
	Owner       string `json:"owner"`
	ReviewBy    string `json:"reviewBy"`
	Phase       string `json:"phase"`
	// The four the reconciler decides. Read, not recomputed: it holds the
	// upstream state and the review dates, and a second opinion here would
	// be a different answer on the same question.
	ReviewOverdue        bool `json:"reviewOverdue"`
	UpstreamStale        bool `json:"upstreamStale"`
	TargetVersionDrift   bool `json:"targetVersionDrift"`
	RungAboveRecommended bool `json:"rungAboveRecommended"`
}

// CustomizationDebt is how much the cluster is carrying, and which of it
// wants attention.
type CustomizationDebt struct {
	TotalRecords int `json:"totalRecords"`
	// CarriedDeltas is what is actually being maintained: everything above
	// rung L0, which is the "we changed nothing" rung.
	CarriedDeltas        int                   `json:"carriedDeltas"`
	ByRung               map[string]int        `json:"byRung"`
	ReviewOverdue        []CustomizationRecord `json:"reviewOverdue"`
	UpstreamStale        []CustomizationRecord `json:"upstreamStale"`
	RungAboveRecommended []CustomizationRecord `json:"rungAboveRecommended"`
	Records              []CustomizationRecord `json:"records"`
}

// CustomizationDebtReport lists every carried customization.
func (s *Service) CustomizationDebtReport(ctx context.Context) (*CustomizationDebt, error) {
	var list gentianov1alpha1.CustomizationList
	if err := s.client.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list customizations: %w", err)
	}
	out := &CustomizationDebt{
		ByRung:               map[string]int{},
		ReviewOverdue:        []CustomizationRecord{},
		UpstreamStale:        []CustomizationRecord{},
		RungAboveRecommended: []CustomizationRecord{},
		Records:              []CustomizationRecord{},
	}
	for i := range list.Items {
		c := &list.Items[i]
		record := CustomizationRecord{
			Name: c.Name, Namespace: c.Namespace, Summary: c.Spec.Summary,
			TargetProfile: c.Spec.Target.Profile, Rung: string(c.Spec.Rung),
			Scope: string(c.Spec.Scope), Tenants: c.Spec.Tenants, UpgradeRisk: string(c.Spec.UpgradeRisk),
			Owner: c.Spec.Owner, ReviewBy: c.Spec.ReviewBy,
			Phase:                string(c.Status.Phase),
			ReviewOverdue:        c.Status.ReviewOverdue,
			UpstreamStale:        c.Status.UpstreamStale,
			TargetVersionDrift:   c.Status.TargetVersionDrift,
			RungAboveRecommended: c.Status.RungAboveRecommended,
		}
		out.Records = append(out.Records, record)
		out.ByRung[record.Rung]++
		// L0 is "we changed nothing"; everything above it is a delta somebody
		// maintains. The rung is a free identifier on the CR, so it is
		// compared as one.
		if record.Rung != customizationRungNone {
			out.CarriedDeltas++
		}
		if record.ReviewOverdue {
			out.ReviewOverdue = append(out.ReviewOverdue, record)
		}
		if record.UpstreamStale {
			out.UpstreamStale = append(out.UpstreamStale, record)
		}
		if record.RungAboveRecommended {
			out.RungAboveRecommended = append(out.RungAboveRecommended, record)
		}
	}
	out.TotalRecords = len(out.Records)
	sort.Slice(out.Records, func(i, j int) bool { return out.Records[i].Name < out.Records[j].Name })
	return out, nil
}

// customizationRungNone is the rung that carries no delta.
const customizationRungNone = "L0"

// macWaiverAsks reads what one profile asks to escape.
func macWaiverAsks(privileges *gentianov1alpha1.PrivilegeRequest) []MacWaiverAsk {
	if privileges == nil || len(privileges.PodSecurity) == 0 {
		return nil
	}
	out := make([]MacWaiverAsk, 0, len(privileges.PodSecurity))
	for _, w := range privileges.PodSecurity {
		out = append(out, MacWaiverAsk{Policy: w.Policy, Scope: w.Scope})
	}
	return out
}
