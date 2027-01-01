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
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/addresses"
	"github.com/gentian-org/gentian-os/internal/apprender"
	"github.com/gentian-org/gentian-os/internal/credentialprobe"
	"github.com/gentian-org/gentian-os/internal/dispatcher"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/profilebundle"
	"github.com/gentian-org/gentian-os/internal/schemacheck/crdcheck"
	"github.com/gentian-org/gentian-os/internal/security"
)

// ComponentReconciler turns a Component into what runs: the chart its profile
// names as a provider-helm Release in the component's namespace, the
// requirements its profile declares fulfilled beside it, and one route and
// one policy per gateway exposure in the tenant's zone. It writes nothing
// outside the component's namespace except the ReferenceGrant the zone's
// policy needs in the edge namespace.
type ComponentReconciler struct {
	// Definitions holds this reconciler while the cluster's resource
	// definitions would drop fields it writes (internal/schemacheck). Nil
	// holds nothing.
	Definitions *crdcheck.Holder
	client.Client
	Scheme       *runtime.Scheme
	KernelDomain string
	KernelRealm  string
	TenancyMode  string
	// MainAddressTenant is the tenant the cluster names for its main address
	// (ClusterMainAddressTenant); "" is the tenancy mode's default.
	MainAddressTenant string
	Cluster           string
	BouncerService    string
	// EdgeTable asks the bouncer's replicas which route table they have
	// loaded: a component is ready once each decides by the one that lists
	// its hosts (edge_table.go). Nil waits for nothing.
	EdgeTable EdgeTableProber
	// DirectorURL is where the desktop relays to; empty derives it from the
	// layout's control namespace.
	DirectorURL string
	// UsherURL is where a desktop asks what a person may open; empty derives
	// it from the edge namespace.
	UsherURL string
	// DispatcherURL overrides where a component that starts runs is told
	// the dispatcher is. Empty derives it from the layout.
	DispatcherURL string
	// CustodianURL overrides where a component is told the credential
	// manager is. Empty derives it from the layout.
	CustodianURL string
	// RegistrarURL overrides where a component is told the registrar is.
	// Empty derives it from the layout.
	RegistrarURL string
	// Seeder holds the credentials of the databases this reconciler makes
	// for tenant components. Nil leaves those requirements waiting.
	Seeder *secrets.Seeder
	// Exec runs a profile's verification command in the app's pod after a
	// move (component_move.go). Nil skips the verification.
	Exec AppExecer
	// ExecTimeout replaces AppCommandTimeout where a test needs a short one.
	ExecTimeout time.Duration
	// Recorder writes the events a person should see on a Component without
	// reading its conditions. Nil writes none.
	Recorder record.EventRecorder
	// Builds checks the actions tenants built themselves. Nil holds every
	// one short of Ready.
	Builds *WorkspaceBuilds
	// UsageStatisticsEnabled is whether this cluster reports what it runs: half of
	// whether it offers an App Store, which decides what a component that
	// asked where the store is gets told and may reach.
	UsageStatisticsEnabled bool
	// WatchClusterClaim re-runs the components told where the store is when
	// the Cluster claim changes. Off where the claim's kind is not installed.
	WatchClusterClaim bool
	// ClusterRoles is the set of cluster roles a profile may ask for. Nil is
	// the platform's own (security.PlatformClusterRoles); a test names its
	// own.
	ClusterRoles security.ClusterRoleSet
	// CRDReader gets CustomResourceDefinitions by name, uncached: the
	// operator may not list or watch them (component_api_extensions.go).
	CRDReader client.Reader
	// VolumeReader lists a tenant's volume claims, uncached, for whether an
	// app holds data before a move (component_move.go); nil reads through
	// Client.
	VolumeReader client.Reader
	// Discovery tells which resources a group serves, for an API
	// extension's check that its group is its own.
	Discovery discovery.DiscoveryInterface
	// Charts checks the signature on an app's chart before it is handed
	// over (component_chart_signature.go). Nil checks none.
	Charts ChartChecker
}

// The markers are a free-floating block: controller-gen ignores a block that
// is part of a declaration's doc comment.
//
// +kubebuilder:rbac:groups=gentianos.io,resources=components,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gentianos.io,resources=components/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gentianos.io,resources=components/finalizers,verbs=update
// +kubebuilder:rbac:groups=gentianos.io,resources=componentprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups=gentianos.io,resources=profilebuilds,verbs=get;list;watch
// What a profile's bundle may bring beside it, read one at a time by name to
// compare with the bundle before a pinned install is rolled out
// (internal/profilebundle). The other three kinds are read elsewhere already.
// +kubebuilder:rbac:groups=apiextensions.crossplane.io,resources=compositions,verbs=get
// +kubebuilder:rbac:groups=helm.crossplane.io,resources=releases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=referencegrants,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch

const (
	conditionComponentReady = "Ready"
	// reasonClassMismatch is a Component whose class is not one its profile
	// is certified for.
	reasonClassMismatch = "ClassMismatch"
	// reasonCompositionRefused is a profile below the platform's trust that
	// brings its own Composition.
	reasonCompositionRefused = "CompositionRefused"
	componentFinalizer       = "gentianos.io/component-cleanup"
	componentLabel           = "gentianos.io/component"
	componentRequeue         = 15 * time.Second
	// modelAccessRecheck is how often a Ready component the platform placed,
	// whose profile declares the model gateway, is reconciled again.
	modelAccessRecheck = 5 * time.Minute
	// bouncerRouteLabel marks an HTTPRoute whose L2 question the gateway
	// reconciler copies into the bouncer's table; the question is in the
	// annotations below.
	bouncerRouteLabel = "gentianos.io/bouncer"
)

// helmReleaseGVK is provider-helm's Release, the shape a component's chart is
// installed as.
var helmReleaseGVK = schema.GroupVersionKind{
	Group:   "helm.crossplane.io",
	Version: "v1beta1",
	Kind:    "Release",
}

const (
	bouncerRelationAnnotation = "gentianos.io/bouncer-relation"
	bouncerObjectAnnotation   = "gentianos.io/bouncer-object"
	bouncerForwardAnnotation  = "gentianos.io/bouncer-forward-token"
	// bouncerExchangeScopeAnnotation names the scope the bouncer exchanges
	// the session's token for on this route: the app's own, which makes the
	// app the token's audience.
	bouncerExchangeScopeAnnotation = "gentianos.io/bouncer-exchange-scope"
	bouncerAuthModeAnnotation      = "gentianos.io/bouncer-mode"
	// On a route that takes a token in place of a session: the audience
	// and the realm the bouncer holds the token against, and where the
	// entry's protected resource metadata is (RFC 9728).
	bouncerTokenAudienceAnnotation    = "gentianos.io/bouncer-token-audience"
	bouncerTokenRealmAnnotation       = "gentianos.io/bouncer-token-realm"
	bouncerResourceMetadataAnnotation = "gentianos.io/bouncer-resource-metadata"
	// bouncerDenyPathsAnnotation carries the exposure's denyPaths to the
	// bouncer's table. Comma-separated because an annotation is a string and a
	// path cannot contain a comma without being escaped, which none are.
	bouncerDenyPathsAnnotation = "gentianos.io/bouncer-deny-paths"
	// bouncerSessionCookiesAnnotation names the zone's two token cookies on
	// a route behind a session, comma-separated, for the bouncer's table:
	// the bouncer takes them out of the request before the backend sees it.
	bouncerSessionCookiesAnnotation = "gentianos.io/bouncer-session-cookies"
	// bouncerIDTokenAudienceAnnotation names the zone's client on a route
	// whose policy proves the session by its ID token and leaves the
	// Authorization header as the client sent it.
	// bouncerClientAuthorizationAnnotation, "app", says that header is the
	// app's own on this route and stays: the entry declared it and the
	// tenant's perimeter approver approved it. Without it the header is
	// removed as on any route.
	bouncerIDTokenAudienceAnnotation     = "gentianos.io/bouncer-id-token-audience"
	bouncerClientAuthorizationAnnotation = "gentianos.io/bouncer-client-authorization"
	bouncerClientAuthorizationApp        = string(gentianov1alpha1.ClientAuthorizationApp)
	componentDatabaseSecretSuffix        = "-database"
)

func (r *ComponentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	comp := &gentianov1alpha1.Component{}
	if err := r.Get(ctx, req.NamespacedName, comp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !comp.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(comp, componentFinalizer) {
			// The release first, and the component stays until it is gone:
			// "the component is gone" is what a purge waits for before it
			// drops a database, and it must not be true while the chart's
			// pods are still running.
			// What was rendered outside the component's namespace, where no
			// owner reference reaches: its releases, its registration at the
			// realm, its supplied credentials' declarations. Then a release
			// written before there was an inventory.
			// A handoff begun and not finished is finished first, so that
			// what was taken over from the composite is in the inventory.
			tenant, err := tenantInNamespace(ctx, r.Client, comp.Namespace)
			if err != nil {
				return ctrl.Result{}, err
			}
			tenantName := componentTenant(tenant, comp.Namespace)
			if done, err := r.handOffOnDelete(ctx, comp, tenantName); err != nil {
				return ctrl.Result{}, err
			} else if !done {
				return ctrl.Result{RequeueAfter: componentRequeue}, nil
			}
			rendered, err := r.deleteRendered(ctx, comp, tenantName)
			if err != nil {
				return ctrl.Result{}, err
			}
			gone, err := r.deleteDirectRelease(ctx, comp, tenantName)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !rendered || !gone {
				return ctrl.Result{RequeueAfter: componentRequeue}, nil
			}
			if err := r.deleteZoneGrant(ctx, comp); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.deleteClusterRoles(ctx, comp); err != nil {
				return ctrl.Result{}, err
			}
			if err := r.deleteAPIExtensionBindings(ctx, comp); err != nil {
				return ctrl.Result{}, err
			}
			// The log destination's certificate lives in the observability
			// namespace, where no owner reference of this component reaches.
			if err := r.deleteLogDestinationCertificate(ctx, comp); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(comp, componentFinalizer)
			return ctrl.Result{}, r.Update(ctx, comp)
		}
		return ctrl.Result{}, nil
	}
	if !controllerutil.ContainsFinalizer(comp, componentFinalizer) {
		controllerutil.AddFinalizer(comp, componentFinalizer)
		return ctrl.Result{}, r.Update(ctx, comp)
	}

	// The restore hold before anything else: whatever below ends this pass
	// early, a route is held while a restore puts the app back and is not
	// once the restore has ended (restore_hold.go).
	held, wait, err := r.restoreHold(ctx, comp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("restore hold: %w", err)
	}
	// A tenant that is asleep has nothing rolled out: what it would start
	// its namespaces do not admit. Its components are told when it wakes
	// (sleepChanged), and one whose pods are coming back is looked at again
	// until they are (hibernation.go).
	if wait != nil {
		if wait.asleep {
			return r.status(ctx, comp, metav1.ConditionFalse, reasonHibernated,
				"the tenant is asleep: nothing of this component runs, and nothing of it is rolled out", 0)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, reasonHibernated,
			"the tenant has been woken, and this component is served when its pods are back: "+
				strings.Join(wait.pending, ", "), componentRequeue)
	}

	profile := &gentianov1alpha1.ComponentProfile{}
	if err := r.Get(ctx, types.NamespacedName{Name: comp.Spec.ProfileRef.Name}, profile); err != nil {
		if errors.IsNotFound(err) {
			// Said with what to do: no profile is on a cluster ahead of
			// an install, so this is an app named without the build to
			// fetch -- by hand in the manifest, by an import, or left
			// from when profiles were copied in wholesale.
			return r.status(ctx, comp, metav1.ConditionFalse, "ProfileMissing", fmt.Sprintf(
				"ComponentProfile %q is not on this cluster, so there is nothing to install it from: "+
					"install it with its coordinate and digest so that the profile is fetched "+
					"(kubectl gentian apps install %s --tenant <tenant>)",
				comp.Spec.ProfileRef.Name, comp.Spec.ProfileRef.Name), componentRequeue)
		}
		return ctrl.Result{}, err
	}
	// An app and a bridge run in their tenant's namespace from a release of
	// their own, and are reconciled alike from here; what an agent bridge may
	// reach, and who may reach it, is the tenant's network rules' to say
	// (netpolicy.AgentBridgeNetworkPolicies), because it depends on what else
	// the tenant has installed.
	//
	// An action is installed and never deployed: it is held and let through
	// by the same checks, and stops where a release would begin
	// (actionInstalled).
	switch comp.Spec.Class {
	case gentianov1alpha1.ComponentClassApp, gentianov1alpha1.ComponentClassAction, gentianov1alpha1.ComponentClassBridge:
	default:
		return r.status(ctx, comp, metav1.ConditionFalse, "ClassUnsupported",
			fmt.Sprintf("class %q is not reconciled yet; only apps, actions and bridges are", comp.Spec.Class), 0)
	}
	// The instance runs under one of the modes its profile is certified for.
	// A Component written before its profile was on the cluster was given
	// the class an install usually has, and the class cannot be changed
	// afterwards: a bridge must not run as an app, where the tenant's
	// rules would treat it as one.
	if !classIncludes(profile, comp.Spec.Class) {
		return r.status(ctx, comp, metav1.ConditionFalse, reasonClassMismatch, fmt.Sprintf(
			"ComponentProfile %q is certified for %v, and this instance is of class %q: "+
				"nothing is rolled out; uninstall and install it again to take the profile's class",
			profile.Name, profile.Spec.Classes, comp.Spec.Class), 0)
	}
	// An install pinned to a digest rolls out that build and no other. The
	// director checked the bytes it fetched before it committed them; this is
	// the check that what the cluster now holds under that name is still
	// those bytes' profile -- which nothing between the commit and here
	// guarantees: the file can be edited in git, the object in the cluster,
	// and another tenant's install of the same entry at another digest
	// replaces the one profile both of them name.
	//
	// Before anything else is read or written: no privilege is asked for, no
	// network policy, release, App claim or route is rendered from a profile
	// that is not the one installed. And nothing is taken away either. What
	// an earlier pass rolled out from the right profile stays as it is, held
	// at that state, until the profile is the pinned build again or the pin
	// is moved.
	// Which build this pass renders: the pinned one, or the one the instance
	// runs while a move waits for its export or has been rolled back
	// (component_move.go). In memory only: the pin stays what git says, and
	// the status subresource ignores the spec.
	requested := comp.Spec.ProfileRef.Digest
	effective, stop, err := r.beginMove(ctx, comp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if stop != nil {
		return *stop, nil
	}
	comp.Spec.ProfileRef.Digest = effective
	// build names the ProfileBuild this instance is rendered from when the
	// pinned build is not the profile's current one; "" when the profile
	// itself is the build.
	build := ""
	if digest := comp.Spec.ProfileRef.Digest; digest != "" {
		//
		// The pin is to the whole bundle: the profile, and every object the
		// bundle brings beside it. Each of those is read from the cluster
		// and compared with the bundle too, and one that is missing or is
		// not what the bundle says holds the rollout the same way.
		//
		// The profile is one object per name for the whole cluster, and it
		// is the newest build any tenant installed. When this tenant's pin
		// is another build, the ProfileBuild of that digest is read instead
		// -- the director writes one beside every build it materializes --
		// and this instance renders from it, held to the same checks. So
		// one tenant's move does not hold another's install; what holds an
		// install is a build the cluster does not have.
		refusal, err := profilebundle.VerifyOnCluster(ctx, r.Client, catalogueNamespace(), profile, digest)
		if err != nil {
			return ctrl.Result{}, err
		}
		if refusal != nil && refusal.Reason == profilebundle.ReasonMismatch {
			fromBuild, bundle, found, err := r.profileFromBuild(ctx, comp.Spec.ProfileRef.Name, digest)
			if err != nil {
				return ctrl.Result{}, err
			}
			if found {
				profile, refusal = fromBuild, bundle
				build = profilebundle.BuildName(comp.Spec.ProfileRef.Name, digest)
			}
		}
		if refusal != nil {
			message := refusal.Message + "; nothing is rolled out from it, and what is running is left as it is"
			if r.Recorder != nil && !componentReports(comp, refusal.Reason, message) {
				r.Recorder.Event(comp, corev1.EventTypeWarning, refusal.Reason, message)
			}
			logger.Info("component held: its profile is not the build the install is pinned to",
				"component", comp.Name, "namespace", comp.Namespace, "reason", refusal.Reason, "detail", refusal.Message)
			// A build that is rolling out and that the cluster does not have
			// yet has not begun to come up: its deadline does not run.
			holdMove(comp)
			// No requeue for the profile: a change to it or to the pin
			// re-runs this. A companion is not watched, and one Argo CD
			// has yet to apply arrives without either changing.
			return r.status(ctx, comp, metav1.ConditionFalse, refusal.Reason, message, heldRequeue(refusal))
		}
	} else if profile.Placeable() {
		// A component the platform places names no digest in its entry.
		// Where its profile was placed from a catalog -- the installer's
		// default profiles are -- the digest is the one recorded with the
		// profile, and the profile and its companions are held to it at the
		// same point and in the same way. One whose profile the platform's
		// chart ships has no record and is not asked.
		refusal, err := profilebundle.VerifyRecordedOnCluster(ctx, r.Client, catalogueNamespace(), profile)
		if err != nil {
			return ctrl.Result{}, err
		}
		if refusal != nil {
			message := refusal.Message + "; nothing is rolled out from it, and what is running is left as it is"
			if r.Recorder != nil && !componentReports(comp, refusal.Reason, message) {
				r.Recorder.Event(comp, corev1.EventTypeWarning, refusal.Reason, message)
			}
			logger.Info("component held: its profile is not the build recorded for it",
				"component", comp.Name, "namespace", comp.Namespace, "reason", refusal.Reason, "detail", refusal.Message)
			return r.status(ctx, comp, metav1.ConditionFalse, refusal.Reason, message, heldRequeue(refusal))
		}
	}
	// The same for every addon this instance activates at a pinned build.
	//
	// An addon's own Component deploys nothing, so holding it would hold
	// nothing: the addon takes effect in THIS component's release, through
	// the list this component hands on. The check therefore sits here, on
	// the base, and at the same point as the base's own -- before anything
	// is rendered -- so an addon the cluster does not hold at the pinned
	// build never reaches the release values, by any path through what
	// follows.
	//
	// The base is held whole rather than rolled out without the addon. The
	// list reconciles: a release rendered without an addon that is already
	// active switches it off, and "nothing already rolled out is removed"
	// is the promise a pin makes.
	refusal, err := r.unverifiedAddon(ctx, comp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if refusal != nil {
		message := refusal.Message + "; nothing is rolled out for " + comp.Name + " while it is activated, and what is running is left as it is"
		if r.Recorder != nil && !componentReports(comp, refusal.Reason, message) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, refusal.Reason, message)
		}
		logger.Info("component held: an addon's profile is not the build it is pinned to",
			"component", comp.Name, "namespace", comp.Namespace, "reason", refusal.Reason, "detail", refusal.Message)
		// Nothing of a build that is rolling out has begun to come up while
		// an addon holds it: its deadline does not run.
		holdMove(comp)
		// No requeue for the profile: a change to the addon's profile or to
		// the pin re-runs this. A companion is looked for again.
		return r.status(ctx, comp, metav1.ConditionFalse, refusal.Reason, message, heldRequeue(refusal))
	}
	tenant, err := tenantInNamespace(ctx, r.Client, comp.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	if tenant == nil {
		return r.status(ctx, comp, metav1.ConditionFalse, "NoTenant",
			fmt.Sprintf("namespace %q belongs to no Tenant", comp.Namespace), componentRequeue)
	}
	// Whose the profile is, and whether every add-on has one.
	//
	// A ComponentProfile is cluster-scoped, and a catalog need not be: a
	// tenant may have one only it sees, and what was materialized from it
	// says so (profilebundle.OriginAnnotation). The director refuses to
	// install such a profile anywhere else, but the object is there for the
	// whole cluster and a Component can be written naming it by other means,
	// so it is refused here as well -- at the same point as the digest, before
	// anything is rendered, and leaving what is running as it is.
	//
	// An add-on switched on by name whose profile is not on the cluster is
	// held the same way. Profiles are not on a cluster ahead of an install,
	// and an add-on that resolves to nothing would otherwise be dropped from
	// the release without a word: selected on every screen, active nowhere.
	if refusal, err := r.unusableProfile(ctx, comp, profile, tenant.Name); err != nil {
		return ctrl.Result{}, err
	} else if refusal != nil {
		message := refusal.Message + "; nothing is rolled out for " + comp.Name + ", and what is running is left as it is"
		if r.Recorder != nil && !componentReports(comp, refusal.Reason, message) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, refusal.Reason, message)
		}
		logger.Info("component held: a profile it needs is not one this tenant can use",
			"component", comp.Name, "namespace", comp.Namespace, "reason", refusal.Reason, "detail", refusal.Message)
		// Requeued: an add-on's profile arriving is not an event on this
		// Component.
		return r.status(ctx, comp, metav1.ConditionFalse, refusal.Reason, message, componentRequeue)
	}

	// Privileges are requests, never grants (AD-5). Anything the profile asks
	// for that no live grant answers holds the install here: not rejected,
	// because the approver may still say yes and a rejected Component would
	// have to be reinstalled to receive the answer; and not run without it,
	// because a component that quietly starts unprivileged is the exact
	// failure the mechanism exists to prevent. The reconciler stops before it
	// has written anything -- no network policy, no release -- so a component
	// waiting for an approval has no half-built footprint in the namespace.
	// A cluster role is bound, and unbound, before the install is held or
	// let through: a grant that was withdrawn or has run out holds the
	// install below, and the binding it answered must not outlive it there.
	if err := r.ensureClusterRoles(ctx, comp, profile); err != nil {
		return ctrl.Result{}, err
	}
	// API extensions the same way: installed once granted, and the
	// component's reading of them unbound when the grant goes.
	noExtension, err := r.ensureAPIExtensions(ctx, comp, profile)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Egress the cluster's policy answers counts as granted: hosts in a
	// trusted domain, and a profile the platform ships.
	preApproved, err := r.preApprovedEgress(ctx, profile, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	comp.Status.PendingPrivileges = security.PendingPrivilegesUnder(profile, comp, time.Now(), preApproved)
	// The hosts outside it was granted, said before anything holds the
	// install: the gateway for outgoing connections carries what is listed
	// here, so a grant that went takes its host's listener with it at once.
	bridgeSignIns, err := bridgeHosts(ctx, r.Client, profile, comp, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	var hostRefusal string
	var granted []string
	granted, hostRefusal = grantedOutgoingHosts(profile, comp, preApproved, bridgeSignIns)
	// A host the cluster serves itself is not the gateway's to carry
	// (own_served_hosts.go).
	own, err := r.ownServedHosts(ctx, granted)
	if err != nil {
		return ctrl.Result{}, err
	}
	comp.Status.OutgoingHosts, _ = splitOwnHosts(granted, own)
	if len(comp.Status.PendingPrivileges) > 0 {
		// The policy follows the live grants while the component waits, too:
		// a grant withdrawn or run out closes its way now, not once whatever
		// is pending was answered. Written from the grants alone, it only
		// ever narrows what a running pod reaches.
		models, err := modelAccessFor(ctx, r.Client, comp, profile, tenant)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensureNetworkPolicy(ctx, comp, profile, tenant, models.delivered); err != nil {
			return ctrl.Result{}, fmt.Errorf("network policy while waiting: %w", err)
		}
		holdMove(comp)
		return r.status(ctx, comp, metav1.ConditionFalse, "PrivilegesPending",
			fmt.Sprintf("waiting for approval of %s", strings.Join(comp.Status.PendingPrivileges, ", ")),
			componentRequeue)
	}
	if hostRefusal != "" {
		return r.status(ctx, comp, metav1.ConditionFalse, "EgressHostRefused", hostRefusal, componentRequeue)
	}
	// Granted and not installed: a component started without its types
	// fails on its first read of them.
	if noExtension != "" {
		return r.status(ctx, comp, metav1.ConditionFalse, "APIExtensionRefused", noExtension, componentRequeue)
	}
	// An action ends here. Its profile is the one the install names, usable
	// on this cluster, and what it asked for is answered; there is nothing
	// to roll out. A run of it is the dispatcher's.
	if comp.Spec.Class == gentianov1alpha1.ComponentClassAction {
		// Its credentials are files a run reads: a field that names no
		// variable cannot be written, and one a person has not set yet
		// holds every run (run_credentials.go).
		if refusal := actionCredentialsRefusal(profile); refusal != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "ProfileInvalid", refusal, 0)
		}
		if awaits := actionAwaits(ctx, r.Client, tenant.Name, comp, profile); awaits != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "CredentialsPending", awaits, componentRequeue)
		}
		// A granted host the gateway for outgoing connections does not
		// carry yet holds every run, as it holds a component's chart.
		ways, err := readOutgoingWays(ctx, r.Client, comp.Status.OutgoingHosts)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("outgoing hosts: %w", err)
		}
		if len(ways.waiting) > 0 {
			return r.status(ctx, comp, metav1.ConditionFalse, "OutgoingGatewayPending", outgoingGatewayPending(ways.waiting), componentRequeue)
		}
		// One its tenant built runs only once its image is found signed
		// with the key the tenant trusts (workspace_builds.go).
		if isWorkspaceBuilt(profile) {
			refusal, err := r.Builds.Refusal(ctx, r.Client, tenant, profile)
			if err != nil {
				return ctrl.Result{}, err
			}
			if refusal != "" {
				return r.status(ctx, comp, metav1.ConditionFalse, "BuildUnverified", refusal, componentRequeue)
			}
		}
		return r.status(ctx, comp, metav1.ConditionTrue, "Ready", actionInstalled(profile), 0)
	}

	zone := r.zoneOf(tenant)
	// An address name the platform depends on -- the desktop's, the
	// administration console's, a sign-in page's, or one of the kernel's own
	// hosts where the tenant is at their level: refused here, before
	// anything is written. The director refuses the install for the same
	// reason; this is asked again because a Component can be written by
	// other means, and a profile can change under an installed one.
	if refusal := reservedHostRefusal(comp, profile, zone.zoneNames, r.KernelDomain); refusal != "" {
		if r.Recorder != nil && !componentReports(comp, "HostReserved", refusal) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, "HostReserved", refusal)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, "HostReserved", refusal, 0)
	}
	// The sign-in sidecar, for a profile that declares one: decided before
	// anything is written, because a profile that may not have one -- its
	// handler comes from a tenant's own catalog, or from no reviewed
	// bundle at all -- must not be installed with no way in either.
	signIn, noSignIn := r.signInSidecarFor(comp, profile, tenant, zone)
	if noSignIn != "" {
		if r.Recorder != nil && !componentReports(comp, reasonSignInSidecarRefused, noSignIn) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, reasonSignInSidecarRefused, noSignIn)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, reasonSignInSidecarRefused, noSignIn, 0)
	}
	// What the app's sign-in client puts in its tokens: audiences are a
	// grant and a request parameter a narrowing of where codes go, held at
	// the same point as the sidecar (token_audiences.go).
	noSignInClient, err := r.signInClientRefusalFor(ctx, profile, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if noSignInClient != "" {
		if r.Recorder != nil && !componentReports(comp, reasonSignInClientRefused, noSignInClient) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, reasonSignInClientRefused, noSignInClient)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, reasonSignInClientRefused, noSignInClient, 0)
	}
	if profile.Spec.Package.ExtraValues != nil && len(profile.Spec.Package.ExtraValues.Raw) > 0 {
		if err := decodeJSONObject(profile.Spec.Package.ExtraValues.Raw, &map[string]interface{}{}); err != nil {
			return r.status(ctx, comp, metav1.ConditionFalse, "ProfileInvalid", "package.extraValues is not an object", 0)
		}
	}
	// What the operator itself tells the chart -- the platform's facts, the
	// component's placement, a placed component's database and model
	// gateway -- laid over the profile's values and the component's own.
	// The component's settings lie under all of it: they are the first
	// thing laid, and every fact of the operator's goes over them
	// (component_settings.go).
	operatorValues := r.applySettings(comp, profile)

	// An authorization model that does not compile holds the install before
	// anything is written: the store would be decided against something the
	// profile does not say.
	if refusal := authorizationModelRefusal(profile); refusal != "" {
		if r.Recorder != nil && !componentReports(comp, reasonAuthorizationModelInvalid, refusal) {
			r.Recorder.Event(comp, corev1.EventTypeWarning, reasonAuthorizationModelInvalid, refusal)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, reasonAuthorizationModelInvalid, refusal, 0)
	}
	// Runs of its own that name an image the profile does not pin are
	// refused whole, for the reason the pins exist.
	if refusal := runsRefusal(profile); refusal != "" {
		return r.status(ctx, comp, metav1.ConditionFalse, reasonRunsInvalid, refusal, 0)
	}
	// The system engines it declares, before anything that needs one: a
	// component's first install is what asks for an engine that was not
	// running, and until the engine answers the component waits under a
	// condition that names it rather than failing on a store that is not
	// there (system_engines.go). What its addons declare counts as its own:
	// they run inside this component's release.
	addons, err := r.addonProfiles(ctx, comp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if engine, why, err := systemEngineWaiting(ctx, r.Client, append([]*gentianov1alpha1.ComponentProfile{profile}, addons...)...); err != nil {
		return ctrl.Result{}, err
	} else if engine != "" {
		message := fmt.Sprintf("waiting for the system engine %s, which this component is the first to declare or which is not ready yet", engine)
		if why != "" {
			message = fmt.Sprintf("the system engine %s cannot run on this cluster: %s", engine, why)
		}
		return r.status(ctx, comp, metav1.ConditionFalse, reasonSystemEngineNotReady, message, componentRequeue)
	}

	// Requirements first: a chart whose database does not exist yet is not
	// installed, it is waited for. A placed component is handed its
	// database as a Secret: the desktop the tenant's own, any other the one
	// the tenant's stores make under its name. An installed app's is read
	// by its sensitive values.
	if operatorPlaced(profile) && profile.Spec.Requires != nil && profile.Spec.Requires.Services != nil && profile.Spec.Requires.Services.Database != nil {
		ready, reason, message, err := r.ensureDatabaseRequirement(ctx, comp, profile, tenant)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			return r.status(ctx, comp, metav1.ConditionFalse, reason, message, componentRequeue)
		}
		mergeValues(operatorValues, databaseValues(profile, comp.Name+componentDatabaseSecretSuffix))
	}
	// The secrets the profile has the platform generate, for a component the
	// platform placed: the tenant's loop seeds them only for what a tenant
	// installed, and the chart's sensitive values read them before it runs.
	if operatorPlaced(profile) {
		if err := seedGeneratedSecrets(ctx, r.Seeder, tenant.Name, comp.Name, profile); err != nil {
			return ctrl.Result{}, fmt.Errorf("generated secrets: %w", err)
		}
	}
	// The model gateway, for a component that declares it: nothing is
	// installed while the cluster has none, or before the component's key is
	// registered there and delivered. Asked for every delivery, because the
	// requirement is met by the tenant's reconciler either way. A component
	// the platform placed is told here where the gateway and its key are --
	// or, when its requirement is optional and not met, that there is none.
	models, err := modelAccessFor(ctx, r.Client, comp, profile, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if models.reason != "" {
		return r.status(ctx, comp, metav1.ConditionFalse, models.reason, models.message, componentRequeue)
	}
	if models.placed {
		mergeValues(operatorValues, modelAccessValues(comp, profile, models.delivered))
	}
	// The key to the brand's images, for a component that reads them: its
	// Secret's name once the tenant's reconciler delivered it, and until
	// then that there is none, so the component runs without the
	// background meanwhile.
	brandValues, err := brandReaderValues(ctx, r.Client, comp, profile)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, brandValues)
	// The key for the rights check, for a component that declares it, before
	// the chart runs so that its pods find the Secret they are told to read.
	// Whichever way the chart is delivered: the Secret is this reconciler's,
	// and a chart reads it by its name.
	if err := r.ensureRightsCheck(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("rights check: %w", err)
	}
	// The key for its authorization store, for a component that declares
	// one, for the same reason and in the same way.
	if err := r.ensureAuthorization(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("authorization: %w", err)
	}
	// The key for the dispatcher, for a component that starts runs, for the
	// same reason and in the same way.
	if err := r.ensureRuns(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("runs: %w", err)
	}
	// The TURN edge's address and secret, for a component that declares it
	// or activates an addon that does, for the same reason and in the same
	// way.
	if err := r.ensureTURNCredentials(ctx, comp, tenant.Name, profile, addons); err != nil {
		return ctrl.Result{}, fmt.Errorf("turn credentials: %w", err)
	}
	// What the platform tells any component about itself, where its profile
	// says its chart takes it. Nothing is keyed on which component this is.
	mergeValues(operatorValues, r.platformValues(profile, tenant, zone))
	// And those that are this component's own: the host it answers on, where
	// the store is and where the desktop's API is, for a profile that asked.
	placed, err := r.placementValues(ctx, comp, profile, zone)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, placed)
	// The scopes of the homes it calls as the person and is granted, for a
	// profile that names keys for them (component_home_scope.go).
	scopes, err := homeScopeValues(ctx, r.Client, comp, profile)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, scopes)
	// The addresses of the homes an agent bridge works in by the grant of
	// the app it connects (agent_bridge_app_homes.go).
	bridgeHomes, err := bridgeHomeValues(ctx, r.Client, comp, profile)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, bridgeHomes)
	// The addresses and scopes of the homes a bridge to the home writes to,
	// one per approved way (bridge_home_ways.go).
	wayHomes, err := homeWayValues(ctx, r.Client, comp, profile, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, wayHomes)
	// The bridges to the home the tenant's liaison serves, each with the
	// hash of its key and its one connection (liaison_consumers.go).
	consumers, err := liaisonConsumers(ctx, r.Client, profile, comp, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	mergeValues(operatorValues, consumers)
	// The namespace is closed by default; the component's pods may reach
	// what its requirements were fulfilled with, written down before the
	// chart runs so its first connection is not the one that is refused.
	// Whichever way the chart is delivered.
	if err := r.ensureNetworkPolicy(ctx, comp, profile, tenant, models.delivered); err != nil {
		return ctrl.Result{}, fmt.Errorf("network policy: %w", err)
	}
	// A granted host the gateway for outgoing connections does not carry
	// yet holds the chart: a pod started without the host in its host table
	// resolves the host's real address, which its policy does not open, and
	// fails with a timeout that says nothing of why.
	ways, err := readOutgoingWays(ctx, r.Client, comp.Status.OutgoingHosts)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("outgoing hosts: %w", err)
	}
	if len(ways.waiting) > 0 {
		return r.status(ctx, comp, metav1.ConditionFalse, "OutgoingGatewayPending", outgoingGatewayPending(ways.waiting), componentRequeue)
	}
	// The same for a public name of the cluster the pods dial -- the realm's
	// issuer, the name mail is submitted at, a granted host the cluster
	// serves itself: the name is in the host table at the address of the
	// platform's own Service of its way in (ways_in.go), and the chart waits
	// for that address.
	if _, waiting, err := r.publicNames(ctx, comp, profile, tenant); err != nil {
		return ctrl.Result{}, fmt.Errorf("public names: %w", err)
	} else if len(waiting) > 0 {
		return r.status(ctx, comp, metav1.ConditionFalse, "WayInPending", wayInPending(waiting), componentRequeue)
	}
	// The certificate and the way in for the platform's log forwarder, for
	// the component of the platform tenant that declares it, before the chart
	// runs so that its pods find the Secret they serve with.
	if err := r.ensureLogDestination(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("log destination: %w", err)
	}
	// The way to the desktop's API, for a component that asked where it is.
	if err := r.ensureDesktopAccess(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("desktop access: %w", err)
	}
	// The desktop's way to it, for a component that asked where the desktop
	// answers.
	if err := r.ensureDesktopReach(ctx, comp, tenant.Name, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("desktop reach: %w", err)
	}

	// The package is exactly one of chart, composition, api or addon, and what
	// "installed" means differs for each. Two of them run nothing at all, and
	// that is not a gap to refuse -- it is the answer.
	releaseReady, releaseMessage := true, ""
	// What the tenant declared it installs from, and so which of its pull
	// credentials this component's chart and pods are told about. Names
	// only: the Secrets are the repository Composition's, in this namespace.
	var pull pullSecrets
	if profile.Spec.Package.Chart != nil {
		repos, err := r.tenantPullRepositories(ctx, tenant.Name)
		if err != nil {
			return ctrl.Result{}, err
		}
		var refusal string
		if pull, refusal = resolvePullSecrets(profile, repos); refusal != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "RepositoryAmbiguous", refusal, componentRequeue)
		}
	}
	// The sign-in sidecar beside the app, for a profile that declares one,
	// and its removal for one that no longer does. Asked of every component
	// that installs a chart: only such a component can have had one.
	if profile.Spec.Package.Chart != nil {
		if err := r.ensureSignInSidecar(ctx, comp, tenant, signIn, pull); err != nil {
			return ctrl.Result{}, fmt.Errorf("sign-in sidecar: %w", err)
		}
	}
	if err := r.ensureImagePins(ctx, comp, profile); err != nil {
		return ctrl.Result{}, fmt.Errorf("image pins: %w", err)
	}
	// A bridge is served by routing its door ways to the Service of the app
	// it connects, for an agent bridge by the tenant's network rules and
	// the list its callers are told (agent_bridge_list.go), or, for a way
	// from the tenant's apps, by the binding of the contract it serves
	// (bridge_outside_ways.go), or, for a way to the home, by what its
	// approval gives the bridge's own pods (bridge_home_ways.go). One with
	// none of these has nothing here that serves it: held, and said so,
	// rather than deployed where no caller can reach it.
	if isBridge(profile) && bridgeEntryOf(profile) == nil && profile.AgentWay() == nil && !servesApps(profile) && !servesHome(profile) {
		return r.status(ctx, comp, metav1.ConditionFalse, "WayUnsupported",
			"no way of this bridge is served yet: the platform serves a way from a program on a person's device to the app the bridge connects, in webdav, caldav or carddav, "+
				"for a bridge packaged as an api that names the Service of that app (package.api.backend), a way from the tenant's agents, "+
				"a way from the tenant's apps to the outside for a bridge that provides the way's contract with an endpoint, "+
				"and a way from an outside service to the home for a bridge that runs pods of its own (package.chart)", 0)
	}
	switch {
	case profile.Spec.Package.Chart != nil && appComposition(comp, profile) != "":
		// A profile that brings its own Composition is rendered by it, and
		// only a profile of the platform's trust may: what a Composition
		// renders is anything at all, and a tenant's app rendering arbitrary
		// objects is not something the platform has assessed.
		if profile.Spec.TrustTier != gentianov1alpha1.TrustTierPlatform {
			message := fmt.Sprintf("the profile brings its own Composition %s, which only a profile of the platform's trust may; "+
				"nothing is rendered from it", appComposition(comp, profile))
			if r.Recorder != nil && !componentReports(comp, reasonCompositionRefused, message) {
				r.Recorder.Event(comp, corev1.EventTypeWarning, reasonCompositionRefused, message)
			}
			return r.status(ctx, comp, metav1.ConditionFalse, reasonCompositionRefused, message, 0)
		}
		var err error
		releaseReady, releaseMessage, err = r.ensureAppClaim(ctx, comp, tenant, zone, pull, appComposition(comp, profile), build,
			r.mailboxTokenSignIn(ctx, tenant, profile), signIn, operatorValues)
		if err != nil {
			return ctrl.Result{}, err
		}
		if releaseReady && wantsPartners(profile) {
			if err := r.rollOnPartnersSecret(ctx, comp, profile); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !releaseReady {
			releaseMessage = r.withCredentialHint(ctx, comp, tenant, profile, r.withWaiverHint(ctx, comp, profile, pull.withPullHint(releaseMessage, profile)))
		}

	case profile.Spec.Package.Chart != nil:
		// An app the platform's former app Composition installed is taken
		// over from it first, in place (component_handoff.go).
		if waiting, err := r.handOff(ctx, comp, tenant.Name); err != nil {
			return ctrl.Result{}, fmt.Errorf("handoff: %w", err)
		} else if waiting != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "Installing", waiting, componentRequeue)
		}
		// Not beside what an earlier install left composed: its Release
		// names the same Helm release and the two would fight over it.
		if waiting, err := r.composedLeftovers(ctx, comp, comp.Annotations[compositeAnnotation]); err != nil {
			return ctrl.Result{}, err
		} else if waiting != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "Installing", waiting, componentRequeue)
		}
		if err := r.recordHelmRelease(ctx, comp); err != nil {
			return ctrl.Result{}, fmt.Errorf("helm release: %w", err)
		}
		r.checkChartSignature(ctx, comp, profile.Spec.Package.Chart)
		in, err := r.renderInput(ctx, comp, profile, tenant, zone, pull, r.mailboxTokenSignIn(ctx, tenant, profile), signIn, operatorValues)
		if err != nil {
			return ctrl.Result{}, err
		}
		in.Placed = operatorPlaced(profile)
		in.ModelAccessWithheld = models.withheld
		in.Consumer = gentianov1alpha1.CredentialConsumer{Kind: "Component", Name: comp.Name}
		// The realm client of the token entry, for as long as the entry is
		// approved: without the approval the realm issues nobody a token
		// for it.
		if e := tokenEntryOf(comp, profile); e != nil && (tokenEntryApproved(comp, e, time.Now()) ||
			tokenEntryApprovalWaived(tenant, clusterAllowsTokenEntryWaiver(ctx, r.Client))) {
			in.TokenEntry = &apprender.TokenEntry{
				Host:          exposureHost(zone, comp, e),
				RedirectURIs:  tokenEntryRedirectURIs(comp, e, zone.domain, time.Now()),
				SessionMaxAge: tokenEntrySessionMaxAge(tenant, clusterAllowsTokenEntrySessions(ctx, r.Client)),
			}
			for _, p := range e.ExchangedBy {
				in.TokenEntry.Exchangers = append(in.TokenEntry.Exchangers, VouchingAlias(p))
			}
		}
		rendered, err := r.render(ctx, in)
		if err != nil {
			return r.status(ctx, comp, metav1.ConditionFalse, "ProfileInvalid", err.Error(), 0)
		}
		ready, reason, message, err := r.applyRendered(ctx, comp, tenant.Name, rendered)
		if err != nil {
			return ctrl.Result{}, err
		}
		if reason == "ValuesPending" {
			return r.status(ctx, comp, metav1.ConditionFalse, reason, message, componentRequeue)
		}
		releaseReady, releaseMessage = ready, message
		if releaseReady && wantsPartners(profile) {
			if err := r.rollOnPartnersSecret(ctx, comp, profile); err != nil {
				return ctrl.Result{}, err
			}
		}
		if !releaseReady {
			releaseMessage = r.withCredentialHint(ctx, comp, tenant, profile, r.withWaiverHint(ctx, comp, profile, pull.withPullHint(releaseMessage, profile)))
		}

	case profile.Spec.Package.Addon != nil:
		// An addon is activation state inside another component, not a
		// deployment. There is nothing to install; what has to be true is that
		// the thing it activates into is there, because an addon whose base is
		// missing is a tile pointing at a host nobody serves.
		//
		// The activation itself is the base's: the base's chart is what turns
		// the feature on, from the addon list the tenant carries. This
		// component exists so the addon is a first-class thing that can be
		// named, granted privileges, and given a tile.
		ready, reason, message, err := r.addonBaseReady(ctx, comp, profile)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !ready {
			return r.status(ctx, comp, metav1.ConditionFalse, reason, message, componentRequeue)
		}
		releaseMessage = message

	case profile.Spec.Package.API != nil:
		// An API entry runs nothing here: it is an external service the tenant
		// is pointed at. The platform's part is the tile and whatever
		// integration the profile declares, both of which are already done by
		// the time this is reached.
		if profile.Spec.Package.API.Runtime == gentianov1alpha1.APIIntegrationRuntimePortalProxy {
			// The proxy runtime needs something in the tenant's DMZ to
			// terminate the caller and hold the credential, and that is not
			// built. Refusing names it rather than reporting Ready for an
			// entry nothing serves.
			return r.status(ctx, comp, metav1.ConditionFalse, "PackageUnsupported",
				"an API entry with runtime portal-proxy needs a publishing proxy, which is not built yet", 0)
		}
		releaseMessage = "external service at " + profile.Spec.Package.API.BaseURL
		// A bridge routed to the Service of the app it connects: nothing
		// runs for it, and what is served of it is settled with its entry
		// at the door, below.
		if b := profile.Spec.Package.API.Backend; b != nil {
			releaseMessage = fmt.Sprintf("routes to %s:%d", b.Service, b.Port)
		}
		// A client a sign-in names and the profile does not ask for is
		// never set: said here, where whoever wrote the profile reads it.
		if problem := signInClientProblem(profile); problem != "" {
			return r.status(ctx, comp, metav1.ConditionFalse, "ProfileInvalid", problem, 0)
		}
		// What the platform holds for a component that installs nothing:
		// the client a program signs a person in through, for as long as
		// the bridge is approved, and what it asks a person to set.
		ready, message, err := r.ensureBridgeKept(ctx, comp, profile, tenant, zone, pull, signIn, operatorValues)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("bridge: %w", err)
		}
		if !ready {
			releaseReady, releaseMessage = false, message
		}

	default:
		// A composition package: the claim chooses the Composition and
		// Crossplane renders it, so there is nothing for this reconciler to
		// create. Naming the delivery makes the refusal actionable.
		return r.status(ctx, comp, metav1.ConditionFalse, "PackageUnsupported",
			fmt.Sprintf("delivery %q is not reconciled here", profile.Spec.Delivery()), 0)
	}

	// Exposures: every gateway entry becomes a route in this namespace and
	// a policy carrying the zone's session and the bouncer. Not before the
	// zone's client exists -- a policy naming a missing Secret is invalid,
	// and an invalid policy leaves its route open.
	// What this component actually PUBLISHES, which is not the same as what it
	// declares. An entry naming another component's Service routes nothing
	// here -- the named component already serves that host -- so a component
	// whose every entry is somebody else's needs no zone client, no
	// ReferenceGrant and no policy, and must not wait for a secret it will
	// never use. That is every addon.
	routable, refused := routableExposures(comp, profile)
	for _, e := range refused {
		logger.Info("gateway exposure not routed: only authMode oidc is served on the authenticated Gateway",
			"component", comp.Name, "namespace", comp.Namespace, "exposure", e.Name, "authMode", string(e.AuthMode))
	}

	// The entries whose Authorization header is the app's own: declared by
	// the profile and approved by the tenant's perimeter approver. Asked of
	// every component, so the condition goes when the declaration does.
	kept := approvedClientAuthorization(comp, profile, routable, time.Now())

	// The redirects without a session the live perimeter entries ask for
	// (component_guest_redirect.go): known before the routes, which carry
	// the session's half of them.
	guests, err := r.guestRedirectsFor(ctx, comp, profile, tenant, zone)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("guest redirect: %w", err)
	}

	exposed := 0
	if len(routable) > 0 {
		zoneReady, err := r.zoneReady(ctx, zone)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !zoneReady {
			return r.status(ctx, comp, metav1.ConditionFalse, "ZoneNotReady",
				fmt.Sprintf("the zone's client secret %s/%s does not exist yet; nothing is routed until it does", servicesNamespace, zone.secretName), componentRequeue)
		}
		if err := r.ensureZoneGrant(ctx, comp, tenant.Name); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensureZoneSecret(ctx, comp, tenant.Name, zone); err != nil {
			return ctrl.Result{}, fmt.Errorf("zone secret: %w", err)
		}
		visitors, err := r.signInDesktops(ctx, tenant)
		if err != nil {
			return ctrl.Result{}, err
		}
		var oidcRoutes []string
		forward := false
		for _, e := range routable {
			authz := exposureAuthz(tenant, comp, profile, r.Cluster, e.ForwardToken)
			// Where any entry keeps its header, the component's one policy
			// proves the session by its ID token on every route; the routes
			// that keep nothing still have the header removed.
			if len(kept) > 0 {
				authz.keepClientToken = kept[e.Name]
				authz.idTokenSession = !kept[e.Name]
			}
			routeName, err := r.ensureExposureRoute(ctx, comp, tenant.Name, profile, zone, e, authz, signIn, guests[e.Name], held, visitors)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("expose %s: %w", e.Name, err)
			}
			if e.AuthMode == gentianov1alpha1.AuthModeOIDC {
				oidcRoutes = append(oidcRoutes, routeName)
				forward = forward || e.ForwardToken
			}
			exposed++
		}
		// One policy over every oidc route of the component. Envoy Gateway
		// binds a session's cookies to the policy that made it, so two
		// policies on one host would be two sessions; forwardToken is
		// therefore the component's, held if any of its entries holds it,
		// and so is leaving the Authorization header to the app.
		if len(oidcRoutes) > 0 {
			authz := exposureAuthz(tenant, comp, profile, r.Cluster, forward)
			authz.idTokenSession = len(kept) > 0
			if err := r.ensureZonePolicy(ctx, comp, tenant.Name, zone, oidcRoutes, authz); err != nil {
				return ctrl.Result{}, fmt.Errorf("zone policy: %w", err)
			}
		}
	}
	// The token entry: a host of its own that takes a token of the tenant's
	// realm in place of a session, served once the tenant's perimeter
	// approver approved it and removed when that ends. Asked of every
	// component, so the condition and the route go when the declaration does.
	//
	// A bridge is served the same way, at the tenant's door (bridge.go):
	// its entry is read from what it connects, and its route says what the
	// bouncer asks under its paths.
	tokenEntry := tokenEntryOf(comp, profile)
	tokenWaived := false
	var door *bridgeDoor
	var bridgeWays []string
	if bridge := bridgeEntryOf(profile); bridge != nil {
		// Served under the paths of the ways approved; until one is, the
		// entry is the whole bridge's, awaiting approval.
		tokenWaived = tokenEntryApprovalWaived(tenant, clusterAllowsTokenEntryWaiver(ctx, r.Client))
		bridgeWays = approvedBridgeWays(comp, profile, tokenWaived, time.Now())
		tokenEntry = bridge
		if served := servedBridgeEntry(profile, bridgeWays); served != nil {
			tokenEntry = served
		}
		door = bridgeDoorOf(tenant, profile, bridgeWays...)
	}
	tokenHost := ""
	sessionHosts := map[string]bool{}
	if tokenEntry != nil {
		tokenHost = exposureHost(zone, comp, tokenEntry)
		for _, e := range routable {
			sessionHosts[exposureHost(zone, comp, e)] = true
		}
	}
	bridgeOK, err := r.bridgeServable(ctx, comp, profile, tokenHost)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("bridge: %w", err)
	}
	// A component that declares none, never did and routes nothing has no
	// such route to look for: an API entry, an addon. One whose profile
	// stopped declaring it still carries the condition, and is asked once
	// more so that the route goes.
	hadTokenEntry := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionTokenEntry) != nil
	var tokenServed bool
	if door != nil {
		byPerson := approvedBridgeWays(comp, profile, false, time.Now())
		tokenServed = servedEntry(comp, profile, tokenEntry, tokenHost, sessionHosts, len(byPerson) > 0, tokenWaived)
		if cond := apimeta.FindStatusCondition(comp.Status.Conditions, ConditionTokenEntry); tokenServed && cond != nil {
			cond.Message = fmt.Sprintf("the ways %s: %s", strings.Join(bridgeWays, ", "), cond.Message)
		}
	} else {
		tokenWaived = tokenEntry != nil && tokenEntryApprovalWaived(tenant, clusterAllowsTokenEntryWaiver(ctx, r.Client))
		tokenServed = servedTokenEntry(comp, profile, tokenEntry, tokenHost, sessionHosts, tokenWaived, time.Now())
	}
	// A bridge whose app is gone, or whose path is another's, has no route
	// whatever was approved.
	if door != nil && !bridgeOK {
		tokenServed = false
	}
	if tokenEntry != nil || hadTokenEntry || len(routable) > 0 {
		if err := r.ensureTokenEntry(ctx, comp, tenant, profile, zone, tokenEntry, door, tokenServed, held); err != nil {
			return ctrl.Result{}, fmt.Errorf("token entry: %w", err)
		}
	}
	if tokenServed {
		exposed++
	}
	// The redirects of browsers without a session to a published guest
	// page, and their removal once the entry is withdrawn or expired.
	// Asked only of a component that routes anything, as the sign-in route
	// below: one that publishes nothing on the Gateway never had one.
	if len(routable) > 0 || len(guests) > 0 {
		if err := r.ensureGuestRedirectRoutes(ctx, comp, tenant.Name, zone, routable, guests, held); err != nil {
			return ctrl.Result{}, fmt.Errorf("guest redirect: %w", err)
		}
	}
	// The one route that takes no session, for the realm's answer to the
	// sidecar -- and its removal, where the profile no longer declares one.
	// Asked only of a component that routes anything: one that publishes
	// nothing on the Gateway never had such a route.
	if signIn != nil || len(routable) > 0 {
		if err := r.ensureSignInACSRoute(ctx, comp, tenant.Name, zone, signIn, held); err != nil {
			return ctrl.Result{}, fmt.Errorf("sign-in route: %w", err)
		}
	}
	// A move ends here: the first build recorded, a rolling build verified
	// or rolled back, an instance left on its old build said so.
	if handled, res, err := r.finishMove(ctx, comp, profile, requested, effective, releaseReady); handled || err != nil {
		return resultUnlessError(res, err)
	}
	if !releaseReady {
		return r.status(ctx, comp, metav1.ConditionFalse, "Installing", releaseMessage, componentRequeue)
	}
	logger.V(1).Info("component reconciled", "component", comp.Name, "namespace", comp.Namespace, "exposures", exposed)
	// The perimeter: a surface the profile declared and a perimeter approver
	// enabled, published from the tenant's DMZ with no session in front of it
	// (AD-6). Declaring one publishes nothing; this only acts on enablements.
	published, inside, err := r.ensurePerimeterSurfaces(ctx, comp, profile, tenant, zone)
	if err != nil {
		// Said on the component, not only in the log: a surface an approver
		// published and the cluster does not serve is not a Ready component.
		logger.Error(err, "perimeter", "component", comp.Name, "namespace", comp.Namespace)
		return r.status(ctx, comp, metav1.ConditionFalse, "PerimeterFailed",
			fmt.Sprintf("the perimeter's published surfaces could not be set up: %v", err), componentRequeue)
	}

	// The edge knows the component: every replica of the bouncer decides by a
	// route table that lists its hosts. Before that a person who opens the
	// app is refused, whatever else is in place.
	if r.EdgeTable != nil {
		edgeHosts, err := componentEdgeHosts(ctx, r.Client, comp.Namespace, comp.Name)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("edge hosts: %w", err)
		}
		if decided, waiting, err := edgeDecidesFor(ctx, r.Client, r.EdgeTable, edgeHosts); err != nil {
			return ctrl.Result{}, fmt.Errorf("edge route table: %w", err)
		} else if !decided {
			return r.status(ctx, comp, metav1.ConditionFalse, "EdgePending", waiting, edgeTableRequeue)
		}
	}

	// What Ready MEANS differs by package, so the message says which it is
	// rather than claiming a release for a component that deploys none.
	installed := "release deployed"
	if releaseMessage != "" && profile.Spec.Package.Chart == nil {
		installed = releaseMessage
	}
	message := fmt.Sprintf("%s; %d gateway exposure(s) routed in zone %s", installed, exposed, zone.domain)
	if published > 0 {
		// Said out loud, because a public surface is the one thing about a
		// component that somebody should never discover by accident.
		message += fmt.Sprintf("; %d published on the perimeter", published)
	}
	if inside > 0 {
		message += fmt.Sprintf("; %d answering inside the cluster only", inside)
	}
	// A placed component that declares the gateway is looked at again without
	// an event: the claim switching the gateway on or off changes what it is
	// told, and is no change to anything this reconciler watches.
	recheck := time.Duration(0)
	if models.placed {
		recheck = modelAccessRecheck
	}
	return r.status(ctx, comp, metav1.ConditionTrue, "Ready", message, recheck)
}

// addonBaseReady reports whether the component this addon activates into is
// installed and Ready.
//
// An addon deploys nothing, so "is it working" is a question about something
// else: the base. Until the base is there, an addon that reported Ready would
// be advertising a tile pointing at a host nobody serves.
//
// The base is looked for in this component's own namespace, which is the
// tenant's. An addon cannot activate into another tenant's install, and not
// looking outside the namespace is what makes that true rather than intended.
func (r *ComponentReconciler) addonBaseReady(
	ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile,
) (bool, string, string, error) {
	base := profile.Spec.Package.Addon.Of
	if base == "" {
		return false, "AddonBaseNotReady", "package.addon names no base to activate into", nil
	}
	installed := &gentianov1alpha1.Component{}
	err := r.Get(ctx, types.NamespacedName{Name: base, Namespace: comp.Namespace}, installed)
	if errors.IsNotFound(err) {
		return false, "AddonBaseNotReady", fmt.Sprintf("%s is not installed in this tenant, and this activates inside it", base), nil
	}
	if err != nil {
		return false, "", "", err
	}
	// What activates an addon is the base's chart, from the addons the base
	// lists. One the base does not list -- installed as an app of its own --
	// is switched on by nothing, and saying "activated" for it hid exactly
	// that: Nextcloud Office reported Ready while Nextcloud never enabled it
	// and Collabora never started.
	if !slices.Contains(installed.Spec.Addons, comp.Name) {
		return false, "AddonNotSelected", fmt.Sprintf(
			"%s does not list this addon, so nothing switches it on: it is installed as an app of its own. "+
				"Switch it on among %s's addons and remove this app", base, base), nil
	}
	for i := range installed.Status.Conditions {
		c := &installed.Status.Conditions[i]
		if c.Type == conditionComponentReady && c.Status == metav1.ConditionTrue {
			return true, "", "activated inside " + base, nil
		}
	}
	return false, "AddonBaseNotReady", fmt.Sprintf("%s is installed but not ready yet", base), nil
}

// unverifiedAddon answers the first addon this component activates at a
// pinned build that the cluster is not shown to hold, or nil when it holds
// every pinned addon's. An addon's profile is one object per name for the
// whole cluster, as an app's is: when it is another build than the pinned
// one, the ProfileBuild of the pinned digest is checked instead, so one
// tenant's move of an addon does not hold another's base. An addon with no
// pin is not checked, like an app installed with no digest.
func (r *ComponentReconciler) unverifiedAddon(ctx context.Context, comp *gentianov1alpha1.Component) (*profilebundle.Refusal, error) {
	for _, pin := range comp.Spec.AddonPins {
		if !slices.Contains(comp.Spec.Addons, pin.Name) {
			continue
		}
		addon := &gentianov1alpha1.ComponentProfile{}
		if err := r.Get(ctx, types.NamespacedName{Name: pin.Name}, addon); err != nil {
			if !errors.IsNotFound(err) {
				return nil, err
			}
			return &profilebundle.Refusal{Reason: profilebundle.ReasonUnverifiable, Message: fmt.Sprintf(
				"addon %s is pinned to %s and its ComponentProfile is not installed", pin.Name, profilebundle.Short(pin.Digest))}, nil
		}
		refusal, err := profilebundle.VerifyOnCluster(ctx, r.Client, catalogueNamespace(), addon, pin.Digest)
		if err != nil {
			return nil, err
		}
		if refusal != nil && refusal.Reason == profilebundle.ReasonMismatch {
			_, ofBuild, found, err := r.profileFromBuild(ctx, pin.Name, pin.Digest)
			if err != nil {
				return nil, err
			}
			if found {
				refusal = ofBuild
			}
		}
		if refusal != nil {
			return &profilebundle.Refusal{
				Reason: refusal.Reason, Message: "addon " + pin.Name + ": " + refusal.Message, Retry: refusal.Retry,
			}, nil
		}
	}
	return nil, nil
}

// catalogueNamespace is where the cluster's catalog is applied, and so
// where the companions of a bundle that have a namespace are: the destination
// of the Application that syncs the catalog directory
// (kernel/appsets/raw/11b-catalogue.yaml).
func catalogueNamespace() string { return layout.Namespace(layout.Provisioning) }

// heldRequeue is when a held component is looked at again: not at all for a
// refusal only a change to the profile or the pin can end, and soon for one
// that ends when Argo CD has applied what the bundle brings.
func heldRequeue(refusal *profilebundle.Refusal) time.Duration {
	if refusal.Retry {
		return componentRequeue
	}
	return 0
}

// reasonAddonProfileMissing is the condition reason of a Component that
// activates an add-on whose ComponentProfile is not on the cluster.
const reasonAddonProfileMissing = "AddonProfileMissing"

// unusableProfile answers why this component cannot be rolled out for its
// tenant from the profiles it names, or nil: its own profile or an add-on's
// belongs to another tenant, or an add-on has no profile on the cluster.
func (r *ComponentReconciler) unusableProfile(
	ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile, tenant string,
) (*profilebundle.Refusal, error) {
	if refusal := profilebundle.OwnedByAnother(profile, tenant); refusal != nil {
		return refusal, nil
	}
	if refusal := profilebundle.PlatformTierFromTenant(profile); refusal != nil {
		return refusal, nil
	}
	for _, name := range comp.Spec.Addons {
		addon, err := getProfileFor(ctx, r.Client, name, addonPin(comp, name))
		if err != nil {
			if !errors.IsNotFound(err) {
				return nil, err
			}
			return &profilebundle.Refusal{Reason: reasonAddonProfileMissing, Message: fmt.Sprintf(
				"add-on %s is switched on and its ComponentProfile is not on this cluster, so it would activate nothing: "+
					"switch it on with its coordinate and digest (<catalogue>/%s and sha256:<hex>) so that it is fetched, or switch it off",
				name, name)}, nil
		}
		if refusal := profilebundle.OwnedByAnother(addon, tenant); refusal != nil {
			return &profilebundle.Refusal{Reason: refusal.Reason, Message: "add-on " + name + ": " + refusal.Message}, nil
		}
		if refusal := profilebundle.PlatformTierFromTenant(addon); refusal != nil {
			return &profilebundle.Refusal{Reason: refusal.Reason, Message: "add-on " + name + ": " + refusal.Message}, nil
		}
	}
	return nil, nil
}

// addonPin is the build this component activates an addon at, and "" for an
// addon it activates with no pin.
func addonPin(comp *gentianov1alpha1.Component, name string) string {
	for _, pin := range comp.Spec.AddonPins {
		if pin.Name == name {
			return pin.Digest
		}
	}
	return ""
}

// addonProfiles are the profiles of the addons this component activates, each
// at the build it is pinned to, as far as they are on the cluster: an addon
// without one is unusableProfile's to refuse, before this is asked.
func (r *ComponentReconciler) addonProfiles(ctx context.Context, comp *gentianov1alpha1.Component) ([]*gentianov1alpha1.ComponentProfile, error) {
	var out []*gentianov1alpha1.ComponentProfile
	for _, name := range comp.Spec.Addons {
		addon, err := getProfileFor(ctx, r.Client, name, addonPin(comp, name))
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		out = append(out, addon)
	}
	return out, nil
}

// componentReports says whether the component's Ready condition already
// carries this reason and message, so that what is said once as an event is
// not said again on every pass.
func componentReports(comp *gentianov1alpha1.Component, reason, message string) bool {
	for i := range comp.Status.Conditions {
		c := &comp.Status.Conditions[i]
		if c.Type == conditionComponentReady {
			return c.Reason == reason && c.Message == message
		}
	}
	return false
}

func (r *ComponentReconciler) status(ctx context.Context, comp *gentianov1alpha1.Component, st metav1.ConditionStatus, reason, message string, requeue time.Duration) (ctrl.Result, error) {
	setStatusCondition(&comp.Status.Conditions, comp.Generation, conditionComponentReady, st, reason, message)
	if comp.Status.Fulfillment == "" {
		comp.Status.Fulfillment = "dedicated"
	}
	if err := r.Status().Update(ctx, comp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if requeue > 0 {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, nil
}

// tenantInNamespace finds the Tenant whose workloads run in a namespace, or
// nil when there is none.
func tenantInNamespace(ctx context.Context, c client.Reader, namespace string) (*gentianov1alpha1.Tenant, error) {
	list := &gentianov1alpha1.TenantList{}
	if err := c.List(ctx, list); err != nil {
		return nil, err
	}
	return gentianov1alpha1.TenantInNamespace(list.Items, namespace), nil
}

// edgeZone is the session a component's routes live under: one confidential
// client, one cookie, one realm (networking.md §4). The platform tenant's
// zone is the kernel's (AD-10); every other tenant's is its own.
type edgeZone struct {
	zoneNames
	realm      string
	clientID   string
	secretName string // in the edge namespace
	cookie     string
	idCookie   string
	// sectionName is the authenticated Gateway's listener for the zone's
	// hosts below its domain. A host directly under the cluster's domain is
	// on the catch-all listener instead: see listenerFor.
	sectionName string
}

// zoneNames is where a zone's hosts are: what the routes, the perimeter
// listeners and the redirect URIs all have to agree on, and so derived in one
// place (zoneNamesOf) from the tenant and the cluster's tenancy mode.
type zoneNames struct {
	// domain is what the zone's hosts are under: <subDomain>.<domain>.
	//   platform tenant            platform.<kernel>
	//   a tenant, tenancy multi    <tenant>.<kernel>, or its custom domain
	//   the user tenant, single    <kernel> itself
	domain string
	// kernel marks the platform tenant's zone, whose session is the kernel
	// realm's. Its desktop answers on the zone's domain itself --
	// platform.<kernel>, not desktop.platform.<kernel> -- and everything else
	// of it one label below, as admin.platform.<kernel>.
	kernel bool
	// apex is where an apex entry answers: the cluster's bare domain, for the
	// platform tenant, and nowhere for anybody else -- the user tenant's
	// website on a single-tenancy cluster is given that address one entry
	// at a time, by mainAddressHolder, and not through here. Under either tenancy
	// mode: the concierge is published there on a single-tenancy cluster too,
	// because every desktop loads the cluster's brand from it, and the edge
	// sends the front page on to the user tenant's desktop
	// (kernelFrontDoor).
	apex string
	// flat marks the platform tenant's zone on a single-tenancy cluster,
	// whose components other than the desktop answer directly under the
	// cluster's domain, as cluster-admin.<kernel> (addresses.Zone.Flat).
	flat bool
}

// zoneNamesOf is where one tenant's hosts are, under this cluster's mode. The
// rule is internal/addresses, which the director asks as well.
func zoneNamesOf(tenant *gentianov1alpha1.Tenant, kernelDomain, tenancyMode, kernelRealm string) zoneNames {
	zone := addresses.ZoneOf(tenant, kernelDomain, tenancyMode, kernelRealm)
	return zoneNames{domain: zone.Domain, kernel: zone.Kernel, apex: zone.Apex, flat: zone.Flat}
}

// shared is the zone as internal/addresses takes it.
func (z zoneNames) shared() addresses.Zone {
	return addresses.Zone{Domain: z.domain, Kernel: z.kernel, Apex: z.apex, Flat: z.flat}
}

// platformDesktopHost is where the platform administrator's desktop answers,
// on every cluster: platform.<kernel>. The platform tenant's zone is that
// domain and its desktop is on the zone's own name.
func platformDesktopHost(kernelDomain string) string {
	return gentianov1alpha1.PlatformTenantName + "." + kernelDomain
}

// directlyUnder reports a host that is the domain or exactly one label below
// it: the names the cluster's own certificate covers and its catch-all
// listener serves.
func directlyUnder(host, domain string) bool {
	if domain == "" {
		return false
	}
	if host == domain {
		return true
	}
	label, ok := strings.CutSuffix(host, "."+domain)
	return ok && label != "" && !strings.Contains(label, ".")
}

// listenerFor is the authenticated Gateway's listener a host of this zone is
// served on, which a route has to name (gateway_platform_reconciler.go).
//
// A host directly under the cluster's domain is on the catch-all listener,
// whose certificate names the domain and one label below it. That is the
// platform's desktop, platform.<kernel>, and every host of the user tenant of
// a single-tenancy cluster. Anything deeper is on the zone's own listener,
// with the zone's own wildcard certificate: admin.platform.<kernel>, and
// every host of a tenant with a domain of its own.
func (z edgeZone) listenerFor(host, kernelDomain string) string {
	if directlyUnder(host, kernelDomain) {
		return wildcardListenerName
	}
	return z.sectionName
}

// routableExposures are the entries of a profile this component routes on the
// authenticated Gateway, and the ones it refuses to.
//
// A gateway entry is behind the zone's session or it is not routed here. The
// policy that puts a session and the authorization question in front of a
// route is written for oidc entries only, so an entry with any other mode
// would be a route on the authenticated Gateway with nothing in front of it
// at all -- not the session, not even the bouncer. The schema refuses such an
// entry; this holds for a profile admitted before it did. What needs no
// session is a perimeter surface, enabled and published from the DMZ.
func routableExposures(comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile) (routable, refused []*gentianov1alpha1.ExposureSpec) {
	for i := range profile.Spec.Expose {
		e := &profile.Spec.Expose[i]
		if e.Surface != gentianov1alpha1.SurfaceGateway {
			continue // perimeter surfaces are enabled per tenant (§5.1)
		}
		// An entry that routes into another component is not this one's to
		// route: the named component already serves that host.
		if e.Backend.Component != "" && e.Backend.Component != comp.Name {
			continue
		}
		// A token entry has a route and a policy of its own, and only once
		// it is approved (token_entry.go). It is not one of these.
		if tokenEntryOf(comp, profile) == e {
			continue
		}
		if e.AuthMode != gentianov1alpha1.AuthModeOIDC {
			refused = append(refused, e)
			continue
		}
		routable = append(routable, e)
	}
	return routable, refused
}

func (r *ComponentReconciler) zoneOf(tenant *gentianov1alpha1.Tenant) edgeZone {
	names := zoneNamesOf(tenant, r.KernelDomain, r.TenancyMode, r.KernelRealm)
	section := tenantGatewayListenerName(tenant.Name)
	if servedByKernelEdge(names.domain, r.KernelDomain) {
		// The user tenant of a single-tenancy cluster: no listener of its
		// own, because *.<kernel> is the catch-all's.
		section = wildcardListenerName
	}
	if names.kernel {
		return edgeZone{
			zoneNames: names, realm: r.kernelRealm(), clientID: edgeKernelClientID,
			secretName: edgeKernelSecretName, cookie: edgeKernelAccessTokenCookie, idCookie: edgeKernelIDTokenCookie,
			sectionName: section,
		}
	}
	return edgeZone{
		zoneNames:   names,
		realm:       keycloakRealmName(tenant),
		clientID:    "gentian-edge-" + tenant.Name,
		secretName:  "edge-" + tenant.Name + "-oidc",
		cookie:      "gentian-" + tenant.Name + "-access",
		idCookie:    "gentian-" + tenant.Name + "-id",
		sectionName: section,
	}
}

func tenantAdoptsKernelRealm(tenant *gentianov1alpha1.Tenant, kernelRealm string) bool {
	return addresses.AdoptsKernelRealm(tenant, kernelRealm)
}

func (r *ComponentReconciler) kernelRealm() string {
	if r.KernelRealm == "" {
		return "kernel"
	}
	return r.KernelRealm
}

func (r *ComponentReconciler) zoneReady(ctx context.Context, zone edgeZone) (bool, error) {
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: zone.secretName, Namespace: servicesNamespace}, secret)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(secret.Data["client-secret"]) > 0, nil
}

// releaseName is deterministic per component and namespace: a Release is
// cluster-scoped, so it carries both.
func releaseName(comp *gentianov1alpha1.Component) string {
	return comp.Namespace + "-" + comp.Name
}

// keepVolumesName is the ConfigMap a component's release reads its keep
// rule from: every claim the chart renders is left in place by an uninstall
// (apprender renders it).
func keepVolumesName(comp *gentianov1alpha1.Component) string {
	return comp.Name + "-keep-volumes"
}

// deleteDirectRelease removes the Release this reconciler wrote for a
// component, and reports whether it is gone.
//
// A Release is cluster-scoped, so nothing deletes it with the component's
// namespace and it cannot be owned by a namespaced Component: left alone it
// outlived the component, and provider-helm kept the chart's workloads
// running in a tenant that had uninstalled them. A component rendered by a
// profile's own Composition has no Release of this name; its claim is owned
// by the component and takes its own Release with it.
//
// Workloads only. What the release leaves behind is decided by the keep rule
// it was rendered with, and nothing here touches a volume, a database or a
// secret.
func (r *ComponentReconciler) deleteDirectRelease(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string) (bool, error) {
	release := &unstructured.Unstructured{}
	release.SetGroupVersionKind(helmReleaseGVK)
	err := r.Get(ctx, types.NamespacedName{Name: releaseName(comp)}, release)
	if errors.IsNotFound(err) || apimeta.IsNoMatchError(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// Only the one this reconciler made for this component. The name is
	// deterministic, but a Release is not namespaced and a name is a weak
	// reason to delete one.
	labels := release.GetLabels()
	if labels[componentLabel] != comp.Name || labels[tenantLabel] != tenantName ||
		labels[managedByLabel] != managedByValue {
		return true, nil
	}
	if release.GetDeletionTimestamp().IsZero() {
		if err := r.Delete(ctx, release); err != nil && !errors.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

func releaseMessageOf(obj *unstructured.Unstructured) string {
	if msg := releaseFailureOf(obj); msg != "" {
		return msg
	}
	return "waiting for the release to be ready"
}

// releaseFailureOf is what the provider says is wrong with a release, or
// nothing when it has said nothing.
func releaseFailureOf(obj *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		m, _ := c.(map[string]interface{})
		if m["type"] == "Ready" || m["type"] == "Synced" {
			if msg, _ := m["message"].(string); msg != "" && m["status"] != "True" {
				return fmt.Sprintf("%s: %s", m["type"], msg) + releaseFailureOutlook(msg)
			}
		}
	}
	return ""
}

// releaseFailureOutlook says when a failure is one that usually ends by
// itself. A release reads its secret values from Secrets that External
// Secrets writes from the vault; on a first install the provider can try
// before they are there, and it tries again until they are. Said, because
// the bare message reads like an install that has broken.
func releaseFailureOutlook(msg string) string {
	if m := exceededQuota.FindStringSubmatch(msg); m != nil {
		return quotaWarning(m[1], m[2], m[3], m[4])
	}
	if strings.Contains(msg, "failed to get value from source") && strings.Contains(msg, "not found") {
		return secretsOutlook
	}
	return ""
}

const secretsOutlook = " (this usually resolves itself within a minute or two, once the app's secrets are written; " +
	"it is retried on its own)"

// withCredentialHint puts first, on a release that is not ready, the
// credentials the profile asks a person for that are not set: the release
// waits for them, and nothing writes them but that person (or the App
// Store, for what it was handed). The wait is then not one that ends by
// itself, so the outlook that says it does is taken out.
func (r *ComponentReconciler) withCredentialHint(ctx context.Context, comp *gentianov1alpha1.Component, tenant *gentianov1alpha1.Tenant, profile *gentianov1alpha1.ComponentProfile, msg string) string {
	awaited := credentialprobe.Text(credentialprobe.AwaitedSupplied(ctx, r.Client, tenant.Name, comp.Name, profile))
	if awaited == "" {
		return msg
	}
	return "The app " + awaited + ". " + strings.Replace(msg, secretsOutlook, "", 1)
}

// withWaiverHint puts first, on a release that is not ready, the pod-security
// waivers the profile asks for and the cluster's allowlist does not permit.
// Kyverno refuses those pods, and what reached the component was only the
// release timing out: "context deadline exceeded" after ten minutes, then a
// rollback, round after round, with nothing naming the allowlist.
func (r *ComponentReconciler) withWaiverHint(ctx context.Context, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile, msg string) string {
	asks := security.WaiverRequests(profile.Privileges())
	if len(asks) == 0 {
		return msg
	}
	allowed, err := security.LoadAllowedMacWaivers(ctx, r.Client)
	if err != nil {
		return msg
	}
	permitted := security.ApprovedMacWaivers(comp.Spec.ProfileRef.Name, asks, allowed)
	var missing []string
	for _, ask := range asks {
		if !security.IsWaiverApproved(permitted, ask.Policy, ask.Scope) {
			missing = append(missing, ask.Policy+" for "+ask.Scope)
		}
	}
	if len(missing) == 0 {
		return msg
	}
	hint := fmt.Sprintf("waiting for the cluster to allow %s (Platform security in the kernel Admin Console; "+
		"changing it needs break-glass): its pods are refused until then", strings.Join(missing, ", "))
	if msg == "" {
		return hint
	}
	return hint + "; " + msg
}

// exceededQuota is Kubernetes refusing an object for the tenant's quota:
// "exceeded quota: tenant-quota, requested: requests.storage=20Gi, used:
// requests.storage=37Gi, limited: requests.storage=50Gi". The first resource
// of each list is the one named.
var exceededQuota = regexp.MustCompile(`exceeded quota: [^,]+, requested: ([a-z.]+)=([^,]+), used: [a-z.]+=([^,]+), limited: [a-z.]+=([^,\s"]+)`)

// quotaWarning says, for a release the tenant's quota refused, what is
// missing and what to do. It does not resolve itself: the provider retries
// and keeps being refused until the tenant has room.
func quotaWarning(resource, requested, used, limit string) string {
	what := map[string]string{
		"requests.storage": "storage",
		"requests.cpu":     "CPU", "limits.cpu": "CPU",
		"requests.memory": "memory", "limits.memory": "memory",
	}[resource]
	if what == "" {
		what = resource
	}
	return fmt.Sprintf(" (warning: the tenant's plan has no room for this app: it asks for %s more %s, "+
		"and %s of the plan's %s are in use. Move the tenant to a larger plan or remove an app; "+
		"the install goes on by itself once there is room)", requested, what, used, limit)
}

// componentLabels are the labels of everything written for a component, by
// the name of the tenant it belongs to (componentTenant).
func componentLabels(comp *gentianov1alpha1.Component, tenantName string) map[string]string {
	return map[string]string{
		managedByLabel: managedByValue,
		componentLabel: comp.Name,
		tenantLabel:    tenantName,
	}
}

// componentTenant is the name of the tenant a component belongs to: the
// Tenant's whose workloads run in the component's namespace. A component
// whose Tenant is gone ahead of it is taken to be in the namespace a tenant
// that names none of its own is given.
func componentTenant(tenant *gentianov1alpha1.Tenant, namespace string) string {
	if tenant != nil {
		return tenant.Name
	}
	return strings.TrimPrefix(namespace, "tenant-")
}

// ensureExposureRoute keeps one gateway exposure's route.
//
// The entry a sign-in sidecar stands on carries its rules as well: the login
// path, and the paths that lead to it. They are rules of this route and of
// no other, so the session and the question of the route are theirs too.
//
// visitors are the desktops of the tenants whose people sign in to this one
// (signInDesktops), which may frame the component too.
//
// guests are the redirects without a session that leave from this entry: the
// route serves their paths to a request that carries a session cookie.
func (r *ComponentReconciler) ensureExposureRoute(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, profile *gentianov1alpha1.ComponentProfile, zone edgeZone, e *gentianov1alpha1.ExposureSpec, authz routeAuthz, signIn *signInSidecar, guests []guestRedirect, held bool, visitors []string) (string, error) {
	host := exposureHost(zone, comp, e)
	routeName := comp.Name + "-" + e.Name
	framers := componentFramers(zone, comp, profile, host, visitors)
	route := buildExposureRoute(comp, tenantName, routeName, host, zone, e, authz, r.KernelDomain, framers)
	if signIn != nil && signIn.exposure.Name == e.Name {
		route.Spec.Rules = append(signInRouteRules(comp.Namespace, signIn, frameAncestorsFilters(framers)...), route.Spec.Rules...)
	}
	if len(guests) > 0 && e.AuthMode == gentianov1alpha1.AuthModeOIDC {
		route.Spec.Rules = append(guestSessionRules(e, comp.Namespace, zone, guests, frameAncestorsFilters(framers)...), route.Spec.Rules...)
	}
	if err := controllerutil.SetControllerReference(comp, route, r.Scheme); err != nil {
		return "", err
	}
	if err := withRestoreHold(ctx, r.Client, held, route); err != nil {
		return "", err
	}
	return routeName, ensureHTTPRouteResource(ctx, r.Client, route)
}

// ensureZonePolicy keeps the component's one SecurityPolicy: the zone's
// session and the bouncer, over every oidc route the component has.
func (r *ComponentReconciler) ensureZonePolicy(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, zone edgeZone, routes []string, authz routeAuthz) error {
	spec := zoneSecurityPolicySpec(r.KernelDomain, zone, routes[0], authz, servicesNamespace, r.bouncerService())
	targets := make([]interface{}, 0, len(routes))
	for _, name := range routes {
		targets = append(targets, map[string]interface{}{"group": gatewayv1.GroupName, "kind": "HTTPRoute", "name": name})
	}
	spec["targetRefs"] = targets
	policy := &unstructured.Unstructured{}
	policy.SetGroupVersionKind(securityPolicyGVK)
	policy.SetName("sp-" + comp.Name)
	policy.SetNamespace(comp.Namespace)
	policy.SetLabels(componentLabels(comp, tenantName))
	if err := unstructured.SetNestedField(policy.Object, spec, "spec"); err != nil {
		return err
	}
	if err := controllerutil.SetControllerReference(comp, policy, r.Scheme); err != nil {
		return err
	}
	// One policy per component: any other policy of this component's is a
	// session of its own, and goes.
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: securityPolicyGVK.Group, Version: securityPolicyGVK.Version, Kind: "SecurityPolicyList"})
	if err := r.List(ctx, list, client.InNamespace(comp.Namespace), client.MatchingLabels{componentLabel: comp.Name, managedByLabel: managedByValue}); err != nil {
		return err
	}
	for i := range list.Items {
		// The token entry's policy carries no session and is not this one's
		// to remove (token_entry.go).
		if name := list.Items[i].GetName(); name == policy.GetName() || name == tokenEntryPolicyName(comp.Name) {
			continue
		}
		if err := r.Delete(ctx, &list.Items[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return ensureSpec(ctx, r.Client, policy)
}

// ConditionClientAuthorization is the Component condition that says whether
// the entries whose profile declares the Authorization header the app's own
// (clientAuthorization: app) have been approved. Absent on a component that
// declares none.
const ConditionClientAuthorization = "ClientAuthorization"

// approvedClientAuthorization are the routable entries on which the
// Authorization header is left to the app, by name: the profile declares it
// and an approval of that kind, not expired, is on the Component. It also
// writes the condition that says so (in memory: the caller's status update
// carries it).
//
// A component with an entry that forwards the edge's token, or that asks for
// a token exchanged for the app, keeps none. The
// schema refuses a profile that declares both; this is the same rule where
// the header is decided, so the edge's token and an app's own header are
// never the same header on one policy whatever was admitted.
func approvedClientAuthorization(
	comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile,
	routable []*gentianov1alpha1.ExposureSpec, now time.Time,
) map[string]bool {
	var declared, waiting []string
	kept := map[string]bool{}
	forwards := false
	for _, e := range routable {
		// Either way the platform puts a token of its own choosing in the
		// header: the session's, or one exchanged for the app.
		forwards = forwards || e.ForwardToken || e.ExchangeToken
	}
	for _, e := range routable {
		if e.RequestKind() != gentianov1alpha1.ExposureKindSignInAppAuthorization {
			continue
		}
		declared = append(declared, e.Name)
		approved := false
		for i := range comp.Spec.Exposures {
			on := &comp.Spec.Exposures[i]
			if on.ExposureName != e.Name || !e.ApprovedAs(on.Kind) {
				continue
			}
			if on.ExpiresAt != nil && !now.Before(on.ExpiresAt.Time) {
				continue
			}
			approved = true
		}
		if approved && !forwards {
			kept[e.Name] = true
		} else {
			waiting = append(waiting, e.Name)
		}
	}
	if len(declared) == 0 {
		apimeta.RemoveStatusCondition(&comp.Status.Conditions, ConditionClientAuthorization)
		return nil
	}
	sort.Strings(waiting)
	cond := metav1.Condition{
		Type: ConditionClientAuthorization, Status: metav1.ConditionTrue, Reason: "Approved",
		Message: fmt.Sprintf(
			"the Authorization header is left to the app on %s: approved by the tenant's perimeter approver. Sign-in and the right to use the app are still required",
			strings.Join(declared, ", ")),
		ObservedGeneration: comp.Generation,
	}
	switch {
	case forwards:
		cond.Status, cond.Reason = metav1.ConditionFalse, "ForwardsThePlatformToken"
		cond.Message = fmt.Sprintf(
			"%s of profile %s asks to keep the app's own Authorization header, and an entry of the profile has the platform put a token of its own in that header (forwardToken or exchangeToken). One header cannot be both: the app's own is removed as on any entry behind sign-in",
			strings.Join(declared, ", "), profile.Name)
	case len(waiting) > 0:
		cond.Status, cond.Reason = metav1.ConditionFalse, "AwaitingApproval"
		cond.Message = fmt.Sprintf(
			"%s of profile %s asks to keep the app's own Authorization header, and the tenant's perimeter approver has not approved that (or the approval has expired). "+
				"Until then the entry is served like any other behind sign-in and the header is removed before the app, so calls the app's own pages make with a token of the app's will be refused by the app. "+
				"The request is listed with the tenant's public addresses (kubectl gentian exposures requests)",
			strings.Join(waiting, ", "), profile.Name)
	}
	apimeta.SetStatusCondition(&comp.Status.Conditions, cond)
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// exposureHost is where one entry of a component answers in its zone.
func exposureHost(zone edgeZone, comp *gentianov1alpha1.Component, e *gentianov1alpha1.ExposureSpec) string {
	return exposureHostIn(zone.zoneNames, comp.Name, e)
}

// exposureHostIn is where an entry answers: a label under the zone's domain,
// the entry's own or the component's name, with the two exceptions
// addresses.Host states -- the platform's desktop, on its zone's own domain,
// and an apex entry, on the cluster's bare domain where the zone has it and
// nowhere otherwise.
func exposureHostIn(zone zoneNames, component string, e *gentianov1alpha1.ExposureSpec) string {
	return addresses.Host(zone.shared(), component, e)
}

// exposureAuthz is the L2 question a component's routes ask (networking.md
// §3): whoever may enter the tenant, for what the tenant itself is entered
// through; whoever may use the app, for an app.
//
// Which it is follows from what the profile says about itself, not from its
// name. A component that is the launcher (launch: none) or whose tile is held
// on the tenant -- the desktop, the consoles -- is part of the tenant, and
// entering the tenant is what reaches it. Everything else is an app, and the
// route asks the same relation on the same object its tile does
// (app:<tenant>/<profile>, can_use), so the route cannot be more open than
// the tile: knowing an app's hostname is not a way in.
//
// A tile held on the cluster is asked on the cluster by its route too: such
// a component is for the people who hold that relation on the cluster (the
// operations console's can_configure), wherever it runs, so the route asks
// exactly what the tile asks and nobody else gets past the edge.
//
// One tenant-held tile is not entered by entering the tenant. A component
// whose tile asks can_install_app -- the App Store app -- is for the people
// who may install apps in the tenant and for nobody else, so its route asks
// what its tile asks: a member who knows the host is refused at the edge, not
// by the component's own courtesy. It is the one relation besides can_enter a
// tenant-held route asks; every other tenant-held tile (the consoles'
// can_administer) still shows to fewer people than its route admits, as
// before.
func exposureAuthz(tenant *gentianov1alpha1.Tenant, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile, cluster string, forwardToken bool) routeAuthz {
	if relation := clusterTileRelation(profile); relation != "" {
		return routeAuthz{relation: relation, object: "cluster:" + cluster, forwardToken: forwardToken}
	}
	if tenantScoped(profile) {
		relation := "can_enter"
		if tenantTileAsks(profile, relationInstallApp) {
			relation = relationInstallApp
		}
		return routeAuthz{relation: relation, object: "tenant:" + tenant.Name, forwardToken: forwardToken}
	}
	return routeAuthz{relation: "can_use", object: "app:" + tenant.Name + "/" + comp.Spec.ProfileRef.Name, forwardToken: forwardToken}
}

// tenantScoped reports whether a profile is part of the tenant itself rather
// than an app inside it.
func tenantScoped(profile *gentianov1alpha1.ComponentProfile) bool {
	if profile.Spec.Launch == gentianov1alpha1.ComponentLaunchNone {
		return true
	}
	for i := range profile.Spec.Expose {
		if t := profile.Spec.Expose[i].Tile; t != nil && t.Object == gentianov1alpha1.TileObjectTenant {
			return true
		}
	}
	return false
}

// clusterTileRelation is the relation a profile's tile asks on the cluster,
// or "" when none of its tiles is held there. A profile whose tiles disagree
// on it is held to the first: the admission of profiles is where two
// questions on one host would be refused, not here.
func clusterTileRelation(profile *gentianov1alpha1.ComponentProfile) string {
	for i := range profile.Spec.Expose {
		if t := profile.Spec.Expose[i].Tile; t != nil && t.Object == gentianov1alpha1.TileObjectCluster {
			return t.Relation
		}
	}
	return ""
}

// relationInstallApp is tenant#can_install_app: who may install apps in a
// tenant (authz/model/v1/model.fga).
const relationInstallApp = "can_install_app"

// tenantTileAsks reports whether a profile carries a tile held on the tenant
// that asks the given relation.
func tenantTileAsks(profile *gentianov1alpha1.ComponentProfile, relation string) bool {
	for i := range profile.Spec.Expose {
		t := profile.Spec.Expose[i].Tile
		if t != nil && t.Object == gentianov1alpha1.TileObjectTenant && t.Relation == relation {
			return true
		}
	}
	return false
}

// zoneDesktopHost is where a zone's desktop answers: the zone's own domain
// for the platform tenant, desktop.<domain> for every other.
func zoneDesktopHost(zone zoneNames) string {
	if zone.domain == "" {
		return ""
	}
	if zone.kernel {
		return zone.domain
	}
	return desktopHost(zone.domain)
}

// componentFramers are the hosts that may put one of a component's pages in a
// frame, besides the page's own: the desktop of the tenant the component
// belongs to, which opens it in a window, the desktops of the tenants whose
// people sign in to that tenant (visitors, from signInDesktops), whose tiles
// open it in a window there, and the component's own other hosts, because a
// component may be several programs that embed one another (a file store and
// the document editor it opens).
//
// Named, each of them, and never as a wildcard over the zone's domain. The
// user tenant of a single-tenancy cluster is under the cluster's own domain,
// beside the platform's desktop and the kernel's consoles, so a wildcard
// there would name those too.
//
// The platform's desktop is not among a tenant's framers. It used to be, on
// the argument that its tiles open a tenant's apps; platform administrators
// do not open tenants' apps, and a desktop that may frame every tenant's
// every page is a place from which all of them can be overlaid. The platform
// tenant's own components are framed by the platform's desktop for the same
// reason any tenant's are framed by its own: it is their zone's desktop.
func componentFramers(zone edgeZone, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile, host string, visitors []string) []string {
	seen := map[string]bool{"": true, host: true}
	var framers []string
	add := func(h string) {
		if !seen[h] {
			seen[h] = true
			framers = append(framers, h)
		}
	}
	add(zoneDesktopHost(zone.zoneNames))
	for _, h := range visitors {
		add(h)
	}
	for _, h := range componentOwnHosts(zone.zoneNames, comp, profile) {
		add(h)
	}
	return framers
}

// componentOwnHosts is every host a component answers on through the
// gateway, sorted: its profile's gateway entries that are its own.
func componentOwnHosts(zone zoneNames, comp *gentianov1alpha1.Component, profile *gentianov1alpha1.ComponentProfile) []string {
	var own []string
	if profile == nil {
		return nil
	}
	for i := range profile.Spec.Expose {
		e := &profile.Spec.Expose[i]
		if e.Surface != gentianov1alpha1.SurfaceGateway {
			continue
		}
		if e.Backend.Component != "" && e.Backend.Component != comp.Name {
			continue
		}
		own = append(own, exposureHostIn(zone, comp.Name, e))
	}
	sort.Strings(own)
	return own
}

// buildExposureRoute is one exposure as an HTTPRoute on the zone's Gateway.
//
// Every rule carries a frame policy: the component may be embedded by the
// hosts in framers -- its tenant's desktop, the desktops of the tenants
// signing in to it, and its own other hosts (componentFramers) -- and by
// nothing else. Without one a component is
// embeddable by any origin, which is the clickjacking exposure the kernel
// routes closed, and the desktop opens components in frames, so the policy
// has to admit exactly that and no more. It is not the component's to choose:
// a component that answered X-Frame-Options: DENY would silently break its
// own tile.
// tokenEntryMetadataPath is where an entry that takes a token publishes its
// protected resource metadata (RFC 9728 §3).
const tokenEntryMetadataPath = "/.well-known/oauth-protected-resource"

// tokenEntryAudience is what a token for the entry on a host names as its
// audience: the entry's address, without a path.
func tokenEntryAudience(host string) string { return "https://" + host }

func buildExposureRoute(comp *gentianov1alpha1.Component, tenantName, name, host string, zone edgeZone, e *gentianov1alpha1.ExposureSpec, authz routeAuthz, kernelDomain string, framers []string) *gatewayv1.HTTPRoute {
	parent := gatewayParentRef(AuthenticatedGatewayName)
	ns := gatewayv1.Namespace(servicesNamespace)
	parent.Namespace = &ns
	section := gatewayv1.SectionName(zone.listenerFor(host, kernelDomain))
	parent.SectionName = &section
	paths := e.Paths
	if len(paths) == 0 {
		paths = []string{"/"}
	}
	var rules []gatewayv1.HTTPRouteRule
	wholeHost := false
	frame := frameAncestorsFilters(framers)
	for _, p := range paths {
		rules = append(rules, kernelBackendRulePrefixNS(e.Backend.Service, comp.Namespace, e.Backend.Port, p, frame...))
		wholeHost = wholeHost || p == "/"
	}
	// A route behind a session must carry the path the code flow lands on.
	if e.AuthMode == gentianov1alpha1.AuthModeOIDC && !wholeHost {
		rules = append(rules, kernelBackendRulePrefixNS(e.Backend.Service, comp.Namespace, e.Backend.Port, edgeOAuth2Prefix, frame...))
	}
	labels := componentLabels(comp, tenantName)
	labels[bouncerRouteLabel] = "true"
	mode := string(e.AuthMode)
	if e.AuthMode == gentianov1alpha1.AuthModeJWT || e.AuthMode == gentianov1alpha1.AuthModeBearer {
		mode = "bearer"
	}
	annotations := map[string]string{
		bouncerRelationAnnotation: authz.relation,
		bouncerObjectAnnotation:   authz.object,
		bouncerForwardAnnotation:  fmt.Sprint(authz.forwardToken),
		bouncerAuthModeAnnotation: mode,
	}
	// A token is held against the entry's own address and the zone's realm:
	// one made out to anything else, or issued by another tenant's realm, is
	// refused. Only this reconciler knows both.
	if mode == "bearer" {
		annotations[bouncerForwardAnnotation] = "false"
		annotations[bouncerTokenAudienceAnnotation] = tokenEntryAudience(host)
		annotations[bouncerTokenRealmAnnotation] = zone.realm
		annotations[bouncerResourceMetadataAnnotation] = tokenEntryAudience(host) + tokenEntryMetadataPath
	}
	if e.ExchangeToken && e.AuthMode == gentianov1alpha1.AuthModeOIDC && !authz.forwardToken && !authz.sessionByIDToken() {
		annotations[bouncerExchangeScopeAnnotation] = AppTokenScope(comp.Spec.ProfileRef.Name)
	}
	// denyPaths is not a route rule. A gateway route matches by prefix, so
	// the denied path is already inside the rule that serves the host, and
	// the more specific rule that would shadow it still needs a backend to
	// send the request to. It is refused at L2 instead, which is the one
	// place that sees every request to this host.
	if len(e.DenyPaths) > 0 {
		annotations[bouncerDenyPathsAnnotation] = strings.Join(e.DenyPaths, ",")
	}
	// The session's cookies are the zone's, and only this reconciler knows
	// the zone. A bearer route has no session and names none.
	if cookies := zone.sessionCookies(); mode == "oidc" && len(cookies) > 0 {
		annotations[bouncerSessionCookiesAnnotation] = strings.Join(cookies, ",")
	}
	// Whose ID token proves the session, where the component's policy hands
	// that over and leaves the Authorization header as it came; and whether
	// this route's header is the app's to keep.
	//
	// Both are written on every route, empty where they do not hold. A
	// route that exists is only given the annotations asked for here and
	// keeps the rest, so one left unmentioned after an approval was
	// withdrawn would go on saying the header is the app's.
	annotations[bouncerIDTokenAudienceAnnotation] = ""
	annotations[bouncerClientAuthorizationAnnotation] = ""
	if mode == "oidc" && authz.sessionByIDToken() {
		annotations[bouncerIDTokenAudienceAnnotation] = zone.clientID
		if authz.keepClientToken {
			annotations[bouncerClientAuthorizationAnnotation] = bouncerClientAuthorizationApp
		}
	}
	return &gatewayv1.HTTPRoute{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   comp.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: gatewayv1.HTTPRouteSpec{
			CommonRouteSpec: gatewayv1.CommonRouteSpec{ParentRefs: []gatewayv1.ParentReference{parent}},
			Hostnames:       []gatewayv1.Hostname{gatewayv1.Hostname(host)},
			Rules:           rules,
		},
	}
}

// zoneGrantName is the ReferenceGrant in the edge namespace that lets a
// component namespace's SecurityPolicies name the bouncer's Service. Its
// twin in the identity namespace (zoneProviderGrantName) lets them name the
// identity provider's.
func zoneGrantName(namespace string) string { return "allow-zone-policy-" + namespace }

func (r *ComponentReconciler) ensureZoneGrant(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string) error {
	spec := map[string]interface{}{
		"from": []interface{}{
			map[string]interface{}{"group": "gateway.envoyproxy.io", "kind": "SecurityPolicy", "namespace": comp.Namespace},
		},
		// The bouncer's Service only: the zone's client secret is copied beside
		// the policy, because Envoy Gateway reads it from no other namespace.
		"to": []interface{}{
			map[string]interface{}{"group": "", "kind": "Service"},
		},
	}
	labels := map[string]string{
		managedByLabel: managedByValue,
		tenantLabel:    tenantName,
	}
	desired := buildReferenceGrantObject(servicesNamespace, zoneGrantName(comp.Namespace), spec, labels)
	if err := ensureSpec(ctx, r.Client, desired); err != nil {
		return err
	}
	// And the identity provider's Service, which the policy's provider names
	// as the backend the proxies redeem a code at (zoneProvider).
	provider := buildReferenceGrantObject(identityNamespace, zoneProviderGrantName(comp.Namespace),
		zoneProviderGrantSpec(comp.Namespace), labels)
	return ensureSpec(ctx, r.Client, provider)
}

// ensureZoneSecret keeps a copy of the zone's edge client secret in the
// component's namespace, under the same name the policy uses. The zone is
// the tenant's own (the kernel's for the platform tenant), so its secret in
// the tenant's namespace crosses no trust boundary.
func (r *ComponentReconciler) ensureZoneSecret(ctx context.Context, comp *gentianov1alpha1.Component, tenantName string, zone edgeZone) error {
	source := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: zone.secretName, Namespace: servicesNamespace}, source); err != nil {
		return err
	}
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      zone.secretName,
			Namespace: comp.Namespace,
			Labels: map[string]string{
				managedByLabel: managedByValue,
				tenantLabel:    tenantName,
			},
		},
		Type: source.Type,
		Data: source.Data,
	}
	return ensureObject(ctx, r.Client, desired, func(existing *corev1.Secret) bool {
		if equality.Semantic.DeepEqual(existing.Data, desired.Data) && equality.Semantic.DeepEqual(existing.Labels, desired.Labels) {
			return false
		}
		existing.Data, existing.Labels = desired.Data, desired.Labels
		return true
	})
}

func (r *ComponentReconciler) deleteZoneGrant(ctx context.Context, comp *gentianov1alpha1.Component) error {
	// The grant is per namespace; another component in it may still need it.
	list := &gentianov1alpha1.ComponentList{}
	if err := r.List(ctx, list, client.InNamespace(comp.Namespace)); err != nil {
		return err
	}
	for i := range list.Items {
		if list.Items[i].Name != comp.Name && list.Items[i].DeletionTimestamp.IsZero() {
			return nil
		}
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(referenceGrantGVK)
	obj.SetName(zoneGrantName(comp.Namespace))
	obj.SetNamespace(servicesNamespace)
	if err := client.IgnoreNotFound(r.Delete(ctx, obj)); err != nil {
		return err
	}
	provider := &unstructured.Unstructured{}
	provider.SetGroupVersionKind(referenceGrantGVK)
	provider.SetName(zoneProviderGrantName(comp.Namespace))
	provider.SetNamespace(identityNamespace)
	return client.IgnoreNotFound(r.Delete(ctx, provider))
}

func (r *ComponentReconciler) bouncerService() string {
	if r.BouncerService == "" {
		return "gentian-os-bouncer"
	}
	return r.BouncerService
}

func (r *ComponentReconciler) directorURL() string {
	if r.DirectorURL != "" {
		return r.DirectorURL
	}
	return fmt.Sprintf("http://gentian-os-director.%s.svc.cluster.local:8080", layout.Namespace(layout.Control))
}

// usherURL is where the usher answers inside the cluster: the Service the
// operator's chart puts in the control namespace (templates/usher.yaml),
// beside the director's.
func (r *ComponentReconciler) usherURL() string {
	if r.UsherURL != "" {
		return r.UsherURL
	}
	return fmt.Sprintf("http://gentian-os-usher.%s.svc.cluster.local:8080", layout.Namespace(layout.Control))
}

// dispatcherURL is where the dispatcher answers inside the cluster: the
// Service the operator's chart puts in the control namespace
// (templates/dispatcher.yaml).
func (r *ComponentReconciler) dispatcherURL() string {
	if r.DispatcherURL != "" {
		return r.DispatcherURL
	}
	return fmt.Sprintf("http://gentian-os-dispatcher.%s.svc.cluster.local:%d", layout.Namespace(layout.Control), dispatcher.Port)
}

// custodianPort is charts/gentian-os/values.yaml's
// custodian.port. Named rather than repeated, because a component
// told the wrong port fails at the first credential write with a connection
// refused that names nothing.
const custodianPort = 9444

// custodianURL is where a component relays a person's credential
// writes. In the control namespace beside the director, and for the same
// reason: it holds the OpenBao connection and no authority of its own.
func (r *ComponentReconciler) custodianURL() string {
	if r.CustodianURL != "" {
		return r.CustodianURL
	}
	return fmt.Sprintf("http://gentian-os-custodian.%s.svc.cluster.local:%d",
		layout.Namespace(layout.Control), custodianPort)
}

// registrarPort is charts/gentian-os/values.yaml's registrar.port, named
// for the reason custodianPort is.
const registrarPort = 9445

// registrarURL is where a component relays the managing of people. In the
// control namespace beside the director and the custodian.
func (r *ComponentReconciler) registrarURL() string {
	if r.RegistrarURL != "" {
		return r.RegistrarURL
	}
	return fmt.Sprintf("http://gentian-os-registrar.%s.svc.cluster.local:%d",
		layout.Namespace(layout.Control), registrarPort)
}

func mergeValues(dst, src map[string]interface{}) {
	for k, v := range src {
		if sub, ok := v.(map[string]interface{}); ok {
			if cur, ok := dst[k].(map[string]interface{}); ok {
				mergeValues(cur, sub)
				continue
			}
		}
		dst[k] = v
	}
}

// SetupWithManager registers the controller. A Release, a route or a policy
// changing under a component re-runs it; so does the zone's secret arriving.
func (r *ComponentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	release := &unstructured.Unstructured{}
	release.SetGroupVersionKind(helmReleaseGVK)
	b := ctrl.NewControllerManagedBy(mgr).
		Named("component").
		For(&gentianov1alpha1.Component{}).
		Owns(&gatewayv1.HTTPRoute{}).
		Watches(release, componentOfRelease()).
		Watches(&gentianov1alpha1.ComponentProfile{}, componentsOfProfile(mgr.GetClient())).
		Watches(&gentianov1alpha1.Component{}, bridgesOfApp(mgr.GetClient())).
		Watches(&gentianov1alpha1.Component{}, liaisonOfBridge(mgr.GetClient())).
		// A binding granted or withdrawn changes the home's scope its
		// consumer is told (component_home_scope.go).
		Watches(&gentianov1alpha1.IntegrationBinding{}, componentOfBinding(),
			builder.WithPredicates(homeScopeChanged())).
		// And the home's address a bridge to that consumer is told
		// (agent_bridge_app_homes.go).
		Watches(&gentianov1alpha1.IntegrationBinding{}, bridgesOfBinding(mgr.GetClient()),
			builder.WithPredicates(homeScopeChanged())).
		Watches(&corev1.Secret{}, componentsOfZoneSecret(mgr.GetClient())).
		Watches(&corev1.Secret{}, componentsOfModelCredentials()).
		Watches(&corev1.Secret{}, componentsOfBrandReader()).
		// A partner app's Secret arriving or changing rolls its pods
		// (partner_rollout.go).
		Watches(&corev1.Secret{}, componentsOfPartnersSecret(mgr.GetClient())).
		// A restore holding an app back, or ending, is the edge's business
		// at once: the hold is read from the restore (restore_hold.go).
		Watches(&gentianov1alpha1.TenantRestore{}, componentsOfRestore(mgr.GetClient()),
			builder.WithPredicates(restoreHoldChanged())).
		// A tenant put to sleep or woken: every component of it holds its
		// routes, or gives them back (hibernation.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsOfSleepingTenant(mgr.GetClient()),
			builder.WithPredicates(sleepChanged())).
		// Who holds the cluster's main address turns on the user tenant: what
		// it published and whether it is Ready. The components on that
		// address -- the website's, and the platform's page, which steps back
		// for it -- are another object's and are told here.
		Watches(&gentianov1alpha1.Tenant{}, componentsOnTheMainAddress(mgr.GetClient()),
			builder.WithPredicates(mainAddressChanged())).
		// A tenant's country and organization, which a profile naming countryKey,
		// organizationKey or timeZoneKey is told
		// (tenant_country.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsToldTheCountry(mgr.GetClient()),
			builder.WithPredicates(countryChanged())).
		// A tenant's size, and the cluster's default for tenants that name
		// none, which every component is rendered at (tenant_size_watch.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsOfResizedTenant(mgr.GetClient()),
			builder.WithPredicates(sizeChanged())).
		// A way of a bridge to the home approved or withdrawn, or another
		// home named: what such a bridge is told, and what the liaison is
		// told of it (liaison_consumers.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsOfHomeWays(mgr.GetClient()),
			builder.WithPredicates(homeWaysChanged())).
		Watches(&corev1.ConfigMap{}, componentsFollowingTheDefaultSize(mgr.GetClient()),
			builder.WithPredicates(defaultSizeChanged())).
		// Which desktops may frame a tenant's apps turns on the sign-ins the
		// tenant takes part in, declared on both tenants (signin_framers.go).
		// The tenants that name a component as one that gives their positions
		// put the registrar's address into its key Secret (position_givers.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsNamedAsPositionGivers(mgr.GetClient()),
			builder.WithPredicates(positionGiversChanged())).
		Watches(&gentianov1alpha1.Tenant{}, componentsFramedBySignIn(mgr.GetClient()),
			builder.WithPredicates(signInFramersChanged(r.KernelDomain, r.TenancyMode, r.KernelRealm))).
		// The domains a tenant trusts for itself answer its apps' egress
		// (component_preapproved_egress.go).
		Watches(&gentianov1alpha1.Tenant{}, componentsOfTenantAskingForEgress(mgr.GetClient()),
			builder.WithPredicates(trustedDomainsChanged())).
		// The edge's public address, which a component granted the internet
		// reaches from inside through the edge's pods (own_public_address.go).
		Watches(&corev1.Service{}, componentsAskingForEgress(mgr.GetClient()),
			builder.WithPredicates(edgeAddressChanged())).
		// The hosts the cluster serves itself, which leave the gateway for
		// outgoing connections (own_served_hosts.go).
		Watches(&gatewayv1.HTTPRoute{}, componentsAskingForEgressOnServedHosts(mgr.GetClient()),
			builder.WithPredicates(servedHostsChanged())).
		// The hosts of the tenant's token entries, which its apps that sign
		// people in are given inside the cluster (token_entry_hosts.go).
		Watches(&gatewayv1.HTTPRoute{}, componentsReachingTokenEntries(mgr.GetClient()),
			builder.WithPredicates(tokenEntryHostsChanged())).
		// The cluster's DNS, which a perimeter proxy may ask
		// (ensurePerimeterPolicies).
		Watches(&corev1.Service{}, componentsWithPerimeter(mgr.GetClient()),
			builder.WithPredicates(clusterDNSChanged()))
	// The catalogs whose egress the cluster answers are the policy's: a change
	// there is a change to what each asking component may do.
	b = b.Watches(&gentianov1alpha1.PlatformSecurityPolicy{}, componentsAskingForEgressPrivileges(mgr.GetClient()))
	if len(r.clusterRoleSet()) > 0 {
		// What the cluster permits is another object's: a role it stops
		// permitting is unbound when the policy changes, not when something
		// else next wakes the component.
		b = b.Watches(&gentianov1alpha1.PlatformSecurityPolicy{}, componentsAskingForClusterRoles(mgr.GetClient()))
	}
	if r.WatchClusterClaim {
		b = b.Watches(clusterClaimObject(), componentsToldTheStore(mgr.GetClient()),
			builder.WithPredicates(storeAddressChanged()))
		// The verdict also turns on every tenant's domain (store_offer.go).
		b = b.Watches(&gentianov1alpha1.Tenant{}, componentsToldTheStore(mgr.GetClient()),
			builder.WithPredicates(tenantDomainChanged(r.clusterNames())))
	}
	return b.Complete(r.guarded())
}

// AppTokenScope is the client scope of a tenant's realm that names one app
// as a token's audience. The bouncer asks for it when it exchanges a
// session's token for that app's (exposure exchangeToken), and the realm
// holds one per app that asked.
func AppTokenScope(profile string) string { return "app-" + profile }

// profileFromBuild reads the profile of one build from the ProfileBuild the
// director wrote for it, for an instance pinned to a build that is not the
// profile's current one. found is false when the cluster holds no such
// build, and the caller's refusal stands. With one, the profile returned is
// the build's, and refusal is what holds it: the build not being what it
// says it is, or a companion of its bundle not being on the cluster as the
// bundle says -- companions are one object per name, like the profile, so a
// build whose companions differ from the current build's is held until the
// tenant moves.
func (r *ComponentReconciler) profileFromBuild(
	ctx context.Context, name, digest string,
) (profile *gentianov1alpha1.ComponentProfile, refusal *profilebundle.Refusal, found bool, err error) {
	build := &gentianov1alpha1.ProfileBuild{}
	if err := r.Get(ctx, types.NamespacedName{Name: profilebundle.BuildName(name, digest)}, build); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	if build.Spec.Profile != name || build.Spec.Digest != digest {
		return nil, &profilebundle.Refusal{Reason: profilebundle.ReasonMismatch, Message: fmt.Sprintf(
			"ProfileBuild %s is a build of %s at %s, not of %s at %s",
			build.Name, build.Spec.Profile, profilebundle.Short(build.Spec.Digest), name, profilebundle.Short(digest))}, true, nil
	}
	fromBuild, _, refused := profilebundle.FromBuild(build)
	if refused != nil {
		return nil, refused, true, nil
	}
	// The build's profile carries its bundle as the profile on the cluster
	// would, so its companions are checked the same way.
	refused, err = profilebundle.VerifyCompanions(ctx, r.Client, catalogueNamespace(), fromBuild)
	if err != nil {
		return nil, nil, true, err
	}
	return fromBuild, refused, true, nil
}
