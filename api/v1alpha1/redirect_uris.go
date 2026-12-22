/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package v1alpha1

import "regexp"

// MaxApprovedRedirectURIs is how many further redirect addresses one
// approval of a token entry may carry.
const MaxApprovedRedirectURIs = 8

// approvedRedirectURI is the schema's pattern for a further redirect address
// (TenantExposure.ClientRedirectURIs): https, a host, an exact path. No
// query, no fragment, no wildcard, and no loopback address: a program on a
// person's own computer is one a profile names.
var approvedRedirectURI = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?/[A-Za-z0-9._~:/-]*$`)

// ValidApprovedRedirectURI reports an address an approval may record.
func ValidApprovedRedirectURI(uri string) bool {
	return len(uri) <= 200 && approvedRedirectURI.MatchString(uri)
}
