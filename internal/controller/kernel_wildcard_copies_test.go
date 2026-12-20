/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/gentian-org/gentian-os/internal/layout"
)

func wildcardScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func wildcardSource(crt, key string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: kernelWildcardSourceSecretName, Namespace: layout.Namespace(layout.Edge)},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: []byte(crt), corev1.TLSPrivateKeyKey: []byte(key)},
	}
}

func wildcardNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func reconcileWildcard(t *testing.T, c client.Client) {
	t.Helper()
	if _, err := (&KernelWildcardReconciler{Client: c}).Reconcile(context.Background(), reconcile.Request{}); err != nil {
		t.Fatal(err)
	}
}

func wildcardCopy(t *testing.T, c client.Client, ns string) *corev1.Secret {
	t.Helper()
	got := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: kernelWildcardTLSSecretName}, got); err != nil {
		t.Fatalf("%s: %v", ns, err)
	}
	return got
}

// A renewal reaches every copy: the copy the installer made with the old
// certificate, and one in a namespace that had none, without an installer run.
func TestARenewedKernelWildcardReachesEveryCopy(t *testing.T) {
	edge, gitops, mail := layout.Namespace(layout.Edge), layout.Namespace(layout.GitOps), layout.System("mail")
	installed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: kernelWildcardTLSSecretName, Namespace: edge,
			Labels: map[string]string{"controller.cert-manager.io/fao": "true"},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: []byte("old"), corev1.TLSPrivateKeyKey: []byte("old-key")},
	}
	c := fake.NewClientBuilder().WithScheme(wildcardScheme(t)).WithObjects(
		wildcardNamespace(edge), wildcardNamespace(gitops), wildcardNamespace(mail),
		wildcardSource("new", "new-key"), installed,
	).Build()

	reconcileWildcard(t, c)

	for _, ns := range []string{edge, gitops, mail} {
		got := wildcardCopy(t, c, ns)
		if string(got.Data[corev1.TLSCertKey]) != "new" || string(got.Data[corev1.TLSPrivateKeyKey]) != "new-key" {
			t.Fatalf("%s holds %q, want the renewed certificate", ns, got.Data[corev1.TLSCertKey])
		}
		if got.Type != corev1.SecretTypeTLS {
			t.Fatalf("%s is of type %q", ns, got.Type)
		}
	}
	if wildcardCopy(t, c, edge).Labels["controller.cert-manager.io/fao"] != "true" {
		t.Fatal("the installer's copy lost the labels it carried")
	}

	// The next renewal follows too, and a CA the issuer names comes along.
	src := wildcardSource("newer", "newer-key")
	src.Data["ca.crt"] = []byte("ca")
	if err := c.Update(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	reconcileWildcard(t, c)
	for _, ns := range []string{edge, gitops, mail} {
		got := wildcardCopy(t, c, ns)
		if string(got.Data[corev1.TLSCertKey]) != "newer" || string(got.Data["ca.crt"]) != "ca" {
			t.Fatalf("%s did not follow the second renewal: %q", ns, got.Data[corev1.TLSCertKey])
		}
	}
}

// A namespace the cluster does not have is not a gap: a cluster without its
// own mail gets no mail namespace, and no copy is made for it.
func TestAKernelWildcardCopyIsMadeOnlyWhereTheNamespaceIs(t *testing.T) {
	edge, mail := layout.Namespace(layout.Edge), layout.System("mail")
	c := fake.NewClientBuilder().WithScheme(wildcardScheme(t)).WithObjects(
		wildcardNamespace(edge), wildcardSource("crt", "key"),
	).Build()

	reconcileWildcard(t, c)

	wildcardCopy(t, c, edge)
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: mail, Name: kernelWildcardTLSSecretName}, &corev1.Secret{}); !errors.IsNotFound(err) {
		t.Fatalf("a copy in a namespace the cluster does not have: %v", err)
	}
}

// Before the certificate is issued there is nothing to copy, and a copy
// already there is left as it is rather than emptied.
func TestNoKernelWildcardIsCopiedBeforeItIsIssued(t *testing.T) {
	edge := layout.Namespace(layout.Edge)
	for name, source := range map[string]*corev1.Secret{
		"no source": nil,
		"empty":     {ObjectMeta: metav1.ObjectMeta{Name: kernelWildcardSourceSecretName, Namespace: edge}, Type: corev1.SecretTypeTLS},
	} {
		t.Run(name, func(t *testing.T) {
			kept := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: kernelWildcardTLSSecretName, Namespace: edge},
				Type:       corev1.SecretTypeTLS,
				Data:       map[string][]byte{corev1.TLSCertKey: []byte("kept"), corev1.TLSPrivateKeyKey: []byte("kept-key")},
			}
			objs := []client.Object{wildcardNamespace(edge), kept}
			if source != nil {
				objs = append(objs, source)
			}
			c := fake.NewClientBuilder().WithScheme(wildcardScheme(t)).WithObjects(objs...).Build()

			reconcileWildcard(t, c)

			if got := wildcardCopy(t, c, edge); string(got.Data[corev1.TLSCertKey]) != "kept" {
				t.Fatalf("the copy was overwritten with %q", got.Data[corev1.TLSCertKey])
			}
		})
	}
}

// A copy that already holds the certificate is not written again, so a
// reconcile that changes nothing restarts no mail server.
func TestAnUnchangedKernelWildcardCopyIsNotWritten(t *testing.T) {
	edge := layout.Namespace(layout.Edge)
	c := fake.NewClientBuilder().WithScheme(wildcardScheme(t)).WithObjects(
		wildcardNamespace(edge), wildcardSource("crt", "key"),
	).Build()
	reconcileWildcard(t, c)
	before := wildcardCopy(t, c, edge).ResourceVersion

	reconcileWildcard(t, c)

	if after := wildcardCopy(t, c, edge).ResourceVersion; after != before {
		t.Fatalf("the copy was written again (%s → %s)", before, after)
	}
}
