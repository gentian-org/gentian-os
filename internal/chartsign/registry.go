/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package chartsign

import (
	"context"
	"strings"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
)

// The annotations cosign's legacy form puts on a signature's layer.
const (
	annotationSignature   = "dev.cosignproject.cosign/signature"
	annotationCertificate = "dev.sigstore.cosign/certificate"
	annotationBundle      = "dev.sigstore.cosign/bundle"
)

// fetcherRegistry reads a registry as a catalog is read (catalogue.Fetcher):
// over https to a public host, inside the signer's repository, anonymously,
// since the charts with a signer are public.
type fetcherRegistry struct{ fetcher *catalogue.Fetcher }

func registryOf(within string) catalogue.Registry {
	return catalogue.Registry{Prefix: strings.TrimPrefix(within, "oci://")}
}

func (r fetcherRegistry) Digest(ctx context.Context, within, reference string) (string, error) {
	return r.fetcher.ManifestDigest(ctx, registryOf(within), reference)
}

func (r fetcherRegistry) Signatures(ctx context.Context, within, repository, digest string) ([]Signature, error) {
	signed, err := r.fetcher.ImageSignatures(ctx, registryOf(within), repository, digest)
	if err != nil {
		return nil, err
	}
	var sigs []Signature
	for _, s := range signed {
		sigs = append(sigs, Signature{
			Payload:     s.Payload,
			Signature:   s.Annotations[annotationSignature],
			Certificate: []byte(s.Annotations[annotationCertificate]),
			Bundle:      []byte(s.Annotations[annotationBundle]),
		})
	}
	return sigs, nil
}
