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
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/gentian-org/gentian-os/internal/bouncer"
)

// tableProber answers for each replica by its address.
type tableProber map[string]string

func (p tableProber) Loaded(_ context.Context, podIP string) (string, error) {
	hash, ok := p[podIP]
	if !ok {
		return "", errors.New("connection refused")
	}
	return hash, nil
}

func edgeTableScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := gatewayv1.Install(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func bouncerPod(name, ip string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: servicesNamespace, Labels: map[string]string{
			"app.kubernetes.io/name": "gentian-os", "app.kubernetes.io/component": "bouncer",
		}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip},
	}
}

func routeTable(hosts ...string) (*corev1.ConfigMap, string) {
	var b strings.Builder
	b.WriteString("routes:\n")
	for _, h := range hosts {
		b.WriteString("  - host: " + h + "\n    relation: can_use\n    object: app:acme/wiki\n    authMode: oidc\n")
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: bouncerRoutesConfigMap, Namespace: servicesNamespace},
		Data:       map[string]string{bouncerRoutesKey: b.String()},
	}
	return cm, bouncer.TableHash([]byte(b.String()))
}

// A component is ready once every replica of the bouncer decides by the
// route table that lists its hosts, and not before (#919).
func TestEdgeDecidesFor(t *testing.T) {
	ctx := context.Background()
	scheme := edgeTableScheme(t)
	hosts := []string{"wiki.acme.k.example"}
	table, hash := routeTable("wiki.acme.k.example")
	older, olderHash := routeTable("other.acme.k.example")
	one, two := bouncerPod("bouncer-1", "10.0.0.1"), bouncerPod("bouncer-2", "10.0.0.2")

	with := func(objs ...client.Object) client.Client {
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
	}
	cases := []struct {
		name    string
		c       client.Client
		prober  EdgeTableProber
		hosts   []string
		want    bool
		waiting string
	}{
		{"no prober waits for nothing", with(), nil, hosts, true, ""},
		{"a component with no host at the edge waits for nothing", with(), tableProber{}, nil, true, ""},
		{"no table yet", with(one), tableProber{"10.0.0.1": ""}, hosts, false, "no route table yet"},
		{"the table does not list the host yet", with(older, one), tableProber{"10.0.0.1": olderHash}, hosts, false, "does not list wiki.acme.k.example"},
		{"a replica still decides by the table before", with(table, one, two), tableProber{"10.0.0.1": hash, "10.0.0.2": olderHash}, hosts, false, "bouncer-2 has not loaded"},
		{"a replica that cannot be asked holds nothing back", with(table, one, two), tableProber{"10.0.0.1": hash}, hosts, true, ""},
		{"no replica can be asked: nothing is waited for", with(table, one, two), tableProber{}, hosts, true, ""},
		{"a replica that cannot be asked beside one on the table before", with(table, one, two), tableProber{"10.0.0.2": olderHash}, hosts, false, "bouncer-2 has not loaded"},
		{"every replica has it", with(table, one, two), tableProber{"10.0.0.1": hash, "10.0.0.2": hash}, hosts, true, ""},
		{"a cluster with no bouncer pod has nothing to wait for", with(table), tableProber{}, hosts, true, ""},
	}
	for _, tc := range cases {
		got, waiting, err := edgeDecidesFor(ctx, tc.c, tc.prober, tc.hosts)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want || !strings.Contains(waiting, tc.waiting) {
			t.Errorf("%s: got %v %q, want %v with %q", tc.name, got, waiting, tc.want, tc.waiting)
		}
	}

	// A replica that is going away, or has no address yet, is not asked.
	leaving := bouncerPod("bouncer-3", "10.0.0.3")
	now := metav1.Now()
	leaving.DeletionTimestamp, leaving.Finalizers = &now, []string{"test/held"}
	starting := bouncerPod("bouncer-4", "")
	got, waiting, err := edgeDecidesFor(ctx, with(table, one, leaving, starting), tableProber{"10.0.0.1": hash}, hosts)
	if err != nil || !got {
		t.Fatalf("a replica going away or not started is not waited for: %v %q %v", got, waiting, err)
	}
}

// The hosts asked about are those of the component's own routes that the
// bouncer decides on.
func TestComponentEdgeHosts(t *testing.T) {
	route := func(name, component, host string, asked bool) *gatewayv1.HTTPRoute {
		r := &gatewayv1.HTTPRoute{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "tenant-acme",
			Labels: map[string]string{bouncerRouteLabel: "true", componentLabel: component},
		}}
		if asked {
			r.Annotations = map[string]string{bouncerRelationAnnotation: "can_use", bouncerObjectAnnotation: "app:acme/" + component}
		}
		r.Spec.Hostnames = []gatewayv1.Hostname{gatewayv1.Hostname(host)}
		return r
	}
	c := fake.NewClientBuilder().WithScheme(edgeTableScheme(t)).WithObjects(
		route("wiki-web", "wiki", "wiki.acme.k.example", true),
		route("wiki-more", "wiki", "wiki.acme.k.example", true),
		route("wiki-api", "wiki", "wiki-api.acme.k.example", true),
		route("wiki-open", "wiki", "open.acme.k.example", false),
		route("data-web", "data", "data.acme.k.example", true),
	).Build()
	hosts, err := componentEdgeHosts(context.Background(), c, "tenant-acme", "wiki")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(hosts, " "); got != "wiki-api.acme.k.example wiki.acme.k.example" && got != "wiki.acme.k.example wiki-api.acme.k.example" {
		t.Fatalf("hosts = %q", got)
	}
}

// Writing a table marks each replica with its hash, once.
func TestNudgeBouncerPods(t *testing.T) {
	ctx := context.Background()
	other := bouncerPod("usher-1", "10.0.0.9")
	other.Labels["app.kubernetes.io/component"] = "usher"
	c := fake.NewClientBuilder().WithScheme(edgeTableScheme(t)).WithObjects(
		bouncerPod("bouncer-1", "10.0.0.1"), bouncerPod("bouncer-2", "10.0.0.2"), other).Build()
	if err := nudgeBouncerPods(ctx, c, "abc"); err != nil {
		t.Fatal(err)
	}
	marked := func(name string) (string, string) {
		pod := &corev1.Pod{}
		if err := c.Get(ctx, types.NamespacedName{Name: name, Namespace: servicesNamespace}, pod); err != nil {
			t.Fatal(err)
		}
		return pod.Annotations[bouncerTableAnnotation], pod.ResourceVersion
	}
	hash, version := marked("bouncer-1")
	if hash != "abc" {
		t.Fatalf("bouncer-1 carries %q", hash)
	}
	if hash, _ := marked("bouncer-2"); hash != "abc" {
		t.Fatalf("bouncer-2 carries %q", hash)
	}
	if hash, _ := marked("usher-1"); hash != "" {
		t.Fatalf("a pod that is not the bouncer's was marked: %q", hash)
	}
	if err := nudgeBouncerPods(ctx, c, "abc"); err != nil {
		t.Fatal(err)
	}
	if _, again := marked("bouncer-1"); again != version {
		t.Fatalf("a pod that carries the hash was written again: %s -> %s", version, again)
	}
}
