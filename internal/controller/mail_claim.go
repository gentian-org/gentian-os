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
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Where the cluster's role addresses go: abuse@ and postmaster@ of every
// hosted domain (spec.mail.adminContact) and other addresses forwarded off
// the cluster (spec.mail.aliases, "address=target"). Both are cluster
// settings, on the Cluster claim, set through the director like the others.
//
// A cluster may still carry them in the operator's chart values
// (mailAdminContact, mailAliases: MAIL_ADMIN_CONTACT and MAIL_ALIASES), where
// they lived before. Those are read as well, so nothing stops being
// delivered while they are moved: the claim's contact, where it names one,
// replaces the chart's, and the claim's aliases come first, so the claim's
// target wins for an address both name (parseMailAliases keeps the first).

// claimMail is spec.mail.adminContact and spec.mail.aliases of the claim.
func claimMail(u *unstructured.Unstructured) (contact string, aliases []string) {
	contact, _, _ = unstructured.NestedString(u.Object, "spec", "mail", "adminContact")
	aliases, _, _ = unstructured.NestedStringSlice(u.Object, "spec", "mail", "aliases")
	return strings.TrimSpace(contact), aliases
}

// readClaimMail reads them off the cluster's claim; none without one.
func readClaimMail(ctx context.Context, c client.Reader) (string, []string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{
		Group: clusterClaimGVK.Group, Version: clusterClaimGVK.Version, Kind: clusterClaimGVK.Kind + "List",
	})
	if err := c.List(ctx, list, client.InNamespace(clusterConfigNamespace)); err != nil {
		if meta.IsNoMatchError(err) {
			return "", nil, nil
		}
		return "", nil, err
	}
	sort.Slice(list.Items, func(a, b int) bool { return list.Items[a].GetName() < list.Items[b].GetName() })
	for i := range list.Items {
		contact, aliases := claimMail(&list.Items[i])
		return contact, aliases, nil
	}
	return "", nil, nil
}

// mailRouting is the contact and the aliases (as parseMailAliases reads
// them) the mail maps are written from: the claim's, then the chart's for
// the addresses the claim does not name.
func (r *TenantReconciler) mailRouting(ctx context.Context) (contact, aliases string, err error) {
	claimContact, claimAliases, err := readClaimMail(ctx, r.Client)
	if err != nil {
		return "", "", err
	}
	contact = r.MailAdminContact
	if claimContact != "" {
		contact = claimContact
	}
	// An address the claim forwards is the claim's: the chart's entries for
	// it are left out, since an address given twice is delivered to both
	// targets and the chart's would otherwise be added to the claim's.
	all := append([]string{}, claimAliases...)
	claimed := map[string]bool{}
	for _, entry := range strings.Split(strings.Join(claimAliases, ","), ",") {
		if address, _, ok := strings.Cut(entry, "="); ok {
			claimed[strings.ToLower(strings.TrimSpace(address))] = true
		}
	}
	for _, entry := range strings.Split(r.MailAliases, ",") {
		address, _, _ := strings.Cut(entry, "=")
		if strings.TrimSpace(entry) != "" && !claimed[strings.ToLower(strings.TrimSpace(address))] {
			all = append(all, entry)
		}
	}
	return contact, strings.Join(all, ","), nil
}
