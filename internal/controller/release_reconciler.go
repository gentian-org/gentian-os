/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gentian-org/gentian-os/internal/platformversion"
	"github.com/gentian-org/gentian-os/internal/releaseindex"
)

// ReleaseReconciler applies the Cluster claim's spec.release: the release a
// cluster runs, or the branch it follows (docs/concepts/versioning.md §2).
//
// The claim is where the cluster's state is declared, so the ref a cluster
// runs is declared there, and this is what turns the declaration into the
// Applications. It writes one object: the root Application
// (gentian-bootstrap), which Argo CD renders the bootstrap chart
// (kernel/bootstrap/chart) for. The root Application follows the release's
// revision, and its values name that revision, the release's build of the
// operator's image and the charts built for the release; the chart, rendered
// at that revision, hands them to its Applications. So every Application of
// the chart follows the release's revision, the operator's own image moves
// to the release's build (Argo CD rolls it; the new build carries on), the
// component charts move to the ones built for the release, and whatever
// else the release changed in the chart arrives with them: a new
// Application, a source the project admits, a value. One declaration, one
// coherent set.
//
// The installer applies the root Application at the end of an install. A
// cluster that has none is one whose install has not come that far, and the
// release waits (Pending) until a run of the installer has.
//
// A version is a tag the release index lists: the revision is the tag, the
// image its number, the UI charts the entry's. A track is a branch: the
// revision is the branch's head, the image the build CI published for that
// commit, and the cluster waits (Pending) while the build is not published
// yet, so a branch tip never puts a cluster onto an image that does not
// exist; its component charts are the newest builds of a branch the
// registry lists. main is no track: it holds releases only, and a cluster
// that runs a release declares its version. The infra charts the Cluster composition reads follow by
// themselves: the composition synced at the new revision names its own.
//
// What was done is written on the claim's status (status.release), with
// what the index offers this cluster under its autoUpgrade mode: the
// director moves spec.release by that, and a person reads it in the
// administration console. A release that needs a person (the index entry's
// manual) is offered to nobody's mode, and holds the releases beyond it
// until a person has set it and confirmed its steps (spec.release.confirmed).
// A release the mode takes is taken once the cluster's delay has passed
// since its date (spec.release.delayDays); until then it waits for nobody.
//
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list;patch
type ReleaseReconciler struct {
	// Reader reads the claims and the root Application, uncached, on a timer.
	Reader client.Reader
	// Client patches the root Application and the composite's status.
	Client client.Client
	// Interval is how often the claim is applied; the default is five
	// minutes. A branch moves at that pace.
	Interval time.Duration
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// IndexURL is where the release index is read from (the platform status
	// writer's feed); "" resolves no version.
	IndexURL string
	// Resolver answers what a branch and a registry hold; nil is the one
	// that asks GitHub and ghcr.io.
	Resolver ReleaseResolver
	// HTTP is the client the default resolver and the index reader use; nil
	// is one with a short timeout.
	HTTP *http.Client
}

// ReleaseResolver answers the questions a track needs: where a branch is,
// whether a build is published, and which build of a chart is the newest.
type ReleaseResolver interface {
	// BranchHead is the commit a branch of a git repository points to.
	BranchHead(ctx context.Context, repoURL, branch string) (string, error)
	// ImageExists says whether an image, "ghcr.io/org/name:tag", is published.
	ImageExists(ctx context.Context, image string) (bool, error)
	// NewestBuild is the highest version among a chart's builds of a
	// branch: of "ghcr.io/org/charts/name", "0.5.3-dev.812.gabc1234". A
	// build is a prerelease of the release it leads up to, numbered by its
	// commit count, so the highest is the newest.
	NewestBuild(ctx context.Context, repo string) (string, error)
}

const (
	defaultReleaseInterval = 5 * time.Minute
	defaultGentianOSRepo   = "https://github.com/gentian-org/gentian-os"
	defaultOperatorImage   = "ghcr.io/gentian-org/gentian-os"
	defaultChartRegistry   = "ghcr.io/gentian-org/charts"

	// The states status.release.state takes.
	releaseApplied   = "Applied"
	releasePending   = "Pending"
	releaseRefused   = "Refused"
	releaseUnmanaged = "Unmanaged"

	// releaseBranch is the branch that holds the releases and nothing else.
	releaseBranch = "main"

	// rootApplication is the Application on the bootstrap chart, which the
	// installer applies; bootstrapChartPath is the chart's path in the
	// gentian-os repository, by which its source is known.
	rootApplication    = "gentian-bootstrap"
	bootstrapChartPath = "kernel/bootstrap/chart"
)

// errNoRootApplication says the cluster has no root Application to move.
var errNoRootApplication = errors.New("the " + rootApplication + " Application is not on this cluster: the installer applies it at the end of an install (./install.sh --only B-01 on a cluster installed before it existed)")

// uiComponents maps the bootstrap chart's value keys (<key>.chartVersion) to
// the gentian-ui chart each installs. A release's index entry lists their
// versions.
var uiComponents = []struct{ key, chart string }{
	{"desktop", "gentian-portal"},
	{"adminConsole", "admin-console"},
	{"concierge", "concierge"},
}

// ownComponents are the components published from this repository with the
// operator's image. The operator chart works their chart version out from
// image.tag on a release, so a version's plan names none and what an
// earlier plan wrote is taken out of the root Application; a track names the
// build of each, since a branch build's image tag does not say its chart's
// version.
var ownComponents = []struct{ key, chart string }{
	{"homesync", "homesync"},
	{"porter", "porter"},
	{"liaison", "liaison"},
}

// NeedLeaderElection keeps one replica applying.
func (r *ReleaseReconciler) NeedLeaderElection() bool { return true }

// Start applies the claim at start and then on the interval.
func (r *ReleaseReconciler) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("release")
	interval := r.Interval
	if interval <= 0 {
		interval = defaultReleaseInterval
	}
	for {
		if err := r.Once(ctx); err != nil {
			logger.Error(err, "the Cluster claim's release could not be applied; it is retried")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// releaseSpec is spec.release as read from the claim.
type releaseSpec struct {
	Track, Version, AutoUpgrade string
	// Confirmed is the newest release whose steps by hand a person has
	// confirmed as done.
	Confirmed string
	// DelayDays is how long after a release's date the mode takes it.
	DelayDays int
}

// releasePlan is what a spec resolves to.
type releasePlan struct {
	Revision, Image string
	// UI is the chart version per gentian-ui component key; absent keys are
	// left as they are.
	UI map[string]string
	// Own is the chart version per component key of ownComponents; an
	// absent key is taken out of the root Application, for the operator
	// chart to work out.
	Own map[string]string
}

// Once applies every Cluster claim's spec.release.
func (r *ReleaseReconciler) Once(ctx context.Context) error {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	idx, idxErr := r.index(ctx)
	metrics := releaseMetrics{indexRead: idxErr == nil}
	err := forEachClusterClaim(ctx, r.Reader, func(claim, xr *unstructured.Unstructured) error {
		spec := readReleaseSpec(claim)
		status := map[string]any{}
		current := platformversion.ChartVersion
		switch {
		case spec.Track == "" && spec.Version == "":
			status["state"] = releaseUnmanaged
			status["message"] = "spec.release is absent: the cluster stays on what the installer rendered"
		default:
			desired := spec.Version
			if desired == "" {
				desired = spec.Track
			}
			status["desired"] = desired
			plan, state, message := r.resolve(ctx, spec, idx, idxErr)
			if plan != nil {
				changed, err := r.apply(ctx, plan)
				switch {
				case errors.Is(err, errNoRootApplication):
					state, message = releasePending, err.Error()
				case err != nil:
					return err
				default:
					status["revision"] = plan.Revision
					status["image"] = plan.Image
					status["appliedAt"] = now().UTC().Format(time.RFC3339)
					if changed {
						log.FromContext(ctx).Info("the cluster's release was applied", "claim", claim.GetName(), "desired", desired, "revision", plan.Revision, "image", plan.Image)
					}
				}
			}
			status["state"] = state
			status["message"] = message
			if spec.Version != "" {
				current = spec.Version
				metrics.versions = append(metrics.versions, spec.Version)
			}
		}
		if idxErr == nil && spec.Track == "" {
			mode := releaseindex.Mode(spec.AutoUpgrade)
			if mode == "" {
				mode = releaseindex.ModeNone
			}
			offer := idx.Offer(releaseindex.Cluster{Current: current, Mode: mode, Confirmed: spec.Confirmed, DelayDays: spec.DelayDays, Now: now()})
			if offer.Take != nil {
				status["available"] = offer.Take.Version
			}
			if pending := offer.Pending; pending != nil {
				status["pending"] = pending.Version
				metrics.pending = append(metrics.pending, [2]string{pending.Version, current})
				if pending.Notes != "" {
					status["pendingNotes"] = pending.Notes
				}
				if offer.PendingManual != "" {
					status["pendingManual"] = offer.PendingManual
				}
			}
			if waiting := offer.Waiting; waiting != nil {
				status["waiting"] = waiting.Version
				status["waitingUntil"] = offer.WaitingUntil.UTC().Format(time.RFC3339)
			}
			if held := offer.Unconfirmed; held != nil {
				status["unconfirmed"] = held.Version
				status["unconfirmedManual"] = held.Manual
				if held.Notes != "" {
					status["unconfirmedNotes"] = held.Notes
				}
			}
		}
		return r.writeStatus(ctx, xr, status)
	})
	if err == nil {
		metrics.publish()
	}
	return err
}

func readReleaseSpec(claim *unstructured.Unstructured) releaseSpec {
	track, _, _ := unstructured.NestedString(claim.Object, "spec", "release", "track")
	version, _, _ := unstructured.NestedString(claim.Object, "spec", "release", "version")
	mode, _, _ := unstructured.NestedString(claim.Object, "spec", "release", "autoUpgrade")
	confirmed, _, _ := unstructured.NestedString(claim.Object, "spec", "release", "confirmed")
	delay := releaseindex.DefaultDelayDays
	if days, found, err := unstructured.NestedInt64(claim.Object, "spec", "release", "delayDays"); found && err == nil && days >= 0 {
		delay = int(days)
	} else if days, found, err := unstructured.NestedFloat64(claim.Object, "spec", "release", "delayDays"); found && err == nil && days >= 0 {
		delay = int(days)
	}
	return releaseSpec{Track: strings.TrimSpace(track), Version: strings.TrimSpace(version), AutoUpgrade: strings.TrimSpace(mode), Confirmed: strings.TrimSpace(confirmed), DelayDays: delay}
}

func (r *ReleaseReconciler) index(ctx context.Context) (releaseindex.Index, error) {
	if r.IndexURL == "" {
		return releaseindex.Index{}, fmt.Errorf("no release index address is configured (GENTIAN_RELEASE_FEED_URL)")
	}
	return releaseindex.Fetch(ctx, r.httpClient(), r.IndexURL)
}

func (r *ReleaseReconciler) httpClient() *http.Client {
	if r.HTTP != nil {
		return r.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (r *ReleaseReconciler) resolver() ReleaseResolver {
	if r.Resolver != nil {
		return r.Resolver
	}
	return &httpReleaseResolver{HTTP: r.httpClient()}
}

// resolve turns the spec into a plan, or says why not.
func (r *ReleaseReconciler) resolve(ctx context.Context, spec releaseSpec, idx releaseindex.Index, idxErr error) (*releasePlan, string, string) {
	if spec.Version != "" {
		if idxErr != nil {
			return nil, releasePending, fmt.Sprintf("the release index could not be read: %v", idxErr)
		}
		entry, ok := idx.Find(spec.Version)
		if !ok {
			return nil, releaseRefused, fmt.Sprintf("the release index does not list %s", spec.Version)
		}
		plan := &releasePlan{Revision: entry.Version, Image: strings.TrimPrefix(entry.Version, "v"), UI: map[string]string{}}
		for _, c := range uiComponents {
			if v := entry.UI[c.key]; v != "" {
				plan.UI[c.key] = v
			}
		}
		return plan, releaseApplied, fmt.Sprintf("release %s", entry.Version)
	}
	if spec.Track == releaseBranch {
		message := releaseBranch + " holds releases only and is not a branch a cluster follows: declare the version to run (kubectl gentian release set vX.Y.Z)"
		if newest, ok := idx.Newest(); idxErr == nil && ok {
			message += "; the newest is " + newest.Version
		}
		return nil, releaseRefused, message
	}
	repo, image, err := r.currentPins(ctx)
	if err != nil {
		return nil, releasePending, err.Error()
	}
	res := r.resolver()
	head, err := res.BranchHead(ctx, repo, spec.Track)
	if err != nil {
		return nil, releasePending, fmt.Sprintf("branch %s of %s could not be read: %v", spec.Track, repo, err)
	}
	tag := branchImageTag(spec.Track, head)
	ok, err := res.ImageExists(ctx, image+":"+tag)
	if err != nil {
		return nil, releasePending, fmt.Sprintf("the registry could not say whether %s:%s is published: %v", image, tag, err)
	}
	if !ok {
		return nil, releasePending, fmt.Sprintf("branch %s is at %s, whose build %s:%s is not published yet", spec.Track, head[:7], image, tag)
	}
	plan := &releasePlan{Revision: head, Image: tag, UI: map[string]string{}, Own: map[string]string{}}
	for _, c := range uiComponents {
		build, err := res.NewestBuild(ctx, defaultChartRegistry+"/"+c.chart)
		if err != nil {
			return nil, releasePending, fmt.Sprintf("the newest build of chart %s could not be read: %v", c.chart, err)
		}
		plan.UI[c.key] = build
	}
	for _, c := range ownComponents {
		build, err := res.NewestBuild(ctx, defaultChartRegistry+"/"+c.chart)
		if err != nil {
			return nil, releasePending, fmt.Sprintf("the newest build of chart %s could not be read: %v", c.chart, err)
		}
		plan.Own[c.key] = build
	}
	return plan, releaseApplied, fmt.Sprintf("branch %s at %s", spec.Track, head[:7])
}

// branchImageTag is the image tag CI publishes for a branch's commit:
// <branch>-<sha7>, the branch's slashes as dashes.
func branchImageTag(branch, sha string) string {
	short := sha
	if len(short) > 7 {
		short = short[:7]
	}
	return strings.ReplaceAll(branch, "/", "-") + "-" + short
}

// root reads the root Application; errNoRootApplication where there is none.
func (r *ReleaseReconciler) root(ctx context.Context) (*unstructured.Unstructured, error) {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(argoApplicationGVK)
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: argocdNamespace, Name: rootApplication}, app)
	if apierrors.IsNotFound(err) {
		return nil, errNoRootApplication
	}
	if err != nil {
		return nil, fmt.Errorf("the %s Application could not be read: %w", rootApplication, err)
	}
	return app, nil
}

// isBootstrapChart says whether a source of the root Application is the
// bootstrap chart's, and not the deployments repository it reads the claim
// from.
func isBootstrapChart(src map[string]any) bool {
	path, _, _ := unstructured.NestedString(src, "path")
	return path == bootstrapChartPath
}

// currentPins reads the root Application for the repository it follows and
// the operator image it names, so a track resolves against what the cluster
// was installed with rather than against constants alone.
func (r *ReleaseReconciler) currentPins(ctx context.Context) (repo, image string, err error) {
	repo, image = defaultGentianOSRepo, defaultOperatorImage
	app, err := r.root(ctx)
	if err != nil {
		return "", "", err
	}
	for _, src := range applicationSources(app) {
		if !isBootstrapChart(src) {
			continue
		}
		if u, _, _ := unstructured.NestedString(src, "repoURL"); u != "" {
			repo = u
		}
		if v, _, _ := unstructured.NestedString(src, "helm", "valuesObject", "operator", "image"); v != "" {
			image = v
		}
	}
	return repo, image, nil
}

var argoApplicationGVK = schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"}

// applicationSources is spec.sources, or spec.source as a list of one.
func applicationSources(app *unstructured.Unstructured) []map[string]any {
	if list, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found {
		var out []map[string]any
		for _, s := range list {
			if m, ok := s.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	}
	if m, found, _ := unstructured.NestedMap(app.Object, "spec", "source"); found {
		return []map[string]any{m}
	}
	return nil
}

func setApplicationSources(app *unstructured.Unstructured, sources []map[string]any) {
	if _, found, _ := unstructured.NestedSlice(app.Object, "spec", "sources"); found {
		list := make([]any, len(sources))
		for i := range sources {
			list[i] = sources[i]
		}
		_ = unstructured.SetNestedSlice(app.Object, list, "spec", "sources")
		return
	}
	if len(sources) == 1 {
		_ = unstructured.SetNestedMap(app.Object, sources[0], "spec", "source")
	}
}

// apply moves the root Application to the plan: the revision Argo CD
// renders the bootstrap chart at, and the values that name the release to
// the chart (gentianOsRevision, operator.tag and a chartVersion per
// component). The chart hands them on to its Applications, so nothing else
// is written. Says whether anything changed; errNoRootApplication where the
// cluster has no root Application.
func (r *ReleaseReconciler) apply(ctx context.Context, plan *releasePlan) (bool, error) {
	app, err := r.root(ctx)
	if err != nil {
		return false, err
	}
	before := app.DeepCopy()
	sources := applicationSources(app)
	touched := false
	for _, src := range sources {
		if !isBootstrapChart(src) {
			continue
		}
		touched = setIfDiffers(src, plan.Revision, "targetRevision") || touched
		touched = setIfDiffers(src, plan.Revision, "helm", "valuesObject", "gentianOsRevision") || touched
		touched = setIfDiffers(src, plan.Image, "helm", "valuesObject", "operator", "tag") || touched
		for key, version := range plan.UI {
			touched = setIfDiffers(src, version, "helm", "valuesObject", key, "chartVersion") || touched
		}
		for _, c := range ownComponents {
			if version := plan.Own[c.key]; version != "" {
				touched = setIfDiffers(src, version, "helm", "valuesObject", c.key, "chartVersion") || touched
			} else {
				touched = removeIfSet(src, "helm", "valuesObject", c.key, "chartVersion") || touched
			}
		}
	}
	if !touched {
		return false, nil
	}
	setApplicationSources(app, sources)
	if err := r.Client.Patch(ctx, app, client.MergeFrom(before)); err != nil {
		return false, fmt.Errorf("move Application %s to %s: %w", rootApplication, plan.Revision, err)
	}
	return true, nil
}

func setIfDiffers(m map[string]any, value string, fields ...string) bool {
	if cur, _, _ := unstructured.NestedString(m, fields...); cur == value {
		return false
	}
	_ = unstructured.SetNestedField(m, value, fields...)
	return true
}

// removeIfSet takes a value out, and with it the maps it leaves empty, so
// that the chart's default applies again.
func removeIfSet(m map[string]any, fields ...string) bool {
	if _, found, _ := unstructured.NestedFieldNoCopy(m, fields...); !found {
		return false
	}
	unstructured.RemoveNestedField(m, fields...)
	for n := len(fields) - 1; n > 0; n-- {
		parent, found, _ := unstructured.NestedMap(m, fields[:n]...)
		if !found || len(parent) > 0 {
			break
		}
		unstructured.RemoveNestedField(m, fields[:n]...)
	}
	return true
}

func (r *ReleaseReconciler) writeStatus(ctx context.Context, xr *unstructured.Unstructured, status map[string]any) error {
	// Replace the block whole: a field that no longer applies (pending, once
	// taken) must go, and a merge patch keeps what it is not told about.
	patch, _ := json.Marshal(map[string]any{"status": map[string]any{"release": nil}})
	if err := r.Client.Status().Patch(ctx, xr, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("write the release on %s: %w", xr.GetName(), err)
	}
	patch, _ = json.Marshal(map[string]any{"status": map[string]any{"release": status}})
	if err := r.Client.Status().Patch(ctx, xr, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("write the release on %s: %w", xr.GetName(), err)
	}
	return nil
}
