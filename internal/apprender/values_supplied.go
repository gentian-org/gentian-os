/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package apprender

import (
	"encoding/json"
	"errors"
	"fmt"
	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"strings"

	"github.com/gentian-org/gentian-os/internal/credentialprobe"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// suppliedCredentials asks for each credential only a person can provide
// (spec.secrets.supplied): a CredentialRequirement of the tenant, which its
// Admin Console lists and the custodian writes to, and a probe beside it,
// an ExternalSecret that makes no Secret and exists for ESO's Ready
// condition, which the custodian reads. Rendered here so that neither can
// drift from the path the app's ExternalSecret reads.
func (r *valuesRender) suppliedCredentials() ([]*unstructured.Unstructured, error) {
	supplied := r.supplied()
	if len(supplied) == 0 {
		return nil, nil
	}
	// The probe goes where the custodian looks for every probe; one placed
	// anywhere else is a requirement that reads unsatisfied for ever.
	kernelNs := r.in.ClusterConfig["kernel.controlNamespace"]
	if kernelNs == "" {
		return nil, errors.New("cluster-config carries no kernel.controlNamespace, which the credential probes of a supplied secret are placed in")
	}
	var objs []*unstructured.Unstructured
	for _, sc := range supplied {
		waits := fmt.Sprintf("The app %s waits for it until it is set here.", r.in.App)
		// Nothing is installed for a component without a chart, so nothing
		// of it waits.
		if sc.Optional || r.spec.Package.Chart == nil {
			waits = fmt.Sprintf("The app %s goes without it until it is set here.", r.in.App)
		}
		objs = append(objs, SuppliedRequirement(r.tenant, r.in.App, kernelNs, r.in.Consumer, sc, waits)...)
	}
	return objs, nil
}

// SuppliedRequirement is the CredentialRequirement of one supplied
// credential of one component of a tenant, and its probe in the namespace
// the custodian looks for probes in. waits says, for the person who sets
// it, what waits for it. Nil for an entry that names no field.
func SuppliedRequirement(tenant, app, kernelNs string, consumer gentianov1alpha1.CredentialConsumer, sc gentianov1alpha1.SuppliedSecret, waits string) []*unstructured.Unstructured {
	if sc.Name == "" || len(sc.Fields) == 0 {
		return nil
	}
	reqName := secrets.SuppliedRequirementName(tenant, app, sc.Name)
	path := secrets.CategoryPath(tenant, app, "supplied/"+sc.Name)
	display := sc.DisplayName
	if display == "" {
		display = sc.Name
	}
	var fields, data []interface{}
	for _, f := range sc.Fields {
		if f.Key == "" || f.ValuePath == "" {
			continue
		}
		format := f.Format
		if format == "" {
			format = "string"
		}
		field := map[string]interface{}{"key": f.Key, "format": format, "secret": !f.Public}
		if f.Example != "" {
			field["example"] = f.Example
		}
		fields = append(fields, field)
		data = append(data, secrets.RemoteRef(f.Key, path, f.Key))
	}

	req := valuesObject("gentianos.io/v1alpha1", "CredentialRequirement", reqName, "")
	// Tenant-scoped, and grouped under the app in the console by the
	// provider label.
	req.SetLabels(map[string]string{
		"gentianos.io/credential-phase":    "runtime",
		"gentianos.io/credential-scope":    "tenant",
		"gentianos.io/credential-provider": app,
		"gentianos.io/tenant":              tenant,
	})
	spec := map[string]interface{}{
		"displayName": display,
		"description": strings.TrimSpace(strings.TrimSpace(sc.Description) + " " + waits),
		"phase":       "runtime",
		"scope":       "tenant",
		"tenant":      tenant,
		"vaultPath":   path,
		"validate":    map[string]interface{}{"type": "noop"},
		"consumedBy": []interface{}{map[string]interface{}{
			"kind": consumer.Kind,
			"name": consumer.Name,
		}},
	}
	// A credential with no mapped field has a null field list, as the
	// Composition wrote it.
	spec["fields"] = nil
	if fields != nil {
		spec["fields"] = fields
	}
	req.Object["spec"] = spec

	probe := secrets.ExternalSecret(credentialprobe.Prefix+reqName, kernelNs, secrets.KernelStore,
		map[string]interface{}{"creationPolicy": "None"}, data)
	probe.SetLabels(map[string]string{
		"gentianos.io/credential-requirement": reqName,
		"gentianos.io/credential-phase":       "runtime",
		"gentianos.io/credential-scope":       "tenant",
	})
	return []*unstructured.Unstructured{req, probe}
}

// RenderWithoutRelease renders what the platform keeps for a component that
// installs nothing, a bridge: the client programs sign people in through to
// reach its token entry, while one is served (in.TokenEntry), and the
// requirement of each credential only a person can provide
// (spec.secrets.supplied). What an earlier render made and this one does
// not goes.
func RenderWithoutRelease(in *Input) (*Rendered, error) {
	if in.Profile == nil {
		return nil, fmt.Errorf("no profile to render %s from", in.App)
	}
	out := &Rendered{}
	out.add(newIdentityScope(in).tokenEntryClient()...)
	r := &valuesRender{in: in, spec: in.Profile, tenant: in.Tenant(), ns: in.Namespace}
	supplied, err := r.suppliedCredentials()
	if err != nil {
		return nil, err
	}
	out.add(supplied...)
	return out, nil
}

// DeviceClientValues are the chart values of the public clients people sign
// in as by device code among clients: clients.<name> with the issuer, the
// id and device. Nil where there is none.
func DeviceClientValues(clients []SignInClient) map[string]interface{} {
	out := map[string]interface{}{}
	for _, c := range clients {
		if c.Name == "" || c.Issuer == "" || c.DeviceID == "" {
			continue
		}
		out[c.Name] = map[string]interface{}{"issuer": c.Issuer, "id": c.DeviceID, "device": true}
	}
	if len(out) == 0 {
		return nil
	}
	return map[string]interface{}{"clients": out}
}

// signInClients are the ExternalSecrets of the clients registered by hand
// the tenant's bridges name (in.SignInClients), one each, so that one that
// is not set keeps no other from the release. Each reads the two fields of
// the bridge's supplied credential and makes a Secret holding one values
// document, clients.<name> with the issuer, the id and the secret, which
// the release reads as optional valuesFrom: the chart goes without the
// client until the tenant's administrator sets it, and without a document
// while either field is empty.
func (r *valuesRender) signInClients(v *valuesSensitive) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, c := range r.in.SignInClients {
		if c.Name == "" || c.Issuer == "" || c.Bridge == "" || c.Credential == "" || c.IDKey == "" || c.SecretKey == "" {
			continue
		}
		name := r.in.App + "-client-" + c.Name
		path := secrets.CategoryPath(r.tenant, c.Bridge, "supplied/"+c.Credential)
		// The document is written whole, so that the name and the issuer
		// are quoted as JSON, and the two values are put in afterwards as
		// what the store's template fills in. Neither may carry a template
		// of its own into it.
		if strings.Contains(c.Name+c.Issuer, "{{") || strings.Contains(c.Name+c.Issuer, "}}") {
			continue
		}
		const idMark, secretMark = "\x00id\x00", "\x00secret\x00"
		whole, err := json.Marshal(map[string]interface{}{"clients": map[string]interface{}{
			c.Name: map[string]interface{}{"issuer": c.Issuer, "id": idMark, "secret": secretMark},
		}})
		if err != nil {
			continue
		}
		quoted := func(mark string) string { q, _ := json.Marshal(mark); return string(q) }
		document := strings.NewReplacer(
			quoted(idMark), `{{ index . "id" | toJson }}`,
			quoted(secretMark), `{{ index . "secret" | toJson }}`,
		).Replace(string(whole))
		document = `{{ if and (index . "id") (index . "secret") }}` + document + `{{ end }}`
		target := map[string]interface{}{
			"name":           name,
			"creationPolicy": "Owner",
			"deletionPolicy": "Delete",
			"template": map[string]interface{}{
				"engineVersion": "v2",
				"mergePolicy":   "Replace",
				"data":          map[string]interface{}{"values": document},
			},
		}
		data := []interface{}{
			secrets.RemoteRef("id", path, c.IDKey),
			secrets.RemoteRef("secret", path, c.SecretKey),
		}
		out = append(out, secrets.ExternalSecret(name, r.ns, secrets.TenantStore(r.tenant), target, data))
		v.valuesFrom = append(v.valuesFrom, optionalValuesFrom(name, r.ns, "values"))
	}
	return out
}
