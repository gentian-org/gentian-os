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
	"maps"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/apprender"
	"github.com/gentian-org/gentian-os/internal/egress"
	"github.com/gentian-org/gentian-os/internal/envvar"
)

// The ways in, as a pod inside the cluster takes them.
//
// A pod that has to dial one of the cluster's public names -- the realm's
// issuer, the name mail is submitted at, the name mail is read at, a host the
// edge or the inside Gateway serves -- is given the name in its host table (hostAliases), at
// the address of the way in that answers it. A host table holds an address,
// and a Service keeps its address for as long as the object exists. The
// Services that answer today are not the platform's to keep: Envoy Gateway
// makes the edge's and the inside Gateway's, and the mail chart makes
// Postfix's, and either may delete and make its own again.
//
// So each way in has a Service of the platform's own beside it: the same
// selector and the same ports as the one it stands beside, an address of its
// own, no owner and no public side. It is made once and updated in place,
// never deleted, so the address a pod was given stays good. It carries none
// of the other Service's labels, so nothing that looks for Envoy Gateway's
// Service finds this one.

// The ways in.
const (
	wayInEdge       = "edge"
	wayInInside     = "inside"
	wayInSubmission = "submission"
	wayInIMAP       = "imap"

	// wayInLabel names, on a Service, the way in it is the platform's
	// address of.
	wayInLabel = "gentianos.io/way-in"
)

// wayInKey is the platform's own Service of one way in.
func wayInKey(way string) types.NamespacedName {
	ns := servicesNamespace
	if way == wayInSubmission || way == wayInIMAP {
		ns = mailNamespace
	}
	return types.NamespacedName{Namespace: ns, Name: "in-" + way}
}

// isWayInService reports whether an object is one of those Services.
func isWayInService(obj client.Object) bool {
	_, ok := obj.GetLabels()[wayInLabel]
	return ok
}

// isPostfixService reports whether an object is Postfix's own Service.
func isPostfixService(obj client.Object) bool {
	return obj.GetNamespace() == postfixNamespace && obj.GetName() == postfixServiceName()
}

// isDovecotService reports whether an object is Dovecot's own Service.
func isDovecotService(obj client.Object) bool {
	return obj.GetNamespace() == dovecotNamespace && obj.GetName() == dovecotServiceName()
}

// dovecotServiceName is the Service in front of the cluster's Dovecot, where
// the cluster hosts mailboxes.
func dovecotServiceName() string {
	return "dovecot-" + envvar.Or("GENTIAN_STAGE", envvar.Or("ENV", "dev"))
}

// wayInService is the platform's own Service beside source: its selector and
// its ports, as a ClusterIP Service. nil where source selects nothing or
// serves no port.
func wayInService(way string, source *corev1.Service) *corev1.Service {
	if source == nil || len(source.Spec.Selector) == 0 || len(source.Spec.Ports) == 0 {
		return nil
	}
	key := wayInKey(way)
	ports := make([]corev1.ServicePort, 0, len(source.Spec.Ports))
	for i := range source.Spec.Ports {
		p := &source.Spec.Ports[i]
		target := p.TargetPort
		if target.Type == intstr.Int && target.IntVal == 0 {
			target = intstr.FromInt32(p.Port)
		}
		protocol := p.Protocol
		if protocol == "" {
			protocol = corev1.ProtocolTCP
		}
		ports = append(ports, corev1.ServicePort{
			Name: p.Name, Protocol: protocol, Port: p.Port, TargetPort: target, AppProtocol: p.AppProtocol,
		})
	}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name: key.Name, Namespace: key.Namespace,
			Labels: map[string]string{managedByLabel: managedByValue, wayInLabel: way},
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: maps.Clone(source.Spec.Selector),
			Ports:    ports,
		},
	}
}

// ensureWayIn keeps the platform's own Service of one way in beside source.
// It is created once; afterwards only its selector, its ports and its labels
// follow, in place, so its address stays. The installer makes the Service
// before the operator runs, with one port and no selector, so that what it
// installs first can be given the address: that one is taken over the same
// way. Without a source it is left as it is: the way in may come back, and a
// pod that was given the address still holds it.
func ensureWayIn(ctx context.Context, c client.Client, way string, source *corev1.Service) error {
	desired := wayInService(way, source)
	if desired == nil {
		return nil
	}
	existing := &corev1.Service{}
	err := c.Get(ctx, wayInKey(way), existing)
	if errors.IsNotFound(err) {
		return c.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if equality.Semantic.DeepEqual(existing.Spec.Selector, desired.Spec.Selector) &&
		equality.Semantic.DeepEqual(existing.Spec.Ports, desired.Spec.Ports) &&
		existing.Labels[wayInLabel] == way && existing.Labels[managedByLabel] == managedByValue {
		return nil
	}
	updated := existing.DeepCopy()
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	maps.Copy(updated.Labels, desired.Labels)
	updated.Spec.Selector = desired.Spec.Selector
	updated.Spec.Ports = desired.Spec.Ports
	return c.Update(ctx, updated)
}

// ensureWaysIn keeps the platform's own Service of every way in that has a
// Service to stand beside: the edge's, the inside Gateway's, Postfix's and
// Dovecot's.
func ensureWaysIn(ctx context.Context, c client.Client) error {
	sources := map[string]*corev1.Service{}
	for way, labels := range map[string]client.MatchingLabels{
		wayInEdge: kernelEdgeServiceLabels(), wayInInside: insideServiceLabels(),
	} {
		list := &corev1.ServiceList{}
		if err := c.List(ctx, list, labels); err != nil {
			return fmt.Errorf("list the Service of the way in %q: %w", way, err)
		}
		if len(list.Items) > 0 {
			sources[way] = &list.Items[0]
		}
	}
	postfix := &corev1.Service{}
	switch err := c.Get(ctx, types.NamespacedName{Name: postfixServiceName(), Namespace: postfixNamespace}, postfix); {
	case err == nil:
		sources[wayInSubmission] = postfix
	case !errors.IsNotFound(err):
		return fmt.Errorf("get Postfix's Service: %w", err)
	}
	dovecot := &corev1.Service{}
	switch err := c.Get(ctx, types.NamespacedName{Name: dovecotServiceName(), Namespace: dovecotNamespace}, dovecot); {
	case err == nil:
		sources[wayInIMAP] = dovecot
	case !errors.IsNotFound(err):
		return fmt.Errorf("get Dovecot's Service: %w", err)
	}
	for _, way := range []string{wayInEdge, wayInInside, wayInSubmission, wayInIMAP} {
		if err := ensureWayIn(ctx, c, way, sources[way]); err != nil {
			return fmt.Errorf("the platform's Service of the way in %q: %w", way, err)
		}
	}
	return nil
}

// wayInAddress is the address of the platform's own Service of one way in,
// or "" while there is none.
func wayInAddress(ctx context.Context, c client.Reader, way string) (string, error) {
	svc := &corev1.Service{}
	if err := c.Get(ctx, wayInKey(way), svc); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	if ip := svc.Spec.ClusterIP; ip != corev1.ClusterIPNone {
		return ip, nil
	}
	return "", nil
}

// dialsIssuer reports whether a component's pods may have to dial the
// realm's issuer by its public name: the profile declared an identity the
// component speaks to itself, or is told the issuer by the platform. A
// client that is given the issuer and nothing else reads the realm's
// discovery document and its keys there.
func dialsIssuer(profile *gentianov1alpha1.ComponentProfile) bool {
	// Told the issuer and not where its keys are inside the cluster.
	if m := platformMapping(profile); m != nil && m.IssuerKey != "" && m.JWKSBaseKey == "" {
		return true
	}
	kr := profile.Services()
	if kr == nil || kr.Identity == nil {
		return false
	}
	id := kr.Identity
	return id.OIDC != nil || id.SAML != nil || id.Sidecar == nil
}

// dialsSubmission reports whether a component is handed the name mail is
// submitted at: its profile declared a mail requirement with SMTP.
func dialsSubmission(profile *gentianov1alpha1.ComponentProfile) bool {
	kr := profile.Services()
	return kr != nil && kr.Mail != nil && kr.Mail.SMTP != nil
}

// dialsIMAP reports whether a component is handed the name mail is read at:
// its profile declared a mail requirement with IMAP.
func dialsIMAP(profile *gentianov1alpha1.ComponentProfile) bool {
	kr := profile.Services()
	return kr != nil && kr.Mail != nil && kr.Mail.IMAP != nil
}

// imapHost is the name every app reads the cluster's mailboxes at, where the
// cluster hosts them: a name the kernel wildcard certificate covers, which
// Dovecot presents on 993. Inside the cluster it answers at Dovecot whether
// or not the mail edge publishes IMAPS to the internet.
func imapHost(kernelDomain string) string {
	return "imap." + kernelDomain
}

// publicNameWays are the public names of the cluster a component's pods
// dial, each with the way in that answers it: the issuer's host at the edge,
// the submission name at Postfix, the IMAP name at Dovecot where the cluster
// hosts mailboxes, and each granted host the cluster serves
// itself (granted, with what ownServedHosts says of them) at the edge or the
// inside Gateway, whichever the host is served at.
func publicNameWays(
	ctx context.Context, c client.Client, kernelDomain string, profile *gentianov1alpha1.ComponentProfile,
	granted []string, served map[string]string,
) (map[string]string, error) {
	out := map[string]string{}
	if kernelDomain == "" {
		return out, nil
	}
	if dialsIssuer(profile) {
		out["id."+kernelDomain] = wayInEdge
	}
	if dialsSubmission(profile) && mailSharedPostfixHost(kernelDomain) == submissionHost(kernelDomain) {
		out[submissionHost(kernelDomain)] = wayInSubmission
	}
	if dialsIMAP(profile) && clusterMailboxes(ctx, c, "") == mailboxesHosted {
		out[imapHost(kernelDomain)] = wayInIMAP
	}
	if len(granted) == 0 {
		return out, nil
	}
	insideIP, err := insideClusterIP(ctx, c)
	if err != nil {
		return nil, err
	}
	for _, s := range granted {
		h, err := egress.ParseHost(s)
		if err != nil {
			continue
		}
		switch address, ok := served[h.Name]; {
		case !ok:
		case insideIP != "" && address == insideIP:
			out[h.Name] = wayInInside
		case h.Name != submissionHost(kernelDomain) && h.Name != imapHost(kernelDomain):
			out[h.Name] = wayInEdge
		}
	}
	return out, nil
}

// publicNameAliases are the host-table entries for names: each name at the
// address of the platform's own Service of its way in, in the order of the
// names. waiting names the ways in that have no address yet; a component
// whose pods would be started without a name they dial is held until they
// do.
func publicNameAliases(ctx context.Context, c client.Reader, names map[string]string) (aliases []apprender.HostAlias, waiting []string, err error) {
	hosts := make([]string, 0, len(names))
	for host := range names {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	addresses := map[string]string{}
	missing := map[string]bool{}
	for _, host := range hosts {
		way := names[host]
		address, read := addresses[way]
		if !read {
			if address, err = wayInAddress(ctx, c, way); err != nil {
				return nil, nil, err
			}
			addresses[way] = address
		}
		if address == "" {
			if !missing[way] {
				missing[way] = true
				waiting = append(waiting, way)
			}
			continue
		}
		aliases = append(aliases, apprender.HostAlias{IP: address, Hostname: host})
	}
	return aliases, waiting, nil
}

// publicNames are the host-table entries of a component's pods for the
// public names of the cluster they dial (publicNameWays), and the ways in
// that have no address yet.
func (r *ComponentReconciler) publicNames(
	ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile, tenant *gentianov1alpha1.Tenant,
) (aliases []apprender.HostAlias, waiting []string, err error) {
	preApproved, err := r.preApprovedEgress(ctx, profile, tenant)
	if err != nil {
		return nil, nil, err
	}
	signIn, err := bridgeHosts(ctx, r.Client, profile, comp, tenant)
	if err != nil {
		return nil, nil, err
	}
	granted, _ := grantedOutgoingHosts(profile, comp, preApproved, signIn)
	served, err := r.ownServedHosts(ctx, granted)
	if err != nil {
		return nil, nil, err
	}
	_, own := splitOwnHosts(granted, served)
	names, err := publicNameWays(ctx, r.Client, r.KernelDomain, profile, own, served)
	if err != nil {
		return nil, nil, err
	}
	if r.KernelDomain != "" && reachesTokenEntries(profile) {
		hosts, err := tokenEntryHosts(ctx, r.Client, comp)
		if err != nil {
			return nil, nil, err
		}
		for _, host := range hosts {
			names[host] = wayInEdge
		}
	}
	return publicNameAliases(ctx, r.Client, names)
}

// wayInPending is what a component says while it waits for the address of a
// way in.
func wayInPending(waiting []string) string {
	return fmt.Sprintf("waiting for the address of the platform's Service of the way in %v, "+
		"which the component's pods are given a public name of the cluster at", waiting)
}
