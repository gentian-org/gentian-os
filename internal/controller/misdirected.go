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

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// The authenticated Gateway's wildcard listeners offer HTTP/2, and that is
// what this file pays for.
//
// A browser holding an HTTP/2 connection reuses it for any other host the
// connection's certificate names at the same address. A wildcard listener's
// certificate names the hosts the perimeter publishes under it as well: a
// tenant's published host is on the tenant's wildcard certificate, and
// id.<kernel> on the cluster's. A request for one of those, sent over a
// connection opened for a host behind sign-in, arrives on the wildcard
// listener, where the published host has no route.
//
// The answer to that request is 421 Misdirected Request, which tells the
// browser to repeat it on a connection of its own; that connection names the
// published host and reaches the perimeter's listener. Without the answer
// Envoy says 404, at random from where a visitor stands: only a browser that
// has a host behind sign-in open is affected.
//
// The perimeter's listeners keep HTTP/1.1, which Envoy Gateway falls back to
// for listeners whose certificates overlap. Nothing is reused from a
// connection to one of them, so nothing behind sign-in is ever asked for on
// a listener without a session.
const (
	// misdirectedFilterName is the Envoy Gateway HTTPRouteFilter every
	// misdirected route answers with.
	misdirectedFilterName  = "misdirected-request"
	misdirectedRoutePrefix = "misdirected-"
	misdirectedBody        = "This host is not served on this connection.\n"
)

// wildcardListenerClientTrafficPolicySpec is the client policy of a wildcard
// listener of the authenticated Gateway: HTTP/2 offered by name, since Envoy
// Gateway offers HTTP/1.1 alone on a listener whose certificate another
// listener's overlaps unless a policy says otherwise, the key exchange groups
// of the edge (edge_tls.go), which the listener would otherwise not take from
// its Gateway's policy, and escaped slashes passed through where an app on
// the cluster needs them.
func wildcardListenerClientTrafficPolicySpec(keepEscapedSlashes bool) map[string]interface{} {
	spec := map[string]interface{}{
		"tls": edgeTLSSettings(map[string]interface{}{
			"alpnProtocols": []interface{}{"h2", "http/1.1"},
		}),
	}
	if keepEscapedSlashes {
		for k, v := range escapedSlashesKeepUnchangedClientTrafficPolicySpec() {
			spec[k] = v
		}
	}
	return spec
}

// misdirectedFilterSpec is the answer to a request for a published host that
// arrived on a wildcard listener.
func misdirectedFilterSpec() map[string]interface{} {
	return map[string]interface{}{
		"directResponse": map[string]interface{}{
			"statusCode":  int64(421),
			"contentType": "text/plain; charset=utf-8",
			"body":        map[string]interface{}{"type": "Inline", "inline": misdirectedBody},
			"header": map[string]interface{}{"set": []interface{}{
				map[string]interface{}{"name": "Cache-Control", "value": "no-store"},
			}},
		},
	}
}

func ensureMisdirectedFilter(ctx context.Context, c client.Client) error {
	f := &unstructured.Unstructured{}
	f.SetGroupVersionKind(httpRouteFilterGVK)
	f.SetName(misdirectedFilterName)
	f.SetNamespace(servicesNamespace)
	f.SetLabels(map[string]string{
		managedByLabel:        managedByValue,
		gatewayComponentLabel: gatewayComponentKernel,
	})
	if err := unstructured.SetNestedField(f.Object, misdirectedFilterSpec(), "spec"); err != nil {
		return err
	}
	return ensureSpec(ctx, c, f)
}

// perimeterHTTPSHosts are the hosts the perimeter Gateway has a listener of
// their own for.
func perimeterHTTPSHosts(perimeter *gatewayv1.Gateway) []string {
	var hosts []string
	for i := range perimeter.Spec.Listeners {
		l := &perimeter.Spec.Listeners[i]
		if l.Protocol != gatewayv1.HTTPSProtocolType || l.Hostname == nil || *l.Hostname == "" {
			continue
		}
		hosts = append(hosts, string(*l.Hostname))
	}
	sort.Strings(hosts)
	return hosts
}

// misdirectedListener is the wildcard listener of the authenticated Gateway
// whose certificate names host, or "" when none does: a tenant's, for a host
// one label under a domain with a listener of its own, and the catch-all, for
// the cluster's domain and a host one label under it. tenantDomains and
// tenantNames are zonedTenantDomains' answer.
func misdirectedListener(host, kernelDomain string, tenantDomains, tenantNames []string) string {
	for i, domain := range tenantDomains {
		if host != domain && directlyUnder(host, domain) {
			return tenantGatewayListenerName(tenantNames[i])
		}
	}
	if directlyUnder(host, kernelDomain) {
		return wildcardListenerName
	}
	return ""
}

// misdirectedRouteSpecs are the routes that answer 421 for the perimeter's
// hosts on the wildcard listeners whose certificates name them. A host that
// has a route on that listener already is left to it.
func misdirectedRouteSpecs(perimeterHosts []string, kernelDomain string, tenantDomains, tenantNames []string, routed []kernelHTTPRouteSpec) []kernelHTTPRouteSpec {
	taken := map[[2]string]struct{}{}
	for i := range routed {
		if routed[i].gateway == "" || routed[i].gateway == AuthenticatedGatewayName {
			taken[[2]string{routed[i].sectionName, routed[i].host}] = struct{}{}
		}
	}
	var specs []kernelHTTPRouteSpec
	for _, host := range perimeterHosts {
		listener := misdirectedListener(host, kernelDomain, tenantDomains, tenantNames)
		if listener == "" {
			continue
		}
		if _, has := taken[[2]string{listener, host}]; has {
			continue
		}
		specs = append(specs, kernelHTTPRouteSpec{
			name:        hostListenerName(misdirectedRoutePrefix, host),
			host:        host,
			sectionName: listener,
			rules: []gatewayv1.HTTPRouteRule{{
				Filters: []gatewayv1.HTTPRouteFilter{{
					Type: gatewayv1.HTTPRouteFilterExtensionRef,
					ExtensionRef: &gatewayv1.LocalObjectReference{
						Group: gatewayv1.Group(httpRouteFilterGVK.Group),
						Kind:  gatewayv1.Kind(httpRouteFilterGVK.Kind),
						Name:  misdirectedFilterName,
					},
				}},
			}},
		})
	}
	return specs
}
