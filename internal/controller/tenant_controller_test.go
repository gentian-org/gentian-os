/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package controller_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/controller"
	"github.com/gentian-org/gentian-os/internal/layout"
	"github.com/gentian-org/gentian-os/internal/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// testClient is the shared client used by all tests in this package.
var testClient client.Client

// envtestWaitTimeout is the default poll deadline for controller envtest waits.
//
// 140 t.Parallel() tests share one manager and one envtest apiserver, so a test
// that loses the scheduling race against the others exceeds a short deadline
// and fails with "timed out waiting for condition" — and which test loses is
// arbitrary. That makes a red build in this package ambiguous: a regression and
// a starved runner are indistinguishable without re-running, which is the worst
// property a suite can have.
//
// Three minutes is a bound on being starved, not on being wrong. These waits
// poll reconcile loops rather than burn CPU, so the extra ceiling costs nothing
// on a healthy run — it is only reached when the answer was never coming, and a
// genuinely hung reconciler still reports, just later.
const envtestWaitTimeout = 3 * time.Minute

// tenantReadyTimeout is an alias for Phase=Ready waits (same ceiling as job waits).
const tenantReadyTimeout = envtestWaitTimeout

// jobAppearTimeout is an alias for waits on Job creation or intermediate conditions.
const jobAppearTimeout = envtestWaitTimeout

// dataPlaneManualTestTenants lists tenants whose data-plane Jobs are completed
// manually in reconciler tests (redis/pg/mariadb/s3 assertions).
var dataPlaneManualTestTenants = map[string]struct{}{
	"cacheready":   {},
	"storageready": {},
	"mariaready":   {},
	"dbcreate":     {},
	"rolejob":      {},
	"dbready":      {},
	"dbdelete":     {},
}

// deleteCleanupSettleWindow is how long a delete-cleanup Job is left alone
// before the auto-completer marks it succeeded, so a test polling for it can
// actually see it. Comfortably more than the 200ms poll in waitFor, and small
// enough to stay far inside the three-minute envtest ceiling.
const deleteCleanupSettleWindow = 1500 * time.Millisecond

// deleteCleanupManualTestTenants lists tenants whose delete-cleanup Jobs must not be
// auto-completed so tests can observe Job creation.
var deleteCleanupManualTestTenants = map[string]struct{}{
	"storagedelete": {},
}

// deleteRetainManualTestTenants lists tenants that assert Retain cleanup Job creation.
var deleteRetainManualTestTenants = map[string]struct{}{
	"identretain": {},
}

func provisioningJobTenant(jobName string) (tenant string, ok bool) {
	for _, prefix := range []string{
		"cache-acl-",
		"pg-role-",
		"mariadb-setup-",
		"s3-bucket-",
	} {
		if strings.HasPrefix(jobName, prefix) {
			rest := strings.TrimPrefix(jobName, prefix)
			if idx := strings.Index(rest, "-"); idx > 0 {
				return rest[:idx], true
			}
			return rest, true
		}
	}
	return "", false
}

func shouldAutoCompleteProvisioningJob(jobName string) bool {
	tenant, ok := provisioningJobTenant(jobName)
	if !ok {
		return false
	}
	if _, manual := dataPlaneManualTestTenants[tenant]; manual {
		switch {
		case strings.HasPrefix(jobName, "cache-acl-"):
			return false
		case strings.HasPrefix(jobName, "pg-role-"):
			// Portal shell DB is required for every tenant; manual data-plane tests
			// control app-specific role jobs only.
			if strings.HasSuffix(jobName, "-shell") {
				return true
			}
			return false
		case strings.HasPrefix(jobName, "mariadb-setup-"):
			return false
		case strings.HasPrefix(jobName, "s3-bucket-"):
			return false
		}
	}
	return true
}

func deleteCleanupJobTenant(jobName string) (tenant string, ok bool) {
	for _, prefix := range []string{
		"keycloak-realm-delete-",
		"keycloak-realm-disable-",
		"mariadb-delete-",
		"s3-delete-",
		"cache-acl-delete-",
	} {
		if strings.HasPrefix(jobName, prefix) {
			rest := strings.TrimPrefix(jobName, prefix)
			if idx := strings.Index(rest, "-"); idx > 0 {
				return rest[:idx], true
			}
			return rest, true
		}
	}
	return "", false
}

func shouldAutoCompleteDeleteCleanupJob(jobName string) bool {
	tenant, ok := deleteCleanupJobTenant(jobName)
	if !ok {
		return false
	}
	if _, manual := deleteCleanupManualTestTenants[tenant]; manual {
		return false
	}
	_, manual := deleteRetainManualTestTenants[tenant]
	return !manual
}

// waitForTenantConditionTrue polls until the tenant has condType=True.
func waitForTenantConditionTrue(t *testing.T, tenantName, condType string) *gentianov1alpha1.Tenant {
	t.Helper()
	updated := &gentianov1alpha1.Tenant{}
	waitFor(t, tenantReadyTimeout, func() bool {
		if err := testClient.Get(context.Background(), types.NamespacedName{Name: tenantName}, updated); err != nil {
			return false
		}
		for _, c := range updated.Status.Conditions {
			if c.Type == condType && c.Status == metav1.ConditionTrue {
				return true
			}
		}
		return false
	})
	return updated
}

// waitForTenantConditionReason polls until the tenant has a status condition
// with the given type and reason (reconciler gates on conditions, not Job creation order).
func waitForTenantConditionReason(t *testing.T, tenantName, condType, reason string) {
	t.Helper()
	waitFor(t, jobAppearTimeout, func() bool {
		tenant := &gentianov1alpha1.Tenant{}
		if err := testClient.Get(context.Background(), types.NamespacedName{Name: tenantName}, tenant); err != nil {
			return false
		}
		for _, c := range tenant.Status.Conditions {
			if c.Type == condType && c.Reason == reason {
				return true
			}
		}
		return false
	})
}

func markJobSucceeded(job *batchv1.Job) {
	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.CompletionTime = &now
	job.Status.Succeeded = 1
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastProbeTime: now, LastTransitionTime: now},
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastProbeTime: now, LastTransitionTime: now},
	}
}

// startFakeKeycloak stands in for the Keycloak Admin REST API. envtest has no
// real Keycloak, but the tenant reconcile now calls the Admin REST API
// in-process (browser security headers in the SharedKernel stage, app-admin
// group membership in the AppsAndEdge stage). Without a reachable endpoint the
// SharedKernel stage requeues forever and tenants never reach Ready. The
// handler issues admin tokens, accepts realm updates (204), returns empty
// arrays for group/member/user list queries, and answers a realm's discovery
// document and signing keys. The realm itself reads as
// an empty object, so its settings are always written.
func startFakeKeycloak() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/realms/master/protocol/openid-connect/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"test-admin-token","expires_in":300}`)
	})
	mux.HandleFunc("/admin/realms/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			// The realm itself is an object, read before its settings are
			// written; everything below it here is a list.
			if !strings.Contains(strings.TrimPrefix(r.URL.Path, "/admin/realms/"), "/") {
				_, _ = io.WriteString(w, `{}`)
				return
			}
			_, _ = io.WriteString(w, `[]`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// What the mail server's configuration is written from: a realm's issuer
	// and its signing keys.
	mux.HandleFunc("/realms/", func(w http.ResponseWriter, r *http.Request) {
		realm, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/realms/"), "/")
		w.Header().Set("Content-Type", "application/json")
		switch rest {
		case ".well-known/openid-configuration":
			_, _ = io.WriteString(w, `{"issuer":"https://id.test.example/realms/`+realm+`"}`)
		case "protocol/openid-connect/certs":
			_, _ = io.WriteString(w, `{"keys":[{"kid":"k-`+realm+`","alg":"RS256","use":"sig","kty":"RSA","n":"AQAB","e":"AQAB"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return httptest.NewServer(mux)
}

// TestMain sets up a single envtest environment and controller manager shared
// across all tests. Each test creates its own Tenant with a unique name.
func TestMain(m *testing.M) {
	// Controller logs are discarded by default: 158 parallel tests share this
	// manager, so the combined output runs to megabytes and buries the test
	// output that matters.
	//
	// They are also the only record of why a tenant did not converge, and the
	// failures worth diagnosing here are the intermittent ones — a wait that
	// times out once and passes on a rerun, leaving nothing behind to read.
	// GENTIAN_TEST_LOG names a file to keep this run's logs in, so a loop
	// reproducing a flake can hold on to the log of whichever run failed:
	//
	//	GENTIAN_TEST_LOG=/tmp/ctrl.log go test ./internal/controller/
	logSink := io.Discard
	if path := os.Getenv("GENTIAN_TEST_LOG"); path != "" {
		fh, err := os.Create(path)
		if err != nil {
			panic(fmt.Sprintf("GENTIAN_TEST_LOG=%s: %v", path, err))
		}
		defer func() { _ = fh.Close() }()
		logSink = fh
	}
	ctrl.SetLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(logSink)))

	binDir := "/tmp/envtest-bins/k8s/1.32.0-linux-amd64"
	if v := os.Getenv("KUBEBUILDER_ASSETS"); v != "" {
		binDir = v
	}

	if err := gentianov1alpha1.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
	if err := networkingv1.AddToScheme(scheme.Scheme); err != nil {
		panic(err)
	}
	if err := gatewayv1.Install(scheme.Scheme); err != nil {
		panic(err)
	}

	env := &envtest.Environment{
		CRDDirectoryPaths: []string{
			filepath.Join("..", "..", "config", "crd"),
		},
		BinaryAssetsDirectory: binDir,
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := env.Start()
	if err != nil {
		panic(err)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		panic(err)
	}

	if err := (&controller.TenantReconciler{
		Client:                   mgr.GetClient(),
		APIReader:                mgr.GetAPIReader(),
		Scheme:                   mgr.GetScheme(),
		KernelDomain:             "platform.example.test",
		TenantDNS01ClusterIssuer: "letsencrypt-dns01-cloudflare",
		KernelRealm:              "kernel",
		// The mail tests assert the shared Postfix AND Dovecot artifacts, which
		// is what kernel mode provisions. With this unset the suite would run as
		// external, where Dovecot is deliberately not configured at all.
		MailServiceMode: "internal",
		// This suite has no vault, and says so: without the statement a
		// tenant's deletion stops at the step that destroys its stored
		// credentials, which is what a deployment missing its vault must do.
		WithoutVault: true,
	}).SetupWithManager(mgr); err != nil {
		panic(err)
	}

	testClient = mgr.GetClient()

	ctx, cancel := context.WithCancel(context.Background())
	startXTenantShellSimulator(ctx, testClient)
	startTenantProvisioningJobSimulator(ctx, testClient)
	startNamespaceFinalizer(ctx, testClient)
	go func() { _ = mgr.Start(ctx) }()

	// Stand in for Crossplane and provider-keycloak, which do not run here.
	//
	// The mail path waits for the tenant's Dovecot OIDC client to be Ready before
	// it writes Dovecot's realm auth config, because that config carries the
	// client secret and introspection URL and is useless pointed at a client that
	// does not exist. On a real cluster the Composition creates the client and the
	// provider marks it Ready; under envtest nothing does either, so the wait
	// never ends and every tenant stops at mail.
	//
	// It has to do both halves, because neither runs here: create the client the
	// Composition would create for each XTenant, and mark it Ready the way the
	// provider would. Marking alone was not enough — with no Crossplane there is
	// nothing to mark, so the wait never ended.
	go fakeKeycloakClientProvider(ctx, mgr.GetClient())

	// The authentication namespace: the identity reconciler's Keycloak Jobs.
	if err := testClient.Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: layout.Namespace(layout.Authentication)},
	}); err != nil {
		panic(err)
	}

	// The platform namespaces tenant provisioning writes to, one per function
	// (internal/controller/namespaces.go): identity Jobs in the authentication
	// namespace, the Gateway and its reference grants at the edge, the
	// provisioning ConfigMap in the provisioning one, and each data-plane Job
	// beside its system service.
	for _, ns := range testPlatformNamespaces[1:] {
		if err := testClient.Create(context.Background(), &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: ns},
		}); err != nil {
			panic(err)
		}
	}

	// dovecot-admin Secret provides OIDC + doveadm credentials for shared Dovecot.
	if err := testClient.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "dovecot-admin", Namespace: "system-mail"},
		Data: map[string][]byte{
			"doveadm_password":   []byte("test-doveadm-password"),
			"oidc_client_secret": []byte("test-oidc-secret"),
		},
	}); err != nil {
		panic(err)
	}

	// keycloak-admin Secret provides the Keycloak URL for OIDC token introspection
	// and Admin REST calls. Point it at the in-process fake so reconcile stages
	// that talk to Keycloak (browser security headers, app-admin membership)
	// succeed under envtest.
	fakeKC := startFakeKeycloak()
	if err := testClient.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "keycloak-admin", Namespace: layout.Namespace(layout.Authentication)},
		Data: map[string][]byte{
			"url":           []byte(fakeKC.URL),
			"client_id":     []byte("kcadmin"),
			"client_secret": []byte("test-kc-password"),
		},
	}); err != nil {
		panic(err)
	}

	// The kernel OIDCPackCatalog, as the operator chart ships it. Selfhosted mail
	// resolves the gentian-dovecot service pack from it to provision the client
	// Dovecot introspects IMAP XOAUTH2 tokens with, so without it every tenant
	// using mail waits on a catalog that never arrives.
	if err := testClient.Create(context.Background(), &gentianov1alpha1.OIDCPackCatalog{
		ObjectMeta: metav1.ObjectMeta{Name: "gentian-kernel"},
		Spec: gentianov1alpha1.OIDCPackCatalogSpec{
			Packs: map[string]gentianov1alpha1.OIDCPackSpec{
				"gentian-dovecot": {ServiceClient: true},
			},
		},
	}); err != nil {
		panic(err)
	}

	// s3-admin Secret is required by S3 provisioning Jobs in the kernel namespace.
	if err := testClient.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-admin", Namespace: "system-s3"},
		Data: map[string][]byte{
			"endpoint":  []byte("http://s3.system-s3.svc:9000"),
			"accessKey": []byte("s3admin"),
			"secretKey": []byte("s3admin"),
		},
	}); err != nil {
		panic(err)
	}

	catalogRaw, err := os.ReadFile(filepath.Join("..", "oidc", "testdata", "minimal-oidc-catalog.yaml"))
	if err != nil {
		panic(err)
	}
	var oidcCatalog gentianov1alpha1.OIDCPackCatalog
	if err := yaml.Unmarshal(catalogRaw, &oidcCatalog); err != nil {
		panic(err)
	}
	if err := testClient.Create(context.Background(), &oidcCatalog); err != nil {
		panic(err)
	}

	// Auto-complete Keycloak Jobs and data-plane provisioning Jobs for tests that
	// do not assert job ordering manually.
	go func() {
		for {
			time.Sleep(50 * time.Millisecond)
			var jobs batchv1.JobList
			for _, ns := range testPlatformNamespaces {
				var page batchv1.JobList
				if err := testClient.List(context.Background(), &page, client.InNamespace(ns)); err == nil {
					jobs.Items = append(jobs.Items, page.Items...)
				}
			}
			{
				for _, job := range jobs.Items {
					j := job // copy loop variable
					if j.Status.Succeeded > 0 {
						continue
					}
					name := j.Name
					// A test that asserts "deleting the Tenant creates this
					// cleanup Job" is otherwise racing this loop. The reconciler
					// creates the Job, this marks it succeeded within 50ms, the
					// reconciler advances the deletion chain on its next pass,
					// and purgeTenantKernelResources removes the finished Job
					// when the chain ends — all of which fits between two of the
					// test's 200ms polls, leaving the Job it waited for created
					// and destroyed unseen. It surfaced as a three-minute
					// timeout in whichever deletion test lost the race that run,
					// which is why it read as flaky infrastructure.
					//
					// Holding a delete-cleanup Job for a moment before
					// completing it keeps it observable for several polls. The
					// Job is still completed, so the chain still advances on its
					// own and every downstream assertion — Memcached teardown,
					// the Tenant disappearing, Jobs being purged, and the
					// orphaned Job a post-purge reconcile can re-create — still
					// happens without a test having to drive it.
					if _, isCleanup := deleteCleanupJobTenant(name); isCleanup {
						if time.Since(j.CreationTimestamp.Time) < deleteCleanupSettleWindow {
							continue
						}
					}
					autoKeycloak := strings.HasPrefix(name, "keycloak-")
					autoProv := shouldAutoCompleteProvisioningJob(name)
					autoDeleteCleanup := shouldAutoCompleteDeleteCleanupJob(name)
					if !autoKeycloak && !autoProv && !autoDeleteCleanup {
						continue
					}
					if autoDeleteCleanup && strings.Contains(name, "realm-disable") {
						// identretain asserts disable Job creation before completion.
						if strings.Contains(name, "identretain") {
							continue
						}
					}
					if autoKeycloak && (strings.Contains(name, "clienttest") || strings.Contains(name, "admintest") || strings.Contains(name, "identretain") || strings.Contains(name, "del-tenant")) {
						// These tests control Keycloak job timing or test deletion flows.
						continue
					}
					markJobSucceeded(&j)
					for attempt := 0; attempt < 3; attempt++ {
						if err := testClient.Status().Update(context.Background(), &j); err == nil {
							break
						} else if k8serrors.IsConflict(err) {
							time.Sleep(20 * time.Millisecond)
							if err := testClient.Get(context.Background(), types.NamespacedName{Name: name, Namespace: j.Namespace}, &j); err != nil {
								break
							}
							if j.Status.Succeeded > 0 {
								break
							}
							markJobSucceeded(&j)
						}
					}
				}
			}
		}
	}()

	// Memcached Deployments are created from tenant data-plane manifests; envtest has
	// no kubelet to mark them ready, so integration tests would stall in CacheReady.
	go func() {
		for {
			time.Sleep(50 * time.Millisecond)
			var deps appsv1.DeploymentList
			if err := testClient.List(context.Background(), &deps); err != nil {
				continue
			}
			for _, dep := range deps.Items {
				if dep.Name != "memcached" || dep.Status.ReadyReplicas > 0 {
					continue
				}
				if !strings.HasPrefix(dep.Namespace, "tenant-") {
					continue
				}
				patchDeploymentReady(context.Background(), testClient, dep.Namespace, dep.Name)
			}
		}
	}()

	code := m.Run()

	cancel()
	fakeKC.Close()
	_ = env.Stop()
	os.Exit(code)
}

// waitFor polls cond every 200ms until it returns true or timeout elapses.
// It logs progress every 5s so CI output shows the test is alive.
// waitForKernelJob waits for a Job to appear in the kernel namespace and, on
// timeout, reports what was actually there rather than "timed out waiting for
// condition".
//
// Every cleanup-Job wait here used the bare condition form, so each time one
// flaked the output said only that a condition never came true. The
// explanations need different fixes and the run keeps none of the evidence that
// separates them: the Job was never created, or it was created and already
// purged, or the Tenant finished deleting without getting that far. Reporting
// the tenant's surviving kernel Jobs and whether the Tenant outlived the wait
// tells them apart from a single failed run.
func waitForKernelJob(t *testing.T, jobName, tenantName string) *batchv1.Job {
	t.Helper()
	ctx := context.Background()
	deadline := time.Now().Add(jobAppearTimeout)
	for {
		if found := getPlatformJob(ctx, jobName); found != nil {
			return found
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	list := &batchv1.JobList{}
	for _, ns := range testPlatformNamespaces {
		page := &batchv1.JobList{}
		_ = testClient.List(ctx, page, client.InNamespace(ns))
		list.Items = append(list.Items, page.Items...)
	}
	present := make([]string, 0, len(list.Items))
	for i := range list.Items {
		if list.Items[i].Labels[meta.TenantLabel] == tenantName {
			present = append(present, list.Items[i].Name)
		}
	}
	tenantAlive := testClient.Get(ctx, types.NamespacedName{Name: tenantName}, &gentianov1alpha1.Tenant{}) == nil

	t.Fatalf("Job %q never appeared in %s within %s\n\tkernel Jobs still labelled for tenant %q: %v\n\tTenant object still present: %v",
		jobName, testPlatformNamespaces, jobAppearTimeout, tenantName, present, tenantAlive)
	return nil
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	logEvery := 5 * time.Second
	nextLog := time.Now().Add(logEvery)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			break
		}
		if time.Now().After(nextLog) {
			t.Logf("still waiting... (%s remaining)", time.Until(deadline).Round(time.Second))
			nextLog = time.Now().Add(logEvery)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("timed out waiting for condition")
	}
}

// ----- Tests -----------------------------------------------------------------

func TestTenantReconciler_CreatesNamespace(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "acme"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "GTN Demo",
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	ns := &corev1.Namespace{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-acme"}, ns) == nil
	})

	if ns.Labels["gentianos.io/tenant"] != "acme" {
		t.Errorf("expected tenant label acme, got %q", ns.Labels["gentianos.io/tenant"])
	}
	if ns.Labels["app.kubernetes.io/managed-by"] != "gentian-os" {
		t.Errorf("expected managed-by label, got %q", ns.Labels["app.kubernetes.io/managed-by"])
	}
}

func TestTenantReconciler_SetsStatusReady(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "beta"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Beta Co",
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	updated := &gentianov1alpha1.Tenant{}
	waitFor(t, tenantReadyTimeout, func() bool {
		_ = testClient.Get(context.Background(), types.NamespacedName{Name: "beta"}, updated)
		return updated.Status.Phase == gentianov1alpha1.TenantPhaseReady
	})

	if !apimeta.IsStatusConditionTrue(updated.Status.Conditions, gentianov1alpha1.TenantConditionEstablished) {
		t.Errorf("a Ready tenant does not say that it has been Ready: %+v", updated.Status.Conditions)
	}
	if updated.Status.Namespace != "tenant-beta" {
		t.Errorf("expected status.namespace tenant-beta, got %q", updated.Status.Namespace)
	}

	var nsReadyCond *metav1.Condition
	for i := range updated.Status.Conditions {
		if updated.Status.Conditions[i].Type == "NamespaceReady" {
			nsReadyCond = &updated.Status.Conditions[i]
			break
		}
	}
	if nsReadyCond == nil {
		t.Fatal("expected NamespaceReady condition")
	}
	if nsReadyCond.Status != metav1.ConditionTrue {
		t.Errorf("expected NamespaceReady=True, got %v", nsReadyCond.Status)
	}
}

func TestTenantReconciler_AppliesResourceQuota(t *testing.T) {
	t.Parallel()
	storage := resource.MustParse("50Gi")
	cpu := resource.MustParse("4")
	memory := resource.MustParse("8Gi")

	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "gamma"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Gamma Inc",
			Quotas: &gentianov1alpha1.TenantQuotas{
				Storage: &storage,
				CPU:     &cpu,
				Memory:  &memory,
			},
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	rq := &corev1.ResourceQuota{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-quota", Namespace: "tenant-gamma"}, rq) == nil
	})

	if rq.Spec.Hard[corev1.ResourceRequestsStorage] != storage {
		t.Errorf("storage quota mismatch: got %v", rq.Spec.Hard[corev1.ResourceRequestsStorage])
	}
	if rq.Spec.Hard[corev1.ResourceLimitsCPU] != cpu {
		t.Errorf("cpu quota mismatch: got %v", rq.Spec.Hard[corev1.ResourceLimitsCPU])
	}
}

func TestTenantReconciler_AppliesLimitRange(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "delta"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Delta Ltd",
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	lr := &corev1.LimitRange{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-limits", Namespace: "tenant-delta"}, lr) == nil
	})

	if len(lr.Spec.Limits) == 0 {
		t.Fatal("expected at least one LimitRange item")
	}
	item := lr.Spec.Limits[0]
	if item.Type != corev1.LimitTypeContainer {
		t.Errorf("expected Container limit type, got %v", item.Type)
	}
	if _, ok := item.Default[corev1.ResourceCPU]; !ok {
		t.Error("expected default CPU limit")
	}
}

func TestTenantReconciler_AppliesNetworkPolicy(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "epsilon"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Epsilon GmbH",
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	np := &networkingv1.NetworkPolicy{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-isolation", Namespace: "tenant-epsilon"}, np) == nil
	})

	if len(np.Spec.Ingress) == 0 {
		t.Fatal("expected ingress rules")
	}
	if len(np.Spec.Egress) == 0 {
		t.Fatal("expected egress rules")
	}
	if !containsPolicyType(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
		t.Error("expected Ingress policy type")
	}
	if !containsPolicyType(np.Spec.PolicyTypes, networkingv1.PolicyTypeEgress) {
		t.Error("expected Egress policy type")
	}
}

func TestTenantReconciler_ProfilesMissingBlocksProvisioning(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "missing-profile"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Missing Profile Co",
			Apps: []gentianov1alpha1.TenantApp{
				{Profile: "does-not-exist"},
			},
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	updated := &gentianov1alpha1.Tenant{}
	waitFor(t, jobAppearTimeout, func() bool {
		_ = testClient.Get(context.Background(), types.NamespacedName{Name: "missing-profile"}, updated)
		return updated.Status.Phase == gentianov1alpha1.TenantPhaseDegraded
	})

	if updated.Status.Phase != gentianov1alpha1.TenantPhaseDegraded {
		t.Fatalf("expected Phase=Degraded, got %v", updated.Status.Phase)
	}

	var appsCond *metav1.Condition
	for i := range updated.Status.Conditions {
		if updated.Status.Conditions[i].Type == "AppsReady" {
			appsCond = &updated.Status.Conditions[i]
			break
		}
	}
	if appsCond == nil {
		t.Fatal("expected AppsReady condition")
	}
	if appsCond.Reason != "ProfileNotFound" {
		t.Errorf("expected AppsReady reason ProfileNotFound, got %q", appsCond.Reason)
	}

	ns := &corev1.Namespace{}
	err := testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-missing-profile"}, ns)
	if err == nil {
		t.Fatal("expected tenant namespace to not be created when profiles are missing")
	}
	if !k8serrors.IsNotFound(err) {
		t.Fatalf("expected NotFound for tenant namespace, got: %v", err)
	}
}

func TestTenantReconciler_CustomNamespace(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "zeta"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Zeta Corp",
			Isolation:   &gentianov1alpha1.TenantIsolation{Namespace: "zeta-custom"},
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	ns := &corev1.Namespace{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "zeta-custom"}, ns) == nil
	})

	if ns.Labels["gentianos.io/tenant"] != "zeta" {
		t.Errorf("expected tenant label zeta, got %q", ns.Labels["gentianos.io/tenant"])
	}
}

func TestTenantReconciler_DeleteRetainKeepsNamespace(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "retainer"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName:    "Retainer LLC",
			DeletionPolicy: gentianov1alpha1.DeletionPolicyRetain,
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	// Wait for namespace to exist
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-retainer"}, &corev1.Namespace{}) == nil
	})

	// Delete the tenant
	if err := testClient.Delete(context.Background(), tenant); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	// For Retain policy deleteIdentity is a no-op: retainer has no apps so no realm was provisioned.

	// Wait for Tenant CR to be gone (finalizer removed)
	waitFor(t, tenantReadyTimeout, func() bool {
		err := testClient.Get(context.Background(), types.NamespacedName{Name: "retainer"}, &gentianov1alpha1.Tenant{})
		return err != nil // NotFound = gone
	})

	// Namespace must still exist
	ns := &corev1.Namespace{}
	if err := testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-retainer"}, ns); err != nil {
		t.Errorf("namespace should be retained after Retain delete, but got error: %v", err)
	}
}

func TestTenantReconciler_DeleteDeleteRemovesNamespace(t *testing.T) {
	t.Parallel()
	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "destroyer"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName:    "Destroyer Co",
			DeletionPolicy: gentianov1alpha1.DeletionPolicyDelete,
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}

	// Wait for namespace to be created
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-destroyer"}, &corev1.Namespace{}) == nil
	})

	// Delete the tenant
	if err := testClient.Delete(context.Background(), tenant); err != nil {
		t.Fatalf("delete tenant: %v", err)
	}
	// For Delete policy deleteIdentity creates cleanup jobs.
	// Stores go before the realm (backup.TeardownOrder), and a purge always
	// removes the backup bucket: that Job has to finish for the rest to follow.
	go markJobCompleteWhenReady("s3-delete-destroyer-gentian-backup", "system-s3")
	go markJobCompleteWhenReady("keycloak-realm-delete-destroyer", layout.Namespace(layout.Authentication))

	// Wait for Tenant CR to be gone
	waitFor(t, tenantReadyTimeout, func() bool {
		err := testClient.Get(context.Background(), types.NamespacedName{Name: "destroyer"}, &gentianov1alpha1.Tenant{})
		return err != nil
	})

	// The namespace is gone, not merely terminating: the Tenant's finalizer
	// comes off only once it is, because every volume of the tenant is in it.
	ns := &corev1.Namespace{}
	err := testClient.Get(context.Background(), types.NamespacedName{Name: "tenant-destroyer"}, ns)
	if err == nil {
		t.Errorf("the tenant is gone while its namespace is still there (deletionTimestamp %v)", ns.DeletionTimestamp)
	}
}

// TestTenantReconciler_DataPlaneRedisAndPostgresJobs verifies a tenant with both
// cache and database profiles triggers kernel Jobs for each data-plane engine.
func TestTenantReconciler_DataPlaneRedisAndPostgresJobs(t *testing.T) {
	t.Parallel()
	pgProfile := newPostgresProfile("combo-pg")
	redisProfile := newRedisProfile("combo-redis")
	for _, p := range []*gentianov1alpha1.ComponentProfile{pgProfile, redisProfile} {
		if err := testClient.Create(context.Background(), p); err != nil {
			t.Fatalf("create ComponentProfile: %v", err)
		}
		t.Cleanup(func() { _ = testClient.Delete(context.Background(), p) })
	}

	tenant := &gentianov1alpha1.Tenant{
		ObjectMeta: metav1.ObjectMeta{Name: "combodp"},
		Spec: gentianov1alpha1.TenantSpec{
			DisplayName: "Combo DP Co",
			Apps: []gentianov1alpha1.TenantApp{
				{Profile: "combo-pg"},
				{Profile: "combo-redis"},
			},
		},
	}
	if err := testClient.Create(context.Background(), tenant); err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	t.Cleanup(func() { _ = testClient.Delete(context.Background(), tenant) })

	pgJob := &batchv1.Job{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(),
			types.NamespacedName{Name: "pg-role-combodp-combo-pg", Namespace: "system-postgresql"}, pgJob) == nil
	})
	redisJob := &batchv1.Job{}
	waitFor(t, jobAppearTimeout, func() bool {
		return testClient.Get(context.Background(),
			types.NamespacedName{Name: "cache-acl-combodp-combo-redis", Namespace: "system-cache"}, redisJob) == nil
	})
}

// containsPolicyType checks if the policy type is in the list.
func containsPolicyType(types []networkingv1.PolicyType, t networkingv1.PolicyType) bool {
	for _, pt := range types {
		if pt == t {
			return true
		}
	}
	return false
}

// fakeKeycloakClientProvider stands in for Crossplane and provider-keycloak.
//
// For every Tenant it ensures the Dovecot OIDC client the tenant Composition
// declares exists, and marks it Ready as the provider would. Polling rather than
// watching: the manager cache is already running by then, and a poll is easier to
// reason about in a test binary than another informer racing setup.
//
// Keyed off Tenant, not XTenant. The Composition names the client after the
// XTenant, and the two names are the same — but nothing creates an XTenant in
// envtest, because that is Crossplane's job and Crossplane is what this function
// is pretending to be. Keying off XTenant meant the client appeared only for the
// handful of tests that made one by hand, so the operator's wait never finished
// anywhere else and four reconcilers reported a nil Ready condition, none of
// them having anything to do with mail.
//
// The name matches the Composition's, because that is what the operator looks
// for. If the Composition renames it, this must move with it — a fake that
// answers to the wrong name would make the wait pass here and hang on a cluster.
func fakeKeycloakClientProvider(ctx context.Context, c client.Client) {
	tenantGVK := schema.GroupVersionKind{Group: "gentianos.io", Version: "v1alpha1", Kind: "TenantList"}
	clientGVK := schema.GroupVersionKind{Group: "openidclient.keycloak.crossplane.io", Version: "v1alpha1", Kind: "Client"}

	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			xts := &unstructured.UnstructuredList{}
			xts.SetGroupVersionKind(tenantGVK)
			if err := c.List(ctx, xts); err != nil {
				continue
			}
			for i := range xts.Items {
				name := xts.Items[i].GetName() + "-dovecot-oidc-client"
				obj := &unstructured.Unstructured{}
				obj.SetGroupVersionKind(clientGVK)
				err := c.Get(ctx, types.NamespacedName{Name: name}, obj)
				if err != nil {
					created := &unstructured.Unstructured{}
					created.SetGroupVersionKind(clientGVK)
					created.SetName(name)
					_ = unstructured.SetNestedMap(created.Object, map[string]interface{}{
						"clientId": "gentian-dovecot",
						"realmId":  xts.Items[i].GetName(),
					}, "spec", "forProvider")
					if err := c.Create(ctx, created); err != nil {
						continue
					}
					obj = created
				}
				conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
				for _, cond := range conds {
					if m, ok := cond.(map[string]interface{}); ok && m["type"] == "Ready" && m["status"] == "True" {
						goto next
					}
				}
				_ = unstructured.SetNestedSlice(obj.Object, []interface{}{
					map[string]interface{}{
						"type":               "Ready",
						"status":             "True",
						"reason":             "Available",
						"lastTransitionTime": time.Now().UTC().Format(time.RFC3339),
					},
				}, "status", "conditions")
				_ = c.Status().Update(ctx, obj)
			next:
			}
		}
	}
}

// testPlatformNamespaces are the namespaces a tenant's provisioning writes
// to under the layout the tests run with: no GENTIAN_NS_* set, so the kernel
// function, and each system function is always system-<function>. First is
// the authentication namespace, which several helpers look in by position.
//
// Every one of these is CREATED by TestMain as well as searched. They used to
// collapse onto one name because the layout they were written against put
// authentication, the edge and control in a single namespace; they do not any
// more, and a namespace a reconciler writes to and the suite never created is
// a test that waits three minutes for something that cannot happen.
var testPlatformNamespaces = []string{
	layout.Namespace(layout.Authentication),
	layout.Namespace(layout.Provisioning),
	layout.Namespace(layout.Edge),
	layout.Namespace(layout.Control),
	"system-postgresql",
	"system-mariadb",
	"system-s3",
	"system-cache",
	"system-mail",
	"system-mail-dmz",
}

// getPlatformJob finds a Job by name in whichever platform namespace its
// function put it, or nil.
func getPlatformJob(ctx context.Context, name string) *batchv1.Job {
	for _, ns := range testPlatformNamespaces {
		job := &batchv1.Job{}
		if testClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, job) == nil {
			return job
		}
	}
	return nil
}
