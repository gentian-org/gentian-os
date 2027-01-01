/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package apprender

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// A bridge installs nothing and still asks a person for a credential: its
// render carries the requirement the Admin Console lists and the probe the
// custodian reads, and nothing of it is said to wait.
func TestABridgeThatInstallsNothingAsksForItsCredential(t *testing.T) {
	in := &Input{
		App: "tracker", Namespace: "tenant-demo", TenantName: "demo", ProfileName: "tracker",
		Consumer: gentianov1alpha1.CredentialConsumer{Kind: "Component", Name: "tracker"},
		Profile: &gentianov1alpha1.ComponentProfileSpec{
			Secrets: &gentianov1alpha1.ComponentSecrets{Supplied: []gentianov1alpha1.SuppliedSecret{{
				Name: "app", DisplayName: "Registered app",
				Fields: []gentianov1alpha1.SuppliedField{
					{Key: "client_id", ValuePath: "id", Public: true},
					{Key: "client_secret", ValuePath: "secret"},
				},
			}}},
		},
		ClusterConfig: map[string]string{"kernel.controlNamespace": "kernel-control"},
		Observed:      map[string]*unstructured.Unstructured{},
	}
	out, err := RenderWithoutRelease(in)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]*unstructured.Unstructured{}
	for _, o := range out.Objects {
		kinds[o.GetKind()] = o
	}
	req, probe := kinds["CredentialRequirement"], kinds["ExternalSecret"]
	if len(out.Objects) != 2 || req == nil || probe == nil {
		t.Fatalf("%d objects, want the requirement and its probe", len(out.Objects))
	}
	path, _, _ := unstructured.NestedString(req.Object, "spec", "vaultPath")
	if path != "gentian-os/tenants/demo/apps/tracker/supplied/app" {
		t.Errorf("the requirement is stored at %s", path)
	}
	description, _, _ := unstructured.NestedString(req.Object, "spec", "description")
	if !strings.Contains(description, "goes without it") {
		t.Errorf("the requirement says %q of a component that installs nothing", description)
	}
	if probe.GetNamespace() != "kernel-control" {
		t.Errorf("the probe is in %s", probe.GetNamespace())
	}
}

// The clients the tenant's bridges name reach the chart that keeps people's
// connections as values documents of their own, read from where each
// bridge's credential is stored, and the release goes without one that is
// not set.
func TestSignInClientsReachTheReleaseAsOptionalValues(t *testing.T) {
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{})
	in.SignInClients = []SignInClient{
		{Name: "tracker-tools", Issuer: "https://auth.example/login", Bridge: "tracker", Credential: "app", IDKey: "client_id", SecretKey: "client_secret"},
		{Name: "unnamed"},
		// A public client holds no secret: nothing is read from the store.
		{Name: "forge-tools", Issuer: "https://forge.example", Bridge: "forge", DeviceID: "public-1"},
		// Nothing a profile writes is carried into the store's template.
		{Name: "sly", Issuer: "https://auth.example/{{ .secret }}", Bridge: "sly", Credential: "app", IDKey: "client_id", SecretKey: "client_secret"},
	}
	out := &Rendered{}
	if err := renderValues(in, out); err != nil {
		t.Fatal(err)
	}
	var secret, release *unstructured.Unstructured
	for _, o := range out.Objects {
		switch {
		case o.GetKind() == "ExternalSecret" && o.GetName() == in.App+"-client-tracker-tools":
			secret = o
		case o.GetKind() == "ExternalSecret" && strings.Contains(o.GetName(), "-client-"):
			t.Errorf("a client that is not to be read is read: %s", o.GetName())
		case o.GetKind() == "Release":
			release = o
		}
	}
	if secret == nil || release == nil {
		t.Fatalf("the client's ExternalSecret %v, the release %v", secret != nil, release != nil)
	}
	data, _, _ := unstructured.NestedSlice(secret.Object, "spec", "data")
	read := map[string]string{}
	for _, d := range data {
		entry := d.(map[string]interface{})
		ref := entry["remoteRef"].(map[string]interface{})
		if ref["key"] != "gentian-os/tenants/"+in.Tenant()+"/apps/tracker/supplied/app" {
			t.Errorf("read from %v", ref["key"])
		}
		read[entry["secretKey"].(string)] = ref["property"].(string)
	}
	if read["id"] != "client_id" || read["secret"] != "client_secret" {
		t.Errorf("the fields read: %v", read)
	}
	document, _, _ := unstructured.NestedString(secret.Object, "spec", "target", "template", "data", "values")
	for _, want := range []string{`{"clients":{"tracker-tools":{"id":{{ index . "id" | toJson }},"issuer":"https://auth.example/login","secret":{{ index . "secret" | toJson }}}}}`, `{{ if and (index . "id") (index . "secret") }}`} {
		if !strings.Contains(document, want) {
			t.Errorf("the values document %q lacks %q", document, want)
		}
	}
	valuesFrom, _, _ := unstructured.NestedSlice(release.Object, "spec", "forProvider", "valuesFrom")
	found := false
	for _, v := range valuesFrom {
		ref, _ := v.(map[string]interface{})["secretKeyRef"].(map[string]interface{})
		if ref["name"] == secret.GetName() && ref["key"] == "values" {
			found = ref["optional"] == true
		}
	}
	if !found {
		t.Errorf("the release does not read the client as optional values: %v", valuesFrom)
	}
}
