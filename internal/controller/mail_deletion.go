/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

// A tenant's mail, taken off the shared servers when the tenant goes.

package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// deleteMail removes the tenant's registration from the shared mail infrastructure.
//
// The tenant domain is always removed from the shared Postfix and Dovecot ConfigMaps so
// that those instances stop accepting mail for the domain. Under DeletionPolicy=Delete
// the DKIM key Secret (kernel namespace) and SMTP credentials Secret (tenant namespace)
// are also removed; under Retain they are preserved.
func (r *TenantReconciler) deleteMail(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	mode := gentianov1alpha1.MailModeSelfhosted
	if tenant.Spec.Mail != nil && tenant.Spec.Mail.Mode != "" {
		mode = tenant.Spec.Mail.Mode
	}

	// A cluster that composes no mail function registered nothing (ensureMail),
	// and has no namespace to rewrite the shared maps in: writing them there
	// fails on every pass, and the tenant's deletion never ends.
	present, err := r.mailFunctionPresent(ctx)
	if err != nil {
		return err
	}

	// Remove domain entries from shared ConfigMaps (always — these affect live routing).
	if present && (mode == gentianov1alpha1.MailModeSelfhosted || mode == gentianov1alpha1.MailModeTransportOnly) {
		if err := r.removeFromMailConfigMap(ctx, mailPostfixVirtualDomainsConfigMap, tenant.Name); err != nil {
			return fmt.Errorf("remove Postfix virtual domain for tenant %s: %w", tenant.Name, err)
		}
		// The LMTP map is derived from that registry, so it has to follow the
		// removal — otherwise Postfix keeps delivering to a domain it no longer
		// accepts mail for.
		if err := r.syncPostfixVirtualMailboxMaps(ctx); err != nil {
			return fmt.Errorf("sync Postfix virtual mailbox maps for tenant %s: %w", tenant.Name, err)
		}
	}
	if present && mode == gentianov1alpha1.MailModeSelfhosted {
		if err := r.removeFromMailConfigMap(ctx, mailDovecotDomainsConfigMap, tenant.Name); err != nil {
			return fmt.Errorf("remove Dovecot domain config for tenant %s: %w", tenant.Name, err)
		}
	}

	// The tenant's mail records, removed whatever the deletion policy says,
	// for the reason the routing above is. The DNSEndpoint is in the mail
	// perimeter's namespace, not the tenant's, and carries no tenant label, so
	// neither the namespace's deletion nor the sweep of labeled objects took
	// it: the domain of a deleted tenant went on publishing an MX for this
	// cluster, an SPF record authorizing it and a DKIM key, for a domain
	// Postfix had stopped accepting.
	if err := r.deleteTenantMailDNS(ctx, tenant, mailEdgeNamespace); err != nil {
		return fmt.Errorf("remove the mail DNS records of tenant %s: %w", tenant.Name, err)
	}

	// The tenant's SASL credentials, removed whatever the deletion policy says.
	//
	// DeletionPolicy governs whether the tenant's DATA is kept — a mailbox one
	// might still want to read is a different question from a login that should
	// still work. Leaving the passwd-files behind means the deleted tenant's users
	// and its apps can go on authenticating to submission and IMAP, which is the
	// one thing deleting a tenant has to stop.
	//
	// Domain routing above is already gone by this point, so what is left is
	// exactly a credential with nothing to reach.
	if err := r.deleteSecretKeys(ctx, dovecotAppPasswordsSecret, dovecotNamespace,
		mailPasswdFileKeys(tenant.Name)...); err != nil {
		return fmt.Errorf("remove mail passdb entries for tenant %s: %w", tenant.Name, err)
	}

	if tenant.Spec.DeletionPolicy != gentianov1alpha1.DeletionPolicyDelete {
		return nil
	}

	// DeletionPolicy=Delete: also remove Secrets.
	nsName := tenantNamespaceName(tenant)
	if mode == gentianov1alpha1.MailModeSelfhosted || mode == gentianov1alpha1.MailModeTransportOnly {
		// SMTP credentials Secret in tenant namespace.
		smtpSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: smtpCredentialsSecretName(tenant.Name), Namespace: nsName,
		}}
		if err := r.Delete(ctx, smtpSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete SMTP credentials secret for tenant %s: %w", tenant.Name, err)
		}
	}
	if mode == gentianov1alpha1.MailModeSelfhosted {
		// DKIM key Secret in kernel namespace.
		dkimSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: dkimSecretName(tenant.Name), Namespace: mailNamespace,
		}}
		if err := r.Delete(ctx, dkimSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete DKIM secret for tenant %s: %w", tenant.Name, err)
		}
	}
	if mode == gentianov1alpha1.MailModeExternal {
		smtpSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: smtpCredentialsSecretName(tenant.Name), Namespace: nsName,
		}}
		if err := r.Delete(ctx, smtpSec); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete SMTP credentials secret for tenant %s: %w", tenant.Name, err)
		}
	}
	return nil
}

// removeFromMailConfigMap removes the tenant key from a shared mail ConfigMap.
// It is a no-op when the ConfigMap or key does not exist.
func (r *TenantReconciler) removeFromMailConfigMap(ctx context.Context, cmName, tenantName string) error {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: cmName, Namespace: mailNamespace}, cm)
	if errors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, ok := cm.Data[tenantName]; !ok {
		return nil // key not present — nothing to do
	}
	delete(cm.Data, tenantName)
	return r.Update(ctx, cm)
}
