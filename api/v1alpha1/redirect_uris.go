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

import (
	"regexp"
	"strings"
)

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

// tenantDomainPlaceholder stands for the tenant's domain in an address a
// profile declares.
const tenantDomainPlaceholder = "${TENANT_DOMAIN}"

// RedirectURIsAt are the addresses a token entry's profile declares
// (ExposureSpec.ClientRedirectURIs) in a tenant of this domain: each with the
// tenant's domain in place of the placeholder. The operator registers these
// and the director shows them, so that what is approved is what the realm
// accepts. An address that needs the domain is left out while there is none.
func RedirectURIsAt(declared []string, domain string) []string {
	out := make([]string, 0, len(declared))
	for _, uri := range declared {
		if domain == "" && strings.Contains(uri, tenantDomainPlaceholder) {
			continue
		}
		out = append(out, strings.ReplaceAll(uri, tenantDomainPlaceholder, domain))
	}
	return out
}
