/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package kernelnet

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/gentian-org/gentian-os/internal/kernel/netpolicy"
	"github.com/gentian-org/gentian-os/internal/layout"
)

const (
	repoRoot     = "../../.."
	manifestPath = "kernel/security/network-policies/kernel-network-policies.yaml"
)

func load(t *testing.T) *Inventory {
	t.Helper()
	inv, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

// What the installer applies is what the inventory says, to the byte.
func TestTheManifestIsTheInventorys(t *testing.T) {
	want, err := load(t).Manifest()
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(repoRoot, manifestPath))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s is not what the inventory generates: run `make gen-kernel-network-policies`", manifestPath)
	}
}

// Every kernel namespace has one policy that selects every pod, which is
// what refuses an ingress nothing lists. Every policy but kernel-egress is
// ingress only, so that none of them gives a pod egress semantics; none is
// in a namespace that is not a kernel one, and the mail namespaces in
// particular carry none of these.
func TestEveryKernelNamespaceRefusesByDefault(t *testing.T) {
	inv := load(t)
	policies := inv.Policies()
	kernel := map[string]bool{}
	for _, ns := range layout.KernelNamespaces() {
		kernel[ns] = false
	}
	for _, p := range policies {
		if _, ok := kernel[p.Namespace]; !ok {
			t.Errorf("%s/%s: not a kernel namespace", p.Namespace, p.Name)
		}
		if p.Name == EgressPolicyName {
			continue // TestClusterEgressStaysInTheCluster
		}
		if len(p.Spec.PolicyTypes) != 1 || p.Spec.PolicyTypes[0] != networkingv1.PolicyTypeIngress {
			t.Errorf("%s/%s: policyTypes %v; only %s restricts egress", p.Namespace, p.Name, p.Spec.PolicyTypes, EgressPolicyName)
		}
		if len(p.Spec.Egress) != 0 {
			t.Errorf("%s/%s restricts egress", p.Namespace, p.Name)
		}
		if p.Labels[PolicyLabel] != "true" {
			t.Errorf("%s/%s lacks the label the installer removes it by", p.Namespace, p.Name)
		}
		for _, rule := range p.Spec.Ingress {
			for _, peer := range rule.From {
				if peer.IPBlock != nil {
					t.Errorf("%s/%s names an address block; node and API server addresses differ per cluster", p.Namespace, p.Name)
				}
			}
		}
		if p.Name == NamespacePolicyName && len(p.Spec.PodSelector.MatchLabels) == 0 && len(p.Spec.PodSelector.MatchExpressions) == 0 {
			kernel[p.Namespace] = true
		}
	}
	for ns, has := range kernel {
		if !has {
			t.Errorf("%s has no policy selecting every pod", ns)
		}
	}
	for _, e := range inv.Excluded {
		for _, p := range policies {
			if p.Namespace == e.Namespace {
				t.Errorf("%s is %s's to write rules for, and %s is in it", e.Namespace, e.Owner, p.Name)
			}
		}
	}
	for _, want := range []string{"system-mail", "system-mail-dmz"} {
		found := false
		for _, e := range inv.Excluded {
			found = found || e.Namespace == want
		}
		if !found {
			t.Errorf("%s is no longer listed as excluded", want)
		}
	}
}

func nsLabels(name string) map[string]string {
	l := map[string]string{nameLabel: name}
	switch {
	case strings.HasPrefix(name, "kernel-"):
		l[layout.LabelTier] = string(layout.TierKernel)
		l[layout.LabelFunction] = strings.TrimPrefix(name, "kernel-")
	case strings.HasSuffix(name, "-dmz") && strings.HasPrefix(name, "tenant-"):
		l[layout.LabelTier] = string(layout.TierTenantDMZ)
	case strings.HasPrefix(name, "tenant-"):
		l[layout.LabelTier] = string(layout.TierTenant)
	case strings.HasSuffix(name, "-dmz") && strings.HasPrefix(name, "system-"):
		l[layout.LabelTier] = string(layout.TierSystemDMZ)
	case strings.HasPrefix(name, "system-"):
		l[layout.LabelTier] = string(layout.TierSystem)
	}
	return l
}

func at(namespace string, podLabels map[string]string) pod {
	return pod{namespace: namespace, nsLabels: nsLabels(namespace), labels: podLabels}
}

// sources are pods a peer stands for: one per namespace it names.
func sources(p Peer) []pod {
	var out []pod
	if p.Namespace != "" {
		out = append(out, at(p.Namespace, p.PodLabels))
	}
	for _, ns := range p.Namespaces {
		out = append(out, at(ns, p.PodLabels))
	}
	for _, tier := range p.Tier {
		if tier == "tenant" {
			out = append(out, at("tenant-acme", map[string]string{"app.kubernetes.io/instance": "tenant-acme-desktop"}))
			out = append(out, at("tenant-platform", map[string]string{"app.kubernetes.io/instance": "tenant-platform-admin-console"}))
		}
	}
	return out
}

// Every caller the inventory names is admitted by the policies made from it,
// and every port it calls open admits a pod from nowhere in particular.
func TestEveryInventoriedCallerIsAdmitted(t *testing.T) {
	inv := load(t)
	policies := inv.Policies()
	stranger := at("default", map[string]string{"app": "stranger"})
	for _, ns := range inv.Namespaces {
		for _, w := range ns.Workloads {
			dst := at(ns.Name, w.PodLabels)
			for _, p := range w.Ports {
				for _, f := range p.From {
					srcs := sources(inv.Peers[f.Peer])
					if len(srcs) == 0 {
						t.Errorf("%s/%s port %d: peer %s names nobody", ns.Name, w.Name, p.Port, f.Peer)
					}
					for _, src := range srcs {
						if !admitted(policies, src, dst, p.Port) {
							t.Errorf("%s/%s port %d refuses %s from %s %v", ns.Name, w.Name, p.Port, f.Peer, src.namespace, src.labels)
						}
					}
				}
				if p.Open != "" && !admitted(policies, stranger, dst, p.Port) {
					t.Errorf("%s/%s port %d is open and refuses a pod of another namespace", ns.Name, w.Name, p.Port)
				}
				if p.Closed != "" && admitted(policies, stranger, dst, p.Port) {
					t.Errorf("%s/%s port %d is closed and admits a pod of another namespace", ns.Name, w.Name, p.Port)
				}
				if len(p.From) > 0 && admitted(policies, stranger, dst, p.Port) {
					t.Errorf("%s/%s port %d names its callers and admits a pod of another namespace", ns.Name, w.Name, p.Port)
				}
			}
		}
	}
}

var (
	chart = func(component string) map[string]string {
		return map[string]string{"app.kubernetes.io/name": "gentian-os", "app.kubernetes.io/instance": "gentian-os", "app.kubernetes.io/component": component}
	}
	envoyPod = map[string]string{"app.kubernetes.io/name": "envoy", "app.kubernetes.io/component": "proxy", "app.kubernetes.io/managed-by": "envoy-gateway", "gateway.envoyproxy.io/owning-gatewayclass": "gentian-envoy"}
	// A proxy pod of the fleet for outgoing connections: the label
	// every proxy pod has, and not the inbound class.
	otherFleet = map[string]string{"app.kubernetes.io/name": "envoy", "app.kubernetes.io/component": "proxy", "app.kubernetes.io/managed-by": "envoy-gateway", "gateway.envoyproxy.io/owning-gatewayclass": "gentian-envoy-out"}
	// A proxy pod of the fleet for inside entries.
	insideFleet = map[string]string{"app.kubernetes.io/name": "envoy", "app.kubernetes.io/component": "proxy", "app.kubernetes.io/managed-by": "envoy-gateway", "gateway.envoyproxy.io/owning-gatewayclass": "gentian-envoy-inside"}
	openfgaPod  = map[string]string{"app.kubernetes.io/name": "openfga", "app.kubernetes.io/instance": "gentian-openfga"}
	openbaoPod  = map[string]string{"app.kubernetes.io/name": "openbao", "app.kubernetes.io/instance": "openbao"}
	transitPod  = map[string]string{"app.kubernetes.io/name": "openbao", "app.kubernetes.io/instance": "openbao-transit"}
	keycloakPod = map[string]string{"app.kubernetes.io/name": "keycloakx", "app.kubernetes.io/instance": "gentian-idp-keycloak"}
	postgresPod = map[string]string{"cnpg.io/cluster": "kernel-postgres", "cnpg.io/podRole": "instance"}
	tenantApp   = at("tenant-acme", map[string]string{"gentianos.io/app": "nextcloud"})
	tenantDMZ   = at("tenant-acme-dmz", map[string]string{"app.kubernetes.io/name": "perimeter-proxy"})
)

// The flows a fresh install and a running cluster cannot do without, each by
// the pods' real labels. The inventory's own test above asks the same of
// every line; these are written out so that a reader sees them, and so that
// the flows inside a namespace -- which the inventory lists as `also` -- are
// asked too.
func TestTheFlowsAClusterNeeds(t *testing.T) {
	policies := load(t).Policies()
	for _, f := range []struct {
		what string
		src  pod
		dst  pod
		port int32
	}{
		{"Envoy asks the bouncer", at("kernel-edge", envoyPod), at("kernel-edge", chart("bouncer")), 9001},
		{"Envoy fetches its configuration", at("kernel-edge", envoyPod), at("kernel-edge", map[string]string{"control-plane": "envoy-gateway"}), 18000},
		{"the outgoing fleet fetches its configuration", at("kernel-edge", otherFleet), at("kernel-edge", map[string]string{"control-plane": "envoy-gateway"}), 18000},
		{"the inside fleet fetches its configuration", at("kernel-edge", insideFleet), at("kernel-edge", map[string]string{"control-plane": "envoy-gateway"}), 18000},
		{"a component calls an inside entry", tenantApp, at("kernel-edge", insideFleet), 10443},
		{"the bouncer asks OpenFGA", at("kernel-edge", chart("bouncer")), at("kernel-authorization", openfgaPod), 8080},
		{"the bouncer reads Keycloak's keys", at("kernel-edge", chart("bouncer")), at("kernel-authentication", keycloakPod), 8080},
		{"Envoy routes id.<kernel> to Keycloak", at("kernel-edge", envoyPod), at("kernel-authentication", keycloakPod), 8080},
		{"Envoy routes headlamp.<kernel>", at("kernel-edge", envoyPod), at("kernel-observability", map[string]string{"app.kubernetes.io/name": "headlamp"}), 4466},
		{"Headlamp reaches kube-oidc-proxy", at("kernel-observability", map[string]string{"app.kubernetes.io/name": "headlamp"}), at("kernel-observability", map[string]string{"app.kubernetes.io/name": "kube-oidc-proxy"}), 8443},
		{"the operator writes the authorization model", at("kernel-control", chart("operator")), at("kernel-authorization", openfgaPod), 8080},
		{"the director asks OpenFGA", at("kernel-control", chart("director")), at("kernel-authorization", openfgaPod), 8080},
		{"the usher asks OpenFGA", at("kernel-control", chart("usher")), at("kernel-authorization", openfgaPod), 8080},
		{"the custodian asks OpenFGA", at("kernel-control", chart("custodian")), at("kernel-authorization", openfgaPod), 8080},
		{"the registrar asks OpenFGA", at("kernel-control", chart("registrar")), at("kernel-authorization", openfgaPod), 8080},
		{"the operator calls Keycloak's administration", at("kernel-control", chart("operator")), at("kernel-authentication", keycloakPod), 8080},
		{"the registrar calls Keycloak's administration", at("kernel-control", chart("registrar")), at("kernel-authentication", keycloakPod), 8080},
		{"the director reads Keycloak's keys", at("kernel-control", chart("director")), at("kernel-authentication", keycloakPod), 8080},
		{"provider-keycloak configures realms", at("kernel-provisioning", map[string]string{"pkg.crossplane.io/provider": "provider-keycloak"}), at("kernel-authentication", keycloakPod), 8080},
		{"a realm Job, unlabeled, calls Keycloak", at("kernel-authentication", map[string]string{"job-name": "realm-acme"}), at("kernel-authentication", keycloakPod), 8080},
		{"the sign-in sidecar reads the SAML descriptor", at("tenant-acme", map[string]string{"gentianos.io/sign-in-sidecar": "wiki"}), at("kernel-authentication", keycloakPod), 8080},
		{"Dovecot asks whether a token is good", at("system-mail", map[string]string{"app.kubernetes.io/name": "dovecot"}), at("kernel-authentication", keycloakPod), 8080},
		{"the operator reads the vault", at("kernel-control", chart("operator")), at("kernel-secrets", openbaoPod), 8200},
		{"the custodian writes the vault", at("kernel-control", chart("custodian")), at("kernel-secrets", openbaoPod), 8200},
		// For the credential of a repository a catalog artifact is pulled
		// with, which its role at the vault is limited to.
		{"the director reads a repository credential", at("kernel-control", chart("director")), at("kernel-secrets", openbaoPod), 8200},
		{"provider-vault configures the vault", at("kernel-provisioning", map[string]string{"pkg.crossplane.io/provider": "provider-vault"}), at("kernel-secrets", openbaoPod), 8200},
		{"External Secrets reads the vault", at("kernel-secrets", map[string]string{"app.kubernetes.io/name": "external-secrets"}), at("kernel-secrets", openbaoPod), 8200},
		{"the vault unseals through the seal", at("kernel-secrets", openbaoPod), at("kernel-seal", transitPod), 8200},
		{"Crossplane calls a function", at("kernel-provisioning", map[string]string{"app": "crossplane"}), at("kernel-provisioning", map[string]string{"pkg.crossplane.io/function": "function-go-templating"}), 9443},
		{"a component asks the rights check", tenantApp, at("kernel-edge", chart("bouncer")), 8082},
		{"the desktop calls the director", at("tenant-platform", map[string]string{"app.kubernetes.io/instance": "tenant-platform-desktop"}), at("kernel-control", chart("director")), 8080},
		{"the desktop calls the usher", at("tenant-acme", map[string]string{"app.kubernetes.io/instance": "tenant-acme-desktop"}), at("kernel-control", chart("usher")), 8080},
		{"the administration console calls the custodian", at("tenant-platform", map[string]string{"app.kubernetes.io/instance": "tenant-platform-admin-console"}), at("kernel-control", chart("custodian")), 9444},
		{"the administration console calls the registrar", at("tenant-platform", map[string]string{"app.kubernetes.io/instance": "tenant-platform-admin-console"}), at("kernel-control", chart("registrar")), 9445},
		{"CloudNativePG's operator and an instance", at("kernel-data", map[string]string{"app.kubernetes.io/name": "cloudnative-pg"}), at("kernel-data", postgresPod), 8000},
		{"anybody reaches a public listener", tenantApp, at("kernel-edge", envoyPod), 10443},
		{"the internet reaches a public listener", at("default", nil), at("kernel-edge", envoyPod), 10080},
	} {
		if !admitted(policies, f.src, f.dst, f.port) {
			t.Errorf("refused: %s (%s -> %s:%d)", f.what, f.src.namespace, f.dst.namespace, f.port)
		}
	}
}

// What these rules exist to refuse.
func TestWhatIsRefused(t *testing.T) {
	policies := load(t).Policies()
	certManager := at("kernel-edge", map[string]string{"app.kubernetes.io/name": "cert-manager"})
	argocd := at("kernel-gitops", map[string]string{"app.kubernetes.io/name": "argocd-repo-server"})
	otherPod := at("kernel-control", map[string]string{"gentianos.io/component": "something-else"})
	desktop := at("tenant-acme", map[string]string{"app.kubernetes.io/instance": "tenant-acme-desktop"})
	adminConsole := at("tenant-platform", map[string]string{"app.kubernetes.io/instance": "tenant-platform-admin-console"})
	for _, f := range []struct {
		what string
		src  pod
		dst  pod
		port int32
	}{
		{"a tenant's app asks OpenFGA", tenantApp, at("kernel-authorization", openfgaPod), 8080},
		{"a tenant's app reaches the vault", tenantApp, at("kernel-secrets", openbaoPod), 8200},
		{"a tenant's app reaches the seal", tenantApp, at("kernel-seal", transitPod), 8200},
		{"a tenant's app asks the bouncer", tenantApp, at("kernel-edge", chart("bouncer")), 9001},
		{"a tenant's app reaches the Gateway's configuration", tenantApp, at("kernel-edge", map[string]string{"control-plane": "envoy-gateway"}), 18000},
		{"a tenant's app reaches the operator's listener", tenantApp, at("kernel-control", chart("operator")), 8082},
		{"a tenant's app reaches Keycloak's management port", tenantApp, at("kernel-authentication", keycloakPod), 9000},
		{"a tenant's app reaches Headlamp", tenantApp, at("kernel-observability", map[string]string{"app.kubernetes.io/name": "headlamp"}), 4466},
		{"a tenant's app reaches kube-oidc-proxy", tenantApp, at("kernel-observability", map[string]string{"app.kubernetes.io/name": "kube-oidc-proxy"}), 8443},
		{"a tenant's app reaches CloudNativePG's metrics", tenantApp, at("kernel-data", map[string]string{"app.kubernetes.io/name": "cloudnative-pg"}), 8080},
		{"a tenant's app reaches the image updater", tenantApp, at("kernel-gitops", map[string]string{"app.kubernetes.io/name": "argocd-image-updater"}), 8443},
		{"a publishing proxy reaches the director", tenantDMZ, at("kernel-control", chart("director")), 8080},
		{"a publishing proxy reaches the custodian", tenantDMZ, at("kernel-control", chart("custodian")), 9444},
		{"a publishing proxy reaches Keycloak", tenantDMZ, at("kernel-authentication", keycloakPod), 8080},
		{"a publishing proxy asks OpenFGA", tenantDMZ, at("kernel-authorization", openfgaPod), 8080},
		{"cert-manager asks the bouncer", certManager, at("kernel-edge", chart("bouncer")), 9001},
		{"cert-manager asks OpenFGA", certManager, at("kernel-authorization", openfgaPod), 8080},
		{"Envoy asks OpenFGA itself", at("kernel-edge", envoyPod), at("kernel-authorization", openfgaPod), 8080},
		{"Envoy reaches the vault", at("kernel-edge", envoyPod), at("kernel-secrets", openbaoPod), 8200},
		{"Argo CD reaches the vault", argocd, at("kernel-secrets", openbaoPod), 8200},
		{"Argo CD asks OpenFGA", argocd, at("kernel-authorization", openfgaPod), 8080},
		{"Keycloak reaches the vault", at("kernel-authentication", keycloakPod), at("kernel-secrets", openbaoPod), 8200},
		{"OpenFGA reaches the vault", at("kernel-authorization", openfgaPod), at("kernel-secrets", openbaoPod), 8200},
		{"another pod of the control namespace reaches the vault", otherPod, at("kernel-secrets", openbaoPod), 8200},
		{"another pod of the control namespace asks OpenFGA", otherPod, at("kernel-authorization", openfgaPod), 8080},
		{"another pod of the control namespace reaches the custodian", otherPod, at("kernel-control", chart("custodian")), 9444},
		{"a pod outside the layout reaches Keycloak", at("default", map[string]string{"app": "x"}), at("kernel-authentication", keycloakPod), 8080},
		{"a pod outside the layout reaches the director", at("default", map[string]string{"app": "x"}), at("kernel-control", chart("director")), 8080},
		{"a system namespace's pod reaches the director", at("system-s3", map[string]string{"app.kubernetes.io/name": "seaweedfs"}), at("kernel-control", chart("director")), 8080},
		// A port is admitted on the pods of the workload that serves it,
		// not on every pod of the namespace.
		{"the desktop reaches the operator on the director's port", desktop, at("kernel-control", chart("operator")), 8080},
		{"the desktop reaches the custodian on the director's port", desktop, at("kernel-control", chart("custodian")), 8080},
		{"the administration console reaches the registrar on the custodian's port", adminConsole, at("kernel-control", chart("registrar")), 9444},
		{"the administration console reaches the operator on the registrar's port", adminConsole, at("kernel-control", chart("operator")), 9445},
		{"a component reaches cert-manager on the rights check's port", tenantApp, certManager, 8082},
		{"Envoy reaches cert-manager on the bouncer's port", at("kernel-edge", envoyPod), certManager, 9001},
		// The edge is the inbound fleet. Another fleet in the edge namespace
		// is admitted nowhere the edge is, and takes no connection as it.
		{"another fleet asks the bouncer", at("kernel-edge", otherFleet), at("kernel-edge", chart("bouncer")), 9001},
		{"another fleet reaches Keycloak", at("kernel-edge", otherFleet), at("kernel-authentication", keycloakPod), 8080},
		{"another fleet reaches headlamp", at("kernel-edge", otherFleet), at("kernel-observability", map[string]string{"app.kubernetes.io/name": "headlamp"}), 4466},
		{"a component reaches another fleet as a public listener", tenantApp, at("kernel-edge", otherFleet), 10443},
		{"the inside fleet asks the bouncer", at("kernel-edge", insideFleet), at("kernel-edge", chart("bouncer")), 9001},
		{"a pod outside the layout calls an inside entry", at("default", map[string]string{"app": "x"}), at("kernel-edge", insideFleet), 10443},
		{"a component reaches the inside fleet's metrics", tenantApp, at("kernel-edge", insideFleet), 19001},
	} {
		if admitted(policies, f.src, f.dst, f.port) {
			t.Errorf("admitted: %s (%s -> %s:%d)", f.what, f.src.namespace, f.dst.namespace, f.port)
		}
	}
}

var evidencePath = regexp.MustCompile(`^([A-Za-z0-9_./-]+\.[a-z]+):[0-9]+$`)

// Evidence that names a file of this repository names one that exists.
func TestEvidenceNamesFilesThatExist(t *testing.T) {
	inv := load(t)
	var all []string
	for _, p := range inv.Peers {
		all = append(all, p.Evidence...)
	}
	for _, ns := range inv.Namespaces {
		for _, w := range ns.Workloads {
			all = append(all, w.Evidence...)
			for _, p := range w.Ports {
				all = append(all, p.Evidence...)
				for _, f := range p.From {
					all = append(all, f.Evidence...)
				}
			}
		}
	}
	for _, e := range all {
		m := evidencePath.FindStringSubmatch(e)
		if m == nil {
			continue // a sentence about an upstream source
		}
		if _, err := os.Stat(filepath.Join(repoRoot, m[1])); err != nil {
			t.Errorf("evidence %q: %v", e, err)
		}
	}
}

// admits reports whether the inventory lets anybody outside reach the port.
func (inv *Inventory) admits(namespace string, port int32) bool {
	for _, ns := range inv.Namespaces {
		if ns.Name != namespace {
			continue
		}
		for _, w := range ns.Workloads {
			for _, p := range w.Ports {
				if p.Port == port && p.Closed == "" {
					return true
				}
			}
		}
	}
	return false
}

// kernelAddress is one in-cluster address of a kernel service that a file of
// this repository builds or names.
type kernelAddress struct {
	namespace string
	port      int32
}

// The files that build or name an in-cluster address, and which kernel
// service each is a client of. A file that is not here and has such an
// address fails the test below: whoever adds a client of a kernel service
// says so here, and the inventory must admit it.
var inClusterAddressFiles = map[string][]kernelAddress{
	"charts/gentian-os/templates/bouncer.yaml":    {{"kernel-authentication", 8080}, {"kernel-authorization", 8080}},
	"charts/gentian-os/templates/confidant.yaml":  {{"kernel-authentication", 8080}, {"kernel-secrets", 8200}},
	"charts/gentian-os/templates/custodian.yaml":  {{"kernel-authentication", 8080}, {"kernel-authorization", 8080}, {"kernel-secrets", 8200}},
	"charts/gentian-os/templates/deployment.yaml": {{"kernel-authorization", 8080}, {"kernel-secrets", 8200}, {"kernel-authentication", 8080}},
	"charts/gentian-os/templates/director.yaml":   {{"kernel-authentication", 8080}, {"kernel-authorization", 8080}, {"kernel-control", 8082}},
	"charts/gentian-os/templates/registrar.yaml":  {{"kernel-authentication", 8080}, {"kernel-authorization", 8080}},
	"charts/gentian-os/templates/usher.yaml":      {{"kernel-authentication", 8080}, {"kernel-authorization", 8080}, {"kernel-control", 8082}},
	// The registrar's database: kernel-postgres, by its own policy.
	"charts/gentian-os/templates/externalsecret-registrar-database.yaml": {{"kernel-data", 5432}},
	// The webhook's certificate names, not a client.
	"charts/gentian-os/templates/webhook-cert-manager.yaml": {},
	// The log destination's certificate names, a Service of the platform
	// tenant, not a client.
	"internal/controller/argocd_backend_tls.go": {},
	"internal/controller/log_destination.go":    {},
	// The operator reads the alerts that fire and the silences in force from Alertmanager, and posts a test alert to it.
	"internal/applifecycle/alerts.go": {{"kernel-observability", 9093}},
	// The snapshot job of the transit seal, in the seal's own namespace (the
	// vault's job reads the vault's address from the values).
	"charts/gentian-os/templates/openbao-snapshots.yaml": {{"kernel-seal", 8200}},
	// A comment naming the vault's address.
	"cmd/main.go": {{"kernel-secrets", 8200}},
	// The desktop's database: kernel-postgres or the tenants' server.
	"internal/controller/component_desktop.go": {{"kernel-data", 5432}},
	// The same database, for the units of a backup and the Job of a deletion
	// that run beside kernel-postgres as the database's owner.
	"internal/backup/desktop.go": {{"kernel-data", 5432}},
	// A name a component's statements carry as their issuer, in a tenant's
	// namespace: never dialed, by this program or any other.
	"internal/controller/vouching.go": {},
	// The tenants' MariaDB, in a system namespace.
	"internal/controller/tenantrestore_retained.go": {},
	// The proxy's upstream is a tenant's Service.
	"internal/controller/component_perimeter.go": {},
	// The addresses the realm calls back on when a person signs out: the
	// app's own Service and its sign-in sidecar's, in the tenant's
	// namespace, not a kernel service.
	"internal/apprender/identity_rules.go":  {},
	"internal/apprender/identity_signin.go": {},
	// The addresses a component is handed: director, usher, custodian, registrar.
	"internal/controller/component_reconciler.go": {{"kernel-control", 8080}, {"kernel-control", 9444}, {"kernel-control", 9445}},
	// The tunnel's origin: the Gateway's own Service.
	"internal/controller/gateway_tunnel.go": {{"kernel-edge", 10443}},
	// A tenant's app to another app of the same tenant.
	"internal/controller/integration_binding_controller.go": {},
	"internal/controller/integration_reconciler.go":         {},
	// The operator to the component a sign-up tenant names, in that tenant.
	"internal/controller/sign_up_notify.go": {},
	// The operator to the desktop of a tenant, in that tenant.
	"internal/controller/desktop_departures.go": {},
	// The mail servers', in the mail namespaces.
	"internal/controller/mail_reconciler.go": {{"kernel-authentication", 8080}},
	// A comment on why an app is handed the public name, not this one.
	"internal/controller/mail_credentials.go": {},
	// The address of the bouncer's rights check, handed to a component.
	"internal/controller/person_secrets.go": {{"kernel-control", 9446}},
	"internal/controller/rights_check.go":   {{"kernel-edge", 8082}},
	// The arbiter's address, handed to a component: a system namespace.
	"internal/controller/authorization_service.go": {},
	// A run's way back to the component that started it, in its tenant.
	"internal/dispatcher/table.go": {},
	// The app instance's datastore, on the tenants' PostgreSQL.
	"internal/controller/authorization_engine.go": {},
	// The arbiter's own client of the app instance, beside it.
	"cmd/arbiter/main.go": {},
	// The names gentian-ca may sign; dials none of them.
	"cmd/vault-migrator/main.go": {},
	// The operator's client of the arbiter's platform path: a system namespace.
	"internal/arbiter/client.go": {},
	// The TURN edge's list of peers, its own pods: a system DMZ.
	"internal/controller/turn_edge.go": {},
	// The sidecar reads the realm's SAML descriptor.
	"internal/controller/signin_sidecar.go": {{"kernel-authentication", 8080}},
	// The address a realm's client reads another realm's keys at: Keycloak
	// to its own Service.
	"internal/controller/kernel_gateway_routes.go": {{"kernel-authentication", 8080}},
	// The operator's own mail, to Postfix's Service in the mail namespace.
	"internal/controller/sign_up_admission.go": {},
	// The tenants' stores, in the system namespaces.
	"internal/controller/tenant_data_plane_manifests.go": {},
	// Recognizes an in-cluster address; dials none.
	"internal/director/catalogue/address.go": {},
	// The model gateway, in a system namespace.
	"internal/modelgateway/modelgateway.go": {},
	// Recognizes a name inside a cluster, to refuse it as a host outside;
	// dials none.
	"internal/egress/egress.go": {},
}

var inClusterAddress = regexp.MustCompile(`\.svc(\.cluster\.local)?\b`)

// Every Go file and every template of the operator's chart that carries an
// in-cluster address is listed above, and every kernel address listed is one
// the inventory admits somebody to.
func TestEveryClientOfAKernelServiceIsInventoried(t *testing.T) {
	inv := load(t)
	found := map[string]bool{}
	for _, dir := range []string{"internal", "cmd", "charts/gentian-os/templates"} {
		err := filepath.WalkDir(filepath.Join(repoRoot, dir), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(repoRoot, path)
			if d.IsDir() {
				if d.Name() == "testdata" || d.Name() == "definitions" || rel == "internal/kernel/kernelnet" {
					return filepath.SkipDir
				}
				return nil
			}
			switch filepath.Ext(path) {
			case ".go", ".yaml", ".tpl":
			default:
				return nil
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if inClusterAddress.Match(raw) {
				found[rel] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var missing []string
	for file := range found {
		if _, ok := inClusterAddressFiles[file]; !ok {
			missing = append(missing, file)
		}
	}
	sort.Strings(missing)
	for _, file := range missing {
		t.Errorf("%s carries an in-cluster address and is not classified: add it to inClusterAddressFiles with the kernel services it is a client of, and the caller to inventory.yaml", file)
	}
	for file, addresses := range inClusterAddressFiles {
		if !found[file] {
			t.Errorf("%s is classified and carries no in-cluster address any more: remove it", file)
		}
		for _, a := range addresses {
			if !inv.admits(a.namespace, a.port) {
				t.Errorf("%s is a client of %s port %d, which the inventory admits nobody to", file, a.namespace, a.port)
			}
		}
	}
}

// The kernel's rules and the tenants' baseline name the same Envoy pods.
func TestTheEnvoyPeerIsTheBaselines(t *testing.T) {
	got := load(t).Peers["envoy"]
	want := netpolicy.EdgeProxyPodLabels()
	if got.Namespace != layout.Kernel(layout.Edge) || len(got.PodLabels) != len(want) {
		t.Fatalf("peer envoy is %s %v, the baseline's is %s %v", got.Namespace, got.PodLabels, layout.Kernel(layout.Edge), want)
	}
	for k, v := range want {
		if got.PodLabels[k] != v {
			t.Fatalf("peer envoy is %v, the baseline's is %v", got.PodLabels, want)
		}
	}
}

// withAPIServer is the policies as the installer applies them on a cluster
// whose API server is at cidr and port: the placeholders replaced.
func withAPIServer(policies []*networkingv1.NetworkPolicy, cidr string, port int32) []*networkingv1.NetworkPolicy {
	var out []*networkingv1.NetworkPolicy
	for _, p := range policies {
		p = p.DeepCopy()
		for i, rule := range p.Spec.Egress {
			for j, to := range rule.To {
				if to.IPBlock != nil && to.IPBlock.CIDR == APIServerCIDR {
					p.Spec.Egress[i].To[j].IPBlock.CIDR = cidr
				}
			}
			for j, pp := range rule.Ports {
				if pp.Port != nil && pp.Port.Type == intstr.String && pp.Port.StrVal == APIServerPort {
					v := intstr.FromInt32(port)
					p.Spec.Egress[i].Ports[j].Port = &v
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// A namespace whose egress is "cluster" reaches every pod of the cluster, the
// private ranges, DNS and the API server, and nothing public; a namespace
// whose egress is "open" has no egress policy and reaches everything.
func TestClusterEgressStaysInTheCluster(t *testing.T) {
	inv := load(t)
	generated := inv.Policies()
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	cluster := 0
	for _, ns := range inv.Namespaces {
		var own []*networkingv1.NetworkPolicy
		for _, p := range generated {
			if p.Namespace == ns.Name && p.Name == EgressPolicyName {
				own = append(own, p)
			}
		}
		src := at(ns.Name, map[string]string{"app": "any"})
		if ns.Egress == EgressOpen {
			if len(own) != 0 {
				t.Errorf("%s: egress open, and has %s", ns.Name, EgressPolicyName)
			}
			if !egressAdmitted(generated, src, address("1.1.1.1"), 443, tcp) {
				t.Errorf("%s: egress open, and the internet is refused", ns.Name)
			}
			continue
		}
		cluster++
		if len(own) != 1 {
			t.Fatalf("%s: egress cluster, and %d %s policies", ns.Name, len(own), EgressPolicyName)
		}
		p := own[0]
		if len(p.Spec.PodSelector.MatchLabels)+len(p.Spec.PodSelector.MatchExpressions) != 0 {
			t.Errorf("%s/%s does not select every pod", ns.Name, p.Name)
		}
		if len(p.Spec.PolicyTypes) != 1 || p.Spec.PolicyTypes[0] != networkingv1.PolicyTypeEgress {
			t.Errorf("%s/%s: policyTypes %v; it says nothing of ingress", ns.Name, p.Name, p.Spec.PolicyTypes)
		}
		placeholder := 0
		for _, rule := range p.Spec.Egress {
			for _, to := range rule.To {
				if to.IPBlock != nil && to.IPBlock.CIDR == APIServerCIDR {
					placeholder++
				}
			}
		}
		if placeholder != 1 {
			t.Errorf("%s/%s: %d API server placeholders, not one", ns.Name, p.Name, placeholder)
		}

		// As applied on a cluster whose API server is a public address.
		applied := withAPIServer(generated, "83.166.143.133/32", 31099)
		for _, c := range []struct {
			what  string
			dst   destination
			port  int32
			proto corev1.Protocol
			want  bool
		}{
			{"a pod of a tenant", toPod(at("tenant-acme", nil)), 8080, tcp, true},
			{"a pod of another kernel namespace", toPod(at("kernel-control", nil)), 9443, tcp, true},
			{"a pod of its own namespace", toPod(at(ns.Name, nil)), 5432, tcp, true},
			{"a Service address", address("10.96.0.1"), 443, tcp, true},
			{"a node's address", address("172.21.0.128"), 10250, tcp, true},
			{"a home network's address", address("192.168.0.100"), 16443, tcp, true},
			{"the shared address space", address("100.64.3.4"), 443, tcp, true},
			{"a node-local DNS cache", address("169.254.20.10"), 53, udp, true},
			{"a node-local DNS cache over TCP", address("169.254.20.10"), 53, tcp, true},
			{"the API server", address("83.166.143.133"), 31099, tcp, true},
			{"the API server's address on another port", address("83.166.143.133"), 22, tcp, false},
			{"a public address on the API server's port", address("83.166.143.134"), 31099, tcp, false},
			{"a public address", address("1.1.1.1"), 443, tcp, false},
			{"a public resolver", address("8.8.8.8"), 53, udp, false},
			{"the cloud's metadata service", address("169.254.169.254"), 80, tcp, false},
			{"a public address over UDP", address("9.9.9.9"), 443, udp, false},
		} {
			if got := egressAdmitted(applied, src, c.dst, c.port, c.proto); got != c.want {
				t.Errorf("%s to %s (%d/%s): admitted %v, want %v", ns.Name, c.what, c.port, c.proto, got, c.want)
			}
		}
		// Before the installer fills it in, the API server's public address
		// is refused like any other.
		if egressAdmitted(generated, src, address("83.166.143.133"), 31099, tcp) {
			t.Errorf("%s: the placeholder admits an address", ns.Name)
		}
	}
	if cluster == 0 {
		t.Error("no kernel namespace keeps its egress inside the cluster")
	}
}
