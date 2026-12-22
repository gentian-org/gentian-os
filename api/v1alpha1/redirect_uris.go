/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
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
