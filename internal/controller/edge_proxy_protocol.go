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

	"sigs.k8s.io/controller-runtime/pkg/client"
)

// edgeProxyProtocolAnnotation marks the edge's Service when the load balancer
// in front of it passes the client's address with the PROXY protocol. The
// platform's entry in kernel/platforms.yaml sets it beside the load
// balancer's own annotation, so the two are switched together.
//
// Without it, a load balancer that opens its own connection to the node
// (OpenStack's Octavia) makes every visitor one address: the apps' brute-force
// protection and the perimeter's limits then count everyone together, and one
// caller guessing tokens locks out every other (#1997).
const edgeProxyProtocolAnnotation = "gentianos.io/proxy-protocol"

// edgeProxyProtocol reports whether the edge's Service says its load balancer
// sends the PROXY header.
func edgeProxyProtocol(ctx context.Context, c client.Client) bool {
	if c == nil {
		return false
	}
	svc, err := findKernelEdgeService(ctx, c)
	if err != nil {
		return false
	}
	return svc.Annotations[edgeProxyProtocolAnnotation] == "true"
}

// withEdgeProxyProtocol has a client policy of the edge read the PROXY
// header where the load balancer sends one, and on is false everywhere else.
//
// The header is optional, not required: a pod that calls one of the
// cluster's public names reaches Envoy without passing the load balancer
// (the cluster's DNS answers with Envoy's own address, and kube-proxy takes a
// connection to the balancer's address straight to Envoy), and carries none.
// Such a caller could also send a header of its own and name any address.
// That fools only what goes by address (limits, brute-force protection,
// logs), never sign-in or an approval; a caller from outside cannot, as the
// load balancer's header comes first.
//
// The policy is written without the setting when on is false, so switching
// it off takes it out again.
func withEdgeProxyProtocol(spec map[string]interface{}, on bool) map[string]interface{} {
	if on {
		spec["proxyProtocol"] = map[string]interface{}{"optional": true}
	} else {
		delete(spec, "proxyProtocol")
	}
	return spec
}
