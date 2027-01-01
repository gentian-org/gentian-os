/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/applifecycle"
	"github.com/gentian-org/gentian-os/internal/arbiter"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/bundlestore"
	"github.com/gentian-org/gentian-os/internal/chartsign"
	"github.com/gentian-org/gentian-os/internal/controller"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/director/catalogue"
	"github.com/gentian-org/gentian-os/internal/envvar"
	"github.com/gentian-org/gentian-os/internal/kernel/secrets"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/membership"
	"github.com/gentian-org/gentian-os/internal/perimetertraffic"
	"github.com/gentian-org/gentian-os/internal/releaseindex"
	"github.com/gentian-org/gentian-os/internal/schemacheck"
	"github.com/gentian-org/gentian-os/internal/schemacheck/crdcheck"
	"github.com/gentian-org/gentian-os/internal/usage"
	"github.com/gentian-org/gentian-os/internal/usagestatistics"
	"github.com/gentian-org/gentian-os/internal/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(corev1.AddToScheme(scheme))
	utilruntime.Must(discoveryv1.AddToScheme(scheme))
	utilruntime.Must(networkingv1.AddToScheme(scheme))
	utilruntime.Must(gentianov1alpha1.AddToScheme(scheme))
	utilruntime.Must(gatewayv1.Install(scheme))
	// Read, never watched or written: the definitions check reads the
	// cluster's CustomResourceDefinitions by name (internal/schemacheck).
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
}

// buildLogTailer gives the export loop a way to read a failed capture
// container's output. A cluster that will not hand out a clientset is not a
// reason to refuse to run: the operator starts without it and failures are
// merely less explicit.
func buildLogTailer(mgr ctrl.Manager) controller.PodLogTailer {
	cs, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "no clientset for reading capture logs; "+
			"capture failures will report that a Job failed but not why")
		return nil
	}
	return controller.ClientsetLogTailer{Clientset: cs}
}

// bootClient reads the API server before the manager's cache exists.
//
// Settings taken from the claim are needed to build the reconcilers, which is
// before the cache is running, so a cached client would answer from nothing.
// A nil client is a working answer: every reader of it falls back to the value
// this process was started with.
func bootClient() client.Reader {
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return nil
	}
	c, err := client.New(cfg, client.Options{})
	if err != nil {
		return nil
	}
	return c
}

// authorizationGraph builds the operator's OpenFGA client, creating the store
// and writing the model when this cluster has neither, and records the ids in
// the ConfigMap every enforcement point reads them from.
//
// Nil is a working answer: a cluster with no OPENFGA_API_URL has no
// authorization service, and the projection is simply not run. A cluster that
// has one and cannot be reached is a different thing, and says so loudly --
// nobody administers a cluster whose roles were never projected, and that
// reads from the outside exactly like a broken login.
func authorizationGraph(log logr.Logger) *authz.OpenFGA {
	url := os.Getenv("OPENFGA_API_URL")
	if url == "" {
		return nil
	}
	control := envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control))
	opts := authz.Options{
		BaseURL:  url,
		APIToken: os.Getenv("OPENFGA_API_TOKEN"),
		Logger:   slog.New(slog.NewTextHandler(os.Stderr, nil)),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	boot, err := client.New(ctrl.GetConfigOrDie(), client.Options{})
	if err != nil {
		log.Error(err, "no client to record the authorization store with; exiting so the pod restarts")
		os.Exit(1)
	}
	opts.StoreID = controller.RecordedAuthorizationStore(ctx, boot, control)
	store, model, err := authz.Bootstrap(ctx, opts)
	if err == nil {
		err = controller.RecordAuthorizationStore(ctx, boot,
			[]string{control, layout.Namespace(layout.Edge)}, store, model)
	}
	if err != nil {
		// Exit, so the pod restarts and asks again. Carrying on without
		// the graph was carrying on for good: nothing retried, the store
		// was never created, and the director and the edge bouncer -- which
		// only read it -- crash-looped on "no authorization store yet"
		// long after OpenFGA was answering. A configured OpenFGA that
		// does not answer is a dependency not up yet, and a restart with
		// back-off is how this cluster already waits for one.
		log.Error(err, "authorization graph unavailable; exiting so the pod restarts and asks again",
			"openfga", url)
		os.Exit(1)
	}
	opts.StoreID, opts.ModelID = store, model
	graph, err := authz.NewOpenFGA(opts)
	if err != nil {
		log.Error(err, "authorization graph unavailable: the cluster's roles and tenants are not projected")
		return nil
	}
	log.Info("authorization graph ready", "store", opts.StoreID, "model", opts.ModelID)
	return graph
}

func main() {
	var metricsAddr string
	var probeAddr string
	var enableLeaderElection bool
	var enableWebhook bool
	var pprofAddr string

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. Ensures only one active controller when scaled.")
	flag.BoolVar(&enableWebhook, "enable-webhook", false,
		"Enable the validating webhook server. Requires TLS certs in the webhook cert dir.")
	flag.StringVar(&pprofAddr, "pprof-bind-address", "",
		"Serve Go's profiles (/debug/pprof) at this loopback address, for example 127.0.0.1:6060. "+
			"Empty, the default, serves none. Read through kubectl port-forward.")
	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()
	if err := loopbackOnly(pprofAddr); err != nil {
		fmt.Fprintf(os.Stderr, "--pprof-bind-address: %v\n", err)
		os.Exit(2)
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		PprofBindAddress:       pprofAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "gentianos.io",
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	// Tenancy from the claim, not from this process's Helm value.
	//
	// The claim is where a cluster's settings are written down and the
	// director's API is how they are changed; an operator that kept reading
	// its own value would ignore both. Read once at start: the Deployment
	// restarts when the projection changes, so an edit takes effect without
	// anybody remembering to roll it.
	tenancyMode := controller.ClusterTenancyMode(context.Background(), bootClient(), os.Getenv("TENANCY_MODE"))
	if tenancyMode != os.Getenv("TENANCY_MODE") {
		setupLog.Info("tenancy mode taken from the Cluster claim",
			"claim", tenancyMode, "helmValue", os.Getenv("TENANCY_MODE"))
	}
	// Which tenant may put a website on the cluster's main address, from the
	// claim with the tenancy mode. Empty is the mode's own default.
	mainAddressTenant := controller.ClusterMainAddressTenant(context.Background(), bootClient())
	if mainAddressTenant != "" {
		setupLog.Info("the cluster names a tenant for its main address", "tenant", mainAddressTenant)
	}

	// Exec lets a profile's maintenance-mode and restore hooks run inside the
	// app's own pod. Optional: without it those fall back to scaling the app,
	// which still pauses writes, so a failure here must not stop the operator.
	// The nil stays a plain interface nil: assigning a typed-nil *PodExecer
	// would make every `Exec == nil` guard pass while calls panic.
	var appExecer controller.AppExecer
	if podExecer, execErr := controller.NewPodExecer(mgr.GetConfig()); execErr != nil {
		setupLog.Error(execErr, "pod exec unavailable; backup hooks will fall back to scaling")
	} else {
		appExecer = podExecer
	}

	// The definitions check: whether this cluster serves every field of the
	// resource definitions this operator was built with.
	//
	// A cluster whose CRDs or Crossplane-generated CRDs are older drops what
	// it does not know on every write, and says nothing. So the cluster's
	// definitions are compared with the embedded ones at start and on a timer,
	// the result is logged, recorded as an Event and served to the director
	// and to an operations screen from this operator's listener, and every
	// reconciler that writes one of these kinds is held until the comparison
	// has been made and comes out clean. Held, not stopped: the operator
	// keeps running, says what is wrong on each object it would have
	// reconciled, and resumes by itself once the definitions are updated.
	definitions := schemacheck.NewGate(schemacheck.Embedded())
	held := &crdcheck.Holder{
		Gate:     definitions,
		Recorder: mgr.GetEventRecorderFor("definitions"), //nolint:staticcheck
	}
	if err := mgr.Add(&crdcheck.Checker{
		// The API reader: one get per definition, by name. The cached client
		// would list and watch every CustomResourceDefinition in the cluster,
		// which the operator is deliberately not permitted to do.
		Reader:   mgr.GetAPIReader(),
		Gate:     definitions,
		Version:  buildVersion(),
		Recorder: mgr.GetEventRecorderFor("definitions"), //nolint:staticcheck
		EventOn:  ownPod(),
	}); err != nil {
		setupLog.Error(err, "unable to add the definitions check to manager")
		os.Exit(1)
	}

	// Which platform this cluster runs, on the Cluster claim's status: the
	// version line every compatibility check compares against, and the
	// build. The claim is what a person and the director read for it.
	if err := mgr.Add(&controller.PlatformStatusWriter{
		Reader: mgr.GetAPIReader(),
		Writer: mgr.GetClient(),
		Build:  buildVersion(),
		// The platform's releases, so the status says when a newer one
		// exists. "none" asks nothing: an air-gapped cluster.
		ReleaseFeed: releaseindex.FeedFromEnv(),
	}); err != nil {
		setupLog.Error(err, "unable to add the platform status writer to manager")
		os.Exit(1)
	}

	// The release the Cluster claim declares (spec.release): the
	// Applications of the gentian-os repository, the operator's image and
	// the gentian-ui charts follow it; a branch follows build by build.
	if err := mgr.Add(&controller.ReleaseReconciler{
		Reader:   mgr.GetAPIReader(),
		Client:   mgr.GetClient(),
		IndexURL: releaseindex.FeedFromEnv(),
	}); err != nil {
		setupLog.Error(err, "unable to add the release reconciler to manager")
		os.Exit(1)
	}

	// The arbiter's platform path, for the app authorization stores of a
	// tenant's export, restore and deletion.
	arbiterPlatform := arbiter.NewPlatformClient()
	tenantReconciler := &controller.TenantReconciler{
		Definitions:   held,
		Client:        mgr.GetClient(),
		Authorization: arbiterPlatform,
		// Needed by the deletion path, which has to tell "gone" apart from "not
		// in the cache yet" before it acts on a Tenant being deleted.
		APIReader:    mgr.GetAPIReader(),
		Exec:         appExecer,
		Scheme:       mgr.GetScheme(),
		Seeder:       buildSeeder(),
		WithoutVault: withoutVault(),
		KernelDomain: os.Getenv("KERNEL_DOMAIN"),
		TenancyMode:  tenancyMode,
		// The id the cluster has in its deployments repository: what a
		// bundle records as the cluster it was taken on, and what the
		// rights store names the cluster by.
		ClusterID:                os.Getenv("GENTIAN_DEPLOYMENTS_CLUSTER_ID"),
		MailServiceMode:          os.Getenv("MAIL_SERVICE_MODE"),
		MailAdminContact:         os.Getenv("MAIL_ADMIN_CONTACT"),
		MailAliases:              os.Getenv("MAIL_ALIASES"),
		MailRecipientPolicy:      os.Getenv("MAIL_RECIPIENT_POLICY"),
		TenantDNS01ClusterIssuer: os.Getenv("TENANT_DNS01_CLUSTER_ISSUER"),
		EdgeCertificates:         os.Getenv("EDGE_CERTIFICATES"),
		KernelRealm:              kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
		Ingress:                  buildEdgeIngress(),
		CrossplaneOnly:           controller.EnvBool("TENANT_CROSSPLANE_ONLY"),
		// Whether the cluster offers an App Store: it reports what it runs
		// and its claim names a store. The first half is this process's own
		// setting; the claim is read, and watched, for the second.
		UsageStatisticsEnabled: usagestatistics.SettingsFromEnv().Active(),
		WatchClusterClaim:      true,
		ServiceAccountIssuer:   controller.ServiceAccountIssuer(),
	}
	if err := tenantReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Tenant")
		os.Exit(1)
	}

	// DNS publication: whether the records the platform requests through
	// DNSEndpoints are actually served. external-dns can decline a record in
	// silence — it did, for the kernel domain's SPF and MX — and without this the
	// first report of it is a receiving mail server's verdict. Off only by an
	// explicit env var, because silence is the failure it exists to end.
	if os.Getenv("DNS_PUBLICATION_VERIFY") != "false" {
		if err := mgr.Add(&controller.DNSPublicationVerifier{
			Client: mgr.GetClient(),
			// The status by domain (gentian-dns-status), which the director
			// reads for the Operations Console and kubectl gentian domains.
			KernelDomain: os.Getenv("KERNEL_DOMAIN"),
			TenancyMode:  tenancyMode,
			KernelRealm:  kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
			Namespace:    envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
			// The core-API recorder, deliberately. Its replacement writes
			// events.k8s.io/v1 Events, which the operator's RBAC does not grant;
			// the existing rule covers core Events. controller-runtime marks its
			// own call to this the same way.
			Recorder: mgr.GetEventRecorderFor("dns-publication-verifier"), //nolint:staticcheck
		}); err != nil {
			setupLog.Error(err, "unable to add DNS publication verifier to manager")
			os.Exit(1)
		}
	}

	// Usage sampling: the tenant ceiling and what is committed under it,
	// recorded on a ticker so "current use" has a history behind it and a
	// month resolves to something invoiceable. Off by a single env var, since
	// a cluster without the per-tenant shell databases has nowhere to write.
	if os.Getenv("USAGE_SAMPLER_ENABLED") != "false" {
		sampler := &usage.Sampler{
			Client:    mgr.GetClient(),
			Interval:  envDuration("USAGE_SAMPLE_INTERVAL", 15*time.Minute),
			Retention: envDuration("USAGE_RETENTION", 400*24*time.Hour),
		}
		// The live series is optional and its absence is not an error: a
		// cluster with no metrics-server still records the figures a plan is
		// chosen and billed on, and only loses the answer to "is this tenant
		// using what they pay for".
		if controller.EnvBool("METRICS_SERVER_ENABLED") {
			src, err := usage.NewMetricsAPISource(mgr.GetConfig())
			if err != nil {
				setupLog.Error(err, "unable to build the metrics usage source; sampling committed usage only")
			} else {
				sampler.Actual = src
			}
		}
		if err := mgr.Add(sampler); err != nil {
			setupLog.Error(err, "unable to add the usage sampler to manager")
			os.Exit(1)
		}
		setupLog.Info("usage sampler enabled",
			"interval", sampler.Interval, "retention", sampler.Retention,
			"actualSource", sampler.Actual != nil)
	}

	// Perimeter traffic: what each tenant's public entries carry, per path and
	// by response class, from the counters the edge's Envoy keeps anyway.
	// Kept in each tenant's own database beside its usage, so it needs the
	// same; off with the usage sampler, or on its own.
	if os.Getenv("USAGE_SAMPLER_ENABLED") != "false" && os.Getenv("PERIMETER_TRAFFIC_ENABLED") != "false" {
		traffic := &perimetertraffic.Sampler{
			Client:    mgr.GetAPIReader(),
			Interval:  envDuration("PERIMETER_TRAFFIC_INTERVAL", 5*time.Minute),
			Retention: envDuration("PERIMETER_TRAFFIC_RETENTION", 90*24*time.Hour),
		}
		if err := mgr.Add(traffic); err != nil {
			setupLog.Error(err, "unable to add the perimeter traffic sampler to manager")
			os.Exit(1)
		}
		setupLog.Info("perimeter traffic sampler enabled",
			"interval", traffic.Interval, "retention", traffic.Retention)
	}

	if err := (&controller.KeycloakPlatformReconciler{
		Client:       mgr.GetClient(),
		KernelDomain: os.Getenv("KERNEL_DOMAIN"),
		TenancyMode:  tenancyMode,
		KernelRealm:  kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KeycloakPlatform")
		os.Exit(1)
	}

	if err := (&controller.GatewayPlatformReconciler{
		Client:            mgr.GetClient(),
		KernelDomain:      os.Getenv("KERNEL_DOMAIN"),
		TenancyMode:       tenancyMode,
		MainAddressTenant: mainAddressTenant,
		Ingress:           buildEdgeIngress(),
		Cluster:           envvar.Or("GENTIAN_DEPLOYMENTS_CLUSTER_ID", "default-cluster"),
		KernelRealm:       kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
		BouncerService:    envvar.Or("BOUNCER_SERVICE", "gentian-os-bouncer"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "GatewayPlatform")
		os.Exit(1)
	}

	if err := (&controller.KernelWildcardReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "KernelWildcard")
		os.Exit(1)
	}

	if err := (&controller.OutgoingGatewayReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "OutgoingGateway")
		os.Exit(1)
	}

	componentDiscovery, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		setupLog.Error(err, "unable to create discovery client")
		os.Exit(1)
	}
	// The actions tenants built themselves: their signatures are read from
	// the tenant's registry as a catalog artifact is, over https to a public
	// host only (catalogue.NewFetcher), and remembered once found.
	workspaceBuilds := controller.NewWorkspaceBuilds(catalogue.NewFetcher())
	if err := (&controller.ComponentReconciler{
		Builds:            workspaceBuilds,
		Definitions:       held,
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		KernelDomain:      os.Getenv("KERNEL_DOMAIN"),
		KernelRealm:       kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
		TenancyMode:       tenancyMode,
		MainAddressTenant: mainAddressTenant,
		Cluster:           envvar.Or("GENTIAN_DEPLOYMENTS_CLUSTER_ID", "default-cluster"),
		BouncerService:    envvar.Or("BOUNCER_SERVICE", "gentian-os-bouncer"),
		EdgeTable:         controller.HTTPEdgeTableProber{},
		DirectorURL:       os.Getenv("DIRECTOR_URL"),
		UsherURL:          os.Getenv("USHER_URL"),
		DispatcherURL:     os.Getenv("DISPATCHER_URL"),
		Seeder:            buildSeeder(),
		// Runs a profile's verification command in the app's pod after a
		// move, the way the restore does; nil skips the verification.
		Exec:     appExecer,
		Recorder: mgr.GetEventRecorderFor("component"), //nolint:staticcheck
		// The signature on an app's chart, checked against the identity
		// the platform's charts are signed with; the registry is read as a
		// catalog is.
		Charts: chartsign.New(catalogue.NewFetcher(), chartsign.GentianOrg),
		// What a component that asked where the App Store is gets told.
		UsageStatisticsEnabled: usagestatistics.SettingsFromEnv().Active(),
		WatchClusterClaim:      true,
		// An API extension's definitions, by name and uncached
		// (component_api_extensions.go), and its group's other types.
		CRDReader: mgr.GetAPIReader(),
		// A tenant's volume claims, uncached as the export reads them.
		VolumeReader: mgr.GetAPIReader(),
		Discovery:    componentDiscovery,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Component")
		os.Exit(1)
	}

	if err := (&controller.CustomizationReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Customization")
		os.Exit(1)
	}

	// Each build of a profile any tenant installed: its bundle read and
	// verified once, the profile's spec written on its status for the app
	// Composition to read when a tenant runs that build.
	if err := (&controller.ProfileBuildReconciler{Definitions: held, Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ProfileBuild")
		os.Exit(1)
	}
	// The builds the catalog directory no longer declares and nothing runs
	// are deleted: the Application that applies the directory does not
	// prune.
	if err := mgr.Add(&controller.ProfileBuildSweep{Client: mgr.GetClient(), Reader: mgr.GetAPIReader()}); err != nil {
		setupLog.Error(err, "unable to add the profile build sweep")
		os.Exit(1)
	}
	// A Release whose install a provider-helm restart cut off is cleared, so
	// that provider-helm installs it again.
	if err := mgr.Add(&controller.InterruptedInstalls{
		Client:   mgr.GetClient(),
		Reader:   mgr.GetAPIReader(),
		Recorder: mgr.GetEventRecorderFor("interrupted-installs"), //nolint:staticcheck
	}); err != nil {
		setupLog.Error(err, "unable to add the repair of interrupted Helm installs")
		os.Exit(1)
	}

	if err := (&controller.PlatformSecurityPolicyReconciler{
		Definitions:       held,
		Client:            mgr.GetClient(),
		OperatorNamespace: layout.Namespace(layout.Control),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "PlatformSecurityPolicy")
		os.Exit(1)
	}

	if err := (&controller.AppGrantReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AppGrant")
		os.Exit(1)
	}

	// The account a tenant's apps are installed as, bound in each tenant
	// namespace (internal/controller/tenant_apps_helm.go).
	if err := (&controller.TenantAppsHelmReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TenantAppsHelm")
		os.Exit(1)
	}

	if err := (&controller.BrandingReconciler{Definitions: held, Client: mgr.GetClient(), KernelRealm: kernelRealmOrDefault(os.Getenv("KERNEL_REALM"))}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Branding")
		os.Exit(1)
	}

	// The system engines something on this cluster declares, for the
	// Cluster composition to compose (internal/controller/system_engines.go).
	if err := (&controller.SystemEnginesReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Namespace:   envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
		Recorder:    mgr.GetEventRecorderFor("system-engines"), //nolint:staticcheck
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "SystemEngines")
		os.Exit(1)
	}

	// The app instance of OpenFGA's database and the arbiter, while a
	// component declares an authorization store.
	if err := (&controller.AuthorizationEngineReconciler{
		Client: mgr.GetClient(),
		// The instance's credentials, in the vault the tenants' are kept in.
		Seeder:    tenantReconciler.Seeder,
		Namespace: envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
		Image:     os.Getenv("GENTIAN_IMAGE"),
		PlatformCaller: applifecycle.ServiceAccountUsername(
			envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)), os.Getenv("OPERATOR_SA")),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AuthorizationEngine")
		os.Exit(1)
	}

	// A failed ExternalSecret read again, when the secrets operator has not.
	if err := (&controller.ExternalSecretRetryReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ExternalSecretRetry")
		os.Exit(1)
	}

	// The TURN edge, while a component declares requires.services.turn.
	if err := (&controller.TURNEdgeReconciler{
		Client: mgr.GetClient(),
		// The shared secret, in the vault the tenants' credentials are kept in.
		Seeder:        tenantReconciler.Seeder,
		Namespace:     envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
		KernelDomain:  os.Getenv("KERNEL_DOMAIN"),
		ClusterIssuer: os.Getenv("TENANT_DNS01_CLUSTER_ISSUER"),
		Certificates:  os.Getenv("EDGE_CERTIFICATES"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TURNEdge")
		os.Exit(1)
	}

	// The egress policy of the model gateway's PostgreSQL, which names the
	// API server's addresses.
	if err := (&controller.ModelGatewayDatabaseEgressReconciler{
		Client:            mgr.GetClient(),
		NetworkPolicies:   controller.StoreNetworkPoliciesEnabled(),
		KubeAPIServerCIDR: controller.KubeAPIServerCIDR(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ModelGatewayDatabaseEgress")
		os.Exit(1)
	}

	// Beside every managed policy that admits the API server by address, a
	// CiliumNetworkPolicy that admits it by identity (#1918).
	if err := (&controller.APIServerTwinReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "APIServerTwin")
		os.Exit(1)
	}

	// The arbiter's table: which component's key opens which authorization
	// store, and the model each is decided against.
	if err := (&controller.AuthorizationTableReconciler{Definitions: held, Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "AuthorizationTable")
		os.Exit(1)
	}

	// What a run needs before it starts: each tenant's namespace for runs
	// and the dispatcher's table.
	if err := (&controller.RunsReconciler{
		Definitions: held, Client: mgr.GetClient(), ProgramImage: os.Getenv("GENTIAN_IMAGE"),
		Builds:            workspaceBuilds,
		Namespace:         envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
		DispatcherAccount: os.Getenv("DISPATCHER_SA"),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "Runs")
		os.Exit(1)
	}

	if err := (&controller.ConciergeLookupReconciler{
		Client:       mgr.GetClient(),
		KernelDomain: os.Getenv("KERNEL_DOMAIN"),
		KernelRealm:  kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
		TenancyMode:  tenancyMode,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "ConciergeLookup")
		os.Exit(1)
	}

	if err := (&controller.IntegrationBindingReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
		Seeder:      buildSeeder(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "IntegrationBinding")
		os.Exit(1)
	}

	tenantExportReconciler := &controller.TenantExportReconciler{
		Definitions:   held,
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Reconciler:    tenantReconciler,
		Authorization: arbiterPlatform,
		// The API reader, not the cached client: appVolumes explains why a
		// cached PVC read is how an export comes to hold an app offline
		// indefinitely with nothing in the log.
		VolumeReader: mgr.GetAPIReader(),
		// Logs are a subresource served as a stream, so they need a clientset
		// rather than the manager's client. Nil is tolerated by the reconciler;
		// a failure then reports that a Job failed and not why.
		LogTailer: buildLogTailer(mgr),
		// An app's own secrets go into a bundle from the operator's memory,
		// encrypted there: this is how it writes them.
		Bundles: &bundlestore.Store{Client: mgr.GetClient()},
		// The cluster's bundle signing key, read from the vault with the
		// operator's own identity. A restore checks bundles with it too.
		SigningKey: bundleSigningKey(),
	}
	if err := tenantExportReconciler.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TenantExport")
		os.Exit(1)
	}

	// What becomes of a removed person's mailbox: the registrar writes down
	// what whoever removed the person chose, and this carries it out beside
	// the mail server's volume, which the registrar cannot reach.
	if err := (&controller.MailboxRemovalReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Tenant:      tenantReconciler,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MailboxRemoval")
		os.Exit(1)
	}

	if err := (&controller.TenantRestoreReconciler{
		Definitions:   held,
		Client:        mgr.GetClient(),
		Scheme:        mgr.GetScheme(),
		Reconciler:    tenantExportReconciler,
		Authorization: arbiterPlatform,
		Tenant:        tenantReconciler,
		// The bundle's manifest is what a restore goes by; this is how the
		// operator reads it, with the credentials it holds for the store
		// the bundle sits in.
		Bundles: &bundlestore.Store{Client: mgr.GetClient()},
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TenantRestore")
		os.Exit(1)
	}
	// Nothing stays in the import bucket longer than a week, used or not.
	if err := mgr.Add(&bundlestore.Sweeper{
		Store:  &bundlestore.Store{Client: mgr.GetClient()},
		Client: mgr.GetClient(),
	}); err != nil {
		setupLog.Error(err, "unable to add the import bucket sweep")
		os.Exit(1)
	}

	if err := (&controller.BackupPolicyReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BackupPolicy")
		os.Exit(1)
	}

	if err := (&controller.BundleSourceReconciler{
		Definitions: held,
		Client:      mgr.GetClient(),
		Scheme:      mgr.GetScheme(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BundleSource")
		os.Exit(1)
	}
	if err := (&controller.BundleFetchReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "BundleFetch")
		os.Exit(1)
	}
	// A node that joins or gets its address is told to every load balancer
	// again (internal/controller/load_balancer_nodes.go).
	if err := (&controller.LoadBalancerNodes{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "LoadBalancerNodes")
		os.Exit(1)
	}

	// The authorization graph's structure: which tenants this cluster has and
	// which group holds which role over it.
	//
	// The director used to do this at its own start, with a token that could
	// write anything in the graph. Projecting declared state into cluster
	// state is the operator's work, and leaving the write capability with the
	// service that only has to READ the graph to make a decision is the part
	// that was wrong. Off entirely when no OpenFGA address is configured,
	// which is what a cluster with no authorization service runs.
	// Set where the rights store is configured; the lifecycle API relays
	// the director's sign-up decisions to it.
	var signUpAdmission *controller.SignUpAdmission
	if graph := authorizationGraph(setupLog); graph != nil {
		// The same client, for the entries of the store a tenant's backup
		// carries and a restore puts back: read and written by the operator,
		// which is the store's one writer.
		tenantReconciler.Rights = graph
		if err := (&controller.AuthzProjectionReconciler{
			Client:      mgr.GetClient(),
			Cluster:     os.Getenv("GENTIAN_DEPLOYMENTS_CLUSTER_ID"),
			Graph:       graph,
			Roles:       arbiterPlatform,
			RightsTaken: tenantReconciler.RightsTaken,
		}).SetupWithManager(mgr); err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "AuthzProjection")
			os.Exit(1)
		}
		// What only a realm sees happen to a person: somebody arriving
		// from another realm is given what the tenant declares for them,
		// and what a removed person held goes with them.
		arrivals := &controller.RealmArrivals{Client: mgr.GetClient(), Rights: graph, RightsTaken: tenantReconciler.RightsTaken}
		// What components keep for a person in the vault ends when the
		// realm says the person is gone. Without a vault there is nothing
		// kept.
		var departures membership.Departures
		if addr := os.Getenv("BAO_ADDR"); addr != "" {
			departures = &controller.PersonSecretsDepartures{
				Client: mgr.GetClient(),
				Vault:  secrets.NewKVClient(addr, envvar.Or("BAO_ROLE", "gentian-os-operator"), ""),
			}
		}
		// The accounts people made on a registration page, removed every
		// night where the tenant says so; the departures are told as the
		// listener would tell them.
		// What the desktop keeps for a person ends too: it is told, and
		// told again until it answered.
		desktopDepartures := &controller.DesktopDepartures{Client: mgr.GetClient()}
		if err := mgr.Add(desktopDepartures); err != nil {
			setupLog.Error(err, "unable to add the desktop departures")
			os.Exit(1)
		}
		expiryDepartures := []membership.Departures{arrivals, desktopDepartures}
		if departures != nil {
			expiryDepartures = append(expiryDepartures, departures)
		}
		// How a confirmed account comes in where a tenant queues or
		// approves: shared by the listener, the nightly runner and the
		// director's decisions (through the lifecycle API below).
		signUpAdmission = &controller.SignUpAdmission{
			Client:       mgr.GetClient(),
			Rights:       graph,
			Recorder:     mgr.GetEventRecorderFor("sign-up-admission"), //nolint:staticcheck
			KernelDomain: os.Getenv("KERNEL_DOMAIN"),
			TenancyMode:  tenancyMode,
		}
		for _, d := range expiryDepartures {
			signUpAdmission.Departures = append(signUpAdmission.Departures, d)
		}
		arrivals.Admission = signUpAdmission
		if err := mgr.Add(&controller.SignUpExpiry{
			Client:     mgr.GetClient(),
			Rights:     graph,
			Recorder:   mgr.GetEventRecorderFor("sign-up-expiry"), //nolint:staticcheck
			Departures: expiryDepartures,
			Admission:  signUpAdmission,
		}); err != nil {
			setupLog.Error(err, "unable to add the sign-up expiry")
			os.Exit(1)
		}
		listener, err := controller.NewMembershipListener(arrivals, slog.New(slog.NewJSONHandler(os.Stderr, nil)), arrivals, departures, desktopDepartures)
		if err != nil {
			setupLog.Error(err, "unable to create the membership listener")
			os.Exit(1)
		}
		if listener != nil {
			if err := mgr.Add(listener); err != nil {
				setupLog.Error(err, "unable to add the membership listener")
				os.Exit(1)
			}
			setupLog.Info("membership listener enabled", "addr", listener.Addr)
		}
	}

	// The tile catalogue: the kernel consoles this operator routes, plus every
	// exposure of an installed component whose profile declares a tile.
	//
	// The director used to carry this as a list compiled into its binary,
	// which is a second copy of facts the operator already holds and which no
	// installed app could add itself to without a director release.
	if err := (&controller.TileProjectionReconciler{
		Client:      mgr.GetClient(),
		Cluster:     envvar.Or("GENTIAN_DEPLOYMENTS_CLUSTER_ID", "default-cluster"),
		KernelRealm: kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
		// What a tenant's own domain is derived from: a link tile names the
		// tenant to the service it leads to.
		KernelDomain: os.Getenv("KERNEL_DOMAIN"),
		TenancyMode:  tenancyMode,
		// Whether the cluster offers an App Store, written beside the tiles.
		UsageStatisticsEnabled: usagestatistics.SettingsFromEnv().Active(),
		WatchClusterClaim:      true,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TileProjection")
		os.Exit(1)
	}

	if enableWebhook {
		(&webhook.TenantValidator{
			Client:       mgr.GetClient(),
			TenancyMode:  tenancyMode,
			KernelDomain: os.Getenv("KERNEL_DOMAIN"),
			// Default on. A cluster that has not proven its administrator can
			// write credentials is one where the recovery from a broken write
			// path is still cheap, and admitting tenants is what makes it
			// expensive — so the safe default is the one that keeps the exit open.
			GateOnHandover:    os.Getenv("HANDOVER_GATE_TENANTS") != "false",
			KernelRealm:       kernelRealmOrDefault(os.Getenv("KERNEL_REALM")),
			HandoverNamespace: envvar.Or("HANDOVER_NAMESPACE", envvar.Or("OPERATOR_NAMESPACE", layout.Namespace(layout.Control))),
		}).SetupWithManager(mgr)

	}

	if os.Getenv("APP_LIFECYCLE_ENABLED") != "false" {
		lifecycle, err := applifecycle.NewRunnableFromEnv(mgr, tenancyMode)
		if err != nil {
			setupLog.Error(err, "unable to create app lifecycle server")
			os.Exit(1)
		}
		if err := mgr.Add(lifecycle); err != nil {
			setupLog.Error(err, "unable to add app lifecycle server")
			os.Exit(1)
		}
		// Who holds what in a tenant is given and taken through this
		// listener, with the store client the projection writes with: the
		// operator stays the store's one writer.
		if tenantReconciler.Rights != nil {
			lifecycle.Server.Rights = tenantReconciler.Rights
			lifecycle.Server.Service.Rights = tenantReconciler.Rights
			lifecycle.Server.RightsChanged = tenantReconciler.RightsChanged
		}
		// What the check found, for the director to ask before it commits
		// and for an operations screen to show.
		lifecycle.Server.Definitions = definitions
		// Which placeable components go to which tenants, for the
		// director's placement worker to write into their manifests.
		lifecycle.Server.Placements = tenantReconciler.Placements
		// The nodes' architectures, for the director to refuse an app with
		// no build for one of them.
		lifecycle.Server.Architectures = applifecycle.NodeArchitectures(mgr.GetAPIReader())
		// Whether a tenant has mailboxes a token of its realm opens, for the
		// director to refuse an agent bridge that opens mailboxes elsewhere.
		lifecycle.Server.TokenMailboxes = controller.TenantTokenMailboxes(mgr.GetClient(), kernelRealmOrDefault(os.Getenv("KERNEL_REALM")))
		// The waiting accounts of sign-up tenants, listed and decided for
		// the director.
		if signUpAdmission != nil {
			lifecycle.Server.SignUps = signUpAdmission
		}
		setupLog.Info("app lifecycle API enabled", "addr", lifecycle.Server.Addr)
	}

	// The usage statistics report: what this cluster runs, told to the receiving
	// endpoint once a day, signed, and recorded where it can be read. Added
	// whether or not reporting is on, so that the log of every operator says
	// which it is; off, it sends nothing and starts no timer.
	if err := mgr.Add(&usagestatistics.Reporter{
		Client:    mgr.GetClient(),
		Reader:    mgr.GetAPIReader(),
		Namespace: envvar.Or("POD_NAMESPACE", layout.Namespace(layout.Control)),
		Settings:  usagestatistics.SettingsFromEnv(),
		Identity: usagestatistics.Identity{
			ClusterID:    os.Getenv("GENTIAN_DEPLOYMENTS_CLUSTER_ID"),
			KernelDomain: os.Getenv("KERNEL_DOMAIN"),
			TenancyMode:  tenancyMode,
		},
		Counter: &controller.UsageStatisticsCounts{Client: mgr.GetClient(), Rights: tenantReconciler.Rights},
		Key: func() (*usagestatistics.Key, error) {
			return usagestatistics.KeyFromFile(envvar.Or("USAGE_STATISTICS_KEY_FILE", "/etc/gentian/usage-statistics/signing_seed"))
		},
	}); err != nil {
		setupLog.Error(err, "unable to add the usage statistics reporter to manager")
		os.Exit(1)
	}

	// The kernel namespaces' network policies against the set this build
	// renders: what differs is exported for the monitoring stack's rules.
	// Only where the installer applies them (KERNEL_NETWORK_POLICIES).
	if os.Getenv("KERNEL_NETWORK_POLICIES") == "true" {
		if err := mgr.Add(&controller.KernelNetworkPolicyDrift{Reader: mgr.GetAPIReader()}); err != nil {
			setupLog.Error(err, "unable to add the kernel network policy comparison to manager")
			os.Exit(1)
		}
	}

	// The vault's daily snapshot: its bucket and key, and how old the newest
	// one is on the Cluster claim (status.openbaoSnapshots). The snapshot is
	// taken by the CronJob the chart puts in the vault's namespace.
	if controller.EnvBool("OPENBAO_SNAPSHOTS") {
		staleAfter, err := time.ParseDuration(envvar.Or("OPENBAO_SNAPSHOT_STALE_AFTER", "30h"))
		if err != nil {
			setupLog.Error(err, "OPENBAO_SNAPSHOT_STALE_AFTER is not a duration")
			os.Exit(1)
		}
		if err := mgr.Add(&controller.OpenBaoSnapshots{
			Client:     mgr.GetClient(),
			Reader:     mgr.GetAPIReader(),
			Seeder:     tenantReconciler.Seeder,
			Bucket:     envvar.Or("OPENBAO_SNAPSHOT_BUCKET", "gentian-openbao-snapshots"),
			StaleAfter: staleAfter,
			// The chart says false when it takes no snapshot of the seal.
			TransitDisabled: envvar.Or("OPENBAO_TRANSIT_SNAPSHOTS", "true") == "false",
		}); err != nil {
			setupLog.Error(err, "unable to add the vault snapshot report to manager")
			os.Exit(1)
		}
	}

	// No custodian here. It was a runnable of this manager, which put the
	// thing that sets credentials in the same process, under the same
	// ServiceAccount, as a controller whose own vault role reads every
	// secret. It is a Deployment of its own now (cmd/custodian).

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

// buildVersion is the commit this binary was built from, when the build
// recorded one. An image built from a copy of the sources without their git
// history records none, and the report then identifies the build by the
// digest of its definitions alone.
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && setting.Value != "" {
				return setting.Value
			}
		}
	}
	// An image built without the repository's history carries no revision;
	// the chart then names the build by the image tag it renders.
	return os.Getenv("GENTIAN_BUILD")
}

// ownPod names this pod, for the definitions check to record its findings
// against: an Event needs an object, and the operator's own pod is the one
// that is always there and where somebody asking "why is nothing being
// reconciled" looks. Nil outside a pod, which records no Event.
func ownPod() runtime.Object {
	namespace := os.Getenv("POD_NAMESPACE")
	name, err := os.Hostname()
	if namespace == "" || err != nil || name == "" {
		return nil
	}
	return &corev1.ObjectReference{APIVersion: "v1", Kind: "Pod", Namespace: namespace, Name: name}
}

// kernelRealmOrDefault returns realm if non-empty, otherwise "kernel".
func kernelRealmOrDefault(realm string) string {
	if realm == "" {
		return "kernel"
	}
	return realm
}

// buildSeeder constructs a secrets.Seeder backed by an OpenBao KV v2 client
// authenticated via the Kubernetes auth method. Required env vars:
//
//	BAO_ADDR  — OpenBao address (e.g. http://openbao.openbao.svc.cluster.local:8200)
//	BAO_ROLE  — Kubernetes auth role name (default: gentian-os-operator)
//
// On a cluster whose claim says secretMode: derived, every (tenant, app,
// category) credential the operator generates is computed with HKDF-SHA256
// from the platform master password and salt at secrets.MasterPasswordPath,
// so uninstalling and reinstalling an app yields the same credentials. The
// Seeder reads them when it first derives a value, not here: while they
// cannot be read, no credential is made and the reconcile that asked is
// retried. With secretMode: random the master password is not read and each
// credential is drawn from crypto/rand once and kept in OpenBao.
//
// Returns nil (with a warning) when BAO_ADDR is unset — in that mode
// reconcilers skip the seeding step and behave as they did pre-Inc 21a.
// This keeps envtest suites running without an OpenBao double and lets
// early cluster bring-up proceed in stages.
//
// What a missing vault means where credentials are to be destroyed is not
// decided here: see withoutVault.
func buildSeeder() *secrets.Seeder {
	baoAddr := os.Getenv("BAO_ADDR")
	if baoAddr == "" {
		if withoutVault() {
			setupLog.Info("running without a vault, as declared (GENTIAN_WITHOUT_VAULT=true): development and test only; nothing is seeded and nothing stored is destroyed")
		} else {
			setupLog.Error(nil, "BAO_ADDR is not set and GENTIAN_WITHOUT_VAULT is not true: nothing is seeded, and deleting a tenant will stop at the step that destroys its stored credentials until the operator can reach its vault")
		}
		return nil
	}
	role := os.Getenv("BAO_ROLE")
	if role == "" {
		role = "gentian-os-operator"
	}
	kv := secrets.NewKVClient(baoAddr, role, "")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// How a credential is made is the claim's to say (secretMode), and it is
	// asked each time one is made.
	mode := controller.ClusterSecretMode(bootClient())
	configured, modeErr := mode(ctx)
	if modeErr != nil {
		setupLog.Error(modeErr, "the secret mode could not be read; no credential is made until it can be")
	}
	setupLog.Info("secret seeder enabled",
		"bao_addr", baoAddr, "bao_role", role, "secretMode", configured)
	seeder := secrets.NewSeeder(kv, nil).WithMode(mode)
	// A check, not a gate: the operator starts either way, and the Seeder
	// reads again each time it is asked to make a credential.
	if modeErr == nil {
		if err := seeder.CheckDerivation(ctx); err != nil {
			setupLog.Error(err, "no credential can be made yet; reconciles that need one are retried until it can")
		}
	}
	return seeder
}

// bundleSigningKey reads the cluster's bundle signing key from the vault
// with the operator's own identity, each time a manifest is written or
// checked, so that a key written after the operator started is found. The
// key last read is kept: a vault that does not answer for a moment does not
// make a bundle unsigned.
func bundleSigningKey() func() (*backup.SigningKey, error) {
	baoAddr := os.Getenv("BAO_ADDR")
	if baoAddr == "" {
		return func() (*backup.SigningKey, error) { return nil, backup.ErrNoSigningKey }
	}
	kv := secrets.NewKVClient(baoAddr, envvar.Or("BAO_ROLE", "gentian-os-operator"), "")
	absent := func(err error) bool { return errors.Is(err, secrets.ErrNotFound) }
	var (
		mu   sync.Mutex
		last *backup.SigningKey
	)
	return func() (*backup.SigningKey, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		key, err := backup.SigningKeyFromVault(ctx, kv.Get, absent)
		mu.Lock()
		defer mu.Unlock()
		switch {
		case err == nil:
			last = key
		case last != nil && !errors.Is(err, backup.ErrNoSigningKey):
			return last, nil
		}
		return key, err
	}
}

// withoutVault is the operator's statement that it runs without a vault:
// GENTIAN_WITHOUT_VAULT=true, for a development or test set-up. Without the
// statement, having no vault is not a mode but a fault, and the acts that
// destroy stored credentials report it instead of passing over the step. A
// vault that is configured always wins: the statement only says what its
// absence means.
func withoutVault() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("GENTIAN_WITHOUT_VAULT")), "true")
}

// buildEdgeIngress constructs how traffic reaches this cluster, by NAME.
//
// The name is the key in kernel/platforms.yaml's edgeIngress table, which is
// also what decides the credential the installer asks for. One string, two
// consumers, so they cannot disagree. Which implementation that name maps to
// lives in the registry (internal/controller/edge_registry.go), not here, so
// adding an ingress never touches this function.
//
// There is no DNS half. external-dns writes this cluster's records -- every
// provider in kernel/platforms.yaml, from the HTTPRoutes this operator writes
// and from DNSEndpoint CRs for hostnames a tunneled Gateway cannot supply an
// address for. What an ingress contributes is the TARGET those records point
// at. See internal/controller/edge.go.
//
//	EDGE_INGRESS            – which one; defaults from NETWORK_MODE so an
//	                          existing cluster needs no new value
//	CF_TUNNEL_TOKEN         – the ingress credential, falling back to
//	                          CLOUDFLARE_API_TOKEN for single-token clusters
//	CLOUDFLARE_TUNNEL_CNAME – the tunnel to point at
//	CLOUDFLARE_ZONE_ID      – only to resolve the account when the next is unset
//	CLOUDFLARE_ACCOUNT_ID   – supplied, the ingress never reads the zone
func buildEdgeIngress() controller.EdgeIngress {
	name := os.Getenv("EDGE_INGRESS")
	if name == "" {
		// Follows networkMode, the only thing that decides it today. A
		// static-ip cluster routes by LoadBalancer address and programs no
		// ingress; anything else is the tunnel.
		if os.Getenv("NETWORK_MODE") == "static-ip" {
			name = "none"
		} else {
			name = "cf-tunnel"
		}
	}

	token := os.Getenv("CF_TUNNEL_TOKEN")
	separate := token != ""
	if token == "" {
		token = os.Getenv("CLOUDFLARE_API_TOKEN")
	}

	ing, err := controller.BuildEdgeIngress(name, controller.EdgeIngressConfig{
		Token:   token,
		Target:  os.Getenv("CLOUDFLARE_TUNNEL_CNAME"),
		Zone:    os.Getenv("CLOUDFLARE_ZONE_ID"),
		Account: os.Getenv("CLOUDFLARE_ACCOUNT_ID"),
	})
	if err != nil {
		// Named but unbuildable is a configuration error, and continuing would
		// route nothing while looking like a cluster that programs no ingress.
		setupLog.Error(err, "edge ingress is configured but could not be built", "edge_ingress", name)
		return nil
	}
	if ing == nil {
		setupLog.Info("no edge ingress; traffic is expected to reach the gateway directly",
			"edge_ingress", name)
		return nil
	}
	setupLog.Info("edge ingress enabled",
		"edge_ingress", name,
		"separate_token", separate,
		"account_id_supplied", os.Getenv("CLOUDFLARE_ACCOUNT_ID") != "")
	return ing
}

// envDuration reads a Go duration from the environment, falling back when it is
// unset or unparseable.
//
// A malformed value falls back rather than exiting: the sampler's interval is
// an operational preference, and refusing to start the whole operator over a
// mistyped "15min" would turn a cosmetic error into an outage.
func envDuration(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	parsed, err := time.ParseDuration(v)
	if err != nil || parsed <= 0 {
		setupLog.Info("ignoring unparseable duration; using the default",
			"key", key, "value", v, "default", def)
		return def
	}
	return parsed
}
