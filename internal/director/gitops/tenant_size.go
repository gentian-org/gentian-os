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

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// ErrInvalidTenantSize is a size the Tenant kind does not know.
var ErrInvalidTenantSize = errors.New("not a tenant size")

// TenantSizes is what spec.size may say, as the Tenant kind declares them.
var TenantSizes = []string{"small", "medium", "large"}

// SetTenantSize writes spec.size into the tenant's manifest: one commit, or
// "unchanged" where it says so already. The size names the block of each
// profile's spec.package.sizes the operator renders the tenant's components
// with; whether the tenant's quota admits what that block requests is the
// operator's to report (the Tenant's QuotaFits condition), not decided here.
//
// An empty size takes the line out, and the tenant follows the cluster's
// default again (the Cluster claim's tenantDefaults.size).
func (g *GitOps) SetTenantSize(ctx context.Context, tenant, size string, meta Meta) (Result, error) {
	if !gentianov1alpha1.ValidTenantName(tenant) {
		return Result{}, fmt.Errorf("%w: tenant %q", ErrInvalidName, tenant)
	}
	size = strings.ToLower(strings.TrimSpace(size))
	if size == "" {
		msg := fmt.Sprintf("feat(%s): size follows the cluster's default (via %s)", tenant, meta.actor())
		return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
			out, changed := dropSpecScalar(text, "size")
			if !changed {
				return text, "unchanged", false, nil
			}
			return out, "updated", true, nil
		})
	}
	known := false
	for _, s := range TenantSizes {
		if s == size {
			known = true
			break
		}
	}
	if !known {
		return Result{}, fmt.Errorf("%w: %q; one of %s", ErrInvalidTenantSize, size, strings.Join(TenantSizes, ", "))
	}
	msg := fmt.Sprintf("feat(%s): size %s (via %s)", tenant, size, meta.actor())
	return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
		out, changed, err := setKeyPath(text, "spec", []string{"size"}, scalarLeaf(size))
		if err != nil {
			return text, "", false, err
		}
		if !changed {
			return text, "unchanged", false, nil
		}
		return out, "updated", true, nil
	})
}

// dropSpecScalar takes a one-line key directly under spec out of a manifest,
// and says whether there was one.
func dropSpecScalar(text, key string) (string, bool) {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if strings.TrimRight(l, " ") != "spec:" || indentOf(l) != 0 {
			continue
		}
		at := findKeyLine(lines, i+1, blockEnd(lines, i+1, 0), 2, key)
		if at < 0 {
			return text, false
		}
		return strings.Join(replaceLines(lines, at, 1, nil), "\n"), true
	}
	return text, false
}
