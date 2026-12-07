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
	"sort"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/hostnames"
	"github.com/gentian-org/gentian-os/internal/tenancy"
)

// Bringing a tenant on and retiring one, as commits.
//
// This is the errand the console exists for: an MSP employee takes on a
// customer, and what that means here is one directory and one manifest in the
// deployments repository. Argo CD syncs it, the operator provisions the realm,
// the namespaces, the database and the desktop, and the tenant exists.
//
// Nothing in this file talks to the cluster. The director's whole job on the
// write side is to turn an authorized request into a reviewable commit, and a
// tenant is the clearest case of that: the manifest a person would have
// written by hand, written by the thing that checked they were allowed to.

// ErrTenantExists is a create against a name the cluster already has.
var ErrTenantExists = errors.New("tenant already exists")

// ErrNameUsedBefore is a tenant asked for under the name of one this cluster
// had and retired. Rights, memberships and cache keys address a tenant by its
// name and outlive it, so a new tenant of the name starts with what the old
// one left. Refused unless the cluster administrator approves the reuse
// (reuseName), which is what recovering that tenant needs.
var ErrNameUsedBefore = errors.New("a tenant of this name existed before")

// NameUsedBeforeError says which name and when its tenant was retired.
type NameUsedBeforeError struct {
	Name    string
	Retired time.Time
}

func (e *NameUsedBeforeError) Error() string {
	return fmt.Sprintf("a tenant named %s existed on this cluster until %s. Its rights, memberships and cache keys "+
		"are still addressed by that name, so a new tenant of the name starts with the old one's people and rights. "+
		"Choose another name; to recover that tenant, ask again with the name's reuse approved",
		e.Name, e.Retired.UTC().Format("2006-01-02 15:04 UTC"))
}

func (e *NameUsedBeforeError) Unwrap() error { return ErrNameUsedBefore }

// ErrSingleTenancy is a tenant a single-tenancy cluster may not carry: the
// operator's own refusal (internal/tenancy), so the director, the webhook
// and the reconciler say the same sentence about the same rule.
var ErrSingleTenancy = tenancy.ErrSingleTenancy

// ErrSingleRefused is tenancyMode set to single on a cluster that carries
// more tenants than a single-tenancy cluster may.
var ErrSingleRefused = errors.New("tenancyMode cannot be set to single")

// refuseInSingleTenancy answers ErrSingleTenancy for a tenant of this name
// under tenancyMode single, before anything is committed: the operator would
// refuse the tenant too, but only once git already held it.
//
// A single-tenancy cluster carries the platform tenant and exactly one user
// tenant, whose name is fixed. So the one name is admitted -- whether it
// exists already is the caller's next question -- and every other is the
// second user tenant, and is refused.
func (g *GitOps) refuseInSingleTenancy(ctx context.Context, name string) error {
	single, err := g.singleTenancy(ctx)
	if err != nil || !single {
		return err
	}
	return tenancy.SingleRefusal(name)
}

// singleTenancy reports whether the cluster's claim says tenancyMode single.
func (g *GitOps) singleTenancy(ctx context.Context) (bool, error) {
	settings, err := g.ClusterSettingValues(ctx)
	if err != nil && !errors.Is(err, ErrNoClusterClaim) {
		return false, err
	}
	return gentianov1alpha1.NormalizeTenancyMode(settings["tenancyMode"]) == gentianov1alpha1.TenancyModeSingle, nil
}

// ErrPlatformTenant is an app or an add-on asked for in the platform tenant.
//
// The platform tenant holds the cluster's administrators and the platform's
// own components, which are installed with the cluster. A catalog app does
// not belong there, and could not run there either: an app's composition
// takes the tenant's name as its realm, and this tenant's realm is the
// kernel's. That used to be how the install failed, some minutes after it was
// committed. It is refused here instead, with the reason, and the message is
// what a person reads: the API hands it on unchanged.
var ErrPlatformTenant = errors.New(
	"this is the platform tenant: it holds the cluster's administrators and the platform's own components, " +
		"which are installed with the cluster, and it takes no apps or add-ons. " +
		"Install the app in the tenant its users sign in to")

// adoptsAnotherRealm reports whether a tenant's manifest names a Keycloak
// realm that is not the tenant's own.
//
// That is what makes a tenant the platform tenant, by the field and not by
// its name: the operator adopts the realm it names instead of creating one
// (the kernel realm, in every cluster the install scaffolds), and everything
// that follows -- its people being the administrators, its zone being the
// kernel's -- follows from that line. A manifest that names no realm, or its
// own name, is a user tenant. TenantLoginDomain reads the same field for the
// same reason.
func adoptsAnotherRealm(manifest, tenant string) bool {
	var doc struct {
		Spec struct {
			Isolation struct {
				KeycloakRealm string `json:"keycloakRealm"`
			} `json:"isolation"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(manifest), &doc); err != nil {
		return false
	}
	realm := doc.Spec.Isolation.KeycloakRealm
	return realm != "" && realm != tenant
}

// IsPlatformTenant reports whether a tenant is the platform's own: one whose
// manifest adopts another realm. A caller asks before it fetches or commits
// anything for an install; the writes themselves refuse as well.
func (g *GitOps) IsPlatformTenant(ctx context.Context, tenant string) (bool, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return false, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	file, err := g.TenantFile(ctx, tenant)
	if err != nil {
		return false, err
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	return adoptsAnotherRealm(string(b), tenant), nil
}

// ErrTenantProtected is a retire against a tenant that must not be retired.
var ErrTenantProtected = errors.New("tenant is protected")

// Tenant is what a listing says about one tenant.
//
// Read from the manifest rather than from the cluster, because the manifest is
// what the director is responsible for. A tenant whose manifest exists but
// which the operator has not finished provisioning is still a tenant here, and
// the console shows it as committed rather than pretending it is not there.
type Tenant struct {
	Name string `json:"name"`
	// DisplayName is what a person called it. Empty falls back to the name.
	DisplayName string `json:"displayName,omitempty"`
	// Realm is the Keycloak realm this tenant's people live in.
	Realm string `json:"realm,omitempty"`
	// Apps are the profile names installed into it.
	Apps []string `json:"apps"`
	// Placed are the platform's own components placed in it
	// (Tenant.spec.apps[].placed, pinning no build), which nobody
	// installed and which are not listed among its apps.
	Placed []string `json:"placed,omitempty"`
	// LoginDomain is the domain its people sign in under, and so where the
	// concierge sends an address on it: see TenantLoginDomain.
	LoginDomain string `json:"loginDomain,omitempty"`
	// CustomDomain is the domain a TenantDomain binds it to, if any.
	CustomDomain string `json:"customDomain,omitempty"`
	// MailMode is spec.mail.mode as the manifest states it; empty where it
	// names none and the cluster's default applies.
	MailMode string `json:"mailMode,omitempty"`
	// Size is spec.size as the manifest states it; empty where it names
	// none and the cluster's default applies.
	Size string `json:"size,omitempty"`
	// Protected is true for a tenant the director refuses to retire.
	Protected bool `json:"protected"`
	// Purging is true once a purge was asked for: the manifest says
	// deletionPolicy: Delete and carries PurgeAnnotation, and the director
	// removes it as soon as the cluster has taken that in.
	Purging bool `json:"purging,omitempty"`
	// CataloguesDelegated is spec.catalogue.delegated: the tenant's own
	// administrators may add catalogs for the tenant. The cluster's
	// administrator alone sets it; off unless set.
	CataloguesDelegated bool `json:"cataloguesDelegated"`
	// SignUp is spec.signUp.enabled: anybody may make an account in the
	// tenant's realm. Chosen when the tenant is made.
	SignUp bool `json:"signUp"`
	// Country is spec.country: an ISO 3166-1 alpha-2 code, or "".
	Country string `json:"country,omitempty"`
	// AdminsEnter is spec.platformAccess.adminsEnter: the platform's
	// administrators may sign in to the tenant. The tenant's own
	// administrators set it; off unless set.
	AdminsEnter bool `json:"adminsEnter"`
	// Asleep is whether the manifest has the tenant sleeping at the moment
	// of the listing: spec.hibernation.asleep, and no awakeUntil still ahead.
	Asleep bool `json:"asleep"`
	// AwakeUntil is spec.hibernation.awakeUntil while it is still ahead:
	// when a tenant that is kept awake sleeps again.
	AwakeUntil *time.Time `json:"awakeUntil,omitempty"`
}

// PurgeAnnotation marks a tenant whose purge was asked for and not finished.
// Its value is when.
const PurgeAnnotation = "gentianos.io/purge-requested"

// platformTenant is the one tenant that cannot be retired here.
//
// Its realm is the kernel realm, which every administrator signs in against,
// so retiring it is not a tenant going away but the cluster locking everyone
// out at once. Its manifest says deletionPolicy: Retain for the same reason;
// this is the second lock, on the path a person can reach through a UI.
const platformTenant = "platform"

// PlatformTenant is that tenant's name, for a caller outside this package.
const PlatformTenant = platformTenant

// TenantLoginDomain is the domain a tenant's people sign in under: the part
// after the @ in a login the console composes from a local part.
//
// The custom domain when a TenantDomain beside its manifest binds one. The kernel domain for
// a tenant that adopts another realm -- the platform tenant, whose people are
// the kernel realm's administrators (admin@<kernel>, not
// admin@platform.<kernel>) -- and for the user tenant of a single-tenancy
// cluster, which lives on the cluster's own domain. Otherwise
// <tenant>.<kernel>, the operator's default.
func (g *GitOps) TenantLoginDomain(ctx context.Context, tenant string) (string, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return "", fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	file, err := g.TenantFile(ctx, tenant)
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var doc struct {
		Spec struct {
			Isolation struct {
				KeycloakRealm string `json:"keycloakRealm"`
			} `json:"isolation"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return "", fmt.Errorf("read %s: %w", file, err)
	}
	kernel, err := g.KernelDomain(ctx)
	if err != nil {
		return "", err
	}
	custom, err := tenantCustomDomain(file)
	if err != nil {
		return "", err
	}
	// The operator refuses a custom domain on the kernel domain and leaves
	// the tenant where it was; so does this, or the two would disagree.
	if custom != "" && custom != kernel && !strings.HasSuffix(custom, "."+kernel) {
		return custom, nil
	}
	if realm := doc.Spec.Isolation.KeycloakRealm; realm != "" && realm != tenant {
		return kernel, nil
	}
	// The user tenant of a single-tenancy cluster: its domain is the
	// cluster's own (Tenant.EffectiveDomain). Its people share the domain
	// with the platform's and not the realm.
	settings, err := g.ClusterSettingValues(ctx)
	if err == nil && tenant == gentianov1alpha1.SingleUserTenantName &&
		gentianov1alpha1.NormalizeTenancyMode(settings["tenancyMode"]) == gentianov1alpha1.TenancyModeSingle {
		return kernel, nil
	}
	return tenant + "." + kernel, nil
}

// TenantDomainFile is where a tenant's TenantDomain is committed: beside its
// tenant.yaml, so Argo CD applies it with the tenant and the director reads it
// from the same tree. SetTenantDomain writes it.
const TenantDomainFile = "domain.yaml"

// tenantCustomDomain is the domain the TenantDomain beside tenantFile binds,
// or "" when there is none.
func tenantCustomDomain(tenantFile string) (string, error) {
	file := filepath.Join(filepath.Dir(tenantFile), TenantDomainFile)
	b, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var doc struct {
		Kind string `json:"kind"`
		Spec struct {
			Domain string `json:"domain"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return "", fmt.Errorf("read %s: %w", file, err)
	}
	if doc.Kind != "TenantDomain" {
		return "", nil
	}
	return strings.ToLower(strings.TrimSpace(doc.Spec.Domain)), nil
}

// TenantDetails lists this cluster's tenants with what the manifests say.
func (g *GitOps) TenantDetails(ctx context.Context) ([]Tenant, error) {
	names, err := g.Tenants(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Tenant, 0, len(names))
	now := time.Now()
	for _, name := range names {
		t := Tenant{Name: name, Apps: []string{}, Protected: name == platformTenant}
		file, err := g.TenantFile(ctx, name)
		if err == nil {
			if b, readErr := os.ReadFile(file); readErr == nil {
				var doc struct {
					Metadata struct {
						Annotations map[string]string `json:"annotations"`
					} `json:"metadata"`
					Spec struct {
						DisplayName string `json:"displayName"`
						Isolation   struct {
							KeycloakRealm string `json:"keycloakRealm"`
						} `json:"isolation"`
						Apps []struct {
							Profile string `json:"profile"`
							Digest  string `json:"digest"`
							Placed  bool   `json:"placed"`
						} `json:"apps"`
						Catalogue struct {
							Delegated bool `json:"delegated"`
						} `json:"catalogue"`
						SignUp struct {
							Enabled bool `json:"enabled"`
						} `json:"signUp"`
						Country        string `json:"country"`
						PlatformAccess struct {
							AdminsEnter bool `json:"adminsEnter"`
						} `json:"platformAccess"`
						Mail struct {
							Mode string `json:"mode"`
						} `json:"mail"`
						Size        string      `json:"size"`
						Hibernation Hibernation `json:"hibernation"`
					} `json:"spec"`
				}
				if yamlErr := yaml.Unmarshal(b, &doc); yamlErr == nil {
					t.AdminsEnter = doc.Spec.PlatformAccess.AdminsEnter
					t.CataloguesDelegated = doc.Spec.Catalogue.Delegated
					t.SignUp = doc.Spec.SignUp.Enabled
					t.Country = doc.Spec.Country
					t.DisplayName = doc.Spec.DisplayName
					t.MailMode = doc.Spec.Mail.Mode
					t.Size = doc.Spec.Size
					if h := doc.Spec.Hibernation; h.Asleep && !t.Protected && !adoptsAnotherRealm(string(b), name) {
						t.Asleep = h.asleepAt(now)
						if !t.Asleep {
							t.AwakeUntil = h.AwakeUntil
						}
					}
					t.Purging = doc.Metadata.Annotations[PurgeAnnotation] != ""
					t.Realm = doc.Spec.Isolation.KeycloakRealm
					for _, a := range doc.Spec.Apps {
						// One of the platform's own components, which pins
						// no build, is listed apart; one the cluster's
						// capabilities brought from a catalog is an app.
						if a.Profile != "" && a.Placed && a.Digest == "" {
							t.Placed = append(t.Placed, a.Profile)
							continue
						}
						if a.Profile != "" {
							t.Apps = append(t.Apps, a.Profile)
						}
					}
				}
			}
		}
		if domain, err := g.TenantLoginDomain(ctx, name); err == nil {
			t.LoginDomain = domain
		}
		if file != "" {
			if custom, err := tenantCustomDomain(file); err == nil {
				t.CustomDomain = custom
			}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// NewTenant is what a caller asks for.
type NewTenant struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	// RequireMFA makes the administrator enrol a second factor when they
	// activate the account. Nil is the default, which is on.
	RequireMFA *bool `json:"requireMFA,omitempty"`
	// SignUp opens the realm to accounts people make themselves (Tenant
	// spec.signUp.enabled). Off unless the request says so: a tenant's
	// people are invited.
	SignUp bool `json:"signUp,omitempty"`
	// Country is the tenant's country (Tenant spec.country), an ISO 3166-1
	// alpha-2 code; empty names none.
	Country string `json:"country,omitempty"`
	// Catalogue is the switch a tenant is created with, named as the
	// manifest names it: whether its own administrators may add catalogs
	// (catalogue.delegated). Left out, it is off. The route that creates a
	// tenant is the cluster administrator's, as the route that changes it is.
	Catalogue *NewTenantCatalogue `json:"catalogue,omitempty"`
	// PlatformAccess is the switch a tenant is created with, named as the
	// manifest names it: whether the platform's administrators may sign in
	// to it (platformAccess.adminsEnter). Creating the tenant is the one
	// time the cluster's administrator turns it on; the manifest says that
	// they did, for the tenant's administrators to read.
	PlatformAccess *NewTenantPlatformAccess `json:"platformAccess,omitempty"`
	// Placed are the components the platform places in the new tenant,
	// written into it in the commit that creates it. The director's to
	// say, from the operator's placement; never read from a request.
	Placed []string `json:"-"`
	// ReuseName is the cluster administrator's approval to create a tenant
	// under the name of a retired one (ErrNameUsedBefore).
	ReuseName bool `json:"reuseName,omitempty"`
}

// NewTenantCatalogue is the switch in spec.catalogue of a tenant being
// created. Its catalogs are added afterwards, through the catalog routes.
type NewTenantCatalogue struct {
	Delegated bool `json:"delegated"`
}

// NewTenantPlatformAccess is the switch in spec.platformAccess of a tenant
// being created.
type NewTenantPlatformAccess struct {
	AdminsEnter bool `json:"adminsEnter"`
}

// CreateTenant writes a tenant's manifest and commits it.
//
// One file, with the defaults every tenant starts on. Deliberately not a form
// with twenty fields: the things that differ between tenants early on are the
// name and what it is called, and everything else is a plan the cluster
// already has an opinion about. A tenant that needs different quotas gets them
// by editing the manifest afterwards, which is a second reviewable commit
// rather than a twenty-field screen nobody fills in correctly the first time.
func (g *GitOps) CreateTenant(ctx context.Context, req NewTenant, meta Meta) (Result, error) {
	display := strings.TrimSpace(req.DisplayName)
	if display == "" {
		display = req.Name
	}
	requireMFA := req.RequireMFA == nil || *req.RequireMFA
	country, err := NormaliseCountry(req.Country)
	if err != nil {
		return Result{}, err
	}
	// The user tenant of a single-tenancy cluster is made as the installer
	// makes it: no administrator account of its own, the cluster's
	// administrators entering it instead (#1744, #1785). Whoever asks for it
	// again -- the CLI, after it was removed -- gets the same tenant.
	single, err := g.singleTenancy(ctx)
	if err != nil {
		return Result{}, err
	}
	if single {
		req.PlatformAccess = &NewTenantPlatformAccess{AdminsEnter: true}
	}
	res, err := g.createTenant(ctx, req.Name, func() ([]byte, error) {
		text := tenantManifest(req.Name, display, requireMFA, req.SignUp)
		var err error
		if single {
			if text, err = withoutOwnAdminAccount(text); err != nil {
				return nil, err
			}
		}
		if country != "" {
			if text, err = setTenantCountry(text, country); err != nil {
				return nil, err
			}
		}
		if req.Catalogue != nil && req.Catalogue.Delegated {
			if text, err = setTenantCatalogue(text, TenantCatalogue{Delegated: true}); err != nil {
				return nil, err
			}
		}
		if req.PlatformAccess != nil && req.PlatformAccess.AdminsEnter {
			if text, err = setSpecBlock(text, []string{"platformAccess"}, platformAccessBlock(meta.actor(), time.Now(), true)); err != nil {
				return nil, err
			}
		}
		for _, name := range req.Placed {
			if !ValidName(name) {
				return nil, fmt.Errorf("%w: placed profile %q", ErrInvalidName, name)
			}
			if text, _, _, err = placeEntry(text, name, "", "", meta); err != nil {
				return nil, err
			}
		}
		return []byte(text), nil
	}, nil, req.ReuseName, fmt.Sprintf("Add tenant %s", req.Name), "created", meta)
	res.NoAdminAccount = single
	return res, err
}

// ownAdminComment is what tenantManifest says above its admin block.
const ownAdminComment = `  # The administrator account has no password until its holder sets one,
  # through a single-use link the director issues (activate-admin).
`

// withoutOwnAdminAccount turns a manifest of tenantManifest into one whose
// tenant has no administrator account of its own (spec.admin.account false).
func withoutOwnAdminAccount(text string) (string, error) {
	if !strings.Contains(text, ownAdminComment) {
		return "", errors.New("the tenant manifest has no administrator block to replace")
	}
	text = strings.Replace(text, ownAdminComment,
		"  # No account of its own: its administrators are the cluster's.\n", 1)
	return setSpecBlock(text, []string{"admin"}, []string{"  admin:", "    account: false"})
}

// createTenant is how a tenant comes into being in git, for every way there
// is of asking for one: a form (CreateTenant) and a bundle (DeclareTenant).
// They differ in the manifest they write and in nothing else.
//
// What is checked here is checked for both, before anything is written: the
// name, the cluster's tenancy mode, that no tenant of the name exists, that
// none of the names the new tenant would use -- its realm, its database
// prefix, its bucket prefix -- is another tenant's (backup.NamesTaken), that
// the name is not the alias of a published surface (ErrNameIsAlias), and that
// no retired tenant had it, unless reuseName approves that (ErrNameUsedBefore).
//
// manifest is called once those hold, and its answer is committed with the
// kustomization and with beside, further files of the tenant's directory.
func (g *GitOps) createTenant(
	ctx context.Context,
	name string,
	manifest func() ([]byte, error),
	beside map[string][]byte,
	reuseName bool,
	message, status string,
	meta Meta,
) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(name) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, name)
	}
	if reserved := hostnames.TenantName(name); reserved != nil {
		return Result{}, fmt.Errorf("%w: %s", ErrInvalidName, hostnames.TenantNameRefusal(name, reserved))
	}
	if err := g.refuseInSingleTenancy(ctx, name); err != nil {
		return Result{}, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepo(ctx); err != nil {
		return Result{}, err
	}
	cluster := g.cluster
	if cluster == "" {
		cluster = "default-cluster"
	}
	tenants := filepath.Join(g.path, "clusters", cluster, "tenants")
	dir := filepath.Join(tenants, name)
	file := filepath.Join(dir, "tenant.yaml")
	if _, err := os.Stat(file); err == nil {
		return Result{}, fmt.Errorf("%w: %q", ErrTenantExists, name)
	}
	retired, usedBefore, err := g.retiredAt(ctx, dir)
	if err != nil {
		return Result{}, err
	}
	warning := ""
	if usedBefore {
		if !reuseName {
			return Result{}, &NameUsedBeforeError{Name: name, Retired: retired}
		}
		warning = fmt.Sprintf("tenant %s reuses the name of the tenant retired on %s: the rights, memberships and cache keys "+
			"that tenant left pass to this one", name, retired.UTC().Format("2006-01-02 15:04 UTC"))
		message += "\n\nApproved reuse of a retired tenant's name: " + warning + "."
	}
	body, err := manifest()
	if err != nil {
		return Result{}, err
	}
	candidate := &gentianov1alpha1.Tenant{}
	if err := yaml.Unmarshal(body, candidate); err != nil {
		return Result{}, fmt.Errorf("the manifest written for tenant %s does not parse: %w", name, err)
	}
	candidate.Name = name
	others, err := declaredTenants(tenants)
	if err != nil {
		return Result{}, err
	}
	if err := backup.NamesTaken(candidate, others); err != nil {
		return Result{}, err
	}
	// A tenant's own address is <name>.<cluster's domain>, which is also
	// where an alias puts a published surface. Whichever came first keeps
	// the name.
	held, err := aliasesHeld(tenants)
	if err != nil {
		return Result{}, err
	}
	if h, taken := held[name]; taken {
		return Result{}, fmt.Errorf("%w: %s is the alias of %s of tenant %s. Remove the alias, or choose another name",
			ErrNameIsAlias, name, strings.Replace(h.key, " ", "/", 1), h.tenant)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Result{}, err
	}
	// The kustomization the bootstrap scaffolds for the platform tenant,
	// written here for every tenant so that the directory is a kustomization
	// from the start rather than becoming one the day a plan is chosen.
	files := map[string][]byte{"tenant.yaml": body, "kustomization.yaml": []byte(tenantKustomization())}
	for rel, content := range beside {
		files[rel] = content
	}
	rels := make([]string, 0, len(files))
	for base, content := range files {
		path := filepath.Join(dir, base)
		if err := os.WriteFile(path, content, 0o644); err != nil {
			return Result{}, err
		}
		rel, err := filepath.Rel(g.path, path)
		if err != nil {
			return Result{}, err
		}
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	if err := g.commitPaths(ctx, rels, message, meta); err != nil {
		return Result{}, err
	}
	res, err := g.landed(ctx, status)
	res.Warning = warning
	return res, err
}

// retiredAt is when git last changed a tenant directory that is gone, and
// whether there ever was one. A directory git never held has no history.
func (g *GitOps) retiredAt(ctx context.Context, dir string) (time.Time, bool, error) {
	rel, err := filepath.Rel(g.path, dir)
	if err != nil {
		return time.Time{}, false, err
	}
	cmd, cancel := g.gitCmd(ctx, "-C", g.path, "log", "-1", "--format=%cI", "--", rel)
	defer cancel()
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false, fmt.Errorf("git log %s: %w", rel, err)
	}
	stamp := strings.TrimSpace(string(out))
	if stamp == "" {
		return time.Time{}, false, nil
	}
	at, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("git log %s: %w", rel, err)
	}
	return at, true, nil
}

// declaredTenants reads every tenant git declares, as far as its names go.
// A manifest that cannot be read is an error and not a tenant without names:
// what it would have said is exactly what the caller is asking about.
func declaredTenants(dir string) ([]gentianov1alpha1.Tenant, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []gentianov1alpha1.Tenant
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "tenant.yaml"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var doc struct {
			Spec struct {
				Isolation *gentianov1alpha1.TenantIsolation `json:"isolation"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("the manifest of tenant %s does not parse, so which names it uses is not known and no tenant is created beside it: %w",
				e.Name(), err)
		}
		t := gentianov1alpha1.Tenant{}
		t.Name = e.Name()
		t.Spec.Isolation = doc.Spec.Isolation
		out = append(out, t)
	}
	return out, nil
}

// RetireTenant removes a tenant's directory and commits the removal.
//
// Removal and not a flag, because Argo CD prunes what git stops describing and
// the operator's teardown follows from the Tenant object going. A flag would
// mean two sources of truth about whether a tenant exists.
//
// What this does NOT do is decide whether the data goes. The manifest's
// deletionPolicy governs that, the operator honors it, and a tenant created
// with Retain keeps its database and its bucket after this commit. Saying so
// here because "retire" reads like it might mean "delete everything", and the
// console has to be able to tell a person which it was.
func (g *GitOps) RetireTenant(ctx context.Context, tenant string, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	if tenant == platformTenant {
		return Result{}, fmt.Errorf("%w: %q carries the kernel realm every administrator signs in against", ErrTenantProtected, tenant)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepo(ctx); err != nil {
		return Result{}, err
	}
	cluster := g.cluster
	if cluster == "" {
		cluster = "default-cluster"
	}
	dir := filepath.Join(g.path, "clusters", cluster, "tenants", tenant)
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return Result{}, fmt.Errorf("%w: %q", ErrTenantNotFound, tenant)
	}
	if err := os.RemoveAll(dir); err != nil {
		return Result{}, err
	}
	rel, err := filepath.Rel(g.path, dir)
	if err != nil {
		return Result{}, err
	}
	if err := g.commitPaths(ctx, []string{rel}, fmt.Sprintf("Retire tenant %s", tenant), meta); err != nil {
		return Result{}, err
	}
	return g.landed(ctx, "retired")
}

// RequestTenantPurge is the first half of purging a tenant: its manifest
// says deletionPolicy: Delete, and carries PurgeAnnotation so the second half
// can be found again after a restart.
//
// Two commits, not one, because Argo CD applies only what git says at the
// moment it syncs. A manifest switched to Delete and removed before that sync
// is pruned as the cluster last saw it -- Retain -- and the data the purge was
// for stays. So the removal waits until the live Tenant carries Delete; the
// caller watches for that and then calls RetireTenant.
// PurgeOptions refine a purge.
type PurgeOptions struct {
	// KeepBundles spares the tenant's backup bucket: the offboarding case,
	// where the tenant was handed a copy and a provider keeps one.
	KeepBundles bool `json:"keepBundles,omitempty"`
}

func (g *GitOps) RequestTenantPurge(ctx context.Context, tenant string, now time.Time, opts PurgeOptions, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	if tenant == platformTenant {
		return Result{}, fmt.Errorf("%w: %q carries the kernel realm every administrator signs in against", ErrTenantProtected, tenant)
	}
	return g.apply(ctx, tenant, fmt.Sprintf("Purge tenant %s: delete its data when it is retired", tenant), meta,
		func(text string) (string, string, bool, error) {
			out, policyChanged, err := setKeyPath(text, "spec", []string{"deletionPolicy"}, scalarLeaf("Delete"))
			if err != nil {
				return "", "", false, err
			}
			if opts.KeepBundles {
				var kept bool
				out, kept, err = setKeyPath(out, "spec", []string{"deletion", "keepBundles"}, scalarLeaf("true"))
				if err != nil {
					return "", "", false, err
				}
				policyChanged = policyChanged || kept
			}
			marked := tenantPurgeRequested(out)
			if !marked {
				out, _, err = setKeyPath(out, "metadata", []string{"annotations", PurgeAnnotation}, scalarLeaf(now.UTC().Format(time.RFC3339)))
				if err != nil {
					return "", "", false, err
				}
			}
			if !policyChanged && marked {
				return text, "purge_pending", false, nil
			}
			return out, "purge_requested", true, nil
		})
}

// PendingPurges are the tenants whose purge was asked for and not finished.
func (g *GitOps) PendingPurges(ctx context.Context) ([]string, error) {
	tenants, err := g.TenantDetails(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, t := range tenants {
		if t.Purging && !t.Protected {
			out = append(out, t.Name)
		}
	}
	return out, nil
}

func tenantPurgeRequested(text string) bool {
	var doc struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	return yaml.Unmarshal([]byte(text), &doc) == nil && doc.Metadata.Annotations[PurgeAnnotation] != ""
}

// tenantManifest is the file a new tenant starts as.
//
// Written as text rather than marshaled from a struct so the comments survive
// into the repository. Whoever reads this file next is reading a commit in a
// review, and a manifest that explains its own defaults is worth more there
// than one that is merely valid.
func tenantManifest(name, display string, requireMFA, signUp bool) string {
	// Stated only where it is on, so that a tenant made without it reads as
	// every tenant did before the setting existed.
	signUpBlock := ""
	if signUp {
		signUpBlock = `  # Anybody may make an account in the realm: a registration page with an
  # e-mail confirmation and a proof-of-work check. Such an account is in
  # none of the tenant's groups -- no desktop, no rights, not counted as a
  # user. The realm sends the confirmation through the cluster's mail, which
  # is what transport-only mail is.
  signUp:
    enabled: true
  mail:
    mode: transport-only
`
	}
	return fmt.Sprintf(`# Tenant %s, brought on through the director.
#
# Argo CD syncs this file and the operator does the rest: the Keycloak realm,
# the namespaces, the database, and the tenant's desktop. Nothing about the
# tenant exists until this file does, and editing it is how it changes.
apiVersion: gentianos.io/v1alpha1
kind: Tenant
metadata:
  name: %s
  annotations:
    argocd.argoproj.io/sync-wave: "2"
spec:
  displayName: %s
  # The administrator account has no password until its holder sets one,
  # through a single-use link the director issues (activate-admin).
  admin:
    requireMFA: %t
%s  isolation:
    # A namespace per tenant and a realm of its own. The realm is what keeps
    # one tenant's administrators from seeing another's people at all, rather
    # than being trusted not to look.
    mode: namespace
    keycloakRealm: %s
    # A database name has no hyphens: the tenant's become underscores.
    databasePrefix: %s_
    s3Prefix: %s-
  # Retain, so retiring the tenant does not take its data with it. Changing
  # this to Delete is a deliberate, reviewable edit.
  deletionPolicy: Retain
  # The base plan's capacity, which is what every tenant starts on. A tenant
  # that needs more gets it by editing this block, which is one more commit.
  quotas:
    requestsCpu: "4"
    requestsMemory: 16Gi
    cpu: "16"
    memory: 32Gi
    storage: 50Gi
  # Apps are installed through the director, which appends to this list.
  apps: []
`, name, name, display, requireMFA, signUpBlock, name, strings.ReplaceAll(name, "-", "_"), name)
}
