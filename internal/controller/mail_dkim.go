/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// The DKIM keys a tenant's mail is signed with.

package controller

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// ensureDKIMSecret creates a DKIM RSA-2048 private key Secret in the kernel namespace
// if one does not already exist. The kernel namespace is used so that the shared Rspamd
// instance can read the key directly.
//
// Returns the base64-encoded PKIX DER public key suitable for publishing in a DKIM TXT
// record, or "" when the secret was just created (will be derived on the next pass).
func (r *TenantReconciler) ensureDKIMSecret(ctx context.Context, tenant *gentianov1alpha1.Tenant) (string, error) {
	pub, _, err := r.ensureDKIMKeyPair(ctx, dkimSecretName(tenant.Name), map[string]string{
		tenantLabel:    tenant.Name,
		managedByLabel: managedByValue,
	})
	return pub, err
}

// ensureDKIMKeyPair creates or reads a DKIM key Secret by name, returning the
// base64 PKIX public key for the DNS record and the PEM private key for Postfix.
//
// Named rather than tenant-scoped because the kernel domain needs a key on the
// same terms as a tenant: generated once, never rotated, and published from the
// same value that signs. Leaving the kernel domain's key to the image instead
// meant the image generated a new one whenever it restarted, so the record
// published for the old key stayed in DNS and every kernel-domain signature
// failed verification — a state strictly worse than not signing at all.
func (r *TenantReconciler) ensureDKIMKeyPair(ctx context.Context, secretName string, labels map[string]string) (string, []byte, error) {
	existing := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: mailNamespace}, existing)
	if err == nil {
		// Secret already exists — derive the public key from the stored private key.
		privPEM, ok := existing.Data["tls.key"]
		if !ok {
			return "", nil, fmt.Errorf("DKIM secret %s/%s is missing key tls.key", mailNamespace, secretName)
		}
		block, _ := pem.Decode(privPEM)
		if block == nil {
			return "", nil, fmt.Errorf("DKIM secret %s/%s: tls.key is not valid PEM", mailNamespace, secretName)
		}
		priv, parseErr := x509.ParsePKCS1PrivateKey(block.Bytes)
		if parseErr != nil {
			return "", nil, fmt.Errorf("parse DKIM private key in %s/%s: %w", mailNamespace, secretName, parseErr)
		}
		pubDER, marshalErr := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		if marshalErr != nil {
			return "", nil, fmt.Errorf("marshal DKIM public key for %s/%s: %w", mailNamespace, secretName, marshalErr)
		}
		return base64.StdEncoding.EncodeToString(pubDER), privPEM, nil
	}
	if !errors.IsNotFound(err) {
		return "", nil, err
	}

	// Generate a fresh RSA-2048 key pair.
	priv, err := rsa.GenerateKey(rand.Reader, dkimKeySize)
	if err != nil {
		return "", nil, fmt.Errorf("generate DKIM RSA key for %s: %w", secretName, err)
	}
	privDER := x509.MarshalPKCS1PrivateKey(priv)
	privPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: privDER})
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		return "", nil, fmt.Errorf("marshal DKIM public key for %s: %w", secretName, err)
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: mailNamespace,
			Labels:    labels,
		},
		Data: map[string][]byte{
			"tls.key": privPEM,
		},
	}
	if err := r.Create(ctx, secret); err != nil {
		return "", nil, fmt.Errorf("create DKIM secret %s/%s: %w", mailNamespace, secretName, err)
	}
	return base64.StdEncoding.EncodeToString(pubDER), privPEM, nil
}
