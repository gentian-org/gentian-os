/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package chartsign checks the signature on an app's Helm chart before the
// operator hands the chart over to be installed.
//
// A chart in an OCI repository that names a signer (Signers) is looked up by
// its version: the registry says which digest that version is now, and the
// signature that goes with the digest is read in cosign's legacy form, the
// sha256-<digest>.sig tag, which is what the platform's charts are published
// with. The signature is checked as Sigstore checks it: the signing
// certificate chains to Fulcio, the transparency log promised to include the
// signature and the certificate was valid when it did, and the certificate
// names the signer's workflow. The payload must name the digest the version
// resolved to.
//
// A chart from a repository without a signer is not checked: nothing says
// whose signature it should carry.
package chartsign

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
)

// Signer is whose signature the charts of one repository carry: a keyless
// Sigstore identity, the issuer of the signing workflow's token and a pattern
// for the workflow it names.
type Signer struct {
	// Repository is the chart repository as a profile names it,
	// oci://<registry>/<path>. Charts in it and in repositories below it
	// carry this signer's signature.
	Repository string
	// Issuer is the OIDC issuer of the signing identity.
	Issuer string
	// SubjectRegexp matches the certificate's subject, the workflow that
	// signed.
	SubjectRegexp string
}

// GentianOrg is the signer of the charts the platform mirrors and publishes:
// any workflow of the gentian-org organization, the identity the platform's
// images are checked against too
// (kernel/security/kyverno/policies/gentian-image-signatures.yaml).
var GentianOrg = Signer{
	Repository:    "oci://ghcr.io/gentian-org/charts",
	Issuer:        "https://token.actions.githubusercontent.com",
	SubjectRegexp: `^https://github\.com/gentian-org/[^/]+/\.github/workflows/.+@refs/.+$`,
}

// Chart is a chart as a profile names it.
type Chart struct {
	Repository string
	Name       string
	Version    string
}

// Outcome is what a check found.
type Outcome string

const (
	// NoSigner: the chart's repository names no signer; nothing was checked.
	NoSigner Outcome = "NoSigner"
	// Verified: the chart's digest carries a valid signature of its signer.
	Verified Outcome = "Verified"
	// Unsigned: the chart's digest carries no signature.
	Unsigned Outcome = "Unsigned"
	// Invalid: the chart's digest carries signatures, and none of them is a
	// valid one of its signer for that digest.
	Invalid Outcome = "Invalid"
	// Unchecked: the check could not be made, the registry or the trust root
	// out of reach.
	Unchecked Outcome = "Unchecked"
)

// Result is a check's finding.
type Result struct {
	Outcome Outcome
	// Reference is the chart as an OCI reference, <registry>/<path>:<version>.
	Reference string
	// Digest is what the version resolved to; empty when it was not
	// resolved.
	Digest string
	// Subject is the identity that signed, for Verified.
	Subject string
	// Message says what was found, for a person.
	Message string
}

// Signature is one signature as the .sig manifest holds it: the signed
// payload, and the annotations of its layer.
type Signature struct {
	Payload     []byte
	Signature   string // base64
	Certificate []byte // PEM
	Bundle      []byte // the transparency log's promise, JSON
}

// Registry reads what a check needs from an OCI registry, inside the
// repository named by within, a signer's.
type Registry interface {
	// Digest is the digest a reference's tag names now.
	Digest(ctx context.Context, within, reference string) (string, error)
	// Signatures are the signatures stored for a digest of a repository;
	// none when there is no .sig manifest.
	Signatures(ctx context.Context, within, repository, digest string) ([]Signature, error)
}

// Verify checks one signature against a signer for the image at digest in
// repository, returning the certificate's subject.
type Verify func(sig Signature, signer Signer, repository, digest string) (subject string, err error)

// Checker checks charts and remembers what it found for a while, so a
// reconcile does not go to the registry each time.
type Checker struct {
	Signers  []Signer
	Registry Registry
	Verify   Verify
	// Keep is how long a finding is reused; Retry how long an Unchecked one
	// is.
	Keep, Retry time.Duration
	Now         func() time.Time

	mu    sync.Mutex
	found map[Chart]found
}

type found struct {
	result Result
	until  time.Time
}

// New is a checker of the given signers that reads registries with fetcher
// and verifies against the Sigstore public-good trust root.
func New(fetcher *catalogue.Fetcher, signers ...Signer) *Checker {
	return &Checker{
		Signers:  signers,
		Registry: fetcherRegistry{fetcher: fetcher},
		Verify:   NewSigstore().Verify,
		Keep:     time.Hour,
		Retry:    5 * time.Minute,
		Now:      time.Now,
	}
}

// signerOf is the signer of a repository, nil when it has none.
func (c *Checker) signerOf(repository string) *Signer {
	repository = strings.TrimSuffix(repository, "/")
	for i := range c.Signers {
		s := strings.TrimSuffix(c.Signers[i].Repository, "/")
		if repository == s || strings.HasPrefix(repository, s+"/") {
			return &c.Signers[i]
		}
	}
	return nil
}

// Check checks a chart.
func (c *Checker) Check(ctx context.Context, chart Chart) Result {
	signer := c.signerOf(chart.Repository)
	if signer == nil {
		return Result{Outcome: NoSigner, Message: fmt.Sprintf("repository %s names no signer; the chart is not checked", chart.Repository)}
	}
	now := c.Now()
	c.mu.Lock()
	if f, ok := c.found[chart]; ok && now.Before(f.until) {
		c.mu.Unlock()
		return f.result
	}
	c.mu.Unlock()

	result := c.check(ctx, chart, *signer)
	keep := c.Keep
	if result.Outcome == Unchecked {
		keep = c.Retry
	}
	c.mu.Lock()
	if c.found == nil {
		c.found = map[Chart]found{}
	}
	c.found[chart] = found{result: result, until: now.Add(keep)}
	c.mu.Unlock()
	return result
}

func (c *Checker) check(ctx context.Context, chart Chart, signer Signer) Result {
	repository := strings.TrimSuffix(strings.TrimPrefix(chart.Repository, "oci://"), "/") + "/" + chart.Name
	result := Result{Reference: repository + ":" + chart.Version}
	digest, err := c.Registry.Digest(ctx, signer.Repository, result.Reference)
	if err != nil {
		result.Outcome = Unchecked
		result.Message = fmt.Sprintf("chart %s: the registry did not say which digest it is: %v", result.Reference, err)
		return result
	}
	result.Digest = digest
	sigs, err := c.Registry.Signatures(ctx, signer.Repository, repository, digest)
	if err != nil {
		result.Outcome = Unchecked
		result.Message = fmt.Sprintf("chart %s (%s): its signatures could not be read: %v", result.Reference, digest, err)
		return result
	}
	if len(sigs) == 0 {
		result.Outcome = Unsigned
		result.Message = fmt.Sprintf("chart %s (%s) carries no signature; %s signs the charts of %s", result.Reference, digest, signer.Issuer, signer.Repository)
		return result
	}
	var reasons []string
	for _, sig := range sigs {
		subject, err := c.Verify(sig, signer, repository, digest)
		if err == nil {
			result.Outcome = Verified
			result.Subject = subject
			result.Message = fmt.Sprintf("chart %s (%s) is signed by %s", result.Reference, digest, subject)
			return result
		}
		var unreachable Unreachable
		if errors.As(err, &unreachable) {
			result.Outcome = Unchecked
			result.Message = fmt.Sprintf("chart %s (%s): %v", result.Reference, digest, unreachable)
			return result
		}
		reasons = append(reasons, err.Error())
	}
	result.Outcome = Invalid
	result.Message = fmt.Sprintf("chart %s (%s) carries no valid signature of a workflow matching %s: %s",
		result.Reference, digest, signer.SubjectRegexp, strings.Join(reasons, "; "))
	return result
}

// Unreachable is a verification that could not be made, as opposed to one
// that failed: the trust root could not be loaded.
type Unreachable struct{ Err error }

func (u Unreachable) Error() string {
	return "the Sigstore trust root could not be loaded: " + u.Err.Error()
}
