/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package chartsign

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"sync"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/tuf"
	"github.com/sigstore/sigstore-go/pkg/verify"
)

// Sigstore verifies signatures against a Sigstore trust root: Fulcio's
// certificate authorities, the transparency log's keys and the certificate
// transparency logs' keys.
type Sigstore struct {
	// Trust loads the trust root. It is called until it succeeds once.
	Trust func() (root.TrustedMaterial, error)

	mu      sync.Mutex
	trusted root.TrustedMaterial
}

// NewSigstore verifies against the public-good instance's trust root, which
// it takes from Sigstore's TUF repository, starting from the root built into
// sigstore-go, and refreshes daily. Nothing is cached on disk.
func NewSigstore() *Sigstore {
	return &Sigstore{Trust: func() (root.TrustedMaterial, error) {
		return root.NewLiveTrustedRoot(tuf.DefaultOptions().WithDisableLocalCache())
	}}
}

func (s *Sigstore) trust() (root.TrustedMaterial, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.trusted != nil {
		return s.trusted, nil
	}
	trusted, err := s.Trust()
	if err != nil {
		return nil, err
	}
	s.trusted = trusted
	return trusted, nil
}

// cosignBundle is the transparency log's promise as cosign's legacy form
// stores it, in the layer's dev.sigstore.cosign/bundle annotation.
type cosignBundle struct {
	SignedEntryTimestamp []byte `json:"SignedEntryTimestamp"`
	Payload              struct {
		Body           []byte `json:"body"`
		IntegratedTime int64  `json:"integratedTime"`
		LogIndex       int64  `json:"logIndex"`
		LogID          string `json:"logID"`
	} `json:"Payload"`
}

// simpleSigning is what cosign signs for a manifest.
type simpleSigning struct {
	Critical struct {
		Identity struct {
			Reference string `json:"docker-reference"`
		} `json:"identity"`
		Image struct {
			Digest string `json:"docker-manifest-digest"`
		} `json:"image"`
		Type string `json:"type"`
	} `json:"critical"`
}

// Verify checks one signature: that it is a valid Sigstore signature of the
// signer over its payload, and that the payload names the repository and
// the digest. A signature made for another chart does not count for this
// one.
func (s *Sigstore) Verify(sig Signature, signer Signer, repository, digest string) (string, error) {
	trusted, err := s.trust()
	if err != nil {
		return "", Unreachable{Err: err}
	}
	entity, err := legacyBundle(sig)
	if err != nil {
		return "", err
	}
	verifier, err := verify.NewVerifier(trusted,
		verify.WithSignedCertificateTimestamps(1),
		verify.WithTransparencyLog(1),
		verify.WithIntegratedTimestamps(1))
	if err != nil {
		return "", fmt.Errorf("verifier: %w", err)
	}
	identity, err := verify.NewShortCertificateIdentity(signer.Issuer, "", "", signer.SubjectRegexp)
	if err != nil {
		return "", fmt.Errorf("signer %s: %w", signer.Repository, err)
	}
	result, err := verifier.Verify(entity, verify.NewPolicy(
		verify.WithArtifact(bytes.NewReader(sig.Payload)),
		verify.WithCertificateIdentity(identity)))
	if err != nil {
		return "", err
	}
	var payload simpleSigning
	if err := json.Unmarshal(sig.Payload, &payload); err != nil {
		return "", fmt.Errorf("signed payload: %w", err)
	}
	if payload.Critical.Type != "cosign container image signature" {
		return "", fmt.Errorf("signed payload is a %q, not a cosign signature", payload.Critical.Type)
	}
	if payload.Critical.Identity.Reference != repository {
		return "", fmt.Errorf("the signature is for %s, not %s", payload.Critical.Identity.Reference, repository)
	}
	if payload.Critical.Image.Digest != digest {
		return "", fmt.Errorf("the signature is for %s, not %s", payload.Critical.Image.Digest, digest)
	}
	subject := ""
	if result.Signature != nil && result.Signature.Certificate != nil {
		subject = result.Signature.Certificate.SubjectAlternativeName
	}
	return subject, nil
}

// legacyBundle puts a signature in cosign's legacy form into the shape of a
// Sigstore bundle of version 0.1, the version whose transparency log entries
// carry a promise of inclusion rather than a proof, which is what the legacy
// form stores.
func legacyBundle(sig Signature) (*bundle.Bundle, error) {
	if len(sig.Bundle) == 0 {
		return nil, errors.New("the signature has no transparency log entry")
	}
	var promise cosignBundle
	if err := json.Unmarshal(sig.Bundle, &promise); err != nil {
		return nil, fmt.Errorf("transparency log entry: %w", err)
	}
	var body struct {
		Kind       string `json:"kind"`
		APIVersion string `json:"apiVersion"`
	}
	if err := json.Unmarshal(promise.Payload.Body, &body); err != nil {
		return nil, fmt.Errorf("transparency log entry body: %w", err)
	}
	logID, err := hex.DecodeString(promise.Payload.LogID)
	if err != nil {
		return nil, fmt.Errorf("transparency log id: %w", err)
	}
	block, _ := pem.Decode(sig.Certificate)
	if block == nil {
		return nil, errors.New("the signature has no certificate")
	}
	signature, err := base64.StdEncoding.DecodeString(sig.Signature)
	if err != nil {
		return nil, fmt.Errorf("signature: %w", err)
	}
	digest := sha256.Sum256(sig.Payload)
	pb := &protobundle.Bundle{
		MediaType: "application/vnd.dev.sigstore.bundle+json;version=0.1",
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_X509CertificateChain{
				X509CertificateChain: &protocommon.X509CertificateChain{
					Certificates: []*protocommon.X509Certificate{{RawBytes: block.Bytes}},
				},
			},
			TlogEntries: []*protorekor.TransparencyLogEntry{{
				LogIndex:          promise.Payload.LogIndex,
				LogId:             &protocommon.LogId{KeyId: logID},
				KindVersion:       &protorekor.KindVersion{Kind: body.Kind, Version: body.APIVersion},
				IntegratedTime:    promise.Payload.IntegratedTime,
				InclusionPromise:  &protorekor.InclusionPromise{SignedEntryTimestamp: promise.SignedEntryTimestamp},
				CanonicalizedBody: promise.Payload.Body,
			}},
		},
		Content: &protobundle.Bundle_MessageSignature{
			MessageSignature: &protocommon.MessageSignature{
				MessageDigest: &protocommon.HashOutput{Algorithm: protocommon.HashAlgorithm_SHA2_256, Digest: digest[:]},
				Signature:     signature,
			},
		},
	}
	return bundle.NewBundle(pb)
}
