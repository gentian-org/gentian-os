/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/security"
)

func appsService(t *testing.T, objects ...runtime.Object) *Service {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := gentianov1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return &Service{client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()}
}

func component(name, reason, message string, ready bool) *gentianov1alpha1.Component {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	c := &gentianov1alpha1.Component{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "tenant-demo"},
		Spec:       gentianov1alpha1.ComponentSpec{ProfileRef: gentianov1alpha1.ProfileRef{Name: name}},
	}
	if reason != "" {
		c.Status.Conditions = []metav1.Condition{{
			Type: "Ready", Status: status, Reason: reason, Message: message,
		}}
	}
	return c
}

func profile(name string, annotations map[string]string) *gentianov1alpha1.ComponentProfile {
	return &gentianov1alpha1.ComponentProfile{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
}

func byProfile(t *testing.T, states []AppState) map[string]AppState {
	t.Helper()
	out := map[string]AppState{}
	for _, s := range states {
		out[s.Profile] = s
	}
	return out
}

// What the platform places in a tenant is listed with origin "default", so
// a screen can show that it runs and offer nothing to do about it; what the
// tenant installed is "install".
func TestThePlatformsOwnComponentsAreListedWithTheirOrigin(t *testing.T) {
	desktop := component("desktop", "Ready", "release deployed", true)
	placed := profile("desktop", nil)
	placed.Spec.Placement = &gentianov1alpha1.ComponentPlacement{Tenants: gentianov1alpha1.PlacementEvery}
	installed := component("wiki", "Ready", "release deployed", true)
	unlabelled := component("notes", "Ready", "release deployed", true)
	s := appsService(t, demoTenant(), placed, desktop, installed, unlabelled)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)
	for name, want := range map[string]string{"desktop": "default", "wiki": "install", "notes": "install"} {
		state, listed := got[name]
		if !listed || state.Origin != want {
			t.Errorf("%s: listed=%v origin=%q, want %q (%+v)", name, listed, state.Origin, want, states)
		}
	}
	if !got["desktop"].Ready {
		t.Errorf("the default component's state is not reported: %+v", got["desktop"])
	}
}

// Three phases, because those are the three things a person can do about an
// app: wait, use it, or look at it. What separates waiting from looking is
// whether the reason resolves without anybody changing the install.
func TestAnAppIsInstallingReadyOrFailing(t *testing.T) {
	s := appsService(t, demoTenant(),
		component("wiki", "Ready", "release deployed", true),
		component("drive", "Installing", "release created; waiting for the chart to deploy", false),
		component("crm", "PrivilegesPending", "waiting for podSecurity/run-as-root", false),
		component("notes", "ProfileMissing", "profile notes is not in the catalog", false),
		component("fresh", "", "", false),
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)
	for name, want := range map[string]string{
		"wiki": AppPhaseReady, "drive": AppPhaseInstalling, "crm": AppPhaseInstalling,
		"notes": AppPhaseFailing, "fresh": AppPhaseInstalling,
	} {
		if got[name].Phase != want {
			t.Errorf("%s is %q, want %q (%+v)", name, got[name].Phase, want, got[name])
		}
	}
	if !got["wiki"].Ready || got["drive"].Ready {
		t.Errorf("ready: wiki=%v drive=%v", got["wiki"].Ready, got["drive"].Ready)
	}
	if got["notes"].Failure != "ProfileMissing" || !strings.Contains(got["notes"].Message, "not in the catalog") {
		t.Errorf("the failing app does not say why: %+v", got["notes"])
	}
}

// Kubernetes retries a container that cannot start for ever, so the chart is
// "still deploying" for ever too. The pods are what say it never will.
func TestAWorkloadThatCannotStartIsFailingNotInstalling(t *testing.T) {
	s := appsService(t, demoTenant(),
		component("wiki", "Installing", "waiting for the release to be ready", false),
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "wiki-0", Namespace: "tenant-demo",
				Labels: map[string]string{"app.kubernetes.io/instance": "tenant-demo-wiki"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "xwiki",
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("250m"),
					corev1.ResourceMemory: resource.MustParse("512Mi"),
				}},
			}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "xwiki",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "ImagePullBackOff", Message: "Back-off pulling image",
				}},
			}}},
		},
		// Somebody else's pod in the same namespace says nothing about this app.
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: "drive-0", Namespace: "tenant-demo",
				Labels: map[string]string{"app.kubernetes.io/instance": "tenant-demo-drive"},
			},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  "drive",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
			}}},
		},
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("states = %+v", states)
	}
	wiki := states[0]
	if wiki.Reserved == nil || wiki.Reserved.CPUMilli != 250 || wiki.Reserved.MemoryBytes != 512<<20 {
		t.Fatalf("reserved = %+v", wiki.Reserved)
	}
	if wiki.Phase != AppPhaseFailing || !strings.Contains(wiki.Failure, "ImagePullBackOff") ||
		!strings.Contains(wiki.Failure, "wiki-0") {
		t.Fatalf("wiki = %+v", wiki)
	}
}

// Add-ons are not apps a tenant administrator installed, and are not listed
// as apps. An app the platform places is listed as the platform's (origin
// default): it runs, and a screen offers nothing to do about it.
func TestAddonsAreNotListedAndPlatformAppsAreThePlatforms(t *testing.T) {
	s := appsService(t, demoTenant(),
		component("wiki", "Ready", "", true),
		component("desktop", "Ready", "", true),
		component("nextcloud-calendar-ce", "Ready", "", true),
		profile("desktop", map[string]string{platformAppAnnotation: "true"}),
		profile("nextcloud-calendar-ce", map[string]string{deploymentRoleAnnotation: deploymentRoleAddon}),
		profile("wiki", nil),
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	origins := map[string]string{}
	for _, st := range states {
		origins[st.Profile] = st.Origin
	}
	if fmt.Sprint(origins) != "map[desktop:default wiki:install]" {
		t.Fatalf("states = %+v", states)
	}
}

// An add-on that runs as its own Component asks for privileges under its own
// name, and is listed under the app it activates in, so that whoever watches
// the app sees what the add-on waits for and whom to ask.
func TestAnAddonsPendingPrivilegesAreListedUnderItsApp(t *testing.T) {
	base := component("nextcloud-base-ce", "Ready", "", true)
	base.Spec.Addons = []string{"nextcloud-calendar-ce", "nextcloud-deck-ce"}
	calendar := component("nextcloud-calendar-ce", "PrivilegesPending", "waiting for egress/caldav", false)
	calendar.Status.PendingPrivileges = []string{"egress/caldav"}
	s := appsService(t, demoTenant(), base, calendar,
		profile("nextcloud-base-ce", nil),
		profile("nextcloud-calendar-ce", map[string]string{deploymentRoleAnnotation: deploymentRoleAddon}),
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 || len(states[0].Addons) != 1 {
		t.Fatalf("states = %+v", states)
	}
	addon := states[0].Addons[0]
	if addon.Name != "nextcloud-calendar-ce" || addon.Ready || addon.Phase != AppPhaseInstalling ||
		len(addon.PendingPrivilegeApprovals) != 1 || addon.PendingPrivilegeApprovals[0].Privilege != "egress/caldav" ||
		addon.PendingPrivilegeApprovals[0].ApprovedBy != security.PrivilegeApproverPerimeter {
		t.Fatalf("addon = %+v", addon)
	}
}

func TestATenantTheClusterDoesNotHaveIsAnError(t *testing.T) {
	s := appsService(t)
	if _, err := s.AppStates(context.Background(), "nobody"); err == nil {
		t.Fatal("no error for a tenant that does not exist")
	}
}

// Taking an app away must never take its data with it by accident, so a purge
// is refused while the tenant still has the app.
func TestAPurgeIsRefusedWhileTheAppIsInstalled(t *testing.T) {
	tenant := demoTenant()
	tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "wiki"}}
	s := appsService(t, tenant, component("wiki", "Ready", "", true))

	_, err := s.PurgeApp(context.Background(), "demo", "wiki", "tom@example.com")
	if !errors.Is(err, ErrStillInstalled) {
		t.Fatalf("err = %v", err)
	}
}

// A component the platform places keeps its data while it is placed: the
// purge is refused at once, not after waiting for a Component that stays.
func TestAPurgeIsRefusedWhileTheComponentIsPlaced(t *testing.T) {
	tenant := demoTenant()
	tenant.Spec.Apps = []gentianov1alpha1.TenantApp{{Profile: "sync", Placed: true}}
	s := appsService(t, tenant, component("sync", "Ready", "", true))

	_, err := s.PurgeApp(context.Background(), "demo", "sync", "tom@example.com")
	if !errors.Is(err, ErrStillInstalled) {
		t.Fatalf("err = %v", err)
	}
}

// An app that waits for a credential only a person can provide says which:
// no bundle carries one, so an import would otherwise wait two hours for a
// reason nobody is told.
func TestAnAppWaitingForASuppliedCredentialNamesIt(t *testing.T) {
	shop := profile("shop", nil)
	shop.Spec.Secrets = &gentianov1alpha1.ComponentSecrets{Supplied: []gentianov1alpha1.SuppliedSecret{{Name: "payments", DisplayName: "Payment keys"}}}
	wiki := profile("wiki", nil)
	wiki.Spec.Secrets = &gentianov1alpha1.ComponentSecrets{Supplied: []gentianov1alpha1.SuppliedSecret{{Name: "token"}}}
	s := appsService(t, demoTenant(), shop, wiki,
		component("shop", "Installing", "waiting for the release", false),
		// Up: whatever it was given, it waits for nothing.
		component("wiki", "Ready", "release deployed", true),
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)
	if a := got["shop"].AwaitingCredentials; len(a) != 1 || a[0].Name != "payments" || a[0].DisplayName != "Payment keys" || a[0].Requirement != "app-demo-shop-payments" {
		t.Errorf("shop awaits %+v", a)
	}
	if a := got["wiki"].AwaitingCredentials; len(a) != 0 {
		t.Errorf("a ready app awaits %+v", a)
	}
}

// Each pending request says who answers it, so a console offers the approval
// to that person and nobody else; the plain list stays as it was for a reader
// that knows only that.
func TestEachPendingPrivilegeSaysWhoAnswersIt(t *testing.T) {
	crm := component("crm", "PrivilegesPending", "waiting for approval", false)
	crm.Status.PendingPrivileges = []string{"egress/smtp-relay", "podSecurity/run-as-root"}
	s := appsService(t, demoTenant(), crm, component("wiki", "Ready", "release deployed", true))
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)
	if len(got["crm"].PendingPrivileges) != 2 {
		t.Fatalf("pendingPrivileges = %v", got["crm"].PendingPrivileges)
	}
	want := []PendingPrivilege{
		{Privilege: "egress/smtp-relay", ApprovedBy: security.PrivilegeApproverPerimeter},
		{Privilege: "podSecurity/run-as-root", ApprovedBy: security.PrivilegeApproverSecurityOfficer},
	}
	approvals := got["crm"].PendingPrivilegeApprovals
	if len(approvals) != len(want) {
		t.Fatalf("pendingPrivilegeApprovals = %+v, want %+v", approvals, want)
	}
	for i := range want {
		if !reflect.DeepEqual(approvals[i], want[i]) {
			t.Errorf("pendingPrivilegeApprovals[%d] = %+v, want %+v", i, approvals[i], want[i])
		}
	}
	if got["wiki"].PendingPrivilegeApprovals != nil {
		t.Errorf("an app waiting for nothing lists %+v", got["wiki"].PendingPrivilegeApprovals)
	}
}

// A pending egress request tells the approver what it names: its hosts, or
// that the approval names them.
func TestAPendingEgressRequestSaysWhoNamesItsHosts(t *testing.T) {
	profile := &gentianov1alpha1.ComponentProfile{}
	profile.Spec.Requires = &gentianov1alpha1.RequirementSpec{Privileges: &gentianov1alpha1.PrivilegeRequest{
		Egress: []gentianov1alpha1.EgressRequest{
			{Name: "calendars", Reason: "reads the calendars people connected", Hosts: []string{"graph.microsoft.com"}},
			{Name: "backends", Reason: "sends the plans to the ERP its owner runs", HostsAtApproval: true},
		},
	}}
	comp := &gentianov1alpha1.Component{}
	comp.Status.PendingPrivileges = []string{"egress/backends", "egress/calendars"}
	got := pendingApprovals(comp, profile, nil, time.Now())
	if len(got) != 2 || !got[0].HostsAtApproval || len(got[0].Hosts) != 0 ||
		got[1].HostsAtApproval || !reflect.DeepEqual(got[1].Hosts, []string{"graph.microsoft.com"}) {
		t.Errorf("pending = %+v", got)
	}
}

func binding(consumer, contract, provider string, capabilities ...string) *gentianov1alpha1.IntegrationBinding {
	return &gentianov1alpha1.IntegrationBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "demo--" + consumer + "--" + contract, Namespace: "tenant-demo"},
		Spec: gentianov1alpha1.IntegrationBindingSpec{
			Contract:     contract,
			Consumer:     gentianov1alpha1.AppEndpoint{App: consumer, Namespace: "tenant-demo"},
			Provider:     gentianov1alpha1.AppEndpoint{App: provider, Namespace: "tenant-demo"},
			Capabilities: capabilities,
		},
	}
}

func grant(app string, consume ...gentianov1alpha1.ConsumeGrantSpec) *gentianov1alpha1.AppGrant {
	return &gentianov1alpha1.AppGrant{
		ObjectMeta: metav1.ObjectMeta{Name: app, Namespace: "tenant-demo"},
		Spec:       gentianov1alpha1.AppGrantSpec{App: app, Consume: consume},
	}
}

// An app that is bound to a provider and may not consume from it yet is
// ready all the same: it runs without that integration. What it waits for
// is said beside its phase, so that whoever looks at the app is told that
// an approval is the missing piece. A grant that covers the binding ends
// it; one that covers part of it leaves the rest.
func TestAnAppNamesTheIntegrationsThatWaitForAGrant(t *testing.T) {
	s := appsService(t, demoTenant(),
		component("mail", "Ready", "release deployed", true),
		component("tasks", "Ready", "release deployed", true),
		component("notes", "Ready", "release deployed", true),
		component("wiki", "Ready", "release deployed", true),
		// mail: nothing granted. Two contracts, to show the order.
		binding("mail", "contacts-store", "drive", "carddav:read", "carddav:write"),
		binding("mail", "calendar-store", "drive", "caldav:read"),
		// tasks: half of it granted.
		binding("tasks", "calendar-store", "drive", "caldav:read", "caldav:write"),
		grant("tasks", gentianov1alpha1.ConsumeGrantSpec{Contract: "calendar-store", Granted: []string{"caldav:read"}}),
		// notes: all of it granted, and a grant for a contract of another app's.
		binding("notes", "file-store", "drive", "webdav:read"),
		grant("notes", gentianov1alpha1.ConsumeGrantSpec{Contract: "file-store", Granted: []string{"webdav:read", "webdav:write"}}),
		// wiki consumes nothing.
	)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)

	mail := got["mail"]
	if mail.Phase != AppPhaseReady || !mail.Ready {
		t.Errorf("an app that waits for a grant is still ready: %+v", mail)
	}
	want := []AwaitedIntegration{
		{Contract: "calendar-store", Provider: "drive", Ungranted: []string{"caldav:read"}},
		{Contract: "contacts-store", Provider: "drive", Ungranted: []string{"carddav:read", "carddav:write"}},
	}
	if !reflect.DeepEqual(mail.AwaitingIntegrations, want) {
		t.Errorf("mail waits for %+v, want %+v", mail.AwaitingIntegrations, want)
	}

	want = []AwaitedIntegration{{Contract: "calendar-store", Provider: "drive", Ungranted: []string{"caldav:write"}}}
	if !reflect.DeepEqual(got["tasks"].AwaitingIntegrations, want) {
		t.Errorf("tasks waits for %+v, want %+v", got["tasks"].AwaitingIntegrations, want)
	}
	for _, name := range []string{"notes", "wiki"} {
		if len(got[name].AwaitingIntegrations) != 0 {
			t.Errorf("%s waits for nothing, got %+v", name, got[name].AwaitingIntegrations)
		}
	}

	// Left out of the answer where there is nothing to say.
	raw, err := json.Marshal(got["wiki"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "awaitingIntegrations") {
		t.Errorf("an app that waits for nothing does not carry the field: %s", raw)
	}
}

// A screen groups a tenant's components by what they are and keeps a bridge
// with its app, and says what stops working before a provider is removed:
// the state carries the class, the launch, the bridged app and the
// providers a profile names.
func TestAnAppSaysWhatItIsAndWhatItWorksWith(t *testing.T) {
	engine := component("engine", "Ready", "release deployed", true)
	engine.Spec.Class = gentianov1alpha1.ComponentClassApp
	engineProfile := profile("engine", nil)
	engineProfile.Spec.Launch = gentianov1alpha1.ComponentLaunchNone

	app := component("flows", "Ready", "release deployed", true)
	app.Spec.Class = gentianov1alpha1.ComponentClassApp
	appProfile := profile("flows", nil)
	appProfile.Spec.Launch = gentianov1alpha1.ComponentLaunchTile
	appProfile.Spec.Integrations = []gentianov1alpha1.IntegrationRef{
		{Contract: "process-engine", Provider: "engine"},
		{Contract: "notices"},
	}

	bridge := component("flows-bridge", "Ready", "release deployed", true)
	bridge.Spec.Class = gentianov1alpha1.ComponentClassBridge
	bridgeProfile := profile("flows-bridge", nil)
	bridgeProfile.Spec.Launch = gentianov1alpha1.ComponentLaunchNone
	bridgeProfile.Spec.Bridge = &gentianov1alpha1.BridgeSpec{App: &gentianov1alpha1.BridgedApp{Profile: "flows"}}

	s := appsService(t, demoTenant(), engine, engineProfile, app, appProfile, bridge, bridgeProfile)
	states, err := s.AppStates(context.Background(), "demo")
	if err != nil {
		t.Fatal(err)
	}
	got := byProfile(t, states)
	if e := got["engine"]; e.Class != "app" || e.Launch != "none" || len(e.Uses) != 0 {
		t.Errorf("engine: %+v", e)
	}
	f := got["flows"]
	if f.Class != "app" || f.Launch != "tile" {
		t.Errorf("flows: %+v", f)
	}
	if len(f.Uses) != 1 || f.Uses[0] != (AppUse{Contract: "process-engine", Provider: "engine"}) {
		t.Errorf("flows uses %+v, want the named provider only", f.Uses)
	}
	if b := got["flows-bridge"]; b.Class != "bridge" || b.BridgeOf != "flows" {
		t.Errorf("bridge: %+v", b)
	}
}
