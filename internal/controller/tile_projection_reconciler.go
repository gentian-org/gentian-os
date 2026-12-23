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
	"net/url"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/tilecatalogue"
)

// The tile catalogue is cluster state, so the operator projects it.
//
// It used to be a list compiled into the director: three kernel UIs in a YAML
// file embedded in the binary, each with the hostname it answers on and the
// relations that open it. Every one of those facts is already here. This
// operator writes the HTTPRoute that makes headlamp.<kernel> answer, and it
// reads the ComponentProfile of every installed app. A second copy in the
// director could only drift from the first, and while it existed an installed
// app could not appear on the portal without a director release.
//
// So the catalog is projected from what is actually routed, and the usher
// is left with the question it exists to answer: which of these may this
// caller open. A tile whose route does not exist is not in the catalog,
// which means a console the cluster does not serve yet cannot be advertised as
// a broken link.
//
// The projection is one ConfigMap in the control namespace, beside the
// usher, and it is declarative like the rest: an app uninstalled loses its
// tile because the projection is rebuilt, not because anything remembers to
// delete it.

const (
	// tileProjectionRequeue is the floor under which the catalog is rebuilt
	// even when nothing watched has changed. Hostnames come from routes and
	// relations from profiles, both of which are watched; the floor is for the
	// ConfigMap itself, which a person can edit and which nothing else
	// restores.
	tileProjectionRequeue = 10 * time.Minute
)

// TileProjectionReconciler keeps the projected catalogue equal to what the
// cluster routes.
type TileProjectionReconciler struct {
	client.Client
	// Cluster is the id this cluster is known by: the object a kernel
	// console's relations are held on.
	Cluster string
	// KernelRealm is the realm the platform's own accounts live in. Keycloak's
	// administration console is per realm, so the tile has to name it.
	KernelRealm string
	// KernelDomain and TenancyMode are what a tenant's own domain is derived
	// from. A link tile names the tenant to the service it leads to, and that
	// name is the tenant's domain.
	KernelDomain string
	TenancyMode  string
	// UsageStatisticsEnabled is whether this cluster reports what it runs: half of
	// whether it offers an App Store, which is written beside the tiles.
	UsageStatisticsEnabled bool
	// WatchClusterClaim re-runs the projection when the Cluster claim
	// changes, so that a store named or withdrawn there is in the catalog
	// without waiting out the floor. Off where the claim's kind is not
	// installed, which a watch would never get past.
	WatchClusterClaim bool
}

// primaryExposureName is what a component's own host is called: the first
// gateway entry of a profile, which the catalog conversion names "web".
// An addon's tile is resolved against its base's entry of that name.
const primaryExposureName = "web"

// kernelTile is one of the kernel's own UIs, keyed by the HTTPRoute that makes
// it reachable.
type kernelTile struct {
	// route is the name of the HTTPRoute this operator composes for the
	// console. The route is what decides whether the tile exists at all:
	// kernelHTTPRouteSpecs leaves it out on a cluster with no kernel zone, and
	// leaves headlamp out where the layout has no observability namespace.
	route string
	name  string
	// displayName and description are the portal's words for it, in the
	// language of the person using the cluster rather than of the chart.
	displayName string
	description string
	icon        string
	// path is where within the host the console is entered. Empty is the
	// front page.
	path string
	// anyOf are the cluster relations that open it. Any one is enough.
	anyOf []string
}

// kernelTileTable is the kernel's own UIs, in the order the portal shows them.
//
// The hostname of each is deliberately absent: it is read from the route, so
// the tile and the thing it points at cannot disagree. What is here is only
// what a route does not say, which is what a person should be told about the
// console and who may open it.
func kernelTileTable(kernelRealm string) []kernelTile {
	if kernelRealm == "" {
		kernelRealm = "kernel"
	}
	return []kernelTile{
		{
			route:       kernelRouteHeadlamp,
			name:        "headlamp",
			displayName: "Headlamp",
			description: "The cluster as Kubernetes sees it — nodes, workloads, events — with your own identity.",
			icon:        "bulb",
			// Who runs the cluster, and nobody who only reads or approves:
			// Headlamp and Argo CD take kernel-realm sign-ins alone, so a
			// security officer or auditor named from a tenant's realm could
			// not open them, and one of the platform tenant has no business
			// there for the role.
			anyOf: []string{"can_configure", "can_operate_system"},
		},
		{
			route:       kernelRouteArgoCD,
			name:        "argocd",
			displayName: "ArgoCD",
			description: "What git says the cluster should run, and whether it does.",
			icon:        "kube",
			// The sign-in entry, not the front page. Argo CD's front page is a
			// login form with a button that starts the realm's flow; the
			// person following this tile has a session already, so the tile
			// skips the form and the flow completes without them typing
			// anything.
			path:  "/auth/login",
			anyOf: []string{"can_configure", "can_operate_system"},
		},
		{
			// The same hostname that issues the tokens: Keycloak refuses its
			// own Admin REST API when the console is served on a second one,
			// so there is no id-admin.<kernel> (networking.md §3). That is why
			// this tile follows the kernel-id-admin route rather than a route
			// of its own name.
			route:       kernelRouteKeycloakAdmin,
			name:        "keycloak",
			displayName: "Keycloak",
			description: "Realms, clients and the people in them.",
			icon:        "key",
			// Keycloak is served under /auth, and its administration console
			// is per realm: a link to /admin/ alone lands on the master
			// realm's console, which a kernel-realm administrator may not
			// open. That refusal reads like a broken sign-in rather than like
			// a wrong address, so the realm is named here.
			path:  fmt.Sprintf("/auth/admin/%s/console/", kernelRealm),
			anyOf: []string{"can_configure"},
		},
		{
			// Routed only where the claim switches it on
			// (llm.console.enabled), so on most clusters this row finds no
			// route and yields no tile. The relation is the route's own.
			route:       kernelRouteLiteLLM,
			name:        "llm",
			displayName: "Model gateway",
			description: "The models this cluster offers, the keys that may call them and what they spend.",
			icon:        "analytics",
			// LiteLLM's console, not its front page: / is the API's
			// reference, which is no place for a person who wanted the
			// models and the keys.
			path:  "/ui/",
			anyOf: []string{"can_configure"},
		},
	}
}

// The markers are a free-floating block: controller-gen ignores a block that
// is part of a declaration's doc comment.
//
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups=gateway.networking.k8s.io,resources=httproutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=gentianos.io,resources=components;componentprofiles;tenants,verbs=get;list;watch

// Reconcile rebuilds the catalog and writes it.
func (r *TileProjectionReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	if r.Cluster == "" {
		// Without a cluster id there is no object to hold a kernel console's
		// relations on, so every kernel tile would be unanswerable. Say so
		// rather than project a catalog nobody can be checked against.
		logger.Info("no cluster id is configured, so no tile catalog is projected",
			"setting", "GENTIAN_DEPLOYMENTS_CLUSTER_ID")
		return ctrl.Result{RequeueAfter: tileProjectionRequeue}, nil
	}

	catalogue := tilecatalogue.Catalogue{}
	kernel, err := r.kernelTiles(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("project the kernel consoles: %w", err)
	}
	catalogue.Tiles = append(catalogue.Tiles, kernel...)
	apps, err := r.componentTiles(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("project the component tiles: %w", err)
	}
	catalogue.Tiles = append(catalogue.Tiles, apps...)

	// Whether the cluster offers an App Store, by the verdict that also
	// places the App Store app on tenants (store_offer.go). A cluster with no
	// claim kind at all has no claim naming a store; any other failure to
	// read is retried rather than written down as "no store".
	offer, err := readStoreOffer(ctx, r.Client, r.UsageStatisticsEnabled, r.clusterNames())
	switch {
	case err == nil:
	case meta.IsNoMatchError(err) || errors.IsNotFound(err):
		offer = storeOffer{reason: tilecatalogue.AppStoreReasonNoStore}
	default:
		return ctrl.Result{}, fmt.Errorf("read whether the cluster offers an App Store: %w", err)
	}
	catalogue.AppStore = &tilecatalogue.AppStore{Offered: offer.offered(), Reason: offer.reason}

	doors, err := r.doors(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("project the doors: %w", err)
	}
	catalogue.Doors = doors

	if err := r.write(ctx, catalogue); err != nil {
		return ctrl.Result{}, fmt.Errorf("write the tile catalogue: %w", err)
	}
	// The same walk answers a second question the cluster cannot answer for
	// itself: which hosts a zone's Keycloak client must admit a redirect to.
	// Here rather than in its own reconciler because it reads exactly the
	// same objects, and a second watch over them would be a second thing to
	// keep in step.
	if err := r.projectZoneHosts(ctx); err != nil {
		return ctrl.Result{}, fmt.Errorf("project the zone hosts: %w", err)
	}
	logger.V(1).Info("tile catalog projected",
		"cluster", r.Cluster, "kernel", len(kernel), "components", len(apps))
	return ctrl.Result{RequeueAfter: tileProjectionRequeue}, nil
}

// kernelTiles is one tile per kernel console this cluster actually routes.
//
// The route is looked up by name: it is the same object this operator creates,
// so a console that is not served has no route, and a console whose hostname
// changed carries the new one without anything else being edited.
func (r *TileProjectionReconciler) kernelTiles(ctx context.Context) ([]tilecatalogue.Tile, error) {
	object := "cluster:" + r.Cluster
	var out []tilecatalogue.Tile
	for _, kt := range kernelTileTable(r.KernelRealm) {
		route := &gatewayv1.HTTPRoute{}
		err := r.Get(ctx, types.NamespacedName{Name: kt.route, Namespace: servicesNamespace}, route)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(route.Spec.Hostnames) == 0 {
			// A route matching every hostname serves no tile: there is no one
			// address to send a person to.
			continue
		}
		out = append(out, tilecatalogue.Tile{
			Name:        kt.name,
			DisplayName: kt.displayName,
			Description: kt.description,
			Icon:        kt.icon,
			URL:         tilecatalogue.URL(string(route.Spec.Hostnames[0]), kt.path),
			Object:      object,
			AnyOf:       kt.anyOf,
		})
	}
	return out, nil
}

// componentTiles is one tile per exposure of an installed component whose
// profile declares one.
//
// An exposure with no tile is reachable and unadvertised, which is what an API
// or a callback endpoint should be. An exposure with a tile still needs its
// route to exist: until the component's zone is ready nothing is routed, and a
// tile pointing at a hostname that answers nothing is worse than no tile.
func (r *TileProjectionReconciler) componentTiles(ctx context.Context) ([]tilecatalogue.Tile, error) {
	components := &gentianov1alpha1.ComponentList{}
	if err := r.List(ctx, components); err != nil {
		return nil, err
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := r.List(ctx, tenants); err != nil {
		return nil, err
	}
	byNamespace := map[string]string{}
	domains := map[string]string{}
	for i := range tenants.Items {
		if tenants.Items[i].DeletionTimestamp != nil {
			continue
		}
		byNamespace[tenants.Items[i].NamespaceName()] = tenants.Items[i].Name
		domains[tenants.Items[i].Name] = tenants.Items[i].EffectiveDomain(r.KernelDomain, r.TenancyMode)
	}

	var out []tilecatalogue.Tile
	for i := range components.Items {
		comp := &components.Items[i]
		if comp.DeletionTimestamp != nil {
			continue
		}
		// A tile belongs on a tenant's page, and the object its relation is
		// held on is the tenant's install. A component that is not in a
		// tenant's namespace, a system service or a shared backend, is nobody's
		// tile even where it is routed.
		tenant, ok := byNamespace[comp.Namespace]
		if !ok {
			continue
		}
		profile, err := getProfileFor(ctx, r.Client, comp.Spec.ProfileRef.Name, comp.Spec.ProfileRef.Digest)
		if err != nil {
			if errors.IsNotFound(err) {
				continue
			}
			return nil, err
		}
		// An entry that runs nothing: its tile is a link, and leads where the
		// profile says. No route is looked for because none exists -- the
		// service is somebody else's and the cluster puts nothing in front.
		if link := linkTile(profile, tenant, comp.Name, domains[tenant], r.Cluster); link != nil {
			out = append(out, *link)
		}
		for j := range profile.Spec.Expose {
			e := &profile.Spec.Expose[j]
			if e.Tile == nil || e.Surface != gentianov1alpha1.SurfaceGateway {
				continue
			}
			// Whose route carries this tile's host.
			//
			// Normally the component's own. An ADDON has none: it activates
			// inside another component and its exposure names that component's
			// Service, so the host is the base's and the route is the base's
			// too. Following backend.component here is what puts a Nextcloud
			// calendar tile on the desktop pointing at Nextcloud's own host --
			// without it the addon has a tile declared and no route to read a
			// hostname from, and twenty of them vanish.
			//
			// The base's route is found by the exposure NAME the base gave it,
			// not this addon's: they are different entries on different
			// profiles. "web" is the name the conversion gives a component's
			// own host, and an addon's backend names the component, so the
			// pair is enough to find it.
			routeOwner, routeEntry := comp.Name, e.Name
			if e.Backend.Component != "" && e.Backend.Component != comp.Name {
				routeOwner, routeEntry = e.Backend.Component, primaryExposureName
			}
			route := &gatewayv1.HTTPRoute{}
			err := r.Get(ctx, types.NamespacedName{
				Name: routeOwner + "-" + routeEntry, Namespace: comp.Namespace}, route)
			if errors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if len(route.Spec.Hostnames) == 0 {
				continue
			}
			out = append(out, tilecatalogue.Tile{
				// Unique across the catalogue: two tenants may install the
				// same profile, and the portal has to tell the two tiles
				// apart.
				Name:         tenant + "/" + comp.Name + "/" + e.Name,
				DisplayName:  e.Tile.DisplayName,
				DisplayNames: e.Tile.DisplayNames,
				Description:  e.Tile.Description,
				Icon:         e.Tile.Logo,
				URL:          tilecatalogue.URL(string(route.Spec.Hostnames[0]), e.Tile.Path),
				// Which object the relation is asked on is the tile's to say:
				// app:<tenant>/<profile>, where an installed app's own
				// permissions hang off (authorization.md §4), or the
				// tenant itself, where administering it is decided.
				Object:    tileObject(e.Tile, tenant, comp.Spec.ProfileRef.Name, r.Cluster),
				AnyOf:     []string{e.Tile.Relation},
				Preopen:   e.Name == primaryExposureName && profile.Annotations[portalPreopenAnnotation] == "true",
				Companion: e.Name == primaryExposureName && isCompanion(profile),
			})
		}
	}
	// Stable order, so a projection that did not change does not rewrite the
	// ConfigMap and wake everything that watches it.
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out, nil
}

// doors are the ways each tenant's door serves, read from the routes the
// bridges are served on: a way is listed when its route serves it, which is
// when it is approved and the bridge is not held back.
func (r *TileProjectionReconciler) doors(ctx context.Context) ([]tilecatalogue.Door, error) {
	components := &gentianov1alpha1.ComponentList{}
	if err := r.List(ctx, components); err != nil {
		return nil, err
	}
	tenants := &gentianov1alpha1.TenantList{}
	if err := r.List(ctx, tenants); err != nil {
		return nil, err
	}
	byNamespace := map[string]string{}
	for i := range tenants.Items {
		if tenants.Items[i].DeletionTimestamp == nil {
			byNamespace[tenants.Items[i].NamespaceName()] = tenants.Items[i].Name
		}
	}
	doors := map[string]*tilecatalogue.Door{}
	for i := range components.Items {
		comp := &components.Items[i]
		tenant, ok := byNamespace[comp.Namespace]
		if !ok || comp.DeletionTimestamp != nil {
			continue
		}
		profile, err := getProfileFor(ctx, r.Client, comp.Spec.ProfileRef.Name, comp.Spec.ProfileRef.Digest)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !isBridge(profile) {
			continue
		}
		route := &gatewayv1.HTTPRoute{}
		err = r.Get(ctx, types.NamespacedName{
			Name: tokenEntryRouteName(comp.Name, gentianov1alpha1.BridgeEntryName), Namespace: comp.Namespace}, route)
		if errors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if len(route.Spec.Hostnames) == 0 || route.Annotations[bouncerDoorPathsAnnotation] == "" {
			continue
		}
		served := map[string]bool{}
		for _, names := range doorWaysOf(route.Annotations[bouncerDoorWaysAnnotation]) {
			for _, n := range names {
				served[n] = true
			}
		}
		d := doors[tenant]
		if d == nil {
			d = &tilecatalogue.Door{Tenant: tenant, Host: string(route.Spec.Hostnames[0]), Ways: []tilecatalogue.DoorWay{}}
			doors[tenant] = d
		}
		for _, w := range profile.BridgeDoorWays() {
			if !served[w.Name] {
				continue
			}
			d.Ways = append(d.Ways, tilecatalogue.DoorWay{
				Bridge: comp.Name, Name: w.Name, Protocol: string(w.Protocol),
				App: profile.Spec.Bridge.App.Profile, Object: route.Annotations[bouncerObjectAnnotation],
			})
		}
	}
	out := make([]tilecatalogue.Door, 0, len(doors))
	for _, d := range doors {
		sort.Slice(d.Ways, func(a, b int) bool {
			if d.Ways[a].Bridge != d.Ways[b].Bridge {
				return d.Ways[a].Bridge < d.Ways[b].Bridge
			}
			return d.Ways[a].Name < d.Ways[b].Name
		})
		out = append(out, *d)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Tenant < out[b].Tenant })
	return out, nil
}

// portalPreopenAnnotation is a profile asking the portal to open its tile
// hidden at desktop mount. Only the routed tile of the primary exposure
// carries it: a link tile leads off the cluster, and there is no session of
// ours to warm there; another tile of the same app, such as its settings,
// is an ordinary tile.
const portalPreopenAnnotation = "gentianos.io/portal-preopen"

// portalCompanionAnnotation is a profile asking the portal to draw its app as
// a companion: one small floating figure on the desktop, not a window. Only
// the routed tile of the primary exposure carries it, as for preopen.
const portalCompanionAnnotation = "gentianos.io/portal-companion"

// isCompanion reports whether the profile's app is a companion. Honored only
// at trustTier platform: a companion is drawn above every other window, and on
// any other profile the annotation would be a catalog taking that place by
// asking.
func isCompanion(profile *gentianov1alpha1.ComponentProfile) bool {
	return profile.Spec.TrustTier == gentianov1alpha1.TrustTierPlatform &&
		profile.Annotations[portalCompanionAnnotation] == "true"
}

// linkTile is the tile of an entry that runs nothing, or nil.
//
// Only for runtime redirect. A proxied entry is reached through a host of the
// cluster's, and a tile that named the service behind it would walk a person
// around the proxy that was put there to hold the credential.
func linkTile(profile *gentianov1alpha1.ComponentProfile, tenant, component, domain, cluster string) *tilecatalogue.Tile {
	if !profile.IsAPI() || profile.Spec.Package.API.Tile == nil {
		return nil
	}
	api := profile.Spec.Package.API
	if api.Runtime != "" && api.Runtime != gentianov1alpha1.APIIntegrationRuntimeRedirect {
		return nil
	}
	target, err := url.Parse(api.BaseURL)
	if err != nil || target.Host == "" || (target.Scheme != "https" && target.Scheme != "http") {
		return nil
	}
	if api.TenantBinding != gentianov1alpha1.APIIntegrationTenantBindingNone && domain != "" {
		query := target.Query()
		query.Set("tenantDomain", domain)
		target.RawQuery = query.Encode()
	}
	if api.Tile.Path != "" {
		target.Path = strings.TrimSuffix(target.Path, "/") + api.Tile.Path
	}
	return &tilecatalogue.Tile{
		Name:         tenant + "/" + component + "/link",
		DisplayName:  api.Tile.DisplayName,
		DisplayNames: api.Tile.DisplayNames,
		Description:  api.Tile.Description,
		Icon:         api.Tile.Logo,
		URL:          target.String(),
		Object:       tileObject(api.Tile, tenant, profile.Name, cluster),
		AnyOf:        []string{api.Tile.Relation},
	}
}

// tileObject is the graph object a tile's relation is checked against.
func tileObject(tile *gentianov1alpha1.ExposureTile, tenant, profile, cluster string) string {
	switch tile.Object {
	case gentianov1alpha1.TileObjectTenant:
		return "tenant:" + tenant
	case gentianov1alpha1.TileObjectCluster:
		return "cluster:" + cluster
	}
	return "app:" + tenant + "/" + profile
}

// write puts the catalog in the control namespace, beside the usher that
// mounts it and is its only reader, creating the ConfigMap the first time and
// patching it only when the content differs. The bouncer's route table is a
// different object and stays in the edge namespace, where the bouncer is.
func (r *TileProjectionReconciler) write(ctx context.Context, catalogue tilecatalogue.Catalogue) error {
	rendered, err := tilecatalogue.Marshal(catalogue)
	if err != nil {
		return err
	}
	return r.writeTo(ctx, layout.Namespace(layout.Control), rendered)
}

func (r *TileProjectionReconciler) writeTo(ctx context.Context, namespace, rendered string) error {
	key := types.NamespacedName{Name: tilecatalogue.ConfigMapName, Namespace: namespace}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      key.Name,
			Namespace: key.Namespace,
			Labels:    map[string]string{managedByLabel: managedByValue},
		},
		Data: map[string]string{tilecatalogue.Key: rendered},
	}

	return ensureObject(ctx, r.Client, desired, func(existing *corev1.ConfigMap) bool {
		if equality.Semantic.DeepEqual(existing.Data, desired.Data) {
			return false
		}
		existing.Data = desired.Data
		return true
	})
}

// SetupWithManager rebuilds the catalog when a component, a profile, a
// tenant or a route changes, and on the requeue floor otherwise.
//
// Routes are watched because they are the catalog's source of hostnames: a
// console that becomes reachable should appear without waiting out the floor.
func (r *TileProjectionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// One request for the whole projection: it is not per-object work, and a
	// fixed key collapses a burst of events into one pass.
	one := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{}}
	})
	b := ctrl.NewControllerManagedBy(mgr).
		Named("tile-projection").
		For(&gentianov1alpha1.Component{}, builder.WithPredicates()).
		Watches(&gentianov1alpha1.ComponentProfile{}, one).
		Watches(&gentianov1alpha1.Tenant{}, one).
		// A binding granted or taken back changes the homes a component
		// may call as the person (grantedHomes).
		Watches(&gentianov1alpha1.IntegrationBinding{}, one).
		Watches(&gatewayv1.HTTPRoute{}, one)
	if r.WatchClusterClaim {
		b = b.Watches(clusterClaimObject(), one, builder.WithPredicates(storeAddressChanged()))
	}
	return b.Complete(r)
}
