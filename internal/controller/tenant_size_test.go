/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"testing"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A tenant's components are rendered at its own size, at the cluster's
// default for tenants when it names none, and at small on a cluster whose
// claim was composed before it stated a default.
func TestATenantsSizeIsItsOwnThenTheClustersThenSmall(t *testing.T) {
	sized := &gentianov1alpha1.Tenant{Spec: gentianov1alpha1.TenantSpec{Size: "large"}}
	unsized := &gentianov1alpha1.Tenant{}
	for _, c := range []struct {
		name   string
		tenant *gentianov1alpha1.Tenant
		config map[string]string
		want   string
	}{
		{"its own, over the cluster's", sized, map[string]string{tenantSizeKey: "medium"}, "large"},
		{"the cluster's default", unsized, map[string]string{tenantSizeKey: "medium"}, "medium"},
		{"a cluster that states none", unsized, map[string]string{}, "small"},
		{"no tenant at hand", nil, nil, "small"},
	} {
		if got := tenantSize(c.tenant, c.config); got != c.want {
			t.Errorf("%s: size %q, want %q", c.name, got, c.want)
		}
	}
}
