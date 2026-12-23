/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package apprender

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// Branches of the values render no Composition fixture reaches.

func valuesTestInput(spec *gentianov1alpha1.ComponentProfileSpec) *Input {
	if spec.Package.Chart == nil {
		spec.Package.Chart = &gentianov1alpha1.ChartRef{Repository: "oci://example.invalid/x", Name: "x", Version: "1"}
	}
	return &Input{
		App:           "demo-app",
		Namespace:     "tenant-demo",
		TenantName:    "demo",
		ReleaseObject: "demo-app",
		HelmRelease:   "demo-app",
		KeepVolumes:   "demo-app-keep-volumes",
		ProfileName:   "demo-app",
		Profile:       spec,
	}
}

func valuesTestRender(t *testing.T, in *Input) (values map[string]interface{}, release, es *unstructured.Unstructured) {
	t.Helper()
	out := &Rendered{}
	if err := renderValues(in, out); err != nil {
		t.Fatal(err)
	}
	for _, obj := range out.Objects {
		switch obj.GetKind() {
		case "Release":
			release = obj
			values, _, _ = unstructured.NestedMap(obj.Object, "spec", "forProvider", "values")
		case "ExternalSecret":
			es = obj
		}
	}
	return values, release, es
}

func TestValuesMergeOverwriteIsSprigs(t *testing.T) {
	dst := map[string]interface{}{
		"keep":    "dst",
		"flag":    true,
		"list":    []interface{}{"a", "b"},
		"nested":  map[string]interface{}{"a": "1", "b": "2"},
		"empty":   map[string]interface{}{},
		"scalar":  "s",
		"dropped": "x",
	}
	valuesMergeOverwrite(dst, map[string]interface{}{
		"flag":    false,
		"list":    []interface{}{"c"},
		"nested":  map[string]interface{}{"b": "3", "c": "4"},
		"empty":   map[string]interface{}{"x": "y"},
		"scalar":  map[string]interface{}{"now": "a map"},
		"dropped": nil,
	})
	want := map[string]interface{}{
		"keep":    "dst",
		"flag":    false,
		"list":    []interface{}{"c"},
		"nested":  map[string]interface{}{"a": "1", "b": "3", "c": "4"},
		"empty":   map[string]interface{}{"x": "y"},
		"scalar":  map[string]interface{}{"now": "a map"},
		"dropped": nil,
	}
	if diff := cmp.Diff(want, dst); diff != "" {
		t.Errorf("merged (-want +got):\n%s", diff)
	}
}

func TestValuesTenantOverridesReplicasAndStandardPullSecrets(t *testing.T) {
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{
		Package: gentianov1alpha1.PackageSpec{
			ExtraValues: &runtime.RawExtension{Raw: []byte(`{"host":"app.${TENANT_DOMAIN}","node":"${NODE_IP}","enabled":true,"imagePullSecrets":[{"name":"own"}]}`)},
		},
	})
	replicas := int64(2)
	in.Replicas = &replicas
	in.ExtraValues = map[string]interface{}{"enabled": false}
	in.ClusterConfig = map[string]string{"node.ip": "10.0.0.1"}
	in.PullSecrets.Images = []string{"own", "tenant-pull"}
	in.ProfileAnnotations = map[string]string{"gentianos.io/standard-image-pull-secrets": "true"}

	values, _, _ := valuesTestRender(t, in)
	pull := []interface{}{map[string]interface{}{"name": "own"}, map[string]interface{}{"name": "tenant-pull"}}
	want := map[string]interface{}{
		"host":             "app.demo.example.org",
		"node":             "10.0.0.1",
		"enabled":          false,
		"replicaCount":     float64(2),
		"imagePullSecrets": pull,
		"global":           map[string]interface{}{"imagePullSecrets": pull},
		"podLabels":        map[string]interface{}{"gentianos.io/app": "demo-app", "gentianos.io/tenant": "demo"},
	}
	if diff := cmp.Diff(want, values); diff != "" {
		t.Errorf("values (-want +got):\n%s", diff)
	}
	if in.ExtraValues["enabled"] != false || len(in.ExtraValues) != 1 {
		t.Errorf("the input's values were changed: %v", in.ExtraValues)
	}
}

// A profile states its requests per tenant size. The block of the tenant's
// size is merged over the profile's extraValues, and what the tenant set for
// the app itself still wins over it. A size the profile leaves out, or a
// profile with no sizes, leaves extraValues as they are.
func TestValuesTakeTheBlockOfTheTenantsSize(t *testing.T) {
	requests := func(values map[string]interface{}) interface{} {
		got, _, _ := unstructured.NestedFieldNoCopy(values, "resources", "requests")
		return got
	}
	profile := func() *gentianov1alpha1.ComponentProfileSpec {
		return &gentianov1alpha1.ComponentProfileSpec{
			Package: gentianov1alpha1.PackageSpec{
				ExtraValues: &runtime.RawExtension{Raw: []byte(`{"resources":{"requests":{"cpu":"100m","memory":"512Mi"},"limits":{"memory":"2Gi"}}}`)},
				Sizes: &gentianov1alpha1.PackageSizes{
					Small: &runtime.RawExtension{Raw: []byte(`{"resources":{"requests":{"memory":"256Mi"}}}`)},
					Large: &runtime.RawExtension{Raw: []byte(`{"resources":{"requests":{"cpu":"1","memory":"2Gi"}}}`)},
				},
			},
		}
	}
	for _, c := range []struct {
		name, size string
		tenant     map[string]interface{}
		want       map[string]interface{}
	}{
		{"its size's block, over extraValues", "small", nil, map[string]interface{}{"cpu": "100m", "memory": "256Mi"}},
		{"another size's block", "large", nil, map[string]interface{}{"cpu": "1", "memory": "2Gi"}},
		{"a size the profile leaves out", "medium", nil, map[string]interface{}{"cpu": "100m", "memory": "512Mi"}},
		{"no size at all", "", nil, map[string]interface{}{"cpu": "100m", "memory": "512Mi"}},
		{"what the tenant set for the app wins", "large",
			map[string]interface{}{"resources": map[string]interface{}{"requests": map[string]interface{}{"memory": "3Gi"}}},
			map[string]interface{}{"cpu": "1", "memory": "3Gi"}},
	} {
		in := valuesTestInput(profile())
		in.Size, in.ExtraValues = c.size, c.tenant
		values, _, _ := valuesTestRender(t, in)
		if diff := cmp.Diff(c.want, requests(values)); diff != "" {
			t.Errorf("%s: requests (-want +got):\n%s", c.name, diff)
		}
		if limit, _, _ := unstructured.NestedString(values, "resources", "limits", "memory"); limit != "2Gi" {
			t.Errorf("%s: the limit beside the requests is %q, want the profile's 2Gi", c.name, limit)
		}
	}
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{Package: gentianov1alpha1.PackageSpec{
		ExtraValues: &runtime.RawExtension{Raw: []byte(`{"resources":{"requests":{"cpu":"100m"}}}`)},
	}})
	in.Size = "large"
	values, _, _ := valuesTestRender(t, in)
	if diff := cmp.Diff(map[string]interface{}{"cpu": "100m"}, requests(values)); diff != "" {
		t.Errorf("a profile with no sizes: requests (-want +got):\n%s", diff)
	}
}

func TestValuesDatabaseReadKeysAndIntegrations(t *testing.T) {
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{
		Package: gentianov1alpha1.PackageSpec{
			ValueMapping: &gentianov1alpha1.ValueMapping{
				Database: &gentianov1alpha1.DatabaseValueMapping{NameKey: "db.name", ReadNameKey: "db.readName"},
				Integrations: map[string]gentianov1alpha1.IntegrationValueMapping{
					"zeta":  {EndpointKey: "zeta.url", ClientKey: "zeta.client"},
					"alpha": {UserKey: "alpha.user"},
				},
			},
		},
	})
	_, release, es := valuesTestRender(t, in)
	var setNames, setKeys []string
	sets, _, _ := unstructured.NestedSlice(release.Object, "spec", "forProvider", "set")
	for _, s := range sets {
		m := s.(map[string]interface{})
		setNames = append(setNames, m["name"].(string))
		key, _, _ := unstructured.NestedString(m, "valueFrom", "secretKeyRef", "key")
		setKeys = append(setKeys, key)
	}
	if diff := cmp.Diff([]string{"db.name", "db.readName", "alpha.user"}, setNames); diff != "" {
		t.Errorf("set names (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"db-name", "db-name", "integration-alpha-user"}, setKeys); diff != "" {
		t.Errorf("set keys (-want +got):\n%s", diff)
	}
	// A contract's endpoint is a value the chart may go without: empty
	// until the contract is granted, and never one the release must set.
	var optional []string
	from, _, _ := unstructured.NestedSlice(release.Object, "spec", "forProvider", "valuesFrom")
	for _, f := range from {
		key, _, _ := unstructured.NestedString(f.(map[string]interface{}), "secretKeyRef", "key")
		isOptional, _, _ := unstructured.NestedBool(f.(map[string]interface{}), "secretKeyRef", "optional")
		if isOptional {
			optional = append(optional, key)
		}
	}
	if diff := cmp.Diff([]string{"values-integration-zeta-endpoint", "values-integration-zeta-client"}, optional); diff != "" {
		t.Errorf("optional reads (-want +got):\n%s", diff)
	}
	data, _, _ := unstructured.NestedSlice(es.Object, "spec", "data")
	var paths []string
	for _, d := range data {
		key, _, _ := unstructured.NestedString(d.(map[string]interface{}), "remoteRef", "key")
		paths = append(paths, key)
	}
	want := []string{
		"gentian-os/tenants/demo/apps/demo-app/database",
		"gentian-os/tenants/demo/contracts/alpha",
		"gentian-os/tenants/demo/contracts/zeta",
		// Once more: the client the contract's entry is signed in through.
		"gentian-os/tenants/demo/contracts/zeta",
	}
	if diff := cmp.Diff(want, paths); diff != "" {
		t.Errorf("ExternalSecret paths (-want +got):\n%s", diff)
	}
}

func TestValuesTrustAnchorJavaOpts(t *testing.T) {
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{
		Package: gentianov1alpha1.PackageSpec{
			ExtraValues: &runtime.RawExtension{Raw: []byte(`{"javaOpts":["-Xmx1g","-Djavax.net.ssl.trustStoreType=JKS"]}`)},
		},
	})
	in.ClusterConfig = map[string]string{"certificates.trustAnchorSecret": "cert-manager/gentian-root-ca-tls"}
	values, _, _ := valuesTestRender(t, in)
	want := []interface{}{
		"-Xmx1g",
		"-Djavax.net.ssl.trustStoreType=JKS",
		"-Djavax.net.ssl.trustStore=/opt/gentian-trust-anchor/truststore.jks",
		"-Djavax.net.ssl.trustStorePassword=changeit",
	}
	if diff := cmp.Diff(want, values["javaOpts"]); diff != "" {
		t.Errorf("javaOpts (-want +got):\n%s", diff)
	}
}

// A mapped schema role is read from its own record, beside the database's,
// and one the profile maps without declaring it is read from nowhere: its
// record is never written, and an entry naming it would hold the release.
func TestValuesSchemaRolesAreReadWhereDeclared(t *testing.T) {
	in := valuesTestInput(&gentianov1alpha1.ComponentProfileSpec{
		Package: gentianov1alpha1.PackageSpec{
			ValueMapping: &gentianov1alpha1.ValueMapping{
				Database: &gentianov1alpha1.DatabaseValueMapping{
					NameKey: "db.name",
					SchemaRoles: []gentianov1alpha1.SchemaRoleValueMapping{
						{Name: "runner", UserKey: "runner.db.user", PasswordKey: "runner.db.password", SchemaKey: "runner.db.schema"},
						{Name: "undeclared", UserKey: "other.user"},
					},
				},
			},
		},
		Requires: &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
			Database: &gentianov1alpha1.DatabaseRequirement{
				SchemaRoles: []gentianov1alpha1.DatabaseSchemaRole{{Name: "runner"}},
			},
		}},
	})
	_, release, es := valuesTestRender(t, in)
	set := map[string]string{}
	sets, _, _ := unstructured.NestedSlice(release.Object, "spec", "forProvider", "set")
	for _, s := range sets {
		m := s.(map[string]interface{})
		key, _, _ := unstructured.NestedString(m, "valueFrom", "secretKeyRef", "key")
		set[m["name"].(string)] = key
	}
	want := map[string]string{
		"db.name":            "db-name",
		"runner.db.user":     "db-role-runner-user",
		"runner.db.password": "db-role-runner-password",
		"runner.db.schema":   "db-role-runner-schema",
	}
	if diff := cmp.Diff(want, set); diff != "" {
		t.Errorf("set entries (-want +got):\n%s", diff)
	}
	read := map[string]string{}
	data, _, _ := unstructured.NestedSlice(es.Object, "spec", "data")
	for _, d := range data {
		m := d.(map[string]interface{})
		path, _, _ := unstructured.NestedString(m, "remoteRef", "key")
		read[m["secretKey"].(string)] = path
	}
	wantRead := map[string]string{
		"db-name":                 "gentian-os/tenants/demo/apps/demo-app/database",
		"db-role-runner-user":     "gentian-os/tenants/demo/apps/demo-app/database-roles/runner",
		"db-role-runner-password": "gentian-os/tenants/demo/apps/demo-app/database-roles/runner",
		"db-role-runner-schema":   "gentian-os/tenants/demo/apps/demo-app/database-roles/runner",
	}
	if diff := cmp.Diff(wantRead, read); diff != "" {
		t.Errorf("ExternalSecret reads (-want +got):\n%s", diff)
	}
}
