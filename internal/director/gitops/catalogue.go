/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
)

// A profile in the cluster, because a tenant asked for it (AD-3).
//
// The cluster holds no catalog. A ComponentProfile is written here when a
// tenant installs the entry it describes, at the digest the install asked
// for, and it stays because the tenant still has it installed.
//
// It arrives as a bundle: one file, the profile first and after it whatever
// travels with it (profilebundle/bundle.go). The file is committed whole, so
// Argo CD applies the profile and its companions together.
//
// With it goes its carrier: the bytes the digest was taken over, kept so that
// the operator can check at rollout that the profile and each companion it
// holds are that build.
//
// Nothing is taken away by itself. The Application that syncs this directory
// does not prune (kernel/appsets/raw/11b-catalogue.yaml), so a companion a
// newer build no longer brings stays in the cluster, like a profile whose file
// is gone, until somebody removes it.
//
// Committed rather than applied. The director writes git and the operator
// reads the cluster, and a profile that arrived any other way would be the one
// object in the system whose presence nothing explains — no commit, no author,
// and no way to tell a profile somebody installed from one somebody put there.

// CatalogueDir is where materialised profiles live in the deployments
// repository, beside the cluster they were materialised for.
const CatalogueDir = "catalogue"

// BundleFile is the file a profile's bundle is committed in, beside the
// profile: the verified bytes again, as the annotation the operator checks a
// pinned install against.
func BundleFile(name string) string { return name + ".bundle.yaml" }

// BuildsDir is the subdirectory of the catalog directory that holds one
// ProfileBuild per build a tenant installed: the bundle at its digest,
// kept while a tenant's manifest pins it after the profile moved on
// (unusedBuilds).
const BuildsDir = "builds"

// BuildFile is the file of one build, under BuildsDir.
func BuildFile(name, digest string) string {
	return profilebundle.BuildName(name, digest) + ".yaml"
}

// ErrBundleTooLarge is a profile whose bytes cannot be carried beside it for
// the operator to check, and which is therefore not materialised at all: an
// install pinned to a digest nothing can verify at rollout would be held
// there for good.
var ErrBundleTooLarge = errors.New("catalogue: the profile is too large to carry its bundle")

// ErrProfileStatesOrigin is a served profile that carries an annotation only
// the platform writes: its bundle, or where it came from.
var ErrProfileStatesOrigin = errors.New("catalogue: the profile states what only the platform records")

// ErrProfileNameTaken is a profile that cannot be materialised under its name
// because a profile from somewhere else already has it. ComponentProfiles are
// cluster-scoped: one name, one profile, whoever published it.
type ErrProfileNameTaken struct {
	// Name is the profile's name.
	Name string
	// Origin is where the profile being materialised comes from.
	Origin string
	// Holder is the origin of the profile that has the name; empty for one
	// with no recorded origin.
	Holder string
	// Platform says the name is one of the profiles the platform ships.
	Platform bool
}

func (e *ErrProfileNameTaken) Error() string {
	return fmt.Sprintf("catalogue: the name %s is taken on this cluster by a profile of another origin", e.Name)
}

// platformProfiles are the ComponentProfiles the platform's own chart ships
// (charts/gentian-os/templates/componentprofile-*.yaml). They are not in the
// deployments repository, so nothing read from it shows the name as taken;
// a catalog entry of the same name would have Argo CD and Helm each
// applying their own profile over the other's. A test holds this list to the
// chart.
var platformProfiles = map[string]bool{"admin-console": true, "concierge": true, "desktop": true, "homesync": true, "liaison": true, "porter": true}

// PlatformProfile reports whether name is a profile the platform ships.
func PlatformProfile(name string) bool { return platformProfiles[name] }

// broughtPlatformProfiles are the profiles the platform ships and places
// nowhere: a tenant has one while an app it installed comes with it
// (ComponentProfile spec.comesWith). The same test holds this list to the
// chart: the templates that state no placement.
var broughtPlatformProfiles = map[string]bool{"liaison": true}

// BroughtPlatformProfile reports whether name is a profile the platform
// ships for the apps that come with it.
func BroughtPlatformProfile(name string) bool { return broughtPlatformProfiles[name] }

// retiredPlatformProfiles are profiles an earlier release of the platform
// placed on every tenant as its own component and this release no longer
// has, each with what took its place. A tenant's manifest from that release
// still names them; nothing of the tenant's own is in them.
var retiredPlatformProfiles = map[string]string{
	"app-store-me": "it was the platform's per-tenant App Store, which this release no longer has: the App Store is a platform component now, outside the tenant's apps",
}

// RetiredPlatformProfile answers why name is a platform profile this release
// no longer has, or "" when it is not one.
func RetiredPlatformProfile(name string) string { return retiredPlatformProfiles[name] }

// MaterialisedProfile is what the deployments repository says about one
// profile of the cluster's catalog directory.
type MaterialisedProfile struct {
	// Present says the directory holds a profile of this name: one the
	// director materialised or the installer scaffolded.
	Present bool
	// Origin is the catalog it was materialised from, as its bundle
	// records it (profilebundle.OriginAnnotation); empty when none is
	// recorded.
	Origin string
	// Digest is the build the directory holds: the digest of the bundle's
	// bytes as they were committed beside the profile; empty when the profile
	// has no bundle, as one an earlier installer scaffolded has none.
	Digest string
}

// ProfileOnCluster answers whether the cluster's catalog directory holds a
// profile, and where it came from.
//
// "On the cluster" is answered from git, like everything else this service
// knows: the directory is what Argo CD applies, and a profile reaches the
// cluster in no other way but the platform's own chart.
func (g *GitOps) ProfileOnCluster(ctx context.Context, name string) (MaterialisedProfile, error) {
	if !ValidName(name) {
		return MaterialisedProfile{}, fmt.Errorf("%w: profile %q", ErrInvalidName, name)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepoRead(ctx); err != nil {
		return MaterialisedProfile{}, err
	}
	return g.materialised(name)
}

// ErrProfileUnreadable is a profile in the cluster's catalog directory
// that does not read as a ComponentProfile, so that nothing can be said of
// what installing it would do.
var ErrProfileUnreadable = errors.New("catalogue: the profile on this cluster cannot be read")

// ProfileDefinition reads a profile of the cluster's catalog directory as
// the cluster holds it: the document, with what its bundle patch puts on it
// (where it came from, and the bundle itself). Nil when the directory holds
// no profile of this name.
//
// For what an install by name has to be asked before it is committed -- the
// director does not read the cluster, and this directory is what the cluster
// was given.
func (g *GitOps) ProfileDefinition(ctx context.Context, name string) (*gentianov1alpha1.ComponentProfile, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("%w: profile %q", ErrInvalidName, name)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepoRead(ctx); err != nil {
		return nil, err
	}
	dir := filepath.Join(g.path, "clusters", g.cluster, CatalogueDir)
	body, err := os.ReadFile(filepath.Join(dir, name+".yaml"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	profile, err := profilebundle.ReadProfile(body)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrProfileUnreadable, name, err)
	}
	if profile.Name != name {
		return nil, fmt.Errorf("%w: %s.yaml holds a profile named %q", ErrProfileUnreadable, name, profile.Name)
	}
	raw, err := os.ReadFile(filepath.Join(dir, BundleFile(name)))
	if os.IsNotExist(err) {
		return profile, nil
	}
	if err != nil {
		return nil, err
	}
	var patch struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(raw, &patch); err != nil {
		return nil, fmt.Errorf("%w: the bundle of %s does not parse: %v", ErrProfileUnreadable, name, err)
	}
	if profile.Annotations == nil {
		profile.Annotations = map[string]string{}
	}
	for key, value := range patch.Metadata.Annotations {
		profile.Annotations[key] = value
	}
	return profile, nil
}

// StoredBuild is one build the catalog directory keeps: the bundle the
// director wrote under builds/ when a tenant installed it, and the origin it
// came from. For an install of a build the source no longer serves -- a
// tenant moved back to what it ran -- which needs no fetch.
type StoredBuild struct {
	Body   []byte
	Origin string
}

// BuildOnCluster reads the build of a profile at a digest from the catalog
// directory. ok is false when the directory holds no such build.
func (g *GitOps) BuildOnCluster(ctx context.Context, name, digest string) (StoredBuild, bool, error) {
	if !ValidName(name) || !digestPattern.MatchString(digest) {
		return StoredBuild{}, false, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepoRead(ctx); err != nil {
		return StoredBuild{}, false, err
	}
	raw, err := os.ReadFile(filepath.Join(g.path, "clusters", g.cluster, CatalogueDir, BuildsDir, BuildFile(name, digest)))
	if os.IsNotExist(err) {
		return StoredBuild{}, false, nil
	}
	if err != nil {
		return StoredBuild{}, false, err
	}
	var build struct {
		Spec struct {
			Profile, Digest, Origin, Bundle string
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(raw, &build); err != nil {
		return StoredBuild{}, false, fmt.Errorf("catalogue: the build %s of %s does not parse: %w", shortDigest(digest), name, err)
	}
	body, err := base64.StdEncoding.DecodeString(build.Spec.Bundle)
	if err != nil || build.Spec.Profile != name || build.Spec.Digest != digest || profilebundle.Digest(body) != digest {
		return StoredBuild{}, false, fmt.Errorf("catalogue: the build %s of %s is not what it says it is", shortDigest(digest), name)
	}
	return StoredBuild{Body: body, Origin: build.Spec.Origin}, true, nil
}

// materialised reads one profile's presence and origin from the checkout.
// The caller holds the lock and has synced.
func (g *GitOps) materialised(name string) (MaterialisedProfile, error) {
	dir := filepath.Join(g.path, "clusters", g.cluster, CatalogueDir)
	if _, err := os.Stat(filepath.Join(dir, name+".yaml")); err != nil {
		if os.IsNotExist(err) {
			return MaterialisedProfile{}, nil
		}
		return MaterialisedProfile{}, err
	}
	out := MaterialisedProfile{Present: true}
	raw, err := os.ReadFile(filepath.Join(dir, BundleFile(name)))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return MaterialisedProfile{}, err
	}
	var patch struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	if err := yaml.Unmarshal(raw, &patch); err != nil {
		return MaterialisedProfile{}, fmt.Errorf("catalogue: the bundle of %s does not parse: %w", name, err)
	}
	out.Origin = patch.Metadata.Annotations[profilebundle.OriginAnnotation]
	if encoded := patch.Metadata.Annotations[profilebundle.Annotation]; encoded != "" {
		if body, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			out.Digest = profilebundle.Digest(body)
		}
	}
	return out, nil
}

// nameTaken applies the rule for a name that is already a profile's.
//
// The same origin again is the same catalog publishing its own entry: a
// reinstall, or a new build. Otherwise a tenant's catalog never takes a
// name somebody else has, and nobody takes a name a tenant's catalog has --
// in both directions, because the profile is one object for the whole
// cluster and a tenant's is installable only in that tenant. Between two
// catalogs of the whole cluster the later build replaces the earlier, as it
// always has: an install pinned to the earlier one is then held by the
// operator, which says so.
func nameTaken(name, origin string, have MaterialisedProfile) error {
	if PlatformProfile(name) {
		return &ErrProfileNameTaken{Name: name, Origin: origin, Platform: true}
	}
	if !have.Present || have.Origin == origin {
		return nil
	}
	incoming, err := profilebundle.ParseOrigin(origin)
	if err != nil {
		return fmt.Errorf("catalogue: origin %q: %w", origin, err)
	}
	holder, err := profilebundle.ParseOrigin(have.Origin)
	if err != nil || incoming.Tenant != "" || holder.Tenant != "" {
		return &ErrProfileNameTaken{Name: name, Origin: origin, Holder: have.Origin}
	}
	return nil
}

// MaterialiseProfile writes one profile's bundle into the cluster's catalog
// directory, with its carrier, if both are not already there byte for byte.
//
// body is what the source served and what the digest was taken over: the
// profile and its companions, one file, listed in the kustomization once so
// that all of it is applied. It is
// written unchanged: re-serialising it would commit bytes nobody verified,
// and the digest in the commit message would then describe something else.
//
// The same bytes are written a second time, as a kustomize patch that puts
// them on the profile in an annotation. The profile that reaches the cluster
// is not these bytes -- the API server prunes and defaults what Argo CD
// applies -- so the operator could not otherwise recompute the digest an
// install is pinned to. With the bundle it can: it hashes the annotation's
// bytes and checks the profile against what they say
// (internal/profilebundle). The patch is derived from body and from nothing
// else, and the operator does not take its word for anything.
//
// origin is the catalog the bytes were fetched from
// (profilebundle.ClusterOrigin or TenantOrigin), written on the profile by
// the same patch. A name another origin holds is refused with
// ErrProfileNameTaken (see nameTaken), and nothing is written.
func (g *GitOps) MaterialiseProfile(ctx context.Context, name, digest string, body []byte, origin string, meta Meta) (Result, error) {
	if !ValidName(name) {
		return Result{}, fmt.Errorf("%w: profile %q", ErrInvalidName, name)
	}
	if len(body) == 0 {
		return Result{}, fmt.Errorf("catalogue: %s has no body", name)
	}
	if len(body) > profilebundle.MaxBytes {
		return Result{}, fmt.Errorf("%w: %s is %d bytes and the limit is %d",
			ErrBundleTooLarge, name, len(body), profilebundle.MaxBytes)
	}
	if parsed, err := profilebundle.ParseOrigin(origin); err != nil || parsed.Source == "" {
		return Result{}, fmt.Errorf("%w: origin %q", ErrInvalidName, origin)
	}
	bundle, err := renderBundle(name, body, origin)
	if err != nil {
		return Result{}, err
	}
	build, err := renderBuild(name, digest, body, origin)
	if err != nil {
		return Result{}, err
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	// Against the remote's own state, not a checkout that may be a few
	// seconds behind: whether the name is free is the thing being decided.
	if err := g.ensureRepo(ctx); err != nil {
		return Result{}, err
	}
	have, err := g.materialised(name)
	if err != nil {
		return Result{}, err
	}
	if err := nameTaken(name, origin, have); err != nil {
		return Result{}, err
	}

	dir := filepath.Join(g.path, "clusters", g.cluster, CatalogueDir)
	path := filepath.Join(dir, name+".yaml")
	bundlePath := filepath.Join(dir, BundleFile(name))
	buildPath := filepath.Join(dir, BuildsDir, BuildFile(name, digest))
	kustomization := filepath.Join(dir, "kustomization.yaml")
	listed, err := os.ReadFile(kustomization)
	if err != nil && !os.IsNotExist(err) {
		return Result{}, err
	}
	// The kustomization Argo syncs this directory through: the profile as a
	// resource, its bundle as a patch on it, and the build as a resource of
	// its own that stays when the profile moves on.
	next, _ := ensureListed(string(listed), name+".yaml", listResource)
	next, _ = ensureListed(next, BundleFile(name), listPatch)
	next, _ = ensureListed(next, BuildsDir+"/"+BuildFile(name, digest), listResource)

	same := func(file string, want []byte) bool {
		have, err := os.ReadFile(file)
		return err == nil && bytes.Equal(have, want)
	}
	if same(path, body) && same(bundlePath, bundle) && same(buildPath, build) && next == string(listed) {
		// The same entry at the same digest. Installing what another tenant
		// already installed is the common case on a cluster with more than
		// one tenant, and it is not a change.
		return Result{Status: "unchanged"}, nil
	}

	if err := os.MkdirAll(filepath.Join(dir, BuildsDir), 0o755); err != nil {
		return Result{}, err
	}
	// The builds nothing runs any more leave in the same commit, with their
	// entries. Without that the directory only grows, and Argo CD applies
	// all of it again on every commit. When which builds are in use cannot
	// be read, none is removed: keeping one costs a file, removing one a
	// tenant needs holds its install.
	stale, err := g.unusedBuilds(dir, name, BuildFile(name, digest))
	if err != nil {
		stale = nil
	}
	for _, b := range stale {
		next, _ = removeListed(next, BuildsDir+"/"+filepath.Base(b), listResource)
	}
	files := []string{}
	for _, b := range stale {
		if err := os.Remove(b); err != nil && !os.IsNotExist(err) {
			return Result{}, err
		}
		files = append(files, b)
	}
	for _, f := range []struct {
		path string
		want []byte
	}{{path, body}, {bundlePath, bundle}, {buildPath, build}, {kustomization, []byte(next)}} {
		if same(f.path, f.want) {
			continue
		}
		if err := os.WriteFile(f.path, f.want, 0o644); err != nil {
			return Result{}, err
		}
		files = append(files, f.path)
	}

	rels := make([]string, 0, len(files))
	for _, f := range files {
		rel, err := filepath.Rel(g.path, f)
		if err != nil {
			return Result{}, err
		}
		rels = append(rels, rel)
	}
	// The digest is in the message because it is the thing that was checked,
	// and a reviewer asking "is this the build that was asked for" should
	// not have to hash the file to find out.
	msg := fmt.Sprintf("feat(catalog): materialize %s at %s", name, shortDigest(digest))
	if err := g.commitPaths(ctx, rels, msg, meta); err != nil {
		return Result{}, err
	}
	head, err := g.head(ctx)
	if err != nil {
		return Result{Status: "materialised"}, nil
	}
	return Result{Status: "materialised", Changed: true, Commit: head}, nil
}

// unusedBuilds lists the build files under builds/ that no tenant runs: a
// build that is neither the current one of its profile nor pinned in any
// tenant's manifest, as an app or as an add-on. A tenant moved back to such
// a build is fetched from its catalog again (fetchOrStored).
//
// profile is the profile being materialized and build its new build file,
// which is that profile's current one from now on. A profile whose current
// build cannot be told keeps all its builds. The caller holds the lock and
// has synced.
//
// The objects stay in the cluster: the Application that applies the
// directory does not prune. The operator deletes a ProfileBuild once Argo
// CD reports it gone from the directory and no tenant pins it
// (controller.ProfileBuildSweep).
func (g *GitOps) unusedBuilds(dir, profile, build string) ([]string, error) {
	pinned, err := g.pinnedDigests()
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(dir, BuildsDir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	// current is the build file of each profile's current build; "" for a
	// profile whose current build is not known, which keeps all of its.
	current := map[string]string{profile: build}
	var out []string
	for _, file := range files {
		base := filepath.Base(file)
		stem := strings.TrimSuffix(base, ".yaml")
		i := strings.LastIndex(stem, "-")
		if i <= 0 || !shortDigestPattern.MatchString(stem[i+1:]) {
			continue // not a build file this code wrote
		}
		name, short := stem[:i], stem[i+1:]
		if pinned[short] {
			continue
		}
		cur, known := current[name]
		if !known {
			if have, err := g.materialised(name); err == nil && have.Digest != "" {
				cur = BuildFile(name, have.Digest)
			} else if err == nil && !have.Present {
				cur = "none"
			}
			current[name] = cur
		}
		if cur == "" || cur == base {
			continue
		}
		out = append(out, file)
	}
	return out, nil
}

// shortDigestPattern is the part of a build's name that names its digest
// (profilebundle.BuildName).
var shortDigestPattern = regexp.MustCompile(`^[a-f0-9]{12}$`)

// pinnedDigests is every build a tenant's manifest pins, as an app or as an
// add-on, by the twelve hex characters a build's name carries. A manifest
// that does not parse is an error: what it pins is then not known.
func (g *GitOps) pinnedDigests() (map[string]bool, error) {
	cluster := g.cluster
	if cluster == "" {
		cluster = "default-cluster"
	}
	pinned := map[string]bool{}
	pin := func(digest string) {
		if d := strings.TrimPrefix(digest, "sha256:"); len(d) >= 12 {
			pinned[d[:12]] = true
		}
	}
	root := filepath.Join(g.path, "clusters", cluster, "tenants")
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || filepath.Base(path) != "tenant.yaml" {
			return walkErr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var doc struct {
			Spec struct {
				Apps []struct {
					Digest    string     `json:"digest"`
					AddonPins []AddonPin `json:"addonPins"`
				} `json:"apps"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			rel, _ := filepath.Rel(g.path, path)
			return fmt.Errorf("catalogue: %s does not parse, so which builds it pins is not known: %w", rel, err)
		}
		for _, app := range doc.Spec.Apps {
			pin(app.Digest)
			for _, p := range app.AddonPins {
				pin(p.Digest)
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return pinned, nil
}

// renderBundle is the patch that puts a profile's verified bytes on it.
//
// It names its target by the apiVersion the profile itself states -- and by
// its namespace, should the document state one although the kind has none --
// because a patch that names anything else matches nothing, and kustomize
// then fails the whole directory rather than the one entry.
//
// What the fetch checked is checked here again, where it is written: nothing
// is committed that is not a bundle this origin may bring, whoever calls.
// renderBuild is the ProfileBuild of one build: the bundle's bytes, its
// digest and where it came from, for a tenant that runs this build after the
// profile moved on. Fixed text rather than a marshaled object, because the
// installer writes the same file for the profile it places and the two have
// to agree byte for byte (scripts/lib/catalogue.sh, gentian_materialise_profile).
func renderBuild(name, digest string, body []byte, origin string) ([]byte, error) {
	if _, err := profilebundle.Check(body, name, origin); err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w", name, err)
	}
	buildName := profilebundle.BuildName(name, digest)
	var b strings.Builder
	b.WriteString("# One build of " + name + ": the bundle at " + shortDigest(digest) + ", kept for every tenant\n")
	b.WriteString("# that runs it after the profile moved on. Written by the director; a build is\n")
	b.WriteString("# its digest, so nothing edits it.\n")
	b.WriteString("apiVersion: " + gentianov1alpha1.GroupVersion.String() + "\n")
	b.WriteString("kind: ProfileBuild\n")
	b.WriteString("metadata:\n")
	b.WriteString("  name: " + buildName + "\n")
	b.WriteString("  labels:\n")
	b.WriteString("    " + profilebundle.ProfileLabel + ": " + name + "\n")
	b.WriteString("    " + profilebundle.BuildLabel + ": " + buildName + "\n")
	b.WriteString("spec:\n")
	b.WriteString("  profile: " + name + "\n")
	b.WriteString("  digest: " + digest + "\n")
	b.WriteString("  origin: " + quoteScalar(origin) + "\n")
	b.WriteString("  bundle: \"" + profilebundle.Encode(body) + "\"\n")
	return []byte(b.String()), nil
}

func renderBundle(name string, body []byte, origin string) ([]byte, error) {
	read, err := profilebundle.Check(body, name, origin)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w", name, err)
	}
	var head struct {
		APIVersion string `json:"apiVersion"`
		Metadata   struct {
			Namespace   string            `json:"namespace"`
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	// The profile is the bundle's first document; what follows it is not
	// patched and carries nothing of the platform's.
	raw, err := json.Marshal(read.Profile)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return nil, fmt.Errorf("catalogue: %s does not parse: %w", name, err)
	}
	if head.APIVersion == "" {
		return nil, fmt.Errorf("catalogue: %s states no apiVersion", name)
	}
	// Whose a profile is, is recorded by the director from where it fetched
	// it. A profile that arrives saying so itself is a catalog claiming to
	// be another one.
	for _, key := range []string{profilebundle.OriginAnnotation, profilebundle.Annotation} {
		if _, stated := head.Metadata.Annotations[key]; stated {
			return nil, fmt.Errorf("%w: %s states the annotation %s, which only the platform writes",
				ErrProfileStatesOrigin, name, key)
		}
	}
	var b strings.Builder
	b.WriteString("# The bytes of " + name + ".yaml as the catalogue source served them, for the\n")
	b.WriteString("# operator to check a pinned install against. Written by the director with\n")
	b.WriteString("# the profile; do not edit either without the other.\n")
	b.WriteString("apiVersion: " + quoteScalar(head.APIVersion) + "\n")
	b.WriteString("kind: ComponentProfile\n")
	b.WriteString("metadata:\n")
	b.WriteString("  name: " + name + "\n")
	if head.Metadata.Namespace != "" {
		b.WriteString("  namespace: " + quoteScalar(head.Metadata.Namespace) + "\n")
	}
	b.WriteString("  annotations:\n")
	b.WriteString("    " + profilebundle.Annotation + ": \"" + profilebundle.Encode(body) + "\"\n")
	// Where it was fetched from, and so which tenants may install it.
	b.WriteString("    " + profilebundle.OriginAnnotation + ": " + quoteScalar(origin) + "\n")
	return []byte(b.String()), nil
}

// shortDigest is the first twelve hex characters, which is enough to tell two
// versions of an entry apart in a log without filling the line.
func shortDigest(digest string) string {
	d := strings.TrimPrefix(digest, "sha256:")
	if len(d) > 12 {
		d = d[:12]
	}
	return "sha256:" + d
}

// ── Taking a profile out again ──────────────────────────────────────────────

// ErrProfileInUse is a profile that is not removed from the catalog
// directory because something still depends on it.
type ErrProfileInUse struct {
	// Name is the profile.
	Name string
	// Why says what depends on it, for a person.
	Why string
}

func (e *ErrProfileInUse) Error() string {
	return fmt.Sprintf("catalogue: profile %s is in use: %s", e.Name, e.Why)
}

// CatalogueDeclares answers which profile's bundle in the cluster's catalog
// directory declares an object of this kind and name; "" when none does.
//
// It is asked before an object is deleted from the cluster as something no
// bundle owns, so it reads the remote's own state and every file in the
// directory, listed in the kustomization or not. A file that cannot be read
// is an error: what it declares is then not known, and the caller refuses.
func (g *GitOps) CatalogueDeclares(ctx context.Context, kind, name string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.ensureRepo(ctx); err != nil {
		return "", err
	}
	dir := filepath.Join(g.path, "clusters", g.cluster, CatalogueDir)
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		file := entry.Name()
		profile, isYAML := strings.CutSuffix(file, ".yaml")
		if entry.IsDir() || !isYAML || file == "kustomization.yaml" || strings.HasSuffix(file, ".bundle.yaml") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return "", err
		}
		declared, err := profilebundle.Declared(body)
		if err != nil {
			return "", fmt.Errorf("catalogue: %s does not parse, so what it declares is not known: %w", file, err)
		}
		for _, ref := range declared {
			if ref.Kind == kind && ref.Name == name {
				return profile, nil
			}
		}
	}
	return "", nil
}

// RetireProfile removes a profile from the cluster's catalog directory: its
// bundle file, the carrier beside it and both entries in the kustomization,
// as one commit.
//
// It is the only way a materialized profile leaves git, and it is refused
// with ErrProfileInUse while any tenant's manifest names the profile, as an
// app or as an add-on. That is read from the same state the commit is made
// on, and read again when a push is refused because somebody else wrote
// first, so an install that lands a moment earlier is seen.
//
// The object stays in the cluster afterwards: the Application that applies
// the directory does not prune. Whoever calls this has the operator delete
// it once Argo CD has taken the commit in.
//
// A profile that is not in the directory is "unchanged", not an error.
func (g *GitOps) RetireProfile(ctx context.Context, name string, meta Meta) (Result, error) {
	if !ValidName(name) {
		return Result{}, fmt.Errorf("%w: profile %q", ErrInvalidName, name)
	}
	if PlatformProfile(name) {
		return Result{}, &ErrProfileInUse{Name: name, Why: "the platform ships it"}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for started, attempt := time.Now(), 1; ; attempt++ {
		if err := g.ensureRepo(ctx); err != nil {
			return Result{}, err
		}
		if why, err := g.profileUsers(name); err != nil {
			return Result{}, err
		} else if why != "" {
			return Result{}, &ErrProfileInUse{Name: name, Why: why}
		}
		dir := filepath.Join(g.path, "clusters", g.cluster, CatalogueDir)
		kustomization := filepath.Join(dir, "kustomization.yaml")
		listed, err := os.ReadFile(kustomization)
		if err != nil && !os.IsNotExist(err) {
			return Result{}, err
		}
		next, _ := removeListed(string(listed), name+".yaml", listResource)
		next, _ = removeListed(next, BundleFile(name), listPatch)
		// Its builds go with it: a profile nobody has installed has no
		// tenant left on any build of it.
		files := []string{filepath.Join(dir, name+".yaml"), filepath.Join(dir, BundleFile(name))}
		builds, _ := filepath.Glob(filepath.Join(dir, BuildsDir, name+"-????????????.yaml"))
		for _, b := range builds {
			next, _ = removeListed(next, BuildsDir+"/"+filepath.Base(b), listResource)
			files = append(files, b)
		}
		next = closeEmptyLists(next)

		var changed []string
		for _, file := range files {
			err := os.Remove(file)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return Result{}, err
			}
			changed = append(changed, file)
		}
		if len(listed) > 0 && next != string(listed) {
			if err := os.WriteFile(kustomization, []byte(next), 0o644); err != nil {
				return Result{}, err
			}
			changed = append(changed, kustomization)
		}
		if len(changed) == 0 {
			return Result{Status: "unchanged"}, nil
		}
		rels := make([]string, 0, len(changed))
		for _, file := range changed {
			rel, err := filepath.Rel(g.path, file)
			if err != nil {
				return Result{}, err
			}
			rels = append(rels, rel)
		}
		err = g.commitPaths(ctx, rels, fmt.Sprintf("feat(catalog): remove unused profile %s", name), meta)
		if err == nil {
			return g.landed(ctx, "removed")
		}
		if !errors.Is(err, errPushRejected) {
			return Result{}, err
		}
		if err := retryPush(ctx, started, attempt); err != nil {
			return Result{}, err
		}
	}
}

// profileUsers says which tenant's manifest names a profile, as an app or as
// an add-on; "" when none does. The caller holds the lock and has synced.
//
// Every manifest under the cluster's tenants is read. One that does not
// parse is an error: whether it names the profile is then not known.
func (g *GitOps) profileUsers(name string) (string, error) {
	cluster := g.cluster
	if cluster == "" {
		cluster = "default-cluster"
	}
	root := filepath.Join(g.path, "clusters", cluster, "tenants")
	why := ""
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || filepath.Base(path) != "tenant.yaml" || why != "" {
			return walkErr
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var doc struct {
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Apps []struct {
					App
					ProfileRef struct {
						Name string `json:"name"`
					} `json:"profileRef"`
				} `json:"apps"`
			} `json:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			rel, _ := filepath.Rel(g.path, path)
			return fmt.Errorf("catalogue: %s does not parse, so whether it names %s is not known: %w", rel, name, err)
		}
		tenant := doc.Metadata.Name
		for _, app := range doc.Spec.Apps {
			if app.Profile == name || app.ProfileRef.Name == name {
				why = fmt.Sprintf("tenant %s has it installed", tenant)
				return nil
			}
			for _, addon := range app.Addons {
				if addon == name {
					why = fmt.Sprintf("tenant %s has it switched on as an add-on of %s", tenant, app.Profile)
					return nil
				}
			}
			for _, pin := range app.AddonPins {
				if pin.Name == name {
					why = fmt.Sprintf("tenant %s pins it as an add-on of %s", tenant, app.Profile)
					return nil
				}
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return why, nil
}

// closeEmptyLists leaves a kustomization whose last entry was taken out in
// the form it had before the first was put in: `resources: []`, and no
// `patches:` key at all. A key with nothing under it is null, not an empty
// list.
func closeEmptyLists(text string) string {
	if strings.TrimSpace(text) == "" {
		return text
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		key := strings.TrimSpace(line)
		if key == "resources:" || key == "patches:" {
			if i+1 == len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "-") {
				if key == "resources:" {
					out = append(out, strings.Replace(line, "resources:", "resources: []", 1))
				}
				continue
			}
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n") + "\n"
}
