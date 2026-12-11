/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
)

// A tenant's trust in its own builds (Tenant spec.builds).
//
// An action at trustTier workspace-built runs once its image is found
// signed with the key the tenant trusts, in the repository the tenant names
// with it. A trusted key lets whatever it signs run as the tenant's actions,
// so trusting one takes two answers: the tenant's administrator proposes the
// key and the repository, and the tenant's perimeter approver approves
// exactly that key, by its fingerprint. Until then it is proposed and trusted
// for nothing, and a key trusted before stays trusted. Removing trust takes
// the administrator alone: trusting less needs nobody's approval.

// TenantBuildKey is a key, the repository it is held to, and the key's
// fingerprint, as the director answers it.
type TenantBuildKey struct {
	Repository  string `json:"repository"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint,omitempty"`
}

// TenantBuilds is a tenant's spec.builds.
type TenantBuilds struct {
	Trusted  *TenantBuildKey `json:"trusted,omitempty"`
	Proposed *TenantBuildKey `json:"proposed,omitempty"`
}

// Errors of changing a tenant's build key.
var (
	// ErrBuildKeyInvalid is a key that is not one public key.
	ErrBuildKeyInvalid = errors.New("not a public key a build can be checked with")
	// ErrBuildKeyNotProposed is an approval with nothing proposed.
	ErrBuildKeyNotProposed = errors.New("no build key is proposed")
	// ErrBuildKeyChanged is an approval of a key other than the one
	// proposed now.
	ErrBuildKeyChanged = errors.New("the proposed build key is not the one approved")
)

// parseTenantBuilds reads spec.builds from a tenant manifest's text, with
// each key's fingerprint. A key that does not parse is answered without one.
func parseTenantBuilds(text string) (TenantBuilds, error) {
	var doc struct {
		Spec struct {
			Builds *TenantBuilds `json:"builds"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return TenantBuilds{}, fmt.Errorf("parse tenant manifest: %w", err)
	}
	if doc.Spec.Builds == nil {
		return TenantBuilds{}, nil
	}
	out := *doc.Spec.Builds
	for _, k := range []*TenantBuildKey{out.Trusted, out.Proposed} {
		if k != nil {
			k.Fingerprint = ""
			if _, fingerprint, err := catalogue.ParsePublicKey(k.PublicKey); err == nil {
				k.Fingerprint = fingerprint
			}
		}
	}
	return out, nil
}

// TenantBuilds reads one tenant's build keys.
func (g *GitOps) TenantBuilds(ctx context.Context, tenant string) (TenantBuilds, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	file, err := g.tenantFileRead(ctx, tenant)
	if err != nil {
		return TenantBuilds{}, err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return TenantBuilds{}, err
	}
	return parseTenantBuilds(string(raw))
}

// ProposeTenantBuildKey proposes a key for the tenant's builds, and the
// repository they come from: an OCI repository the tenant declared. It
// replaces whatever was proposed before and trusts nothing yet.
func (g *GitOps) ProposeTenantBuildKey(ctx context.Context, tenant, repository, publicKey string, meta Meta) (Result, error) {
	_, fingerprint, err := catalogue.ParsePublicKey(publicKey)
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrBuildKeyInvalid, err)
	}
	if _, err := g.RegistryRepository(ctx, tenant, repository); err != nil {
		return Result{}, err
	}
	key := &TenantBuildKey{Repository: repository, PublicKey: strings.TrimSpace(publicKey) + "\n", Fingerprint: fingerprint}
	msg := fmt.Sprintf("feat(%s): propose the build key %s for %s (via %s)", tenant, shortFingerprint(fingerprint), repository, meta.actor())
	return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
		have, err := parseTenantBuilds(text)
		if err != nil {
			return text, "", false, err
		}
		if have.Proposed != nil && sameBuildKey(have.Proposed, key) {
			return text, "unchanged", false, nil
		}
		have.Proposed = key
		out, err := setTenantBuilds(text, have)
		if err != nil {
			return text, "", false, err
		}
		return out, "proposed", true, nil
	})
}

// ApproveTenantBuildKey trusts the proposed key, if it is the one with
// fingerprint: what the approver saw is what becomes trusted.
func (g *GitOps) ApproveTenantBuildKey(ctx context.Context, tenant, fingerprint string, meta Meta) (Result, error) {
	msg := fmt.Sprintf("feat(%s): trust the build key %s (via %s)", tenant, shortFingerprint(fingerprint), meta.actor())
	return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
		have, err := parseTenantBuilds(text)
		if err != nil {
			return text, "", false, err
		}
		if have.Proposed == nil {
			if have.Trusted != nil && have.Trusted.Fingerprint == fingerprint {
				return text, "unchanged", false, nil
			}
			return text, "", false, ErrBuildKeyNotProposed
		}
		if have.Proposed.Fingerprint == "" || have.Proposed.Fingerprint != fingerprint {
			return text, "", false, ErrBuildKeyChanged
		}
		have.Trusted, have.Proposed = have.Proposed, nil
		out, err := setTenantBuilds(text, have)
		if err != nil {
			return text, "", false, err
		}
		return out, "trusted", true, nil
	})
}

// RemoveTenantBuildKeys stops trusting any key for the tenant's builds and
// drops what was proposed: no build of the tenant's runs until a key is
// approved again.
func (g *GitOps) RemoveTenantBuildKeys(ctx context.Context, tenant string, meta Meta) (Result, error) {
	msg := fmt.Sprintf("feat(%s): trust no build key (via %s)", tenant, meta.actor())
	return g.apply(ctx, tenant, msg, meta, func(text string) (string, string, bool, error) {
		have, err := parseTenantBuilds(text)
		if err != nil {
			return text, "", false, err
		}
		if have.Trusted == nil && have.Proposed == nil {
			return text, "unchanged", false, nil
		}
		out, err := setTenantBuilds(text, TenantBuilds{})
		if err != nil {
			return text, "", false, err
		}
		return out, "removed", true, nil
	})
}

func sameBuildKey(a, b *TenantBuildKey) bool {
	return a.Repository == b.Repository && a.Fingerprint == b.Fingerprint
}

func shortFingerprint(fingerprint string) string {
	if len(fingerprint) > 16 {
		return fingerprint[:16]
	}
	return fingerprint
}

// setTenantBuilds writes spec.builds into a tenant manifest's text, or
// removes it when there is nothing to say, and checks that what it wrote
// reads back as what was meant.
func setTenantBuilds(text string, b TenantBuilds) (string, error) {
	var block []string
	write := func(name string, k *TenantBuildKey) {
		if k == nil {
			return
		}
		block = append(block, "    "+name+":", "      repository: "+quoteScalar(k.Repository), "      publicKey: |")
		for _, line := range strings.Split(strings.TrimSpace(k.PublicKey), "\n") {
			block = append(block, "        "+strings.TrimSpace(line))
		}
	}
	if b.Trusted != nil || b.Proposed != nil {
		block = []string{"  builds:"}
		write("trusted", b.Trusted)
		write("proposed", b.Proposed)
	}
	out, err := setSpecBlock(text, []string{"builds"}, block)
	if err != nil {
		return "", err
	}
	back, err := parseTenantBuilds(out)
	if err != nil {
		return "", fmt.Errorf("the edited manifest is not valid YAML: %w", err)
	}
	same := func(a, b *TenantBuildKey) bool {
		if a == nil || b == nil {
			return a == b
		}
		_, fa, errA := catalogue.ParsePublicKey(a.PublicKey)
		_, fb, errB := catalogue.ParsePublicKey(b.PublicKey)
		return a.Repository == b.Repository && errA == nil && errB == nil && fa == fb
	}
	if !same(back.Trusted, b.Trusted) || !same(back.Proposed, b.Proposed) {
		return "", errors.New("the edited manifest does not read back as written")
	}
	return out, nil
}
