/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/director/lifecycle"
	"github.com/gentian-org/gentian-os/internal/guard"
)

// An app whose images have no build for a node's architecture installs and
// then never starts: the node cannot pull an image it can run ("no match for
// platform in manifest"). So the director asks the operator which
// architectures the nodes have and refuses a build whose catalog entry does
// not cover them all.
//
// What a build covers is its index entry's architectures, which the catalog's
// publisher read from the images' manifests. An entry that does not say is
// unknown and is installed, as everything was before; so is every build when
// the operator or the index cannot be asked. This check keeps a cluster from a
// failure it would otherwise only see later; it is not what keeps anything
// safe, so not knowing does not refuse.

// clusterArchitectures asks the operator for the architectures of the
// cluster's nodes.
func (s *Server) clusterArchitectures(ctx context.Context) ([]string, error) {
	if s.cfg.Lifecycle == nil {
		return nil, errors.New("no operator to ask")
	}
	status, body, err := s.cfg.Lifecycle.Get(ctx, applifecycle.ArchitecturesPath, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("the operator answered %d: %s", status, lifecycle.ErrorMessage(body))
	}
	var answer applifecycle.ArchitecturesAnswer
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, fmt.Errorf("the operator's architectures do not parse: %w", err)
	}
	return answer.Architectures, nil
}

// missingArchitectures are the architectures of the cluster that a build
// has none for, in the cluster's order. None when the build does not say
// (unknown) or the cluster's are not known.
func missingArchitectures(built, cluster []string) []string {
	if len(built) == 0 || len(cluster) == 0 {
		return nil
	}
	has := map[string]bool{}
	for _, a := range built {
		has[a] = true
	}
	var missing []string
	for _, a := range cluster {
		if !has[a] {
			missing = append(missing, a)
		}
	}
	return missing
}

// indexEntry is the entry of a source's index for a profile at a digest, or
// for the profile at all when no digest is given. ok is false when the index
// cannot be read or does not list it.
func (s *Server) indexEntry(ctx context.Context, source catalogue.Source, name, digest string) (catalogue.IndexEntry, bool) {
	if s.cfg.Catalogue == nil {
		return catalogue.IndexEntry{}, false
	}
	listing, err := s.cfg.Catalogue.Index(ctx, source)
	if err != nil {
		return catalogue.IndexEntry{}, false
	}
	for _, e := range append(append(append([]catalogue.IndexEntry{}, listing.Entries...), listing.StoreOnly...), listing.Placed...) {
		if e.Name != name {
			continue
		}
		// The current build, or one its source keeps as a step.
		for _, b := range e.Builds() {
			if digest == "" || b.Digest == digest {
				return b, true
			}
		}
	}
	return catalogue.IndexEntry{}, false
}

// unbuiltFor says why a build cannot run on this cluster's nodes, or "" when
// it can or nobody can tell.
func (s *Server) unbuiltFor(ctx context.Context, source catalogue.Source, name, digest string) string {
	// The nodes first: without them there is nothing to hold a build to,
	// and the index is not read for nothing.
	cluster, err := s.clusterArchitectures(ctx)
	if err != nil {
		s.cfg.Log.WarnContext(ctx, "the nodes' architectures could not be asked; the install is not held to them",
			"request_id", guard.ID(ctx), "profile", name, "error", err.Error())
		return ""
	}
	if len(cluster) == 0 {
		return ""
	}
	entry, ok := s.indexEntry(ctx, source, name, digest)
	if !ok || len(entry.Architectures) == 0 {
		return ""
	}
	missing := missingArchitectures(entry.Architectures, cluster)
	if len(missing) == 0 {
		return ""
	}
	return fmt.Sprintf("has no build for %s: it is built for %s, and this cluster's nodes are %s",
		strings.Join(missing, ", "), strings.Join(entry.Architectures, ", "), strings.Join(cluster, ", "))
}

// refusedByArchitecture refuses a build that has no image for one of the
// nodes' architectures, and reports that it did. Asked beside the floor,
// after the fetch and before anything is written.
func (s *Server) refusedByArchitecture(w http.ResponseWriter, r *http.Request, source catalogue.Source, name, digest, what string) bool {
	why := s.unbuiltFor(r.Context(), source, name, digest)
	if why == "" {
		return false
	}
	s.fail(w, r, http.StatusUnprocessableEntity, what+" "+why+". Nothing was installed")
	return true
}
