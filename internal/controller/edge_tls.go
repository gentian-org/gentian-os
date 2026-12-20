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
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
)

// How a client and the edge agree on the keys of a TLS session.
//
// The groups are offered in this order, and the first one the client has as
// well is taken. X25519MLKEM768 is the hybrid of X25519 and ML-KEM-768
// (FIPS 203): the session's keys hold for as long as either of the two does.
// The two after it are the proxy's own defaults, kept so that a client
// without the hybrid connects as before.
//
// Envoy Gateway takes one client policy per listener, and a listener's own
// policy stands in place of its Gateway's, not beside it. So the groups are
// in the policy of every Gateway that terminates TLS (edgeTLSGateways) and
// in every listener policy as well (wildcardListenerClientTrafficPolicySpec).
var edgeKeyExchangeGroups = []string{"X25519MLKEM768", "X25519", "P-256"}

// edgeTLSGateways are the Gateways that terminate TLS: the two of the edge
// and the inside one. The outgoing Gateways pass TLS through and agree on
// nothing themselves.
var edgeTLSGateways = []string{AuthenticatedGatewayName, PerimeterGatewayName, InsideGatewayName}

// edgeTLSSettings is the tls block of a client policy, with whatever the
// policy sets beside the groups in extra.
func edgeTLSSettings(extra map[string]interface{}) map[string]interface{} {
	groups := make([]interface{}, len(edgeKeyExchangeGroups))
	for i, g := range edgeKeyExchangeGroups {
		groups[i] = g
	}
	tls := map[string]interface{}{"ecdhCurves": groups}
	for k, v := range extra {
		tls[k] = v
	}
	return tls
}

func gatewayClientTrafficPolicyName(gateway string) string {
	return kernelClientTrafficPolicyName("gateway-" + gateway)
}

// gatewayClientTrafficPolicySpec is the client policy of a whole Gateway:
// what every listener without a policy of its own takes. proxyProtocol is
// whether the load balancer in front of the edge sends the PROXY header
// (edge_proxy_protocol.go); only the two Gateways behind it read one.
func gatewayClientTrafficPolicySpec(gateway string, proxyProtocol bool) map[string]interface{} {
	spec := map[string]interface{}{
		"targetRefs": []interface{}{
			map[string]interface{}{
				"group": gatewayv1.GroupName,
				"kind":  "Gateway",
				"name":  gateway,
			},
		},
		"tls": edgeTLSSettings(nil),
	}
	behindTheBalancer := gateway == AuthenticatedGatewayName || gateway == PerimeterGatewayName
	return withEdgeProxyProtocol(spec, proxyProtocol && behindTheBalancer)
}

// ensureGatewayClientTrafficPolicies writes the client policy of each Gateway
// that terminates TLS and stands, and returns the names it wrote. A Gateway
// that does not stand (the inside one, while no inside entry is approved)
// gets none: a policy without its target only reports that it has none.
func (r *GatewayPlatformReconciler) ensureGatewayClientTrafficPolicies(ctx context.Context) ([]string, error) {
	var written []string
	proxyProtocol := edgeProxyProtocol(ctx, r.Client)
	for _, gateway := range edgeTLSGateways {
		gw := &gatewayv1.Gateway{}
		err := r.Get(ctx, types.NamespacedName{Namespace: servicesNamespace, Name: gateway}, gw)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read Gateway %s: %w", gateway, err)
		}
		desired := &unstructured.Unstructured{}
		desired.SetGroupVersionKind(clientTrafficPolicyGVK)
		desired.SetName(gatewayClientTrafficPolicyName(gateway))
		desired.SetNamespace(servicesNamespace)
		desired.SetLabels(map[string]string{
			managedByLabel:        managedByValue,
			gatewayComponentLabel: gatewayComponentKernel,
		})
		if err := unstructured.SetNestedField(desired.Object, gatewayClientTrafficPolicySpec(gateway, proxyProtocol), "spec"); err != nil {
			return nil, err
		}
		if err := ensureSpec(ctx, r.Client, desired); err != nil {
			return nil, fmt.Errorf("ensure the client policy of Gateway %s: %w", gateway, err)
		}
		written = append(written, desired.GetName())
	}
	return written, nil
}
