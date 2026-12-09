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
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/gentian-org/gentian-os/api/bundle"
	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/backup"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	"github.com/gentian-org/gentian-os/internal/meta"
	"github.com/gentian-org/gentian-os/internal/placement"
	"github.com/gentian-org/gentian-os/internal/schemacheck/crdcheck"
)

const (
	conditionExportAccepted = "Accepted"
	conditionExportComplete = "Complete"

	// exportCaptureBackoffLimit bounds a capture Job's own retries.
	//
	// Low on purpose. waitForProvisioningJob deletes a failed Job so it is
	// recreated, which is right for provisioning — a Job that failed because a
	// dependency was not ready yet should simply run again — and wrong here: an
	// export failing because a database is unreachable would retry forever
	// while holding the app paused. The attempt counter in status is the outer
	// bound; this is the inner one.
	exportCaptureBackoffLimit int32 = 2

	// exportMaxAttempts is how many times a unit's Job may be recreated before
	// the export gives up and resumes the app.
	exportMaxAttempts int32 = 2

	// exportScratchLimit bounds the staging volume a dump is written to before
	// upload. A tenant larger than this fails its capture rather than filling a
	// node's ephemeral storage and taking unrelated workloads down with it.
	exportScratchLimit = "20Gi"

	exportRequeueAfter = 5 * time.Second

	// exportFinalizer holds a TenantExport until its bundle is gone from the
	// object store. Without it "delete the backup" deletes the kubectl view of
	// the backup and leaves the data — the part deletion is actually about.
	exportFinalizer = "gentianos.io/tenantexport-bundle"
)

// TenantExportReconciler captures a tenant's data into a bundle.
//
// The loop is deliberately sequential: one app is paused, captured and resumed
// before the next is touched. Capturing several at once would shorten the
// export and lengthen every individual app's outage, and the thing a tenant
// notices is their app being down — not how long the export took.
type TenantExportReconciler struct {
	// Definitions holds this reconciler while the cluster's resource
	// definitions would drop fields it writes (internal/schemacheck). Nil
	// holds nothing.
	Definitions *crdcheck.Holder
	client.Client
	Scheme *runtime.Scheme

	// Reconciler supplies the tenant-side helpers (Job waiting, requeue
	// backoff, catalog lookups) that already exist on the tenant loop.
	Reconciler *TenantReconciler

	// VolumeReader lists a tenant's PVCs, uncached, and deliberately so — see
	// appVolumes for why the cached client is the wrong tool for this one read.
	// Optional: nil falls back to the cached Client, which is what the unit
	// suites build with and is correct there, since a fake client has no
	// informer to wedge.
	VolumeReader client.Reader

	// LogTailer reads a failed capture container's output, so a failure can say
	// what went wrong rather than only that it did. Optional: nil keeps the old
	// behavior, which the unit suites rely on and which is merely less useful,
	// not incorrect.
	LogTailer PodLogTailer

	// Bundles writes into a bundle what the operator makes itself: an app's
	// own secrets, which it encrypts and no Job is handed. Without it an
	// export of an app that has such secrets stored fails and says so.
	Bundles BundleWriter
	// Authorization reads an app's authorization store through the
	// arbiter. Nil on a cluster that runs none: no app has a store.
	Authorization AuthorizationStores

	// SigningKey is the cluster's bundle signing key, read when a manifest
	// is written and when a restore checks one. Nil, or an error, and the
	// bundle is written unsigned: a restore of it then brings back no right
	// that was granted in the tenant, and the export says so.
	SigningKey func() (*backup.SigningKey, error)
}

// bundleSigningKey is the cluster's bundle signing key, or nil and why not.
func (r *TenantExportReconciler) bundleSigningKey() (*backup.SigningKey, string) {
	if r.SigningKey == nil {
		return nil, backup.ErrNoSigningKey.Error()
	}
	key, err := r.SigningKey()
	if err != nil {
		return nil, err.Error()
	}
	return key, ""
}

// clusterUID is the cluster's random id, as its Cluster claim states it;
// "" when it states none.
func (r *TenantExportReconciler) clusterUID(ctx context.Context) string {
	return clusterConfigValueOr(ctx, r.Client, clusterConfigUIDKey, "")
}

// +kubebuilder:rbac:groups=gentianos.io,resources=tenantexports,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=gentianos.io,resources=tenantexports/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=gentianos.io,resources=tenantexports/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;update;patch

// persistentvolumeclaims, for three call sites that had no rule between them:
// appVolumes lists a tenant's claims to decide what an export captures and a
// restore puts back, and applifecycle's purge lists, gets and deletes them when
// an app is uninstalled. No verb here is speculative — get is the purge's
// wait-for-gone poll, delete is the purge itself.
//
// create is a restore's, and only for one case: the data of an app that was
// uninstalled with its data kept, brought into a tenant made new for the
// bundle. The claim it was on is not there, no install will make it -- the
// app stays uninstalled -- and its files have nowhere else to go
// (ensureRetainedClaim).
//
// No watch: nothing reads this type through the manager's cache, and after
// appVolumes stopped doing so, granting it would only invite the read back.
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;create;delete

// pods/log, to read why a capture container failed. Without it a failure can
// report that a Job did not succeed and nothing about why, while the reason
// sits in a pod deleted moments later.
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get

func (r *TenantExportReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("tenantexport")

	export := &gentianov1alpha1.TenantExport{}
	if err := r.Get(ctx, req.NamespacedName, export); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	tenantName := tenantNameFromNamespace(export.Namespace)
	if tenantName == "" {
		return r.fail(ctx, export, "NotATenantNamespace",
			fmt.Sprintf("namespace %q is not a tenant namespace", export.Namespace))
	}

	if !export.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, export, tenantName)
	}
	if err := r.recordTenantExportDue(ctx, export.Namespace); err != nil {
		return ctrl.Result{}, err
	}
	if !controllerutil.ContainsFinalizer(export, exportFinalizer) {
		controllerutil.AddFinalizer(export, exportFinalizer)
		if err := r.Update(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Resuming anything left paused comes before every other decision,
	// including the terminal check. A crash between pausing an app and
	// capturing it leaves the app scaled to zero, and nothing else in the
	// system knows it should not be — so this runs on the very next reconcile,
	// whatever else is true.
	if export.IsTerminal() {
		// Again on every reconcile of an ended export, which is how an
		// operator that started anew learns how each tenant's exports ended.
		recordExportOutcome(export)
		if err := r.resumeAll(ctx, export, tenantName); err != nil {
			return ctrl.Result{}, err
		}
		// Units still running stop before their Secrets go, again: an export
		// can reach its end and the operator stop before they were removed.
		if err := r.stopRunningExportJobs(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.discardPassphrase(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
		// The staged copies too, again: an export can reach its end and the
		// operator stop before the copies were removed.
		if err := r.discardStagedSecrets(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.discardDestinationCredential(ctx, export)
	}

	tenant := &gentianov1alpha1.Tenant{}
	if err := r.Get(ctx, types.NamespacedName{Name: tenantName}, tenant); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(ctx, export, "TenantNotFound",
				fmt.Sprintf("tenant %q does not exist", tenantName))
		}
		return ctrl.Result{}, err
	}
	if ns := backup.TenantNamespace(tenant); ns != export.Namespace {
		// The export finds its tenant by the namespace it is in, and the
		// tenant says where its workloads are. If the two disagree, every
		// volume and every pod this export would look for is somewhere else.
		return r.fail(ctx, export, "NotATenantNamespace",
			fmt.Sprintf("tenant %q runs in namespace %q, not in %q where this export was created",
				tenantName, ns, export.Namespace))
	}

	// A sleeping tenant is not exported: it runs nothing an export could
	// capture from, and nothing of it changed since it fell asleep. An export
	// that has its bundle already started before the tenant slept and is
	// finished; the tenant waits for it.
	if export.Status.Bundle == nil && (tenant.Asleep(time.Now()) || sleeps(tenant)) {
		return r.end(ctx, export, gentianov1alpha1.TenantExportPhaseSkipped, reasonTenantAsleep,
			fmt.Sprintf("tenant %q is asleep and is not exported; wake it to take a backup", tenantName))
	}

	// A saved state is encrypted to the tenant's own saved-state key, so
	// the nightly reset opens it with that key and never with the
	// platform's (sign_up_reset.go). Set before anything is captured.
	if export.Status.Bundle == nil && export.Labels[gentianov1alpha1.TenantExportSavedStateLabel] == "true" && export.Spec.Encryption == nil {
		recipient, err := ensureSavedStateKey(ctx, r.Client, export.Namespace, tenantName)
		if err != nil {
			return ctrl.Result{}, err
		}
		export.Spec.Encryption = &gentianov1alpha1.ExportEncryption{
			Mode: gentianov1alpha1.ExportEncryptionRecipient, Recipients: []string{recipient},
		}
		// The update is an event of its own, which brings the export back.
		return ctrl.Result{}, r.Update(ctx, export)
	}

	// A tenant whose visitors are removed every night takes no scheduled
	// backup: the removal runs in its place. An export a person asks for
	// is taken as for any tenant.
	if export.Status.Bundle == nil && tenant.SignUpExpires() && export.Labels[gentianov1alpha1.TenantExportScheduleLabel] != "" {
		return r.end(ctx, export, gentianov1alpha1.TenantExportPhaseSkipped, reasonSignUpExpiry,
			fmt.Sprintf("tenant %q removes its signed-up accounts every night and takes no scheduled backup", tenantName))
	}

	// One export or restore at a time per tenant, or per app for exports
	// that capture apps alone. Two concurrent captures of one app would pause
	// it twice and race each other's resume.
	if holder, blocked, err := r.blockedByAnotherExport(ctx, export); err != nil {
		return ctrl.Result{}, err
	} else if blocked {
		setStatusCondition(&export.Status.Conditions, export.Generation, conditionExportAccepted, metav1.ConditionFalse, "Busy",
			fmt.Sprintf("waiting for export %q to finish", holder))
		export.Status.Phase = gentianov1alpha1.TenantExportPhasePending
		return resultUnlessError(ctrl.Result{RequeueAfter: exportRequeueAfter}, r.persist(ctx, export))
	}
	holds := "this export holds the tenant"
	if !export.CapturesTenantCore() {
		holds = "this export holds " + strings.Join(export.Spec.Apps, ", ")
	}
	setStatusCondition(&export.Status.Conditions, export.Generation, conditionExportAccepted, metav1.ConditionTrue, "Accepted", holds)

	if export.Status.Bundle == nil {
		// Resolved once, when the bundle is assigned, and recorded on it. An
		// export that resolved its destination afresh on every reconcile could
		// have half its artifacts in one bucket and half in another if the
		// policy changed while it ran.
		if export.Spec.Destination.Resolved() == gentianov1alpha1.ExportDestinationSource {
			// One of the tenant's own stores: its address and its keys, and
			// no policy, which a store does not need.
			store, why, err := r.exportStore(ctx, tenant, export.Spec.Destination.Source)
			if err != nil {
				return ctrl.Result{}, err
			}
			if why != "" {
				return r.fail(ctx, export, "DestinationUnavailable", why)
			}
			bundle := backup.SourceBundle(store, export.Name)
			export.Status.Bundle = &bundle
		} else {
			eff, effErr := r.effectivePolicy(ctx, tenant)
			if effErr != nil {
				return r.fail(ctx, export, "PolicyUnusable", effErr.Error())
			}
			// The export's own choice, applied over the policy. Recorded on
			// the bundle like everything else here, so a restore reads where
			// this bundle actually went rather than where the policy points
			// today.
			eff = backup.ApplyExportDestination(eff, export.Spec.Destination, tenant, export.Name)
			export.Status.Bundle = &gentianov1alpha1.BundleRef{
				Bucket:           eff.Bucket,
				Prefix:           backup.BundlePrefix(eff, tenant, export.Name),
				Endpoint:         eff.Endpoint,
				Region:           eff.Region,
				AddressingStyle:  eff.AddressingStyle,
				CredentialSecret: eff.CredentialSecret,
			}
		}
		export.Status.Phase = gentianov1alpha1.TenantExportPhaseRunning
		export.Status.StartedAt = ptrNow()
		if err := r.persist(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Encryption is resolved before any capture starts. Discovering halfway
	// through that a bundle cannot be protected would leave half a tenant's
	// data already written in the clear.
	encryption, err := r.resolveEncryption(ctx, export)
	if err != nil {
		return r.fail(ctx, export, "EncryptionUnavailable", err.Error())
	}

	// Before any capture, for the reason encryption is: finding out mid-run
	// that the destination cannot be authenticated leaves an app paused and a
	// bundle half written.
	if err := r.stageDestinationCredential(ctx, export); err != nil {
		return r.fail(ctx, export, "DestinationUnavailable", err.Error())
	}
	if export.Status.Encryption == nil {
		recordEncryption(export, encryption, r.clusterRecipients(ctx))
	}

	apps, err := r.exportAppSet(ctx, tenant, export)
	if err != nil {
		return ctrl.Result{}, err
	}
	// And the apps that were uninstalled with their data kept, after the
	// installed ones: what a deletion of the tenant would destroy with them.
	retained, retainedNames, err := r.retainedSet(ctx, tenant, export)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, name := range retainedNames {
		if !slices.Contains(apps, name) {
			apps = append(apps, name)
		}
	}

	// Resume anything paused that is not the app currently being captured. This
	// is the crash-recovery path: after a restart the controller has no memory
	// of what it was doing, and status.quiesced is the only record.
	current := nextPendingApp(export.Status.Apps, apps)
	if err := r.resumeStale(ctx, export, tenantName, current); err != nil {
		return ctrl.Result{}, err
	}

	if current != "" {
		if app, ok := retained[current]; ok {
			return r.captureRetained(ctx, export, tenant, app, encryption)
		}
		return r.captureApp(ctx, export, tenant, current, encryption, logger)
	}

	// Every app is done; capture what belongs to the tenant rather than to an
	// app, unless this export was asked for its apps alone. None of it is
	// quiesced: the realm and the desktop's database are low-write and
	// internally consistent, a mailbox is copied under the mail server's own
	// locks, and pausing identity or mail would lock every member out for
	// the duration.
	if export.CapturesTenantCore() {
		if done, err := r.captureTenantWide(ctx, export, tenant, encryption); err != nil {
			return ctrl.Result{}, err
		} else if !done {
			if why := tenantWideExhausted(export); why != "" {
				return r.fail(ctx, export, "CaptureFailed", why)
			}
			return r.requeueExport(ctx, export, tenant)
		}
	}

	return r.complete(ctx, export, tenant, encryption)
}

// captureApp drives one app through pause, capture and resume.
func (r *TenantExportReconciler) captureApp(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	appName string,
	encryption backup.Encryption,
	logger logr.Logger,
) (ctrl.Result, error) {
	profile, err := resolveProfile(ctx, r.Client, tenant, appName)
	if err != nil {
		return ctrl.Result{}, err
	}
	spec := profileBackupSpec(profile)
	entry := appStatus(&export.Status.Apps, appName)

	if entry.QuiesceStart == nil {
		mode, qErr := r.Reconciler.quiesceApp(ctx, tenant.Name, appName, spec)
		if qErr != nil {
			return r.failApp(ctx, export, tenant, appName, fmt.Sprintf("pause failed: %v", qErr))
		}
		entry.QuiesceStart = ptrNow()
		entry.QuiesceMode = string(mode)
		entry.Phase = gentianov1alpha1.TenantExportPhaseRunning
		entry.Message = fmt.Sprintf("paused (%s)", mode)
		markQuiesced(&export.Status.Quiesced, appName)
		logger.Info("paused app for capture", "app", appName, "mode", mode)
		if err := r.persist(ctx, export); err != nil {
			return ctrl.Result{}, err
		}
	}

	units, err := r.captureUnits(ctx, tenant, appName, profile, export, encryption)
	if err != nil {
		// The app is paused by this point. failApp resumes it and records why,
		// which is the whole difference between a failed export and a hung one.
		return r.failApp(ctx, export, tenant, appName,
			fmt.Sprintf("enumerate what to capture: %v", err))
	}
	if err := r.stageFor(ctx, export, units, encryption); err != nil {
		// With the app paused: failing is what resumes it. A copy that cannot
		// be staged now -- a name another run holds, a source that is gone --
		// is not staged by waiting.
		return r.failApp(ctx, export, tenant, appName, err.Error())
	}
	allDone := true
	var pending []string
	for _, unit := range units {
		done, err := r.ensureCaptureJob(ctx, export, unit)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			allDone = false
			pending = append(pending, unit.JobName)
		}
	}

	if !allDone {
		if entry.Attempts > exportMaxAttempts {
			why := fmt.Sprintf("capture did not succeed after %d attempts (last waiting on %s)",
				entry.Attempts, strings.Join(pending, ", "))
			// What the container said, when it said anything. The Job name alone
			// sends someone to a pod that no longer exists.
			if entry.LastFailure != "" {
				why = fmt.Sprintf("%s — %s", why, entry.LastFailure)
			}
			return r.failApp(ctx, export, tenant, appName, why)
		}
		// Name what is outstanding. An export sitting at Running with an app
		// paused is the situation an operator most needs to diagnose, and
		// "waiting" without saying for what sends them to the Job list to guess.
		entry.Message = fmt.Sprintf("capturing; waiting on %s", strings.Join(pending, ", "))
		return r.requeueExport(ctx, export, tenant)
	}

	if err := resumeQuiescedApp(ctx, r.Client, r.Reconciler,
		tenant.Name, appName, entry.QuiesceMode, entry.Message); err != nil {
		return ctrl.Result{}, fmt.Errorf("resume %s: %w", appName, err)
	}
	entry.QuiesceEnd = ptrNow()
	if entry.QuiesceStart != nil {
		tenantExportQuiesceDuration.
			WithLabelValues(tenant.Name, appName).
			Observe(entry.QuiesceEnd.Sub(entry.QuiesceStart.Time).Seconds())
	}
	entry.Phase = gentianov1alpha1.TenantExportPhaseReady
	entry.Message = ""
	entry.ChartVersion = profileChartVersion(profile)
	entry.Digest = tenantAppDigest(tenant, appName)
	entry.Stores = unitKinds(units)
	// What was captured, artifact by artefact: this is what the manifest
	// says the bundle holds, and what a restore goes by.
	entry.Artefacts = unitArtefacts(units)
	// And the secrets the data was written with, which the operator puts
	// into the bundle itself.
	// Its authorization store too, read through the arbiter.
	err = r.withAppAuthorization(ctx, export, tenant, appName, encryption, entry)
	if err == nil {
		err = r.withAppSecrets(ctx, export, tenant, appName, profile, encryption, entry)
	}
	if err != nil {
		// Bounded like a capture Job: a vault or an object store that does
		// not answer fails the export, with the reason, and a bundle whose
		// data is unreadable without them is not written as complete.
		entry.Attempts++
		if entry.Attempts > exportMaxAttempts {
			return r.failApp(ctx, export, tenant, appName, fmt.Sprintf("its own secrets or its authorization store could not be put into the bundle: %v", err))
		}
		// Not captured yet: the next pass comes back here.
		entry.Artefacts = nil
		entry.Phase = gentianov1alpha1.TenantExportPhaseRunning
		entry.LastFailure = err.Error()
		return r.requeueExport(ctx, export, tenant)
	}
	unmarkQuiesced(&export.Status.Quiesced, appName)
	logger.Info("captured app", "app", appName, "stores", entry.Stores)
	if err := r.persist(ctx, export); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// captureUnit is one artifact to produce.
type captureUnit struct {
	Kind string
	Name string
	Path string
	// Release is the Helm release a volume claim records, when it does.
	Release string
	// Claim is the claim itself, recorded for an uninstalled app's volume.
	Claim   *gentianov1alpha1.BundleClaim
	JobName string
	Job     *batchv1.Job
	// Key is a key pair the Job's pod reads from the Secret of the Job's
	// name, handed over once the Job is made (a bucket's restore).
	Key *objectStoreKey
}

// captureUnits enumerates what to capture for one app, entirely from the
// profile's declared kernelRequirements. No app name appears here, and none may.
func (r *TenantExportReconciler) captureUnits(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	appName string,
	profile *gentianov1alpha1.ComponentProfile,
	export *gentianov1alpha1.TenantExport,
	encryption backup.Encryption,
) ([]captureUnit, error) {
	spec := profileBackupSpec(profile)
	claims, _, err := r.appVolumesAndReleases(ctx, tenant, appName, profile, spec)
	if err != nil {
		return nil, err
	}
	return r.unitsFor(ctx, tenant, appName, profile, backup.ProfileStores(profile), claims, false, export, encryption)
}

// unitsFor is the capture of one app's stores and claims, installed or not:
// one set of units, so that what a bundle holds of an uninstalled app's data
// is what it would hold of the same app installed. recordClaims says to
// record each claim itself beside its archive, which is what lets the data
// of an uninstalled app be brought to a tenant that has no such claim.
func (r *TenantExportReconciler) unitsFor(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	appName string,
	profile *gentianov1alpha1.ComponentProfile,
	stores backup.Stores,
	claims []string,
	recordClaims bool,
	export *gentianov1alpha1.TenantExport,
	encryption backup.Encryption,
) ([]captureUnit, error) {
	spec := profileBackupSpec(profile)
	params := r.jobParams(tenant, appName, export, encryption)
	staged := stagedSecretName(tenant.Name, export.Name)
	// Each database unit beside its database, where that server's
	// administrator Secret is.
	pgParams := placeExportUnit(params, postgresNamespace, staged)
	mariaParams := placeExportUnit(params, mariadbNamespace, staged)

	var units []captureUnit
	switch stores.Database {
	case gentianov1alpha1.DatabaseEnginePostgreSQL:
		db := backup.DatabaseName(tenant, appName)
		p := pgParams
		p.Name = exportJobName(tenant.Name, export.Name, appName, "pg")
		units = append(units, captureUnit{
			Kind: bundle.ArtefactPostgres, Name: db, Path: backup.PostgresArtefact(db),
			JobName: p.Name, Job: backup.PostgresDumpJob(p, db),
		})
		// And every other database the app's role owns: what a purge of the
		// app drops with the role, and so what a bundle has to hold. Always
		// asked for, not only when the profile lets the app create databases
		// now -- a purge goes by what the role owns, not by what the profile
		// says today.
		role := backup.PostgresRole(tenant.Name, appName)
		p = pgParams
		p.Name = exportJobName(tenant.Name, export.Name, appName, "pgo")
		units = append(units, captureUnit{
			Kind: bundle.ArtefactPostgresOwned, Name: role, Path: backup.PostgresOwnedArtefact(db),
			JobName: p.Name, Job: backup.PostgresOwnedDumpJob(p, role, db),
		})
	case gentianov1alpha1.DatabaseEngineMariaDB:
		db := backup.DatabaseName(tenant, appName)
		p := mariaParams
		p.Name = exportJobName(tenant.Name, export.Name, appName, "maria")
		units = append(units, captureUnit{
			Kind: bundle.ArtefactMariaDB, Name: db, Path: backup.MariaDBArtefact(db),
			JobName: p.Name, Job: backup.MariaDBDumpJob(p, db),
		})
		// And every other database that is the app's by its name: what a
		// purge of the app drops with the provisioned one. Always asked for,
		// as on PostgreSQL -- a purge goes by the names that are there, not
		// by what the profile says today.
		p = mariaParams
		p.Name = exportJobName(tenant.Name, export.Name, appName, "mariao")
		units = append(units, captureUnit{
			Kind: bundle.ArtefactMariaDBOwned, Name: db, Path: backup.MariaDBOwnedArtefact(db),
			JobName: p.Name, Job: backup.MariaDBOwnedDumpJob(p, backup.MariaDBUser(tenant.Name, appName), db),
		})
	}

	if stores.S3 {
		bucket := backup.S3Bucket(tenant, appName)
		p := params
		p.Name = exportJobName(tenant.Name, export.Name, appName, "s3")
		units = append(units, captureUnit{
			Kind: bundle.ArtefactS3, Name: bucket, Path: backup.S3Artefact(bucket),
			JobName: p.Name, Job: backup.S3ArchiveJob(p, bucket),
		})
	}

	// Volume Jobs run in the tenant namespace: a PVC is only mountable from
	// its own namespace, and the first live volume capture hung Pending
	// forever in the kernel namespace, holding its app paused the whole time.
	// Their credentials come from the staged copy (see ensureStagedSecret),
	// which also carries the passphrase for a passphrase-mode export.
	volParams := placeExportUnit(params, backup.TenantNamespace(tenant), staged)
	live, err := r.tenantClaims(ctx, tenant)
	if err != nil {
		return nil, err
	}
	for i, claim := range claims {
		p := volParams
		p.Name = exportJobName(tenant.Name, export.Name, appName, fmt.Sprintf("vol%d", i))
		// Where the claim already is. Empty when nothing holds it — an app
		// paused by scaling down releases its volume, and then the scheduler
		// may place this anywhere.
		p.Node = r.nodeHoldingClaim(ctx, p.Namespace, claim)
		unit := captureUnit{
			Kind: bundle.ArtefactVolume, Name: claim, Path: backup.VolumeArtefact(claim),
			JobName: p.Name, Job: backup.VolumeArchiveJob(p, claim, spec.ExcludedPaths()),
		}
		if pvc, ok := live[claim]; ok {
			unit.Release = backup.ClaimRelease(*pvc)
			if recordClaims {
				unit.Claim = claimRecord(pvc)
			}
		}
		units = append(units, unit)
	}
	return units, nil
}

// tenantClaims are the volume claims in the tenant's namespace, by name,
// read as appVolumes reads them.
func (r *TenantExportReconciler) tenantClaims(ctx context.Context, tenant *gentianov1alpha1.Tenant) (map[string]*corev1.PersistentVolumeClaim, error) {
	namespace := backup.TenantNamespace(tenant)
	reader := client.Reader(r.Client)
	if r.VolumeReader != nil {
		reader = r.VolumeReader
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, pvcs, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list claims in %s: %w", namespace, err)
	}
	out := make(map[string]*corev1.PersistentVolumeClaim, len(pvcs.Items))
	for i := range pvcs.Items {
		out[pvcs.Items[i].Name] = &pvcs.Items[i]
	}
	return out, nil
}

// appVolumes resolves which claims to capture: the profile's explicit list when
// it has one, otherwise every claim the app owns.
//
// Reads uncached. The manager's cached client establishes an informer the first
// time a type is read through it, and an informer that may not list never syncs
// — it retries on a loop while the read that started it blocks waiting for a
// sync that will not come. A reconcile carries no deadline, so on 2026-08-30 a
// missing `persistentvolumeclaims` rule did not surface as the Forbidden it was.
// It surfaced as an export that paused an app, logged "paused app for
// capture", and never logged again: one worker wedged forever, the tenant's app
// offline, no error anywhere. An uncached read returns the Forbidden and the
// export fails the way a failure should look.
//
// Threading the context through here was worth doing, but it was never the
// bound it looked like — cancellation only helps if something cancels.
//
// The list not caching is also just right for the work: this enumerates one
// namespace's claims once per app per export, which does not warrant holding
// every PVC in the cluster in memory for the life of the process.
//
// A failed list is an error, not an empty result. Returning nil on failure
// captured no volumes at all and still reported the app Ready — a bundle that
// looks complete and restores a database without the files it refers to, which
// is the one outcome a backup must never produce quietly.
func (r *TenantExportReconciler) appVolumes(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	appName string,
	profile *gentianov1alpha1.ComponentProfile,
	spec *gentianov1alpha1.BackupSpec,
) ([]string, error) {
	claims, _, err := r.appVolumesAndReleases(ctx, tenant, appName, profile, spec)
	return claims, err
}

// appVolumesAndReleases is appVolumes with, per claim, the Helm release the
// claim records -- which the manifest carries, so that a bundle says whose
// each captured volume was.
func (r *TenantExportReconciler) appVolumesAndReleases(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	appName string,
	profile *gentianov1alpha1.ComponentProfile,
	spec *gentianov1alpha1.BackupSpec,
) ([]string, map[string]string, error) {
	if included := spec.IncludedVolumes(); len(included) > 0 {
		return included, nil, nil
	}

	namespace := backup.TenantNamespace(tenant)
	reader := client.Reader(r.Client)
	if r.VolumeReader != nil {
		reader = r.VolumeReader
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := reader.List(ctx, pvcs, client.InNamespace(namespace)); err != nil {
		return nil, nil, fmt.Errorf("list claims in %s: %w", namespace, err)
	}
	// Whose a claim is, is the shared inventory's one rule: the one a purge
	// deletes by and the retained-data read reports by. An export used to
	// match by label and name alone, and the name match is a substring: with
	// two apps of one chart, or one app's name beginning another's, it put a
	// sibling's volume into this app's part of the bundle, and a restore then
	// wrote it back over the sibling's. A claim on record as another release's
	// is left to the app whose release it is, which captures it itself.
	claims, vetoed := backup.AppVolumes(pvcs.Items, tenant, appName, profile)
	for name, release := range vetoed {
		log.FromContext(ctx).Info("not this app's volume: it is on record as another Helm release's",
			"app", appName, "pvc", name, "release", release)
	}
	sort.Strings(claims)
	releases := map[string]string{}
	for i := range pvcs.Items {
		if release := backup.ClaimRelease(pvcs.Items[i]); release != "" {
			releases[pvcs.Items[i].Name] = release
		}
	}
	return claims, releases, nil
}

// ensureCaptureJob creates a Job if absent and reports whether it has finished.
func (r *TenantExportReconciler) ensureCaptureJob(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	unit captureUnit,
) (bool, error) {
	entry := appStatus(&export.Status.Apps, unit.Job.Labels[meta.AppLabel])
	// The status record decides, not the Job's existence: a finished Job can
	// be TTL-collected while a sibling unit is
	// still running, and recreating it here re-ran a dump that had already
	// been uploaded.
	if slices.Contains(entry.CompletedUnits, unit.JobName) {
		return true, nil
	}

	existing := &batchv1.Job{}
	err := r.Get(ctx, types.NamespacedName{Name: unit.JobName, Namespace: unit.Job.Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.Create(ctx, unit.Job); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, fmt.Errorf("create capture Job %s: %w", unit.JobName, err)
		}
		return false, nil
	case err != nil:
		return false, err
	}

	// A Job of this name that is not this export's is never taken for this
	// export's work: its result is another run's. It is left alone and counted
	// against the unit, so the export fails saying so instead of recording a
	// capture it did not make.
	if tenantName := tenantNameFromNamespace(export.Namespace); !runObjectIsOurs(existing.Labels, tenantName, export.Name) {
		entry.LastFailure = fmt.Sprintf("a Job named %s in %s belongs to another run (tenant %q, run %q)",
			existing.Name, existing.Namespace, existing.Labels[tenantLabel], existing.Labels[backup.ExportLabel])
		entry.Attempts++
		return false, nil
	}

	if meta.JobComplete(existing) {
		entry.CompletedUnits = append(entry.CompletedUnits, unit.JobName)
		return true, nil
	}
	// Read the reason while there is still a pod to read it from.
	//
	// Not at Job failure, which is where this used to be: the Job controller
	// deletes the pod when the backoff limit is exceeded, and on corp it won
	// that race twice — the operator saw a failed Job with no pods behind it
	// and recorded nothing, on the two failures the field exists for. A
	// container that has already exited non-zero is the same evidence, and it
	// is there for every pass in between.
	//
	// The first one is kept. A retry usually fails the same way, and the first
	// failure is the one that explains the export.
	if entry.LastFailure == "" {
		if reason := r.captureFailureReason(ctx, unit.Job.Namespace, unit.JobName); reason != "" {
			entry.LastFailure = reason
		}
	}

	// A pod pinned to a node that has no room for it fails the app at once:
	// retrying would only wait on the same full node again, with the app
	// paused.
	if full := r.pinnedNodeFull(ctx, existing); full != "" {
		entry.LastFailure = full
		entry.Attempts = exportMaxAttempts + 1
		if err := r.Delete(ctx, existing,
			client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil &&
			!apierrors.IsNotFound(err) {
			return false, err
		}
		return false, nil
	}

	// A pod that cannot start never fails, so nothing else here would ever
	// count it — and the app stays paused meanwhile.
	if stall := r.stuckCapture(ctx, existing); stall != "" {
		entry.LastFailure = stall
		entry.Attempts++
		if err := r.Delete(ctx, existing,
			client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil &&
			!apierrors.IsNotFound(err) {
			return false, err
		}
		return false, nil
	}

	if meta.JobFailed(existing) {
		// One last look, for the case where the pod outlived the Job's own
		// cleanup and nothing above had seen it yet.
		if entry.LastFailure == "" {
			if reason := r.captureFailureReason(ctx, unit.Job.Namespace, unit.JobName); reason != "" {
				entry.LastFailure = reason
			}
		}
		// Count the failure against the app, then delete so the next pass can
		// retry — bounded by exportMaxAttempts, unlike the provisioning waiter.
		entry.Attempts++
		if err := r.Delete(ctx, existing, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil &&
			!apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return false, nil
}

// tenantWideUnits are the captures that are the tenant's and no app's, each
// taken where the credential it works with is: the realm in the identity
// namespace, with the identity provider's administrator Secret; the
// desktop's database beside the PostgreSQL it is on; the mailboxes beside
// the mail server's volume, where the cluster runs a mail server.
//
// The desktop's database of the tenant that adopts the kernel realm is on
// the kernel's own PostgreSQL, not the tenants'. It is captured there, as
// the database's owner (backup.KernelDesktopDumpJob): an export used to
// leave it out and say so, for want of a credential beside that server.
//
// The entries of the rights store are the tenant's own too and are no unit:
// they are read by the operator and written into the manifest
// (storeOnlyRights).
func (r *TenantExportReconciler) tenantWideUnits(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	export *gentianov1alpha1.TenantExport,
	encryption backup.Encryption,
) ([]captureUnit, error) {
	params := r.jobParams(tenant, backupTenantComponent, export, encryption)
	staged := stagedSecretName(tenant.Name, export.Name)

	realmParams := placeExportUnit(params, identityNamespace, staged)
	realmParams.Name = exportJobName(tenant.Name, export.Name, backupTenantComponent, "realm")
	realm := keycloakRealmName(tenant)
	units := []captureUnit{{
		Kind: bundle.ArtefactIdentity, Name: realm, Path: backup.IdentityArtefact,
		JobName: realmParams.Name, Job: backup.RealmExportJob(realmParams, realm),
	}}

	shellDB, shellNamespace := r.desktopDatabase(tenant)
	shellParams := placeExportUnit(params, shellNamespace, staged)
	shellParams.Name = exportJobName(tenant.Name, export.Name, backupTenantComponent, "shell")
	shellJob := backup.PostgresDumpJob(shellParams, shellDB)
	if r.desktopOnKernelStore(tenant) {
		shellJob = backup.KernelDesktopDumpJob(shellParams)
	}
	units = append(units, captureUnit{
		Kind: bundle.ArtefactPostgres, Name: shellDB, Path: backup.PostgresArtefact(shellDB),
		JobName: shellParams.Name, Job: shellJob,
	})

	if r.Reconciler == nil {
		return units, nil
	}
	boxes, _, err := r.Reconciler.mailboxesOf(ctx, tenant)
	if err != nil {
		return nil, err
	}
	if boxes != nil {
		mailParams := placeExportUnit(params, mailNamespace, staged)
		mailParams.Name = exportJobName(tenant.Name, export.Name, backupTenantComponent, "mail")
		mailParams.Node = boxes.Node
		units = append(units, captureUnit{
			Kind: bundle.ArtefactMailboxes, Name: boxes.Domain, Path: backup.MailboxesArtefact,
			JobName: mailParams.Name, Job: backup.MailboxBackupJob(mailParams, boxes.Claim, boxes.Domain),
		})
	}
	return units, nil
}

// desktopOnKernelStore reports whether the tenant's desktop keeps its
// database on the kernel's PostgreSQL: the tenant that adopts the kernel
// realm does (component_desktop.go componentDatabaseNamespace).
func (r *TenantExportReconciler) desktopOnKernelStore(tenant *gentianov1alpha1.Tenant) bool {
	return r.Reconciler != nil && r.Reconciler.adoptsKernelRealm(tenant)
}

// desktopDatabase is the tenant's desktop database and the namespace of the
// server it is on: where its capture and its restore run.
func (r *TenantExportReconciler) desktopDatabase(tenant *gentianov1alpha1.Tenant) (database, namespace string) {
	if r.desktopOnKernelStore(tenant) {
		return backup.KernelDesktopDatabase, backup.KernelPostgresNamespace()
	}
	return databaseName(tenant, portalShellAppName), postgresNamespace
}

// tenantWideExhausted answers why the tenant-wide captures are given up, once
// they have failed or stalled as often as an app's may. Without a bound the
// last stage of an export retried for ever and the export stayed Running.
func tenantWideExhausted(export *gentianov1alpha1.TenantExport) string {
	entry := appStatus(&export.Status.Apps, backupTenantComponent)
	if entry.Attempts <= exportMaxAttempts {
		return ""
	}
	why := fmt.Sprintf("the realm, the desktop's database, the mailboxes or the manifest: capture did not succeed after %d attempts", entry.Attempts)
	if entry.LastFailure != "" {
		why += " — " + entry.LastFailure
	}
	entry.Phase = gentianov1alpha1.TenantExportPhaseFailed
	entry.Message = why
	return why
}

// captureTenantWide captures the realm, the desktop's database and the
// mailboxes.
func (r *TenantExportReconciler) captureTenantWide(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	encryption backup.Encryption,
) (bool, error) {
	units, err := r.tenantWideUnits(ctx, tenant, export, encryption)
	if err != nil {
		// What cannot be found is not found by waiting either: counted, and
		// said. The mail server's volume missing where there is a mail server
		// is the case.
		entry := appStatus(&export.Status.Apps, backupTenantComponent)
		entry.LastFailure = err.Error()
		entry.Attempts++
		return false, nil
	}
	if err := r.stageFor(ctx, export, units, encryption); err != nil {
		// Counted, like a capture that failed: what cannot be staged now is
		// not staged by waiting, and the export must end.
		entry := appStatus(&export.Status.Apps, backupTenantComponent)
		entry.LastFailure = err.Error()
		entry.Attempts++
		return false, nil
	}

	allDone := true
	for _, unit := range units {
		done, err := r.ensureCaptureJob(ctx, export, unit)
		if err != nil {
			return false, err
		}
		if !done {
			allDone = false
		}
	}

	// Say so on the entry, as captureApp does for an app.
	//
	// ensureCaptureJob creates this entry to hold completedUnits and nothing
	// ever moved it off Pending, so a finished export showed the realm and the
	// portal database as still to do — on a bundle that contained both. The
	// tenant-backup guide tells an administrator their check is "every app is
	// listed and Ready", which made the documented verification report a good
	// backup as incomplete.
	if allDone {
		entry := appStatus(&export.Status.Apps, backupTenantComponent)
		entry.Phase = gentianov1alpha1.TenantExportPhaseReady
		entry.Stores = unitKinds(units)
		entry.Artefacts = unitArtefacts(units)
		entry.Message = ""
	}
	return allDone, nil
}

func (r *TenantExportReconciler) jobParams(
	tenant *gentianov1alpha1.Tenant,
	appName string,
	export *gentianov1alpha1.TenantExport,
	encryption backup.Encryption,
) backup.JobParams {
	bundle := export.Status.Bundle
	p := backup.JobParams{
		Namespace:       s3Namespace,
		Tenant:          tenant.Name,
		App:             appName,
		Export:          export.Name,
		RunKind:         backup.RunKindExport,
		Bucket:          bundle.Bucket,
		Prefix:          bundle.Prefix,
		Endpoint:        bundle.Endpoint,
		Region:          bundle.Region,
		AddressingStyle: bundle.AddressingStyle,
		ScratchLimit:    exportScratchLimit,
		BackoffLimit:    exportCaptureBackoffLimit,
		Encryption:      encryption,
	}
	// The bundle's own record, not the policy's current answer: these Jobs
	// write into a bundle whose address was fixed when it was assigned.
	if bundle.CredentialSecret != "" {
		p.UploadCredentialsSecret = bundle.CredentialSecret
	}
	return p
}

// exportStore is the tenant's own store an export names, or why it cannot be
// written to. A store of another tenant or of the cluster is refused: a
// tenant writes only where its own administrator declared, with keys of its
// own part of the vault. And one whose keys have not been supplied is refused
// before anything is paused, rather than when the first upload fails.
func (r *TenantExportReconciler) exportStore(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	name string,
) (*gentianov1alpha1.BundleSource, string, error) {
	store := &gentianov1alpha1.BundleSource{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, store); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Sprintf("no store %q is declared", name), nil
		}
		return nil, "", err
	}
	if store.Spec.Tenant != tenant.Name {
		return nil, fmt.Sprintf("store %q is not tenant %s's own", name, tenant.Name), nil
	}
	if !store.Status.CredentialSatisfied {
		return nil, fmt.Sprintf("the keys of store %q are not set: supply %s in the custodian",
			name, backup.SourceCredentialName(name)), nil
	}
	return store, "", nil
}

// effectivePolicy resolves what this tenant's backups do right now.
func (r *TenantExportReconciler) effectivePolicy(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
) (backup.Effective, error) {
	return tenantBackupPolicy(ctx, r.Client, tenant)
}

// tenantBackupPolicy resolves a tenant's backup policy: the cluster's, with
// the tenant's own over it.
func tenantBackupPolicy(
	ctx context.Context,
	c client.Reader,
	tenant *gentianov1alpha1.Tenant,
) (backup.Effective, error) {
	cluster, override, err := backupPolicies(ctx, c, tenant)
	if err != nil {
		return backup.Effective{}, err
	}
	return backup.ResolveEffective(tenant, cluster, override)
}

// backupPolicies reads the cluster's backup policy and the tenant's own,
// each nil when there is none.
func backupPolicies(
	ctx context.Context,
	c client.Reader,
	tenant *gentianov1alpha1.Tenant,
) (cluster, override *gentianov1alpha1.BackupPolicy, err error) {
	cluster = &gentianov1alpha1.BackupPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: clusterBackupPolicy}, cluster); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		cluster = nil
	}
	override = &gentianov1alpha1.BackupPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Name: tenant.Name}, override); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, err
		}
		override = nil
	}
	// A policy named after the tenant but scoped to the cluster is not this
	// tenant's override; treating it as one would apply the cluster default
	// twice and, worse, silently.
	if override != nil && (override.Spec.Scope != "tenant" || override.Spec.Tenant != tenant.Name) {
		override = nil
	}
	return cluster, override, nil
}

// complete writes the manifest and marks the export done. The manifest is
// written last, so its presence is what makes a bundle restorable.
func (r *TenantExportReconciler) complete(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	encryption backup.Encryption,
) (ctrl.Result, error) {
	// What the tenant has that this bundle does not hold, found before the
	// manifest is written, so that the manifest and the result say the same.
	notIncluded, err := r.notIncluded(ctx, tenant, export)
	if err != nil {
		return ctrl.Result{}, err
	}
	export.Status.NotIncluded = notIncluded

	// The entries of the rights store that follow from nothing else, read
	// now and written into the manifest.
	rights, err := r.storeOnlyRights(ctx, tenant)
	if err != nil {
		if errors.Is(err, authz.ErrNotProjected) {
			// The operator has not attached the tenant yet; it does so
			// within moments of the tenant existing.
			entry := appStatus(&export.Status.Apps, backupTenantComponent)
			entry.LastFailure = err.Error()
			entry.Attempts++
			if why := tenantWideExhausted(export); why != "" {
				return r.fail(ctx, export, "CaptureFailed", why)
			}
			return r.requeueExport(ctx, export, tenant)
		}
		return ctrl.Result{}, err
	}

	archived, err := r.archivedMailboxes(ctx, export, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	alerts, err := r.alertSubscriptions(ctx, export, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	key, unsigned := r.bundleSigningKey()
	unit, err := r.manifestUnitWith(export, tenant, encryption, rights, archived, signing{key: key, clusterUID: r.clusterUID(ctx), alerts: alerts})
	if err != nil {
		return r.fail(ctx, export, "ManifestFailed", err.Error())
	}
	done, err := r.ensureCaptureJob(ctx, export, unit)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		if why := tenantWideExhausted(export); why != "" {
			return r.fail(ctx, export, "CaptureFailed", why)
		}
		return r.requeueExport(ctx, export, tenant)
	}
	if !export.CapturesTenantCore() {
		// The entry the manifest's unit is booked on, which nothing else
		// moves off Pending when the tenant's own is left out.
		entry := appStatus(&export.Status.Apps, backupTenantComponent)
		entry.Phase = gentianov1alpha1.TenantExportPhaseReady
		entry.Message = "the manifest only: this export was asked for its apps alone"
	}

	if err := r.stopRunningExportJobs(ctx, export); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.discardPassphrase(ctx, export); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.discardStagedSecrets(ctx, export); err != nil {
		return ctrl.Result{}, err
	}
	export.Status.Phase = gentianov1alpha1.TenantExportPhaseReady
	export.Status.CompletedAt = ptrNow()
	tenantExportTotal.WithLabelValues(tenant.Name, string(gentianov1alpha1.TenantExportPhaseReady)).Inc()
	captured := fmt.Sprintf("%d app(s) captured", len(export.Status.Apps))
	// Said in the result and not only in a field: a bundle that does not
	// hold something the tenant has is not to be read as "all of it".
	if len(export.Status.NotIncluded) > 0 {
		captured += "; NOT in the bundle: " + strings.Join(export.Status.NotIncluded, "; ")
	}
	// An unsigned bundle restores, and brings back none of the rights
	// granted in the tenant: said here, where it can still be put right.
	if key == nil {
		captured += "; the bundle is NOT signed (" + unsigned + "): a restore of it brings back no right that was granted in the tenant"
	}
	// A profile may declare secrets its data is welded to
	// (spec.backup.boundSecrets). Of the vault a bundle carries the secrets
	// the platform generated for the app and nothing else, so these are not
	// in it, and an export that said only "captured" would be claiming more
	// than it did.
	if unbound := r.appsWithBoundSecrets(ctx, export); len(unbound) > 0 {
		captured += "; the secrets " + strings.Join(unbound, ", ") +
			" declare in spec.backup.boundSecrets are NOT in the bundle (of the vault a bundle holds the secrets the platform generated for an app, and no other): their data restores readable only where those secrets are the same"
	}
	setStatusCondition(&export.Status.Conditions, export.Generation, conditionExportComplete, metav1.ConditionTrue, "Captured", captured)
	return ctrl.Result{}, r.persist(ctx, export)
}

// notIncluded is what the tenant has that an export of it does not capture,
// beyond what no bundle ever holds.
//
// An export captures every app the tenant has, installed or uninstalled
// with its data kept, unless it was asked for some of them only; and what
// is the tenant's own. What it leaves out of that it names here, so that
// nobody takes a bundle for a copy of everything a deletion would destroy.
func (r *TenantExportReconciler) notIncluded(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	export *gentianov1alpha1.TenantExport,
) ([]string, error) {
	var out []string
	if !export.CapturesTenantCore() {
		out = append(out, "the tenant's own: its realm, its desktop's database and its mailboxes (this export was asked for its apps alone)")
	} else if r.Reconciler != nil {
		// Mailboxes on a domain that is not the tenant's alone.
		if _, shared, err := r.Reconciler.mailboxesOf(ctx, tenant); err != nil {
			return nil, err
		} else if shared != "" {
			out = append(out, shared)
		}
	}
	if len(export.Spec.Apps) == 0 {
		return out, nil
	}
	// Every app the tenant has, whatever this export was asked for.
	all, err := r.exportAppSet(ctx, tenant, &gentianov1alpha1.TenantExport{})
	if err != nil {
		return nil, err
	}
	var unasked []string
	for _, app := range all {
		if !slices.Contains(export.Spec.Apps, app) {
			unasked = append(unasked, app)
		}
	}
	if len(unasked) > 0 {
		out = append(out, "the installed apps this export was not asked for ("+strings.Join(unasked, ", ")+")")
	}
	retained, err := r.retainedApps(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var kept []string
	for _, app := range retained {
		if !slices.Contains(export.Spec.Apps, app.name) {
			kept = append(kept, app.name)
		}
	}
	if len(kept) > 0 {
		out = append(out, "the data of uninstalled apps this export was not asked for ("+strings.Join(kept, ", ")+
			"): deleting the tenant destroys this data")
	}
	return out, nil
}

// archivedMailboxes names the archived mailboxes the export's mailboxes
// archive holds: the tenant's records of mailboxes archived in the domain
// that was captured. Empty when no mailboxes were captured.
func (r *TenantExportReconciler) archivedMailboxes(ctx context.Context, export *gentianov1alpha1.TenantExport, tenant *gentianov1alpha1.Tenant) ([]bundle.ArchivedMailbox, error) {
	domain := ""
	for _, app := range export.Status.Apps {
		if app.Name != backupTenantComponent {
			continue
		}
		for _, a := range app.Artefacts {
			if a.Kind == bundle.ArtefactMailboxes {
				domain = a.Name
			}
		}
	}
	if domain == "" {
		return nil, nil
	}
	records := &gentianov1alpha1.MailboxRemovalList{}
	if err := r.List(ctx, records); err != nil {
		return nil, fmt.Errorf("list the records of archived mailboxes: %w", err)
	}
	var out []bundle.ArchivedMailbox
	for i := range records.Items {
		record := &records.Items[i]
		if record.Spec.Tenant != tenant.Name || record.Status.Phase != gentianov1alpha1.MailboxRemovalArchived || record.Status.Domain != domain {
			continue
		}
		entry := bundle.ArchivedMailbox{
			Archive: record.Status.Archive, Address: record.Spec.Address, By: record.Spec.RequestedBy.Name,
			SizeBytes: record.Status.SizeBytes, Messages: record.Status.Messages,
		}
		if record.Status.ArchivedAt != nil {
			entry.ArchivedAt = record.Status.ArchivedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Archive < out[j].Archive })
	return out, nil
}

// manifestUnit is the Job that writes the manifest, beside the object store.
func (r *TenantExportReconciler) manifestUnit(
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	encryption backup.Encryption,
	rights *bundle.ManifestRights,
) (captureUnit, error) {
	return r.manifestUnitWith(export, tenant, encryption, rights, nil, signing{})
}

// signing is what a manifest is signed with: the cluster's key, nil for an
// unsigned bundle, and the cluster's id, which the manifest records.
type signing struct {
	key        *backup.SigningKey
	clusterUID string
	// alerts is who is mailed the tenant's alerts, which the manifest
	// records beside (alert_subscriptions.go).
	alerts alertLists
}

// manifestUnitWith is manifestUnit with the archived mailboxes the bundle
// holds named in the manifest.
func (r *TenantExportReconciler) manifestUnitWith(
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	encryption backup.Encryption,
	rights *bundle.ManifestRights,
	archived []bundle.ArchivedMailbox,
	sign signing,
) (captureUnit, error) {
	params := r.jobParams(tenant, backupTenantComponent, export, encryption)
	params.Name = exportJobName(tenant.Name, export.Name, backupTenantComponent, "manifest")

	info := backup.NewBundleInfo(tenant.Name, export.Name, timeOrNow(export.Status.StartedAt), encryption)
	manifest := r.buildManifest(export, tenant)
	manifest.Rights = rights
	manifest.ArchivedMailboxes = archived
	manifest.ClusterUID = sign.clusterUID
	manifest.AlertSubscriptions = sign.alerts.tenant
	manifest.ClusterAlertSubscriptions = sign.alerts.cluster
	job, err := backup.ManifestJob(params, manifest, info, sign.key)
	if err != nil {
		return captureUnit{}, err
	}
	return captureUnit{
		Kind: "manifest", Name: "manifest.json", Path: "manifest.json",
		JobName: params.Name, Job: job,
	}, nil
}

// appsWithBoundSecrets names the captured apps whose profile declares bound
// secrets.
func (r *TenantExportReconciler) appsWithBoundSecrets(ctx context.Context, export *gentianov1alpha1.TenantExport) []string {
	profiles, err := loadComponentProfileIndex(ctx, r.Client)
	if err != nil {
		return nil
	}
	var names []string
	for _, app := range export.Status.Apps {
		if profile, ok := profileFromIndex(profiles, app.Name); ok && profile.Spec.Backup != nil && len(profile.Spec.Backup.BoundSecrets) > 0 {
			names = append(names, app.Name)
		}
	}
	return names
}

func (r *TenantExportReconciler) buildManifest(
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
) *backup.Manifest {
	spec := tenant.Spec.DeepCopy()
	m := &backup.Manifest{
		SchemaVersion: backup.ManifestSchemaVersion,
		Tenant:        tenant.Name,
		TenantSpec:    spec,
		Export:        export.Name,
		CreatedAt:     timeOrNow(export.Status.StartedAt),
		// Where and by what the bundle was written, for a restore to compare
		// with where it restores to.
		OperatorVersion: backup.PlatformVersionLine,
		NotIncluded:     export.Status.NotIncluded,
	}
	// The realm, unless the export left the tenant's own out.
	if export.CapturesTenantCore() {
		m.Identity = &backup.ManifestIdentity{
			Realm: keycloakRealmName(tenant),
			Path:  backup.IdentityArtefact,
			// Keycloak's partial-export carries no credentials, so a restore
			// must re-invite rather than pretend the old passwords survived.
			PasswordsIncluded: false,
		}
	}
	if r.Reconciler != nil {
		m.Domain = r.Reconciler.tenantEffectiveDomain(tenant)
		m.Cluster = r.Reconciler.ClusterID
		m.KernelDomain = r.Reconciler.KernelDomain
	}
	// The binding is a TenantDomain beside the tenant, not one of its
	// settings: recorded so that wherever the bundle goes it can be said
	// that it has to be declared again.
	m.CustomDomain = tenant.Status.Domain
	// What is the tenant's own, from what the status says was captured: the
	// desktop's database and, where the cluster keeps them, the mailboxes.
	for _, app := range export.Status.Apps {
		if app.Name != backupTenantComponent {
			continue
		}
		for _, a := range app.Artefacts {
			store := &backup.ManifestStore{Kind: a.Kind, Name: a.Name, Path: a.Path}
			switch a.Kind {
			case bundle.ArtefactPostgres:
				m.Shell = store
			case bundle.ArtefactMailboxes:
				m.Mailboxes = store
			}
		}
	}
	for _, app := range export.Status.Apps {
		// The tenant-wide captures have their own places in the manifest
		// (identity, shell) and are not an app. Format 1 listed them among
		// the apps.
		if app.Name == backupTenantComponent {
			continue
		}
		entry := backup.ManifestApp{
			Name:         app.Name,
			Profile:      app.Name,
			ChartVersion: app.ChartVersion,
			Digest:       app.Digest,
			QuiesceStart: timeOrEmpty(app.QuiesceStart),
			QuiesceEnd:   timeOrEmpty(app.QuiesceEnd),
			QuiesceMode:  app.QuiesceMode,
			Stores:       manifestStores(app),
			// Uninstalled, its data kept: no build wrote it that is running
			// now, so none is recorded.
			Retained: app.Retained,
		}
		// What the app was, by the inventory: the engine and the releases a
		// restore checks the installed app against.
		for _, a := range app.Artefacts {
			switch a.Kind {
			case bundle.ArtefactPostgres:
				entry.DatabaseEngine = string(gentianov1alpha1.DatabaseEnginePostgreSQL)
			case bundle.ArtefactMariaDB:
				entry.DatabaseEngine = string(gentianov1alpha1.DatabaseEngineMariaDB)
			}
		}
		entry.Releases = []string{backup.AppRelease(app.Name), backup.DirectRelease(backup.TenantNamespace(tenant), app.Name)}
		m.Apps = append(m.Apps, entry)
	}
	return m
}

// failApp resumes the app and fails the whole export. A partial bundle is left
// in place: it is evidence, and deleting it would remove the only record of
// what went wrong.
// finalize is the deletion path: it aborts a running export and removes the
// bundle from the object store before the CR is allowed to disappear.
//
// Resume comes first, unconditionally. Deleting the CR is the only abort a
// tenant admin has, and this reconcile loop is the only thing that knows an
// app is paused — without this, deleting a running export would freeze its
// current app at zero replicas with nothing left to notice.
func (r *TenantExportReconciler) finalize(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenantName string,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(export, exportFinalizer) {
		// An export from before the finalizer existed; nothing holds it.
		return ctrl.Result{}, nil
	}
	logger := log.FromContext(ctx).WithName("tenantexport")

	if err := r.resumeAll(ctx, export, tenantName); err != nil {
		return ctrl.Result{}, err
	}
	// Best effort, as on the failure path: staged Secrets are transient state
	// and must not be able to block deletion.
	_ = r.discardPassphrase(ctx, export)
	_ = r.discardDestinationCredential(ctx, export)
	_ = r.discardStagedSecrets(ctx, export)

	// Outstanding capture Jobs upload into the very prefix being deleted;
	// stop them before the cleanup Job races them.
	if err := r.deleteExportJobs(ctx, export); err != nil {
		return ctrl.Result{}, err
	}

	// A backup exists to survive the deletion of what it backs up.
	//
	// These CRs live in the tenant's namespace, so tearing a tenant down
	// deletes them — and deleting them used to delete their bundles, which
	// made "purge the tenant and restore it" destroy the only thing that could
	// have restored it. Teardown therefore keeps the bundles and says where
	// they are; only deleting an export while its tenant still exists means
	// "delete this backup".
	//
	// The cost is deliberate: bundles outlive their tenant and are removed by
	// hand, which matters for an erasure request. That is the right way round
	// — retained data can still be deleted afterwards, and a bundle deleted
	// during teardown is gone at the one moment it was most needed.
	if torn, why := r.tenantTeardown(ctx, export.Namespace, tenantName); torn {
		if b := export.Status.Bundle; b != nil && b.Prefix != "" {
			logger.Info("keeping bundle: the tenant is being torn down, and a backup must outlive it",
				"export", export.Name, "bucket", b.Bucket, "prefix", b.Prefix, "reason", why)
		}
		controllerutil.RemoveFinalizer(export, exportFinalizer)
		return ctrl.Result{}, r.Update(ctx, export)
	}

	done, retryAfter, err := r.ensureBundleDeleted(ctx, export, tenantName, logger)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		if retryAfter <= 0 {
			retryAfter = exportRequeueAfter
		}
		return ctrl.Result{RequeueAfter: retryAfter}, nil
	}
	controllerutil.RemoveFinalizer(export, exportFinalizer)
	return ctrl.Result{}, r.Update(ctx, export)
}

// tenantTeardown reports whether this export is disappearing because its tenant
// is, rather than because someone deleted the backup.
//
// Either signal is enough on its own: the namespace going away sweeps every
// export in it, and the Tenant going away is what the namespace is following.
// A lookup that fails for any other reason is treated as teardown too — the
// safe direction, since the consequence is a retained bundle rather than a
// deleted one.
func (r *TenantExportReconciler) tenantTeardown(
	ctx context.Context,
	namespace, tenantName string,
) (bool, string) {
	ns := &corev1.Namespace{}
	switch err := r.Get(ctx, types.NamespacedName{Name: namespace}, ns); {
	case apierrors.IsNotFound(err):
		return true, "namespace is gone"
	case err != nil:
		return true, fmt.Sprintf("namespace could not be read: %v", err)
	case ns.DeletionTimestamp != nil:
		return true, "namespace is terminating"
	}

	tenant := &gentianov1alpha1.Tenant{}
	switch err := r.Get(ctx, types.NamespacedName{Name: tenantName}, tenant); {
	case apierrors.IsNotFound(err):
		return true, "tenant is gone"
	case err != nil:
		return true, fmt.Sprintf("tenant could not be read: %v", err)
	case tenant.DeletionTimestamp != nil:
		return true, "tenant is terminating"
	}
	return false, ""
}

// bundleDeleteJobName names the cleanup Job; deleteExportJobs spares it.
func bundleDeleteJobName(tenantName, exportName string) string {
	return exportJobName(tenantName, exportName, "bundle", "rm")
}

// deleteExportJobs removes every capture Job belonging to this export, in
// every namespace a unit runs in, ended or not.
func (r *TenantExportReconciler) deleteExportJobs(ctx context.Context, export *gentianov1alpha1.TenantExport) error {
	tenantName := tenantNameFromNamespace(export.Namespace)
	return deleteRunJobs(ctx, r.Client, export.Namespace, export.Name, backup.RunKindExport,
		bundleDeleteJobName(tenantName, export.Name), false)
}

// stopRunningExportJobs removes the capture Jobs of this export that have not
// ended, with their pods. An export that has ended has no use for them, and
// one left running holds what it captures (a volume unit keeps the app's
// ReadWriteOnce claim attached) while it waits on staged Secrets that are
// discarded next. Jobs that ended are left to their TTL.
func (r *TenantExportReconciler) stopRunningExportJobs(ctx context.Context, export *gentianov1alpha1.TenantExport) error {
	tenantName := tenantNameFromNamespace(export.Namespace)
	return deleteRunJobs(ctx, r.Client, export.Namespace, export.Name, backup.RunKindExport,
		bundleDeleteJobName(tenantName, export.Name), true)
}

// runOfOtherKindUnderWay reports whether a run of the other kind than kind
// with this name has started in the namespace and not ended.
func runOfOtherKindUnderWay(ctx context.Context, c client.Client, namespace, name, kind string) (bool, error) {
	key := types.NamespacedName{Name: name, Namespace: namespace}
	if kind == backup.RunKindRestore {
		run := &gentianov1alpha1.TenantExport{}
		if err := c.Get(ctx, key, run); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return run.Status.StartedAt != nil && !run.IsTerminal(), nil
	}
	run := &gentianov1alpha1.TenantRestore{}
	if err := c.Get(ctx, key, run); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return run.Status.StartedAt != nil && !run.IsTerminal(), nil
}

// deleteRunJobs deletes the Jobs of one run, an export or a restore as kind
// says, in every namespace its units run in, with their pods. By the tenant's
// label as well as the run's: those namespaces are shared, and another tenant
// may have a run of the same name. An export and a restore may share a name
// too: a Job labeled as the other kind's is never deleted, and a Job with no
// kind label is deleted only while no run of the other kind with the name is
// under way, since it may be that run's. The Job named keep is spared, and
// with runningOnly so is every Job that has completed or failed.
func deleteRunJobs(ctx context.Context, c client.Client, tenantNamespace, runName, kind, keep string, runningOnly bool) error {
	tenantName := tenantNameFromNamespace(tenantNamespace)
	var otherUnderWay *bool
	for _, ns := range runNamespaces(tenantNamespace) {
		jobs := &batchv1.JobList{}
		if err := c.List(ctx, jobs,
			client.InNamespace(ns),
			client.MatchingLabels{backup.ExportLabel: runName, tenantLabel: tenantName}); err != nil {
			return fmt.Errorf("list the Jobs of %s in %s: %w", runName, ns, err)
		}
		for i := range jobs.Items {
			job := &jobs.Items[i]
			if job.Name == keep || (runningOnly && meta.JobEnded(job)) {
				continue
			}
			switch jobKind := job.Labels[backup.RunKindLabel]; {
			case jobKind != "" && jobKind != kind:
				continue
			case jobKind == "":
				if otherUnderWay == nil {
					running, err := runOfOtherKindUnderWay(ctx, c, tenantNamespace, runName, kind)
					if err != nil {
						return err
					}
					otherUnderWay = &running
				}
				if *otherUnderWay {
					continue
				}
			}
			if err := c.Delete(ctx, job,
				client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete Job %s in %s: %w", job.Name, ns, err)
			}
		}
	}
	return nil
}

// ensureBundleDeleted runs the bundle-cleanup Job and reports when the
// bundle is gone.
//
// A write-protected (WORM) bucket refuses to delete an object before its lock
// ends. The Job reads the locks first and, while one holds, deletes nothing
// and says until when; the export then stays, being deleted, and this comes
// back after that date (retryAfter), as backup software does with a locked
// store. A legal hold has no end: it is looked at again once a day.
//
// A cleanup Job that exhausts its retries releases the CR anyway: an
// undeletable object is the worse failure, and the log names the bucket and
// prefix the leftover objects can be removed from by hand, and what the Job
// said.
func (r *TenantExportReconciler) ensureBundleDeleted(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenantName string,
	logger logr.Logger,
) (done bool, retryAfter time.Duration, err error) {
	bundle := export.Status.Bundle
	if bundle == nil || bundle.Bucket == "" || bundle.Prefix == "" {
		// Nothing was ever written; there is nothing to clean.
		return true, 0, nil
	}

	name := bundleDeleteJobName(tenantName, export.Name)
	existing := &batchv1.Job{}
	err = r.Get(ctx, types.NamespacedName{Name: name, Namespace: s3Namespace}, existing)
	switch {
	case apierrors.IsNotFound(err):
		// Deleting a bundle must address the storage it was written to. A
		// cleanup that assumed the platform's own would report success having
		// deleted a prefix that was never there, leaving the real objects.
		deleteParams := backup.JobParams{
			Namespace:       s3Namespace,
			Name:            name,
			Tenant:          tenantName,
			App:             "bundle",
			Export:          export.Name,
			RunKind:         backup.RunKindExport,
			Bucket:          bundle.Bucket,
			Prefix:          bundle.Prefix,
			Endpoint:        bundle.Endpoint,
			Region:          bundle.Region,
			AddressingStyle: bundle.AddressingStyle,
			BackoffLimit:    exportCaptureBackoffLimit,
		}
		if bundle.CredentialSecret != "" {
			deleteParams.UploadCredentialsSecret = bundle.CredentialSecret
		}
		job := backup.BundleDeleteJob(deleteParams)
		if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
			return false, 0, fmt.Errorf("create bundle cleanup Job %s: %w", name, err)
		}
		return false, 0, nil
	case err != nil:
		return false, 0, err
	}

	done = true
	switch {
	case meta.JobComplete(existing):
		if until, held := r.bundleLock(ctx, name); held {
			// The finished Job is the record that the bundle is held, and
			// until when. It stays until then: deleting it is an event that
			// reconciles this export at once, which would find no Job and
			// run a new one, again and again for as long as the lock lasts.
			//
			// A minute past the lock's end: the store's clock and ours need
			// not agree to the second. A legal hold has no end; it is looked
			// at again a day after the Job said so.
			rerun := until.Add(time.Minute)
			if until.IsZero() {
				rerun = jobFinishedAt(existing).Add(bundleLegalHoldRecheck)
			}
			if wait := time.Until(rerun); wait > 0 {
				if until.IsZero() {
					logger.Info("bundle is under a legal hold; looking again in a day",
						"export", export.Name, "bucket", bundle.Bucket, "prefix", bundle.Prefix)
				} else {
					logger.Info("bundle is locked by its bucket; deleting it when the lock ends",
						"export", export.Name, "bucket", bundle.Bucket, "prefix", bundle.Prefix, "lockedUntil", until.UTC().Format(time.RFC3339))
				}
				return false, wait, nil
			}
			// The hold has ended: this Job goes, and the next pass runs a new one.
			done = false
		}
	case meta.JobFailed(existing):
		logger.Error(nil, "bundle cleanup failed; releasing the export anyway - remove the objects by hand",
			"export", export.Name, "bucket", bundle.Bucket, "prefix", bundle.Prefix, "job", name,
			"reason", r.captureFailureReason(ctx, s3Namespace, name))
	default:
		return false, 0, nil
	}
	if err := r.Delete(ctx, existing,
		client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return false, 0, err
	}
	return done, retryAfter, nil
}

// jobFinishedAt is when job finished, or when it was made if it does not
// say; a Job that says neither is taken as finished now.
func jobFinishedAt(job *batchv1.Job) time.Time {
	switch {
	case job.Status.CompletionTime != nil:
		return job.Status.CompletionTime.Time
	case !job.CreationTimestamp.IsZero():
		return job.CreationTimestamp.Time
	}
	return time.Now()
}

// bundleLegalHoldRecheck is how often a bundle under a legal hold, which has
// no end date, is looked at again.
const bundleLegalHoldRecheck = 24 * time.Hour

// bundleLock reads what a completed bundle-delete Job said about the
// bucket's locks: held, with the lock's end (zero for a legal hold), when it
// deleted nothing because the bucket would have refused. A pod that cannot
// be read says nothing held, and the export is released as before.
func (r *TenantExportReconciler) bundleLock(ctx context.Context, jobName string) (until time.Time, held bool) {
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(s3Namespace),
		client.MatchingLabels{"job-name": jobName}); err != nil {
		return time.Time{}, false
	}
	for i := range pods.Items {
		for _, cs := range pods.Items[i].Status.ContainerStatuses {
			t := cs.State.Terminated
			if t == nil || t.ExitCode != 0 {
				continue
			}
			msg := strings.TrimSpace(t.Message)
			if msg == backup.BundleLegalHold {
				return time.Time{}, true
			}
			if rest, ok := strings.CutPrefix(msg, backup.BundleLockedUntil+" "); ok {
				// Held even when the date has passed since: nothing was
				// deleted, and the next Job deletes it.
				if at, err := time.Parse(time.RFC3339, strings.TrimSpace(rest)); err == nil {
					return at, true
				}
			}
		}
	}
	return time.Time{}, false
}

func (r *TenantExportReconciler) failApp(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenant *gentianov1alpha1.Tenant,
	appName, message string,
) (ctrl.Result, error) {
	entry := appStatus(&export.Status.Apps, appName)
	if err := resumeQuiescedApp(ctx, r.Client, r.Reconciler,
		tenant.Name, appName, entry.QuiesceMode, entry.Message); err != nil {
		return ctrl.Result{}, fmt.Errorf("resume %s after failure: %w", appName, err)
	}
	unmarkQuiesced(&export.Status.Quiesced, appName)
	// The app is resumed by the time we get here, and the status must say so:
	// quiesceEnd left unset painted the app as "paused now" in the Admin
	// Console for as long as the failed export existed, which reads as an
	// outage when there is none.
	if entry.QuiesceStart != nil && entry.QuiesceEnd == nil {
		entry.QuiesceEnd = ptrNow()
		tenantExportQuiesceDuration.
			WithLabelValues(tenant.Name, appName).
			Observe(entry.QuiesceEnd.Sub(entry.QuiesceStart.Time).Seconds())
	}
	entry.Phase = gentianov1alpha1.TenantExportPhaseFailed
	entry.Message = message
	return r.fail(ctx, export, "CaptureFailed", fmt.Sprintf("%s: %s", appName, message))
}

func (r *TenantExportReconciler) fail(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	reason, message string,
) (ctrl.Result, error) {
	return r.end(ctx, export, gentianov1alpha1.TenantExportPhaseFailed, reason, message)
}

// end finishes an export that did not complete: failed, or skipped.
func (r *TenantExportReconciler) end(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	phase gentianov1alpha1.TenantExportPhase,
	reason, message string,
) (ctrl.Result, error) {
	// Best effort: a failure to tidy up must not mask the failure being
	// reported, but it is still attempted on the way out, and again on every
	// reconcile of the ended export. The Jobs first: a unit still running
	// would otherwise wait for ever on the Secrets discarded after them.
	_ = r.stopRunningExportJobs(ctx, export)
	_ = r.discardPassphrase(ctx, export)
	_ = r.discardDestinationCredential(ctx, export)
	_ = r.discardStagedSecrets(ctx, export)
	export.Status.Phase = phase
	export.Status.CompletedAt = ptrNow()
	tenantExportTotal.WithLabelValues(tenantNameFromNamespace(export.Namespace), string(phase)).Inc()
	setStatusCondition(&export.Status.Conditions, export.Generation, conditionExportComplete, metav1.ConditionFalse, reason, message)
	return ctrl.Result{}, r.persist(ctx, export)
}

// resumeAll puts back everything this export paused, and is what makes a
// terminal export safe to leave alone.
func (r *TenantExportReconciler) resumeAll(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenantName string,
) error {
	if len(export.Status.Quiesced) == 0 {
		return nil
	}
	for _, appName := range append([]string(nil), export.Status.Quiesced...) {
		entry := appStatus(&export.Status.Apps, appName)
		if err := resumeQuiescedApp(ctx, r.Client, r.Reconciler,
			tenantName, appName, entry.QuiesceMode, entry.Message); err != nil {
			return fmt.Errorf("resume %s: %w", appName, err)
		}
		unmarkQuiesced(&export.Status.Quiesced, appName)
	}
	return r.persist(ctx, export)
}

// resumeStale resumes any paused app other than the one being captured now.
func (r *TenantExportReconciler) resumeStale(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	tenantName, current string,
) error {
	changed := false
	for _, appName := range append([]string(nil), export.Status.Quiesced...) {
		if appName == current {
			continue
		}
		entry := appStatus(&export.Status.Apps, appName)
		if err := resumeQuiescedApp(ctx, r.Client, r.Reconciler,
			tenantName, appName, entry.QuiesceMode, entry.Message); err != nil {
			return fmt.Errorf("resume stale %s: %w", appName, err)
		}
		unmarkQuiesced(&export.Status.Quiesced, appName)
		changed = true
	}
	if changed {
		return r.persist(ctx, export)
	}
	return nil
}

func (r *TenantExportReconciler) requeueExport(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
	_ *gentianov1alpha1.Tenant,
) (ctrl.Result, error) {
	return resultUnlessError(ctrl.Result{RequeueAfter: exportRequeueAfter}, r.persist(ctx, export))
}

// blockedByAnotherExport reports whether an older, unfinished export holds the
// tenant, or one of the apps this one captures when both capture apps alone. Ordering by creation time makes the winner deterministic, so two
// exports created together do not each decide the other should go first.
func (r *TenantExportReconciler) blockedByAnotherExport(
	ctx context.Context,
	export *gentianov1alpha1.TenantExport,
) (string, bool, error) {
	others := &gentianov1alpha1.TenantExportList{}
	if err := r.List(ctx, others, client.InNamespace(export.Namespace)); err != nil {
		return "", false, err
	}
	for i := range others.Items {
		other := &others.Items[i]
		if other.Name == export.Name || other.IsTerminal() || !export.OverlapsWith(other) {
			continue
		}
		if other.CreationTimestamp.Before(&export.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&export.CreationTimestamp) && other.Name < export.Name) {
			return other.Name, true, nil
		}
	}
	return "", false, nil
}

func (r *TenantExportReconciler) persist(ctx context.Context, export *gentianov1alpha1.TenantExport) error {
	export.Status.ObservedGeneration = export.Generation
	if err := r.Status().Update(ctx, export); err != nil {
		return err
	}
	recordExportOutcome(export)
	return nil
}

// exportAppSet resolves which apps to capture.
//
// The App claims in the tenant namespace are the authority, not
// Tenant.spec.apps. They are not the same list: a Composition may install an
// app the tenant never asked for by name — the LLM wiring adds open-webui to
// every tenant on a cluster with llmSupport enabled — and such an app has a
// database and volumes like any other. Reading spec.apps alone silently
// skipped it, producing a backup that looked complete and was not, which is
// the one failure this whole subsystem exists to prevent.
//
// spec.apps is still unioned in, so an app whose claim has not appeared yet is
// captured rather than quietly dropped.
func (r *TenantExportReconciler) exportAppSet(
	ctx context.Context,
	tenant *gentianov1alpha1.Tenant,
	export *gentianov1alpha1.TenantExport,
) ([]string, error) {
	seen := map[string]struct{}{}
	var installed []string
	add := func(name string) {
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		installed = append(installed, name)
	}

	claims := &unstructured.UnstructuredList{}
	claims.SetGroupVersionKind(appClaimGVK.GroupVersion().WithKind("AppList"))
	if err := r.List(ctx, claims, client.InNamespace(backup.TenantNamespace(tenant))); err != nil {
		// Not fatal on its own: spec.apps still gives a usable set, and an
		// export that captures the declared apps beats one that refuses.
		log.FromContext(ctx).Error(err, "listing App claims; falling back to spec.apps",
			"tenant", tenant.Name)
	} else {
		for i := range claims.Items {
			add(appClaimProfile(&claims.Items[i]))
		}
	}

	// The installed apps: a component the platform places is the
	// platform's, not the tenant's install, and is not exported.
	fromSpec, err := placement.Installed(ctx, r.Client, tenant.Spec.Apps)
	if err != nil {
		return nil, err
	}
	for _, app := range fromSpec {
		add(app.Profile)
	}
	sort.Strings(installed)

	if len(export.Spec.Apps) == 0 {
		return installed, nil
	}

	wanted := make(map[string]struct{}, len(export.Spec.Apps))
	for _, name := range export.Spec.Apps {
		wanted[name] = struct{}{}
	}
	var selected []string
	for _, name := range installed {
		if _, ok := wanted[name]; ok {
			selected = append(selected, name)
		}
	}
	return selected, nil
}

// appClaimProfile returns the profile an App claim installs.
//
// spec.profileRef.name is what the Compositions set; spec.profile is the older
// spelling, and the claim's own name is the last resort, since each claim is
// named after its profile.
func appClaimProfile(claim *unstructured.Unstructured) string {
	if name, ok, _ := unstructured.NestedString(claim.Object, "spec", "profileRef", "name"); ok && name != "" {
		return name
	}
	if name, ok, _ := unstructured.NestedString(claim.Object, "spec", "profile"); ok && name != "" {
		return name
	}
	return claim.GetName()
}

func (r *TenantExportReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&gentianov1alpha1.TenantExport{}).
		// Woken by its own capture Jobs, wherever they run (the database dumps
		// run beside the database, not in the tenant's namespace). A unit is
		// recorded done only when a pass sees its Job complete; waiting for the
		// next requeue lost the completion to the Job's removal on a busy
		// operator, and the Job was run again with the app still paused.
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(r.exportOfJob)).
		Named("tenantexport").
		Complete(r.Definitions.Guard(r.Client, &gentianov1alpha1.TenantExport{}, r))
}

// exportOfJob is the TenantExport a capture Job works for, by its labels:
// the export's name and the tenant whose namespace holds it. Nothing for
// any other Job, a restore's among them.
func (r *TenantExportReconciler) exportOfJob(ctx context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	export, tenantName := labels[backup.ExportLabel], labels[meta.TenantLabel]
	if export == "" || tenantName == "" || labels[meta.ManagedByLabel] != meta.ManagedByValue {
		return nil
	}
	if kind := labels[backup.RunKindLabel]; kind != "" && kind != backup.RunKindExport {
		return nil
	}
	ns, err := tenantNamespaceByName(ctx, r.Client, tenantName)
	if err != nil || ns == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: export, Namespace: ns}}}
}
