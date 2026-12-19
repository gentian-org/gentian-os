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
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
)

func brandReaderProfile(declares bool) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: "desktop"}}
	p.Spec.Package.ValueMapping = &gentianov1alpha1.ValueMapping{Branding: &gentianov1alpha1.BrandingValueMapping{
		SecretNameKey: "brandingStorage.secretName", AvailableKey: "brandingStorage.available"}}
	if declares {
		p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
			Storage: &gentianov1alpha1.StorageRequirement{Branding: &gentianov1alpha1.BrandingStorageRequirement{}}}}
	}
	return p
}

func completeJob(t *testing.T, c client.Client, name string) {
	t.Helper()
	job := &batchv1.Job{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: name, Namespace: s3Namespace}, job); err != nil {
		t.Fatalf("Job %s: %v", name, err)
	}
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := c.Status().Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
}

// A component that declares the brand's images gets a key that reads the
// background prefix and nothing else, delivered in a Secret of its own once
// the store knows it; one that stops declaring it loses the identity and the
// Secret.
func TestABrandReaderIsGivenAReadOnlyKeyAndLosesItAgain(t *testing.T) {
	ctx := context.Background()
	c, vault := openBaoSnapshotsFixture(t)
	r := &TenantReconciler{Client: c, Seeder: secrets.NewSeeder(vault, nil).WithMode(randomMode)}
	tenant := &gentianov1alpha1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}
	tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "desktop"}}
	profiles := map[string]*gentianov1alpha1.ComponentProfile{"desktop": brandReaderProfile(true)}

	// First pass: the key is seeded and handed to the Job that makes the
	// identity; nothing is delivered yet.
	state, err := r.ensureBrandReaders(ctx, tenant, profiles)
	if err != nil || len(state.served) != 0 || len(state.waiting) != 1 {
		t.Fatalf("first pass: %+v %v", state, err)
	}
	rec := vault.data[brandReaderPath("acme", "desktop")]
	if rec["bucket"] != "kernel-branding" || rec["access-key"] == "" {
		t.Fatalf("the vault holds %v", rec)
	}
	job := &batchv1.Job{}
	if err := c.Get(ctx, types.NamespacedName{Name: "s3-branding-acme-desktop", Namespace: s3Namespace}, job); err != nil {
		t.Fatal(err)
	}
	script := job.Spec.Template.Spec.Containers[0].Command[2]
	for _, want := range []string{"-user=branding_acme_desktop", "-buckets=kernel-branding/background/*", "-actions=Read -apply"} {
		if !strings.Contains(script, want) {
			t.Errorf("the identity is not made read-only on the background prefix: lacks %q", want)
		}
	}
	if job.Spec.Template.Labels[backup.ObjectStorageShellLabel] != "true" {
		t.Fatalf("the Job's pod is not one the object store admits")
	}
	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Value == rec["secret-key"] {
			t.Fatalf("the key is in the Job's spec as %s", e.Name)
		}
	}

	// The Job succeeds: the Secret is delivered, the Job's copy of the key
	// goes.
	completeJob(t, c, job.Name)
	if state, err := r.ensureBrandReaders(ctx, tenant, profiles); err != nil || len(state.served) != 1 {
		t.Fatalf("after the Job: %+v %v", state, err)
	}
	reader := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: "branding-reader-desktop", Namespace: tenant.NamespaceName()}, reader); err != nil {
		t.Fatal(err)
	}
	if string(reader.Data[brandReaderSecretKeyKey]) != rec["secret-key"] || string(reader.Data[brandReaderBucketKey]) != "kernel-branding" ||
		string(reader.Data[brandReaderEndpointKey]) != testS3Endpoint {
		t.Fatalf("the reader's Secret = %v", reader.Data)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: job.Name, Namespace: s3Namespace}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Job's key Secret outlived its run: %v", err)
	}

	// The chart is told the Secret's name once it is there.
	comp := &gentianov1alpha1.Component{ObjectMeta: metav1.ObjectMeta{Name: "desktop", Namespace: tenant.NamespaceName()}}
	values, err := brandReaderValues(ctx, c, comp, profiles["desktop"])
	if err != nil {
		t.Fatal(err)
	}
	storage, _ := values["brandingStorage"].(map[string]interface{})
	if storage["secretName"] != "branding-reader-desktop" || storage["available"] != true {
		t.Fatalf("values = %v", values)
	}

	// The profile stops declaring it: the identity is removed first, then
	// the Secret and the Jobs.
	profiles["desktop"] = brandReaderProfile(false)
	if state, err := r.ensureBrandReaders(ctx, tenant, profiles); err != nil || len(state.removed) != 0 {
		t.Fatalf("removal, first pass: %+v %v", state, err)
	}
	removal := &batchv1.Job{}
	if err := c.Get(ctx, types.NamespacedName{Name: "s3-branding-rm-acme-desktop", Namespace: s3Namespace}, removal); err != nil {
		t.Fatal(err)
	}
	if script := removal.Spec.Template.Spec.Containers[0].Command[2]; !strings.Contains(script, `s3.configure -user=branding_acme_desktop -delete -apply`) ||
		strings.Contains(script, "bucket.delete") {
		t.Fatalf("the removal does more or less than remove the identity:\n%s", script)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(reader), &corev1.Secret{}); err != nil {
		t.Fatalf("the Secret went before the identity: %v", err)
	}
	completeJob(t, c, removal.Name)
	if state, err := r.ensureBrandReaders(ctx, tenant, profiles); err != nil || len(state.removed) != 1 {
		t.Fatalf("removal, second pass: %+v %v", state, err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(reader), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Secret outlived the identity: %v", err)
	}
	values, _ = brandReaderValues(ctx, c, comp, brandReaderProfile(true))
	if storage, _ := values["brandingStorage"].(map[string]interface{}); storage["secretName"] != "" || storage["available"] != false {
		t.Fatalf("values without the Secret = %v", values)
	}
}
