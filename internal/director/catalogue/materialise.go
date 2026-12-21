/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// Package catalogue materializes a profile on reference (AD-3).
//
// The cluster holds no catalog. Thirty-odd profiles do not sit in it
// waiting for somebody to want one; a profile arrives when a tenant installs
// it, at a content digest, and it arrives through the director.
//
// What arrives is a bundle: one file holding the profile and, after it, the
// few other objects the app needs on a cluster (profilebundle/bundle.go says
// which). One file, one digest over all of it.
//
// Which makes the digest what pins an install. The REQUEST names an entry and
// the digest of the build it means: the App Store's confirmation carries it,
// and so does the cluster's own listing of a source. The SOURCE serves the
// bytes, and it is not trusted: it is a web server somewhere, possibly a
// customer's own. If what it returns does not hash to the digest requested,
// it is refused and nothing is written. So a compromised source can fail an
// install and cannot change what gets installed.
//
// The digest is not a license and is not signed. Whether a tenant may have an
// app is not decided here at all: it is decided where the app's artifacts are
// pulled, by the credential the tenant holds for their repository.
package catalogue

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
)

// ErrDigestMismatch is what a source serving something other than the build
// requested looks like. It is not a retryable error and it is not a
// formatting complaint: it means the two disagree about what this entry IS.
var ErrDigestMismatch = errors.New("catalogue: the bundle does not match the digest requested")

// ErrNotFound is a source that does not have the entry.
var ErrNotFound = errors.New("catalogue: the source does not serve this entry")

// maxBundle bounds what will be read from a source. A ComponentProfile is a
// few kilobytes; a profile with inline tile art or its own Composition is tens. A megabyte is far
// past anything legitimate and stops an unbounded read from a host the
// platform does not control.
const maxBundle = 1 << 20

// Source is one catalog as an install or a listing names it: resolved, by
// whoever asked, from what the cluster and the tenant declare.
//
// Which address a name means is never the caller's to supply. An install
// that could name its own source would be an install that could name its own
// profile, and then the digest is checked against a number the same person
// chose. The name comes from the request; the address comes from the Cluster
// claim or the tenant's manifest in git.
type Source struct {
	// Key tells this catalog from every other on the cluster:
	// "cluster/<name>" or "tenant/<tenant>/<name>". Two tenants may each have
	// a catalog called the same thing; they are not the same catalog, and
	// what is remembered of one is never served for the other.
	Key string
	// Name is the catalog's name: the first half of a coordinate.
	Name string
	// URL is the base address its index and profiles are served from.
	URL string
	// OCI is the artifact the catalog is kept as, and the repository it is
	// read with (oci.go). A source has one of URL and OCI.
	OCI *OCISource
}

// read is one file of a source, at most limit bytes of it: fetched from its
// address, or pulled from its artifact. A file the source does not have is
// fs.ErrNotExist.
func (f *Fetcher) read(ctx context.Context, src Source, file, what string, limit int) ([]byte, error) {
	var body []byte
	var err error
	if src.OCI != nil {
		body, err = f.ociFile(ctx, src, file)
	} else {
		body, err = f.served(ctx, src.URL, file, limit)
	}
	if err != nil {
		return nil, err
	}
	if len(body) > limit {
		return nil, fmt.Errorf("catalogue: %s is larger than %d bytes", what, limit)
	}
	return body, nil
}

// served fetches one file from a catalog's address.
func (f *Fetcher) served(ctx context.Context, base, file string, limit int) ([]byte, error) {
	parts := strings.Split(file, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	ref, err := url.Parse(strings.TrimSuffix(base, "/") + "/" + strings.Join(parts, "/"))
	if err != nil {
		return nil, fmt.Errorf("catalogue: source %q is not a URL: %w", base, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ref.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w", ref.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("catalogue: %s: %w", ref.Host, fs.ErrNotExist)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("catalogue: %s redirects elsewhere, and a redirect is not followed: "+
			"declare the address the catalog is served from", ref.Host)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalogue: %s answered %d", ref.Host, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, fmt.Errorf("catalogue: reading %s from %s: %w", file, ref.Host, err)
	}
	return body, nil
}

// Fetcher reads profile bundles and indexes from catalogue sources.
type Fetcher struct {
	// Client makes the requests. NewFetcher's refuses every address that is
	// not a public https one, at the moment it connects (address.go).
	Client *http.Client
	// Vet checks an address when a catalog is added: as it is written, and
	// what its host resolves to.
	Vet func(ctx context.Context, address string) error
	// Registries answers the repository, and its credential, a catalog
	// kept as an OCI artifact is read with. Nil is a director that reads no
	// such catalogue.
	Registries Registries
	// CacheFor is how long a fetched index, or a pulled artifact, is reused.
	// Zero is indexTTL. A development cluster that follows a channel
	// published many times a day shortens it.
	CacheFor time.Duration
	// indexCache holds each source's index between fetches. See index.go.
	indexCache
	// ociCache holds each pulled artifact for as long. See oci.go.
	ociCache
}

// NewFetcher returns a Fetcher that fetches from public https addresses and
// from nothing else.
func NewFetcher() *Fetcher {
	return &Fetcher{
		Client: guardedClient(),
		Vet: func(ctx context.Context, address string) error {
			return vet(ctx, net.DefaultResolver, address)
		},
	}
}

// Profile is a materialized catalogue entry.
type Profile struct {
	// Name is the ComponentProfile's own metadata.name, read from the bundle
	// rather than taken from the coordinate — and then checked against it.
	Name string
	// Body is the bundle exactly as the source served it -- the profile and
	// whatever travels with it, one file -- unparsed and unformatted. What is committed is what was hashed: re-serialising it
	// would produce bytes nobody verified.
	Body []byte
	// Digest is what it hashed to: "sha256:<hex>".
	Digest string
	// Companions names what the bundle holds beside the profile, each as
	// "<Kind> <name>". Empty for a profile that travels alone.
	Companions []string
	// Definition is the profile as the cluster would read it once applied:
	// what is asked before the bundle is committed, such as which addresses
	// it would take. Read from Body; Body is what is committed.
	Definition *gentianov1alpha1.ComponentProfile
}

// Fetch reads one entry from its source and refuses anything that is not
// byte-for-byte what the digest names.
//
// name is the entry's name, the second half of its coordinate; digest is
// "sha256:<hex>".
func (f *Fetcher) Fetch(ctx context.Context, src Source, name, digest string) (*Profile, error) {
	coordinate := src.Name + "/" + name
	if src.Name == "" || name == "" || strings.ContainsAny(name, "/\\") {
		return nil, fmt.Errorf("catalogue: %q is not <catalogue>/<name>", coordinate)
	}
	want, err := normaliseDigest(digest)
	if err != nil {
		return nil, err
	}
	// The layout the conversion tool writes and the store ingests:
	// profiles/<name>.yaml beside listings/<name>.yaml, and an earlier build
	// kept as a step at profiles/<name>/<hex>.yaml (IndexEntry.Steps).
	body, err := f.read(ctx, src, "profiles/"+name+".yaml", coordinate, maxBundle)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	current := err == nil
	if !current || bundleDigest(body) != want {
		step, stepErr := f.read(ctx, src, "profiles/"+name+"/"+want+".yaml", coordinate, maxBundle)
		switch {
		case stepErr == nil:
			body = step
		case !errors.Is(stepErr, fs.ErrNotExist):
			return nil, stepErr
		case !current:
			return nil, fmt.Errorf("%w: %s", ErrNotFound, coordinate)
		}
	}

	got := bundleDigest(body)
	if got != want {
		// Deliberately does not say what it got: a mismatch is a security
		// event, and the number the source chose is not evidence of anything.
		return nil, fmt.Errorf("%w: %s", ErrDigestMismatch, coordinate)
	}

	// It hashes correctly, so it is the build that was asked for. It still
	// has to BE a bundle -- a digest can be that of a file that installs
	// something else entirely, if whoever stated it was ever confused about
	// which file they hashed. The file is committed whole and everything in
	// it is applied, so everything in it is looked at: one ComponentProfile
	// of this name, first, and after it only what this profile may bring
	// from a catalog of this origin (profilebundle.Check). Before anything
	// is written, and again by the operator before anything is rolled out.
	bundle, err := profilebundle.Check(body, name, src.Key)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w", coordinate, err)
	}
	companions := make([]string, 0, len(bundle.Companions))
	for _, c := range bundle.Companions {
		companions = append(companions, c.String())
	}
	// And read as the cluster will read it. A profile that does not read as
	// one is refused here rather than committed and found out at rollout:
	// nothing could be said of what it would do.
	definition, err := profilebundle.ReadProfile(body)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w: its profile cannot be read as a ComponentProfile: %v",
			coordinate, profilebundle.ErrRefused, err)
	}
	return &Profile{Name: bundle.Name, Body: body, Digest: "sha256:" + got, Companions: companions, Definition: definition}, nil
}

// bundleDigest is the bare hex of a bundle's sha256.
func bundleDigest(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// FromStored reads a bundle the cluster already holds, as Fetch reads one a
// source serves: checked against the digest and against what a bundle may
// hold, and refused the same way. For a build a tenant moves back to.
func FromStored(body []byte, name, digest, origin string) (*Profile, error) {
	got := profilebundle.Digest(body)
	if got != digest {
		return nil, fmt.Errorf("%w: the stored build of %s", ErrDigestMismatch, name)
	}
	bundle, err := profilebundle.Check(body, name, origin)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w", name, err)
	}
	companions := make([]string, 0, len(bundle.Companions))
	for _, c := range bundle.Companions {
		companions = append(companions, c.Kind+" "+c.Name)
	}
	definition, err := profilebundle.ReadProfile(body)
	if err != nil {
		return nil, fmt.Errorf("catalogue: %s: %w: its profile cannot be read as a ComponentProfile: %v", name, profilebundle.ErrRefused, err)
	}
	return &Profile{Name: bundle.Name, Body: body, Digest: digest, Companions: companions, Definition: definition}, nil
}

// CanonicalDigest returns a digest in the one spelling that is recorded,
// "sha256:<lowercase hex>", or an error if it is not a sha256 digest.
func CanonicalDigest(digest string) (string, error) {
	d, err := normaliseDigest(digest)
	if err != nil {
		return "", err
	}
	return "sha256:" + d, nil
}

// normaliseDigest accepts a digest with or without its prefix and returns the
// bare hex.
func normaliseDigest(digest string) (string, error) {
	d := strings.TrimSpace(strings.ToLower(digest))
	d = strings.TrimPrefix(d, "sha256:")
	if len(d) != 64 {
		return "", fmt.Errorf("catalogue: %q is not a sha256 digest", digest)
	}
	for _, c := range d {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return "", fmt.Errorf("catalogue: %q is not a sha256 digest", digest)
		}
	}
	return d, nil
}
