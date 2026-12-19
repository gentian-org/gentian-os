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
	"strings"

	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/branding"
)

// BrandingFile is the cluster's Branding, among its other declarations.
const BrandingFile = "branding.yaml"

// ErrInvalidBranding is a brand the pages could not show.
var ErrInvalidBranding = errors.New("invalid branding")

// ClusterBranding reads the cluster's brand; false when it sets none and the
// pages show the platform's own.
func (g *GitOps) ClusterBranding(ctx context.Context) (*gentianov1alpha1.BrandingSpec, bool, error) {
	var doc gentianov1alpha1.Branding
	found, err := g.readClaimsFile(ctx, BrandingFile, &doc)
	if err != nil || !found {
		return nil, found, err
	}
	return &doc.Spec, true, nil
}

// SetClusterBranding commits the cluster's brand. It is rendered first, the
// way the operator will render it, so a brand the pages could not show is
// refused here rather than reported on a status nobody is reading.
//
// The background is kept as the cluster has it, whatever spec says: it names
// an image stored before it is committed, which only SetClusterBackground
// does, so a console that edits the colors cannot drop it or name an image
// that is not there.
func (g *GitOps) SetClusterBranding(ctx context.Context, spec gentianov1alpha1.BrandingSpec, meta Meta) (Result, error) {
	current, _, err := g.ClusterBranding(ctx)
	if err != nil {
		return Result{}, err
	}
	spec.Identity.Background = nil
	if current != nil {
		spec.Identity.Background = current.Identity.Background
	}
	return g.commitBranding(ctx, spec, "Set the cluster's branding", meta)
}

// SetClusterBackground commits the brand with bg as its default desktop
// background, nil for none, and the rest as the cluster has it. bg names an
// image already stored.
func (g *GitOps) SetClusterBackground(ctx context.Context, bg *gentianov1alpha1.BrandBackground, meta Meta) (Result, error) {
	current, _, err := g.ClusterBranding(ctx)
	if err != nil {
		return Result{}, err
	}
	spec := gentianov1alpha1.BrandingSpec{}
	if current != nil {
		spec = *current
	}
	spec.Identity.Background = bg
	message := "Set the cluster's default desktop background"
	if bg == nil {
		message = "Remove the cluster's default desktop background"
	}
	return g.commitBranding(ctx, spec, message, meta)
}

func (g *GitOps) commitBranding(ctx context.Context, spec gentianov1alpha1.BrandingSpec, message string, meta Meta) (Result, error) {
	if _, err := branding.Render(&spec); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalidBranding, err)
	}
	doc := gentianov1alpha1.Branding{Spec: spec}
	doc.APIVersion = gentianov1alpha1.GroupVersion.String()
	doc.Kind = "Branding"
	doc.Name = gentianov1alpha1.BrandingName
	body, err := yaml.Marshal(doc)
	if err != nil {
		return Result{}, err
	}
	header := "# Managed by the director: the brand every page on this cluster shows,\n" +
		"# set by whoever the commit names. tokens is a W3C design-token document.\n"
	return g.writeClaimsFile(ctx, BrandingFile, header+stripEmptyStatus(string(body)), message, meta)
}

// stripEmptyStatus drops the status and creationTimestamp a marshaled
// object carries, which belong to the cluster and not to git.
func stripEmptyStatus(text string) string {
	var out strings.Builder
	inStatus := false
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		switch {
		case line == "status: {}" || line == "  creationTimestamp: null":
			continue
		case line == "status:":
			inStatus = true
			continue
		case inStatus && strings.HasPrefix(line, " "):
			continue
		}
		inStatus = false
		out.WriteString(line + "\n")
	}
	return out.String()
}
