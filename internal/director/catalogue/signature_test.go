/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package catalogue_test

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
)

// An action's image, signed as cosign signs one with a key: the payload in a
// layer of the manifest tagged sha256-<hex>.sig, the signature in its
// annotation.

const (
	buildRepository = registryHost + "/acme/builds"
	buildImage      = buildRepository + "/ocr"
	buildDigest     = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func pemOf(t *testing.T, key crypto.PublicKey) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func payloadFor(reference, digest string) []byte {
	raw, _ := json.Marshal(map[string]any{
		"critical": map[string]any{
			"identity": map[string]any{"docker-reference": reference},
			"image":    map[string]any{"docker-manifest-digest": digest},
			"type":     "cosign container image signature",
		},
		"optional": nil,
	})
	return raw
}

// pushSignature stores a signature manifest for digest in the image's
// repository, of payload signed by sign.
func pushSignature(t *testing.T, reg *dt.Registry, path, digest string, payload []byte, sig []byte) {
	t.Helper()
	sum := sha256.Sum256(payload)
	manifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config":        map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:" + strings.Repeat("2", 64), "size": 2},
		"layers": []any{map[string]any{
			"mediaType":   "application/vnd.dev.cosign.simplesigning.v1+json",
			"digest":      "sha256:" + hex.EncodeToString(sum[:]),
			"size":        len(payload),
			"annotations": map[string]string{"dev.cosignproject.cosign/signature": base64.StdEncoding.EncodeToString(sig)},
		}},
	})
	reg.PushManifest(t, registryHost, path, strings.Replace(digest, ":", "-", 1)+".sig", manifest, payload)
}

func ecdsaSign(t *testing.T, key *ecdsa.PrivateKey, payload []byte) []byte {
	t.Helper()
	sum := sha256.Sum256(payload)
	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func signatureFetcher(reg *dt.Registry) *catalogue.Fetcher {
	f := catalogue.NewFetcher()
	f.Client = reg.Client()
	return f
}

func TestAnImageSignedWithTheKeyIsVerified(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	trusted, fingerprint, err := catalogue.ParsePublicKey(pemOf(t, &key.PublicKey))
	if err != nil || len(fingerprint) != 64 {
		t.Fatalf("parse: %v %q", err, fingerprint)
	}
	reg := dt.NewRegistry(t)
	reg.Login = [2]string{"robot", "secret"}
	payload := payloadFor(buildImage, buildDigest)
	pushSignature(t, reg, "acme/builds/ocr", buildDigest, payload, ecdsaSign(t, key, payload))
	f := signatureFetcher(reg)
	creds := catalogue.Registry{Prefix: buildRepository, Username: "robot", Password: "secret"}

	if err := f.VerifyImageSignature(context.Background(), creds, buildImage, buildDigest, trusted); err != nil {
		t.Fatal(err)
	}
	for _, req := range reg.Requests() {
		if req.Host != registryHost {
			t.Fatalf("asked %s", req.Host)
		}
	}
}

func TestWhatIsNotSignedByTheKeyIsRefused(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	other, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	trusted, _, _ := catalogue.ParsePublicKey(pemOf(t, &key.PublicKey))
	creds := catalogue.Registry{Prefix: buildRepository}
	other2 := "sha256:" + strings.Repeat("3", 64)

	cases := map[string]struct {
		digest  string
		payload []byte
		signer  *ecdsa.PrivateKey
		want    string
	}{
		"another key":        {buildDigest, payloadFor(buildImage, buildDigest), other, "no signature is by the trusted key"},
		"another build":      {buildDigest, payloadFor(buildImage, other2), key, "another build"},
		"another repository": {buildDigest, payloadFor(registryHost+"/acme/builds/scan", buildDigest), key, "another repository"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			reg := dt.NewRegistry(t)
			pushSignature(t, reg, "acme/builds/ocr", c.digest, c.payload, ecdsaSign(t, c.signer, c.payload))
			err := signatureFetcher(reg).VerifyImageSignature(context.Background(), creds, buildImage, buildDigest, trusted)
			if !errors.Is(err, catalogue.ErrSignatureRefused) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v", err)
			}
		})
	}

	t.Run("no signature", func(t *testing.T) {
		err := signatureFetcher(dt.NewRegistry(t)).VerifyImageSignature(context.Background(), creds, buildImage, buildDigest, trusted)
		if !errors.Is(err, catalogue.ErrSignatureRefused) {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("outside the repository", func(t *testing.T) {
		err := signatureFetcher(dt.NewRegistry(t)).VerifyImageSignature(context.Background(), creds, registryHost+"/elsewhere/ocr", buildDigest, trusted)
		if !errors.Is(err, catalogue.ErrRegistryRefused) {
			t.Fatalf("got %v", err)
		}
	})
}

func TestAnEd25519SignatureIsOverThePayload(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	trusted, _, err := catalogue.ParsePublicKey(pemOf(t, pub))
	if err != nil {
		t.Fatal(err)
	}
	reg := dt.NewRegistry(t)
	payload := payloadFor(buildImage, buildDigest)
	pushSignature(t, reg, "acme/builds/ocr", buildDigest, payload, ed25519.Sign(priv, payload))
	if err := signatureFetcher(reg).VerifyImageSignature(context.Background(), catalogue.Registry{Prefix: buildRepository}, buildImage, buildDigest, trusted); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyAPublicKeyIsTaken(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, _ := x509.MarshalECPrivateKey(key)
	for name, text := range map[string]string{
		"a private key": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})),
		"not PEM":       "ssh-ed25519 AAAA",
		"two keys":      pemOf(t, &key.PublicKey) + pemOf(t, &key.PublicKey),
	} {
		if _, _, err := catalogue.ParsePublicKey(text); err == nil {
			t.Errorf("%s was taken", name)
		}
	}
}
