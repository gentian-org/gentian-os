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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

func waysInClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// envoyEdgeService is the edge's Service as Envoy Gateway makes it: a
// LoadBalancer with node ports, labeled with the class it serves.
func envoyEdgeService(name, clusterIP string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: servicesNamespace,
			Labels: map[string]string{"gateway.envoyproxy.io/owning-gatewayclass": GentianGatewayClassName},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeLoadBalancer,
			ClusterIP: clusterIP,
			Selector: map[string]string{
				"app.kubernetes.io/name":                    "envoy",
				"gateway.envoyproxy.io/owning-gatewayclass": GentianGatewayClassName,
			},
			Ports: []corev1.ServicePort{
				{Name: "http-80", Port: 80, TargetPort: intstr.FromInt32(10080), NodePort: 30080},
				{Name: "https-443", Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(10443), NodePort: 30443},
			},
		},
	}
}

// The platform's own Service of the edge stands beside Envoy Gateway's: the
// same pods on the same ports, inside the cluster only, and under none of
// Envoy Gateway's labels, so nothing that looks for the edge's Service finds
// it instead.
func TestTheWayInStandsBesideTheEdgesService(t *testing.T) {
	ctx := context.Background()
	c := waysInClient(t, envoyEdgeService("envoy-kernel-edge-abc", "10.96.0.7"))
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, wayInKey(wayInEdge), got); err != nil {
		t.Fatalf("no Service of the edge's way in: %v", err)
	}
	if got.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("type = %s, want ClusterIP", got.Spec.Type)
	}
	if got.Spec.Selector["app.kubernetes.io/name"] != "envoy" || len(got.Spec.Selector) != 2 {
		t.Errorf("selector = %v, want the edge Service's", got.Spec.Selector)
	}
	if len(got.Spec.Ports) != 2 || got.Spec.Ports[1].Port != 443 || got.Spec.Ports[1].TargetPort.IntVal != 10443 ||
		got.Spec.Ports[0].Protocol != corev1.ProtocolTCP || got.Spec.Ports[1].NodePort != 0 {
		t.Errorf("ports = %+v, want the edge Service's without its node ports", got.Spec.Ports)
	}
	if isKernelEdgeService(got) || !isWayInService(got) {
		t.Errorf("labels = %v: the way in must not pass for Envoy Gateway's Service", got.Labels)
	}
	if len(got.OwnerReferences) != 0 {
		t.Error("the way in has an owner, and would go with it")
	}
	// Nothing to stand beside: no Service is made for the inside Gateway,
	// for Postfix or for Dovecot.
	for _, way := range []string{wayInInside, wayInSubmission, wayInIMAP} {
		if err := c.Get(ctx, wayInKey(way), &corev1.Service{}); err == nil {
			t.Errorf("a Service of the way in %q was made beside nothing", way)
		}
	}
}

// Envoy Gateway makes its Service again, under another name and at another
// address: the platform's own keeps its object, and with it its address, and
// follows the new one's ports.
func TestTheWayInKeepsItsAddressWhenTheEdgesServiceIsMadeAgain(t *testing.T) {
	ctx := context.Background()
	old := envoyEdgeService("envoy-kernel-edge-abc", "10.96.0.7")
	c := waysInClient(t, old)
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	first := &corev1.Service{}
	if err := c.Get(ctx, wayInKey(wayInEdge), first); err != nil {
		t.Fatal(err)
	}
	// The API server assigns the address; the fake client does not.
	first.Spec.ClusterIP = "10.96.0.44"
	if err := c.Update(ctx, first); err != nil {
		t.Fatal(err)
	}

	if err := c.Delete(ctx, old); err != nil {
		t.Fatal(err)
	}
	// With nothing to stand beside it is left as it is.
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	again := envoyEdgeService("envoy-kernel-edge-xyz", "10.96.0.99")
	again.Spec.Ports[1].TargetPort = intstr.FromInt32(8443)
	if err := c.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, wayInKey(wayInEdge), got); err != nil {
		t.Fatal(err)
	}
	if got.UID != first.UID || got.Spec.ClusterIP != "10.96.0.44" {
		t.Errorf("the way in was made again (address %s)", got.Spec.ClusterIP)
	}
	if got.Spec.Ports[1].TargetPort.IntVal != 8443 {
		t.Errorf("ports = %+v, want the new Service's", got.Spec.Ports)
	}
	if ip, err := wayInAddress(ctx, c, wayInEdge); err != nil || ip != "10.96.0.44" {
		t.Errorf("wayInAddress = %q, %v", ip, err)
	}
}

// The installer makes the Service before the operator runs, so that what it
// installs first can be given the address: one port, no selector, and not
// the operator's label. The operator takes that one over in place -- the
// object and its address stay, and it gets the selector, the ports and the
// labels of one the operator made.
func TestTheWayInTakesOverThePlaceholderTheInstallerMade(t *testing.T) {
	ctx := context.Background()
	key := wayInKey(wayInEdge)
	placeholder := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: key.Name, Namespace: key.Namespace, UID: "made-by-the-installer",
			Labels: map[string]string{wayInLabel: wayInEdge},
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: "10.96.0.44",
			Ports:     []corev1.ServicePort{{Port: 443, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromInt32(443)}},
		},
	}
	c := waysInClient(t, placeholder)

	// Nothing to stand beside yet: the placeholder is left as it is.
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Spec.Selector) != 0 || len(got.Spec.Ports) != 1 {
		t.Errorf("the placeholder was changed beside nothing: %+v", got.Spec)
	}

	if err := c.Create(ctx, envoyEdgeService("envoy-kernel-edge-abc", "10.96.0.7")); err != nil {
		t.Fatal(err)
	}
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.UID != "made-by-the-installer" || got.Spec.ClusterIP != "10.96.0.44" {
		t.Errorf("the placeholder was made again (uid %s, address %s)", got.UID, got.Spec.ClusterIP)
	}
	if got.Spec.Selector["app.kubernetes.io/name"] != "envoy" || len(got.Spec.Selector) != 2 {
		t.Errorf("selector = %v, want the edge Service's", got.Spec.Selector)
	}
	if len(got.Spec.Ports) != 2 || got.Spec.Ports[1].Port != 443 || got.Spec.Ports[1].TargetPort.IntVal != 10443 {
		t.Errorf("ports = %+v, want the edge Service's", got.Spec.Ports)
	}
	if got.Labels[managedByLabel] != managedByValue || got.Labels[wayInLabel] != wayInEdge {
		t.Errorf("labels = %v, want the operator's and the way in's", got.Labels)
	}

	// A Service that differs from the operator's in the label alone is
	// labeled, and nothing else about it changes.
	delete(got.Labels, managedByLabel)
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[managedByLabel] != managedByValue || got.Spec.ClusterIP != "10.96.0.44" {
		t.Errorf("labels = %v, address %s: want the operator's label on the same Service", got.Labels, got.Spec.ClusterIP)
	}
}

func identityProfile(mutate func(*gentianov1alpha1.ComponentProfile)) *gentianov1alpha1.ComponentProfile {
	p := &gentianov1alpha1.ComponentProfile{}
	if mutate != nil {
		mutate(p)
	}
	return p
}

// Which public names a component's pods are given follows from what its
// profile declares, and from nothing else: a component that declared no
// identity, no mail and no host of the cluster is given none.
func TestThePublicNamesFollowTheProfile(t *testing.T) {
	ctx := context.Background()
	c := waysInClient(t)
	t.Setenv("MAIL_SMTP_HOST", "")

	none, err := publicNameWays(ctx, c, "k.example", identityProfile(nil), nil, nil)
	if err != nil || len(none) != 0 {
		t.Fatalf("a profile that declared nothing is given %v (%v)", none, err)
	}

	told := identityProfile(func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Package.ValueMapping = &gentianov1alpha1.ValueMapping{
			Platform: &gentianov1alpha1.PlatformValueMapping{IssuerKey: "oidc.issuer"},
		}
	})
	got, err := publicNameWays(ctx, c, "k.example", told, nil, nil)
	if err != nil || len(got) != 1 || got["id.k.example"] != wayInEdge {
		t.Errorf("a profile told the issuer is given %v (%v), want the issuer's host at the edge", got, err)
	}

	// Without a kernel domain there is no public name to give.
	if got, _ := publicNameWays(ctx, c, "", told, nil, nil); len(got) != 0 {
		t.Errorf("without a kernel domain: %v", got)
	}

	// A granted host the cluster serves itself, at the way in it is served
	// at; a host outside is the outgoing gateway's and is not named here.
	inside := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: "envoy-inside", Namespace: servicesNamespace,
			Labels: map[string]string{"gateway.envoyproxy.io/owning-gatewayclass": InsideGatewayClassName},
		},
		Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.8"},
	}
	c = waysInClient(t, inside)
	served := map[string]string{"store.k.example": "10.96.0.7", "nc-api.acme.k.example": "10.96.0.8"}
	got, err = publicNameWays(ctx, c, "k.example", identityProfile(nil),
		[]string{"store.k.example", "nc-api.acme.k.example:8443", "api.stripe.com"}, served)
	if err != nil || len(got) != 2 || got["store.k.example"] != wayInEdge || got["nc-api.acme.k.example"] != wayInInside {
		t.Errorf("granted hosts are given %v (%v)", got, err)
	}
}

// A name is given at the address of the platform's own Service of its way
// in. A way in without an address yet gives no entry and is named, so the
// component waits for it and its pods are not started without the name.
func TestAPublicNameIsGivenAtTheWayInsAddress(t *testing.T) {
	ctx := context.Background()
	edge := wayInKey(wayInEdge)
	c := waysInClient(t, &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: edge.Name, Namespace: edge.Namespace},
		Spec:       corev1.ServiceSpec{ClusterIP: "10.96.0.44"},
	})
	aliases, waiting, err := publicNameAliases(ctx, c, map[string]string{
		"id.k.example": wayInEdge, "store.k.example": wayInEdge, "submission.k.example": wayInSubmission,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(aliases) != 2 || aliases[0].Hostname != "id.k.example" || aliases[0].IP != "10.96.0.44" ||
		aliases[1].Hostname != "store.k.example" || aliases[1].IP != "10.96.0.44" {
		t.Errorf("aliases = %+v", aliases)
	}
	if len(waiting) != 1 || waiting[0] != wayInSubmission {
		t.Errorf("waiting = %v, want the submission way in", waiting)
	}
}

// dovecotService is Dovecot's Service as the mail chart makes it, where the
// cluster hosts mailboxes.
func dovecotService(clusterIP string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: dovecotServiceName(), Namespace: dovecotNamespace},
		Spec: corev1.ServiceSpec{
			ClusterIP: clusterIP,
			Selector:  map[string]string{"app.kubernetes.io/name": "dovecot"},
			Ports: []corev1.ServicePort{
				{Name: "imap", Port: 143},
				{Name: "imaps", Port: 993},
			},
		},
	}
}

// Dovecot's Service has a way in of its own beside it, in the mail namespace,
// so the IMAP name a pod is given stays good when the mail chart makes
// Dovecot's Service again.
func TestTheIMAPWayInStandsBesideDovecotsService(t *testing.T) {
	ctx := context.Background()
	c := waysInClient(t, dovecotService("10.96.0.24"))
	if err := ensureWaysIn(ctx, c); err != nil {
		t.Fatal(err)
	}
	key := wayInKey(wayInIMAP)
	if key.Namespace != mailNamespace || key.Name != "in-imap" {
		t.Errorf("the IMAP way in is %v, want in-imap in the mail namespace", key)
	}
	got := &corev1.Service{}
	if err := c.Get(ctx, key, got); err != nil {
		t.Fatalf("no Service of the IMAP way in: %v", err)
	}
	if got.Spec.Selector["app.kubernetes.io/name"] != "dovecot" || len(got.Spec.Ports) != 2 || got.Spec.Ports[1].Port != 993 {
		t.Errorf("selector %v, ports %+v: want Dovecot's", got.Spec.Selector, got.Spec.Ports)
	}
	if isDovecotService(got) || !isWayInService(got) {
		t.Errorf("the way in passes for Dovecot's Service, or not for a way in: %s/%s %v", got.Namespace, got.Name, got.Labels)
	}
}

// An app that reads mail is given the IMAP name only where the cluster hosts
// the mailboxes: elsewhere Dovecot does not run, and the app is told the
// organization's own server instead.
func TestTheIMAPNameIsGivenWhereTheMailboxesAreHosted(t *testing.T) {
	ctx := context.Background()
	t.Setenv("MAIL_SMTP_HOST", "")
	reads := identityProfile(func(p *gentianov1alpha1.ComponentProfile) {
		p.Spec.Requires = &gentianov1alpha1.RequirementSpec{Services: &gentianov1alpha1.ServiceRequirements{
			Mail: &gentianov1alpha1.MailRequirement{IMAP: &gentianov1alpha1.IMAPRequirement{}},
		}}
	})
	config := func(mailboxes string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: clusterConfigName, Namespace: clusterConfigNamespace},
			Data:       map[string]string{clusterConfigMailMailboxesKey: mailboxes},
		}
	}

	got, err := publicNameWays(ctx, waysInClient(t, config(mailboxesHosted)), "k.example", reads, nil, nil)
	if err != nil || len(got) != 1 || got["imap.k.example"] != wayInIMAP {
		t.Errorf("hosted mailboxes: %v (%v), want the IMAP name at Dovecot's way in", got, err)
	}
	for _, mailboxes := range []string{mailboxesOutside, mailboxesNone} {
		if got, _ := publicNameWays(ctx, waysInClient(t, config(mailboxes)), "k.example", reads, nil, nil); len(got) != 0 {
			t.Errorf("mailboxes %s: %v, want no IMAP name", mailboxes, got)
		}
	}

	// Granted as a host of the cluster, the IMAP name is not taken to be one
	// the edge serves.
	served := map[string]string{"imap.k.example": "10.96.0.7"}
	got, _ = publicNameWays(ctx, waysInClient(t, config(mailboxesHosted)), "k.example", reads, []string{"imap.k.example:993"}, served)
	if got["imap.k.example"] != wayInIMAP {
		t.Errorf("a granted IMAP name: %v, want it at Dovecot's way in", got)
	}
}
