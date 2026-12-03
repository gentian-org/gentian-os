/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	admissionv1 "k8s.io/api/admission/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/handover"
	"github.com/gentian-org/gentian-os/internal/hostnames"
	"github.com/gentian-org/gentian-os/internal/tenancy"
)

// TenantValidator validates Tenant create/update requests.
//
// Checks performed:
//  1. Every app in spec.apps references a ComponentProfile that exists.
//
// +kubebuilder:webhook:path=/validate-gentianos-io-v1alpha1-tenant,mutating=false,failurePolicy=fail,sideEffects=None,groups=gentianos.io,resources=tenants,verbs=create;update,versions=v1alpha1,name=vtenant.gentianos.io,admissionReviewVersions=v1
type TenantValidator struct {
	Client       client.Client
	Decoder      admission.Decoder
	TenancyMode  string
	KernelDomain string

	// GateOnHandover refuses to admit a NEW tenant until the cluster's human
	// write path has been proven. See internal/handover for why that is the
	// gate: re-initialising OpenBao is the recovery if the write path turns
	// out broken, and it is affordable on an empty cluster and ruinous on one
	// carrying tenants.
	GateOnHandover bool

	// KernelRealm is the realm the platform's administrators sign in through.
	// A tenant whose isolation names it adopts that realm (Tenant/platform,
	// AD-10): it is admitted before handover, because the handover is proven
	// through its desktop, and it is never deleted, because a realm-disable Job
	// against the kernel realm would lock every administrator out at once.
	KernelRealm string
	// HandoverNamespace holds the record. Empty disables the gate, which is
	// what a misconfigured operator should do — refusing every tenant because
	// a namespace name is unset would be a worse failure than not gating.
	HandoverNamespace string
}

// HandoverOverrideAnnotation admits a tenant before the write path is proven.
//
// The value is the reason, and it is required: an override with no reason is
// indistinguishable from a mistake six months later, and this one accepts a
// recovery that may cost every tenant on the cluster. It lives on the object so
// the decision is in Git next to what it applies to, rather than in a flag
// somebody set on a controller once.
const HandoverOverrideAnnotation = "gentianos.io/handover-override"

// Handle implements admission.Handler.
func (v *TenantValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	if v == nil {
		return admission.Errored(http.StatusInternalServerError, errors.New("tenant validator is nil"))
	}
	if v.Client == nil {
		return admission.Errored(http.StatusInternalServerError, errors.New("tenant validator client is not initialized"))
	}

	if req.Operation == admissionv1.Delete {
		return v.handleDelete(req)
	}
	tenant := &gentianov1alpha1.Tenant{}
	if v.Decoder != nil {
		if err := v.Decoder.DecodeRaw(req.Object, tenant); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	} else {
		if err := json.Unmarshal(req.Object.Raw, tenant); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}

	// Creation only, like the checks below: a tenant's name is built into
	// names with limits of their own (gentianov1alpha1.MaxTenantNameLength),
	// and one that cannot fit them is refused before anything is made from
	// it. A tenant that already exists stays manageable whatever its name.
	if req.Operation == admissionv1.Create && !gentianov1alpha1.ValidTenantName(tenant.Name) {
		return admission.Denied(fmt.Sprintf(
			"tenant %q: a tenant's name is a DNS label of at most %d characters (lower-case letters, digits and hyphens, "+
				"starting and ending with a letter or digit): the names built from it, such as its desktop's Helm release, "+
				"must fit their own limits", tenant.Name, gentianov1alpha1.MaxTenantNameLength))
	}

	// Creation only as well: a tenant answers at <name>.<cluster's domain>,
	// beside the kernel's own names, and may not have one of them.
	if req.Operation == admissionv1.Create {
		if reserved := hostnames.TenantName(tenant.Name); reserved != nil {
			return admission.Denied(hostnames.TenantNameRefusal(tenant.Name, reserved))
		}
	}

	// Creation only. An existing tenant must stay manageable: gating updates
	// would mean a cluster that has not finished handover cannot fix the very
	// tenant that is misconfigured, which turns a precaution into a trap.
	if req.Operation == admissionv1.Create && !v.adoptsKernelRealm(tenant) {
		if err := v.validateHandover(ctx, tenant); err != nil {
			return admission.Denied(err.Error())
		}
	}

	// Creation only, for the same reason: a tenant that already exists stays
	// manageable whatever its names are. One that does not yet is refused
	// when its realm, its database prefix or its bucket prefix is another
	// tenant's -- the rule the director applies before it commits a tenant
	// (backup.NamesTaken), here for a Tenant that reaches the cluster by any
	// other way.
	if req.Operation == admissionv1.Create {
		if err := v.validateNames(ctx, tenant); err != nil {
			return admission.Denied(err.Error())
		}
	}

	if err := v.Validate(ctx, tenant); err != nil {
		// A dry run stores nothing, and the one that matters is the GitOps
		// engine's comparison: a profile and the tenant's entry for it are
		// committed together and applied by two applications, so the tenant
		// is compared before the profile is there. Refusing that comparison
		// leaves the engine with no difference to act on, and the tenant
		// without the app. The dry run is admitted with a warning; the
		// write itself is refused until the profile is there, and the
		// engine tries it again.
		var missing *ProfileNotFoundError
		if req.DryRun != nil && *req.DryRun && errors.As(err, &missing) {
			return admission.Allowed("").WithWarnings(err.Error() + ": the tenant is refused until the profile is there")
		}
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}

// ProfileNotFoundError is a tenant that names a profile the cluster does not
// hold.
type ProfileNotFoundError struct{ Tenant, Profile string }

func (e *ProfileNotFoundError) Error() string {
	return fmt.Sprintf("tenant %q: ComponentProfile %q not found; install the app catalog first", e.Tenant, e.Profile)
}

// validateHandover refuses a new tenant while the write path is unproven.
//
// The message is long on purpose. A denial an operator cannot act on gets
// worked around by disabling the webhook, which removes the ComponentProfile and
// tenancy checks with it.
func (v *TenantValidator) validateHandover(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	if !v.GateOnHandover || v.HandoverNamespace == "" {
		return nil
	}
	if reason := tenant.Annotations[HandoverOverrideAnnotation]; reason != "" {
		return nil
	}

	state, err := handover.Read(ctx, v.Client, v.HandoverNamespace)
	if err != nil {
		// Could not tell. Admitting is the right direction: the gate exists to
		// keep a recovery cheap, not to be the thing that stops a cluster
		// working, and refusing every tenant because the API server hiccupped
		// would be a self-inflicted outage.
		return nil
	}
	if state.WritePathProven {
		return nil
	}

	return fmt.Errorf(
		"tenant %q: this cluster has not proven its administrator can write credentials, "+
			"so creating tenants is held back.\n"+
			"  Why: if the login path turns out not to work, the fix is re-initialising "+
			"OpenBao — cheap on an empty cluster, and a data-loss event on one with tenants.\n"+
			"  To clear it: sign in to the portal as the cluster administrator. The first "+
			"successful sign-in proves the path and lifts this automatically.\n"+
			"  To proceed anyway: annotate this Tenant with %s=\"<reason>\"",
		tenant.Name, HandoverOverrideAnnotation,
	)
}

// Validate runs all validation checks and returns a human-readable error if any fail.
// Exported so tests can exercise the same code path the webhook does.
func (v *TenantValidator) Validate(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	// Check each referenced ComponentProfile exists, the components the
	// platform places among them. A profile that is not there is reported
	// last, after every other check: a caller that admits a dry run for a
	// profile on its way must not admit anything else with it.
	var missing *ProfileNotFoundError
	seen := make(map[string]struct{}, len(tenant.Spec.Apps))
	for _, app := range tenant.Spec.Apps {
		if _, dup := seen[app.Profile]; dup {
			return fmt.Errorf("tenant %q: duplicate app profile %q in spec.apps", tenant.Name, app.Profile)
		}
		seen[app.Profile] = struct{}{}

		profile := &gentianov1alpha1.ComponentProfile{}
		err := v.Client.Get(ctx, types.NamespacedName{Name: app.Profile}, profile)
		if k8serrors.IsNotFound(err) {
			if missing == nil {
				missing = &ProfileNotFoundError{Tenant: tenant.Name, Profile: app.Profile}
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("tenant %q: looking up ComponentProfile %q: %w", tenant.Name, app.Profile, err)
		}
	}

	// A position given without an administrator never administers.
	if what := tenant.AdministrationGivenUnasked(); what != "" {
		return fmt.Errorf("tenant %q: %s, a position that holds admin on the tenant or on an app, itself or "+
			"through a position it includes; a sign-up, a sign-in and a component never give such a position", tenant.Name, what)
	}

	if err := tenancy.EnforceSingle(v.TenancyMode, v.KernelRealm, tenant); err != nil {
		return fmt.Errorf("tenant %q: %w", tenant.Name, err)
	}

	if missing != nil {
		return missing
	}
	return nil
}

// validateNames refuses a new tenant one of whose names another tenant uses.
// A cluster whose tenants cannot be listed refuses the tenant: admitting it
// unasked is how one tenant comes to provision into another's databases.
func (v *TenantValidator) validateNames(ctx context.Context, tenant *gentianov1alpha1.Tenant) error {
	tenants := &gentianov1alpha1.TenantList{}
	if err := v.Client.List(ctx, tenants); err != nil {
		return fmt.Errorf("tenant %q: the cluster's tenants could not be listed, so whether its names are free is not known: %w", tenant.Name, err)
	}
	return backup.NamesTaken(tenant, tenants.Items)
}

// InjectDecoder satisfies admission.DecoderInjector so controller-runtime
// can inject the decoder automatically when the webhook is registered.
func (v *TenantValidator) InjectDecoder(d admission.Decoder) error {
	v.Decoder = d
	return nil
}

// SetupWithManager registers the webhook path with the controller-manager's
// webhook server. The webhook server itself (TLS certs, port) is configured
// in main.go via ctrl.Options.WebhookServer.
func (v *TenantValidator) SetupWithManager(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register(
		"/validate-gentianos-io-v1alpha1-tenant",
		&admission.Webhook{Handler: v},
	)
}

func (v *TenantValidator) adoptsKernelRealm(tenant *gentianov1alpha1.Tenant) bool {
	return v.KernelRealm != "" && tenant.Spec.Isolation != nil && tenant.Spec.Isolation.KeycloakRealm == v.KernelRealm
}

// handleDelete refuses to delete a tenant that adopts the kernel realm. The
// object being deleted arrives in OldObject.
func (v *TenantValidator) handleDelete(req admission.Request) admission.Response {
	tenant := &gentianov1alpha1.Tenant{}
	if len(req.OldObject.Raw) == 0 {
		return admission.Allowed("")
	}
	if err := json.Unmarshal(req.OldObject.Raw, tenant); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if v.adoptsKernelRealm(tenant) {
		return admission.Denied(fmt.Sprintf(
			"tenant %q adopts the kernel realm %q and cannot be deleted: disabling or removing that realm "+
				"would lock every platform administrator out of the cluster at once. The platform tenant "+
				"lives as long as the cluster does.",
			tenant.Name, v.KernelRealm))
	}
	return admission.Allowed("")
}
