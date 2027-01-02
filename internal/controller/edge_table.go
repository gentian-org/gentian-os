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
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/gentian-org/gentian-os/internal/bouncer"
)

// A route table written is not a route table loaded. The bouncer reads the
// table as a file the kubelet mounts from the ConfigMap, and the kubelet
// brings a changed ConfigMap to a pod on its next sync of that pod, up to a
// minute later. Until then the bouncer does not know a new component's host
// and refuses it, while the component already says it is ready: a person who
// opens the tile in that window gets "Forbidden" (#919).
//
// Two things close the window. The operator marks each of the bouncer's pods
// with the table's hash when it writes one, which has the kubelet sync the
// pod, and so the file, at once. And a component is ready only when every
// replica that can be asked says it decides by the table that lists the
// component's hosts.

const (
	// bouncerTableAnnotation is the hash of the route table last written,
	// on each of the bouncer's pods. It carries nothing the bouncer reads:
	// changing it is what has the kubelet bring the mounted file up to date.
	bouncerTableAnnotation = "gentianos.io/route-table"
	// bouncerHealthPort is where a replica says which table it has loaded.
	bouncerHealthPort = 8081
	// edgeTableRequeue is how soon a component waiting for the edge is
	// looked at again: the bouncer rereads its file every five seconds.
	edgeTableRequeue = 2 * time.Second
)

// bouncerPodLabels select the bouncer's pods in the edge namespace.
var bouncerPodLabels = client.MatchingLabels{
	"app.kubernetes.io/name":      "gentian-os",
	"app.kubernetes.io/component": "bouncer",
}

// EdgeTableProber asks one replica of the bouncer which route table it has
// loaded.
type EdgeTableProber interface {
	Loaded(ctx context.Context, podIP string) (string, error)
}

// HTTPEdgeTableProber asks a replica on its health port.
type HTTPEdgeTableProber struct {
	Client *http.Client
}

// Loaded returns the hash the replica at podIP answers with.
func (p HTTPEdgeTableProber) Loaded(ctx context.Context, podIP string) (string, error) {
	hc := p.Client
	if hc == nil {
		hc = &http.Client{Timeout: time.Second}
	}
	url := "http://" + net.JoinHostPort(podIP, fmt.Sprint(bouncerHealthPort)) + "/table"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the bouncer at %s answered %d", podIP, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 256))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// bouncerPods are the bouncer's pods that serve or are about to: one being
// deleted decides nothing for long, and one with no address has not started.
func bouncerPods(ctx context.Context, c client.Reader) ([]corev1.Pod, error) {
	list := &corev1.PodList{}
	if err := c.List(ctx, list, client.InNamespace(servicesNamespace), bouncerPodLabels); err != nil {
		return nil, err
	}
	var out []corev1.Pod
	for _, pod := range list.Items {
		if pod.DeletionTimestamp != nil || pod.Status.PodIP == "" ||
			pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		out = append(out, pod)
	}
	return out, nil
}

// nudgeBouncerPods marks each of the bouncer's pods with the hash of the
// route table just written. A pod that carries it already is left alone, so
// this costs nothing on a reconcile that changed nothing.
func nudgeBouncerPods(ctx context.Context, c client.Client, hash string) error {
	pods, err := bouncerPods(ctx, c)
	if err != nil {
		return err
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Annotations[bouncerTableAnnotation] == hash {
			continue
		}
		patch := client.MergeFrom(pod.DeepCopy())
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations[bouncerTableAnnotation] = hash
		if err := c.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("mark bouncer pod %s with the route table: %w", pod.Name, err)
		}
	}
	return nil
}

// componentEdgeHosts are the hosts of a component's routes the bouncer is
// asked about: the ones the gateway reconciler puts into the route table.
func componentEdgeHosts(ctx context.Context, c client.Reader, namespace, component string) ([]string, error) {
	list := &gatewayv1.HTTPRouteList{}
	if err := c.List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{bouncerRouteLabel: "true", componentLabel: component}); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var hosts []string
	for i := range list.Items {
		route := &list.Items[i]
		ann := route.Annotations
		if route.DeletionTimestamp != nil || ann[bouncerRelationAnnotation] == "" || ann[bouncerObjectAnnotation] == "" {
			continue
		}
		for _, h := range route.Spec.Hostnames {
			if host := string(h); !seen[host] {
				seen[host] = true
				hosts = append(hosts, host)
			}
		}
	}
	return hosts, nil
}

// edgeDecidesFor reports whether every replica of the bouncer that answers
// decides by a route table that lists hosts, and what is waited for when not. A cluster
// with no bouncer pod has nothing to wait for: nothing is served there at
// all, and that is not this component's to say.
func edgeDecidesFor(ctx context.Context, c client.Reader, prober EdgeTableProber, hosts []string) (bool, string, error) {
	if prober == nil || len(hosts) == 0 {
		return true, "", nil
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: bouncerRoutesConfigMap, Namespace: servicesNamespace}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return false, "the edge has no route table yet", nil
		}
		return false, "", err
	}
	written := []byte(cm.Data[bouncerRoutesKey])
	table, err := bouncer.ParseTable(written)
	if err != nil {
		return false, "", fmt.Errorf("the edge's route table: %w", err)
	}
	for _, host := range hosts {
		if table.Match(host) == nil {
			return false, fmt.Sprintf("the edge's route table does not list %s yet", host), nil
		}
	}
	pods, err := bouncerPods(ctx, c)
	if err != nil {
		return false, "", err
	}
	for i := range pods {
		loaded, err := prober.Loaded(ctx, pods[i].Status.PodIP)
		if err != nil {
			// A replica that cannot be asked holds nothing back. The rule
			// that lets the operator ask is one of the kernel network
			// policies, which the installer applies: a cluster that took
			// this operator by following a release does not have it until
			// the installer has run, and its components would wait forever.
			// Such a cluster waits for nothing here, as before there was
			// anything to ask.
			log.FromContext(ctx).V(1).Info("a replica of the bouncer does not say which route table it has loaded",
				"pod", pods[i].Name, "error", err.Error())
			continue
		}
		if loaded != table.Hash {
			return false, fmt.Sprintf("the bouncer's replica %s has not loaded the route table that lists %s yet", pods[i].Name, strings.Join(hosts, ", ")), nil
		}
	}
	return true, "", nil
}
