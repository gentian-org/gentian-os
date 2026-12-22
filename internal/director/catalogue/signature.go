/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package catalogue

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// An image's signature, as cosign writes it with a key.
//
// A tenant's own build server signs the actions it builds with the tenant's
// key, and the cluster runs such an action only once its image is found
// signed with that key (Tenant spec.builds). The signature is read where
// cosign keeps it in its legacy form: a manifest tagged sha256-<hex>.sig in
// the image's own repository, one layer per signature, each layer a
// simple-signing payload that names the image's digest, the signature over
// that payload in the layer's annotation. The registry is read as a catalog
// is: with the credential of the repository the tenant declared, only inside
// that repository's address, over https to a public host.
//
// The payload is held to the image: the digest it names is the digest that
// runs, and the repository it names is the image's. A signature made for
// another image, or another repository, does not count for this one.

// ErrSignatureRefused is an image that carries no signature by the key it is
// held to.
var ErrSignatureRefused = errors.New("catalogue: the image carries no signature by the trusted key")

const (
	signatureLayerType      = "application/vnd.dev.cosign.simplesigning.v1+json"
	signatureAnnotation     = "dev.cosignproject.cosign/signature"
	signaturePayloadType    = "cosign container image signature"
	dockerManifestType      = "application/vnd.docker.distribution.manifest.v2+json"
	maxSignatureLayers      = 16
	maxSignaturePayloadSize = 64 << 10
)

// ParsePublicKey reads a PEM-encoded public key -- ECDSA, Ed25519 or RSA, as
// cosign's key pair writes it -- and answers it with its fingerprint: the
// SHA-256 of its DER encoding, in hex.
func ParsePublicKey(text string) (crypto.PublicKey, string, error) {
	block, rest := pem.Decode([]byte(strings.TrimSpace(text)))
	if block == nil || strings.TrimSpace(string(rest)) != "" {
		return nil, "", errors.New("the key is not one PEM block")
	}
	if block.Type != "PUBLIC KEY" {
		return nil, "", fmt.Errorf("the key is a %s, not a PUBLIC KEY", block.Type)
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, "", fmt.Errorf("the key does not parse: %w", err)
	}
	switch k := key.(type) {
	case *ecdsa.PublicKey, ed25519.PublicKey:
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, "", errors.New("an RSA key has at least 2048 bits")
		}
	default:
		return nil, "", errors.New("the key is not ECDSA, Ed25519 or RSA")
	}
	sum := sha256.Sum256(block.Bytes)
	return key, hex.EncodeToString(sum[:]), nil
}

// VerifyImageSignature says whether the image at digest, inside the
// repository reg covers, carries a signature by key, or why not. Only the
// registry is asked, with reg's credential.
func (f *Fetcher) VerifyImageSignature(ctx context.Context, reg Registry, image, digest string, key crypto.PublicKey) error {
	ref, err := ParseOCIReference(image + "@" + digest)
	if err != nil {
		return err
	}
	if ref.Tag != "" {
		return fmt.Errorf("%w: %s names a tag; an image is checked by its repository and digest", ErrArtifactRefused, image)
	}
	if err := CheckArtifactInRegistry(ref, reg.Prefix); err != nil {
		return err
	}
	s := f.signatureSession(ref, reg, digest)
	layers, err := signatureLayers(ctx, s, ref)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrSignatureRefused, ref, err)
	}
	why := "it has no signature layer"
	for _, layer := range layers {
		if layer.MediaType != signatureLayerType {
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(layer.Annotations[signatureAnnotation])
		if err != nil || len(sig) == 0 {
			why = "a signature layer carries no signature"
			continue
		}
		if layer.Size <= 0 || layer.Size > maxSignaturePayloadSize {
			why = "a signature payload is larger than is read"
			continue
		}
		payload, err := signaturePayload(ctx, s, ref, layer)
		if err != nil {
			return err
		}
		if reason := payloadNames(payload, ref, digest); reason != "" {
			why = reason
			continue
		}
		if !verifySignature(key, payload, sig) {
			why = "no signature is by the trusted key"
			continue
		}
		return nil
	}
	return fmt.Errorf("%w: %s: %s", ErrSignatureRefused, ref, why)
}

// signatureLayer is one layer of a signature manifest.
type signatureLayer struct {
	ociDescriptor
	Annotations map[string]string `json:"annotations"`
}

// signatureSession is a conversation about the signatures of the image at
// digest, with reg's credential.
func (f *Fetcher) signatureSession(ref OCIReference, reg Registry, digest string) *registrySession {
	sigRef := ref
	sigRef.Digest, sigRef.Tag = "", strings.Replace(digest, ":", "-", 1)+".sig"
	return f.session(sigRef, reg)
}

// session is a conversation with the registry ref lies in, with reg's
// credential.
func (f *Fetcher) session(ref OCIReference, reg Registry) *registrySession {
	s := &registrySession{client: f.Client, ref: ref, reg: reg}
	if reg.Token != "" {
		s.authorization = "Bearer " + reg.Token
	}
	return s
}

// signatureLayers reads the manifest cosign's legacy form keeps an image's
// signatures in, the tag sha256-<hex>.sig of the image's own repository
// that a signatureSession asks for, and answers its layers. ErrNoArtifact when the
// image has no such manifest.
func signatureLayers(ctx context.Context, s *registrySession, ref OCIReference) ([]signatureLayer, error) {
	manifestURL := "https://" + ref.Host + "/v2/" + ref.Path + "/manifests/" + s.ref.Tag
	raw, _, err := s.get(ctx, manifestURL, ociManifestType+", "+dockerManifestType, maxManifest, false)
	if err != nil {
		return nil, err
	}
	var m struct {
		Layers []signatureLayer `json:"layers"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, errors.New("the signature manifest is not a manifest")
	}
	if len(m.Layers) > maxSignatureLayers {
		return nil, fmt.Errorf("the signature manifest has %d layers, more than %d are not read", len(m.Layers), maxSignatureLayers)
	}
	return m.Layers, nil
}

// signaturePayload reads the payload a signature layer signs, held to the
// digest the manifest names.
func signaturePayload(ctx context.Context, s *registrySession, ref OCIReference, layer signatureLayer) ([]byte, error) {
	blobURL := "https://" + ref.Host + "/v2/" + ref.Path + "/blobs/" + layer.Digest
	payload, _, err := s.get(ctx, blobURL, "", maxSignaturePayloadSize, true)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrSignatureRefused, ref, err)
	}
	sum := sha256.Sum256(payload)
	if "sha256:"+hex.EncodeToString(sum[:]) != layer.Digest {
		return nil, fmt.Errorf("%w: %s: a signature payload does not hash to the digest the manifest names", ErrDigestMismatch, ref)
	}
	return payload, nil
}

// SignedPayload is one signature as cosign's legacy form keeps it: the
// payload signed, and the annotations of its layer, which carry the
// signature and whatever the signer put beside it.
type SignedPayload struct {
	Payload     []byte
	Annotations map[string]string
}

// ImageSignatures reads every signature cosign's legacy form keeps for the
// image at digest, inside the repository reg covers, with reg's credential;
// none when the image has no signature manifest. What they are signatures
// of, and by whom, is the caller's to check.
func (f *Fetcher) ImageSignatures(ctx context.Context, reg Registry, image, digest string) ([]SignedPayload, error) {
	ref, err := ParseOCIReference(image + "@" + digest)
	if err != nil {
		return nil, err
	}
	if ref.Tag != "" {
		return nil, fmt.Errorf("%w: %s names a tag; an image is checked by its repository and digest", ErrArtifactRefused, image)
	}
	if err := CheckArtifactInRegistry(ref, reg.Prefix); err != nil {
		return nil, err
	}
	s := f.signatureSession(ref, reg, digest)
	layers, err := signatureLayers(ctx, s, ref)
	if errors.Is(err, ErrNoArtifact) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	var out []SignedPayload
	for _, layer := range layers {
		if layer.MediaType != signatureLayerType {
			continue
		}
		if layer.Size <= 0 || layer.Size > maxSignaturePayloadSize {
			return nil, fmt.Errorf("%w: %s: a signature payload is larger than is read", ErrArtifactRefused, ref)
		}
		payload, err := signaturePayload(ctx, s, ref, layer)
		if err != nil {
			return nil, err
		}
		out = append(out, SignedPayload{Payload: payload, Annotations: layer.Annotations})
	}
	return out, nil
}

// ManifestDigest answers the digest of the manifest a reference's tag names
// now, inside the repository reg covers, with reg's credential: what the
// registry serves, hashed, and held to the digest the registry states.
func (f *Fetcher) ManifestDigest(ctx context.Context, reg Registry, reference string) (string, error) {
	ref, err := ParseOCIReference(reference)
	if err != nil {
		return "", err
	}
	if err := CheckArtifactInRegistry(ref, reg.Prefix); err != nil {
		return "", err
	}
	manifestURL := "https://" + ref.Host + "/v2/" + ref.Path + "/manifests/" + ref.Reference()
	raw, header, err := f.session(ref, reg).get(ctx, manifestURL, ociManifestType+", "+dockerManifestType, maxManifest, false)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if ref.Digest != "" && digest != ref.Digest {
		return "", fmt.Errorf("%w: %s: the manifest served does not hash to the digest named", ErrDigestMismatch, ref)
	}
	if stated := header.Get("Docker-Content-Digest"); stated != "" {
		if d, err := CanonicalDigest(stated); err != nil || d != digest {
			return "", fmt.Errorf("%w: %s: the registry states a digest the manifest does not hash to", ErrDigestMismatch, ref)
		}
	}
	return digest, nil
}

// payloadNames says why a simple-signing payload is not one for the image at
// digest in ref's repository, "" when it is.
func payloadNames(payload []byte, ref OCIReference, digest string) string {
	var p struct {
		Critical struct {
			Identity struct {
				DockerReference string `json:"docker-reference"`
			} `json:"identity"`
			Image struct {
				DockerManifestDigest string `json:"docker-manifest-digest"`
			} `json:"image"`
			Type string `json:"type"`
		} `json:"critical"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return "a signature payload is not JSON"
	}
	named := strings.ToLower(p.Critical.Identity.DockerReference)
	if host, rest, ok := strings.Cut(named, "/"); ok {
		named = strings.TrimSuffix(host, ":443") + "/" + rest
	}
	switch {
	case p.Critical.Type != signaturePayloadType:
		return "a signature payload is not a container image signature"
	case p.Critical.Image.DockerManifestDigest != digest:
		return "a signature is for another build"
	case named != ref.Host+"/"+ref.Path:
		return "a signature is for another repository"
	}
	return ""
}

// verifySignature checks sig over payload as cosign makes it with each kind
// of key: ECDSA and RSA over the payload's SHA-256, Ed25519 over the payload.
func verifySignature(key crypto.PublicKey, payload, sig []byte) bool {
	sum := sha256.Sum256(payload)
	switch k := key.(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(k, sum[:], sig)
	case ed25519.PublicKey:
		return ed25519.Verify(k, payload, sig)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) == nil
	}
	return false
}
