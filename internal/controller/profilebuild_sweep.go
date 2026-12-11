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
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/layout"
)

// ProfileBuildSweep deletes the ProfileBuilds nothing runs any more.
//
// The director takes a build's file out of the catalog directory once no
// tenant pins it and it is not its profile's current build
// (gitops.unusedBuilds). The Application that applies the directory does not
// prune, so the object stays, and Argo CD lists it as requiring pruning.
// Such a build is deleted here, unless a tenant or a component still names
// its digest: as the pin of an app or an add-on, or as the build an instance
// runs or is moving to. One Argo CD still lists as declared is never
// deleted, and nothing is deleted while Argo CD's Application for the
// catalog cannot be read.
type ProfileBuildSweep struct {
	Client client.Client
	// Reader reads Argo CD's Applications. The operator does not cache
	// them; the sweep reads them a few times an hour.
	Reader client.Reader
	// Interval is the time between two passes; zero is profileBuildSweepTick.
	Interval time.Duration
}

const profileBuildSweepTick = 10 * time.Minute

// +kubebuilder:rbac:groups=gentianos.io,resources=profilebuilds,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=gentianos.io,resources=tenants;components,verbs=get;list;watch
// +kubebuilder:rbac:groups=argoproj.io,resources=applications,verbs=get;list

// catalogueApplicationPrefix is what the name of the Argo CD Application
// that applies the catalog directory begins with
// (kernel/appsets/raw/11b-catalogue.yaml).
const catalogueApplicationPrefix = "gentian-catalogue-"

// NeedLeaderElection implements manager.LeaderElectionRunnable: one
// operator deletes.
func (s *ProfileBuildSweep) NeedLeaderElection() bool { return true }

// Start runs a pass now and then every interval, until the manager stops.
func (s *ProfileBuildSweep) Start(ctx context.Context) error {
	every := s.Interval
	if every <= 0 {
		every = profileBuildSweepTick
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if _, err := s.Pass(ctx); err != nil {
			log.FromContext(ctx).Error(err, "profile build sweep")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// Pass deletes what is due and answers the names it deleted.
func (s *ProfileBuildSweep) Pass(ctx context.Context) ([]string, error) {
	prunable, err := s.prunable(ctx)
	if err != nil || len(prunable) == 0 {
		return nil, err
	}
	used, err := s.usedDigests(ctx)
	if err != nil {
		return nil, err
	}
	builds := &gentianov1alpha1.ProfileBuildList{}
	if err := s.Client.List(ctx, builds, client.InNamespace(catalogueNamespace())); err != nil {
		return nil, err
	}
	var deleted []string
	for i := range builds.Items {
		b := &builds.Items[i]
		if !prunable[b.Name] || used[b.Spec.Digest] || !b.DeletionTimestamp.IsZero() {
			continue
		}
		err := s.Client.Delete(ctx, b, client.Preconditions{UID: &b.UID, ResourceVersion: &b.ResourceVersion})
		if client.IgnoreNotFound(err) != nil {
			return deleted, err
		}
		deleted = append(deleted, b.Name)
	}
	if len(deleted) > 0 {
		log.FromContext(ctx).Info("deleted the ProfileBuilds no tenant runs and the catalog no longer declares",
			"count", len(deleted))
	}
	return deleted, nil
}

// prunable is the ProfileBuilds Argo CD lists as requiring pruning and as
// nothing else: a name one catalog Application still declares stays.
func (s *ProfileBuildSweep) prunable(ctx context.Context) (map[string]bool, error) {
	apps := &unstructured.UnstructuredList{}
	apps.SetGroupVersionKind(argoApplicationGVK.GroupVersion().WithKind("ApplicationList"))
	if err := s.Reader.List(ctx, apps, client.InNamespace(layout.Namespace(layout.GitOps))); err != nil {
		return nil, err
	}
	prunable, declared := map[string]bool{}, map[string]bool{}
	for i := range apps.Items {
		app := &apps.Items[i]
		if !strings.HasPrefix(app.GetName(), catalogueApplicationPrefix) {
			continue
		}
		resources, _, _ := unstructured.NestedSlice(app.Object, "status", "resources")
		for _, raw := range resources {
			r, _ := raw.(map[string]any)
			if r["group"] != gentianov1alpha1.GroupVersion.Group || r["kind"] != "ProfileBuild" {
				continue
			}
			if ns, _ := r["namespace"].(string); ns != catalogueNamespace() {
				continue
			}
			name, _ := r["name"].(string)
			if r["requiresPruning"] == true {
				prunable[name] = true
			} else {
				declared[name] = true
			}
		}
	}
	for name := range declared {
		delete(prunable, name)
	}
	return prunable, nil
}

// usedDigests is every build a tenant pins or a component pins, runs or is
// moving to.
func (s *ProfileBuildSweep) usedDigests(ctx context.Context) (map[string]bool, error) {
	used := map[string]bool{}
	add := func(digest string) {
		if digest != "" {
			used[digest] = true
		}
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := s.Client.List(ctx, tenants); err != nil {
		return nil, err
	}
	for i := range tenants.Items {
		for _, app := range tenants.Items[i].Spec.Apps {
			add(app.Digest)
			for _, pin := range app.AddonPins {
				add(pin.Digest)
			}
		}
	}
	components := &gentianov1alpha1.ComponentList{}
	if err := s.Client.List(ctx, components); err != nil {
		return nil, err
	}
	for i := range components.Items {
		c := &components.Items[i]
		add(c.Spec.ProfileRef.Digest)
		for _, pin := range c.Spec.AddonPins {
			add(pin.Digest)
		}
		if c.Status.Rollout != nil {
			add(c.Status.Rollout.Digest)
			add(c.Status.Rollout.Target)
		}
	}
	return used, nil
}
