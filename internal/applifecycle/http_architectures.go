/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"errors"
	"net/http"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ArchitecturesPath is where the operator answers which CPU architectures
// the cluster's nodes have.
const ArchitecturesPath = "/v1/architectures"

// ArchitecturesAnswer is the answer: the architectures of the nodes, each
// once, sorted (amd64, arm64).
type ArchitecturesAnswer struct {
	Architectures []string `json:"architectures"`
}

// registerArchitectureRoutes registers the one read of the nodes'
// architectures.
//
// The director asks it before an install, so that an app with no build for
// one of them is refused instead of pulling an image the node cannot run. It
// is answered here because the operator already reads nodes; the director
// holds no cluster credential to read them.
func (h *HTTPServer) registerArchitectureRoutes(mux router) {
	mux.Read("GET "+ArchitecturesPath, h.handleArchitectures)
}

func (h *HTTPServer) handleArchitectures(w http.ResponseWriter, r *http.Request) {
	if h.Architectures == nil {
		writeErr(w, http.StatusServiceUnavailable, errors.New("this operator does not read nodes"))
		return
	}
	archs, err := h.Architectures(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, ArchitecturesAnswer{Architectures: archs})
}

// NodeArchitectures lists the architectures of the cluster's nodes, as the
// kubelet of each reports it (status.nodeInfo.architecture), each once and
// sorted. A cluster with no node reporting one answers none.
func NodeArchitectures(reader client.Reader) func(ctx context.Context) ([]string, error) {
	return func(ctx context.Context) ([]string, error) {
		var nodes corev1.NodeList
		if err := reader.List(ctx, &nodes); err != nil {
			return nil, err
		}
		return architecturesOf(nodes.Items), nil
	}
}

func architecturesOf(nodes []corev1.Node) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, n := range nodes {
		a := n.Status.NodeInfo.Architecture
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, a)
	}
	sort.Strings(out)
	return out
}
