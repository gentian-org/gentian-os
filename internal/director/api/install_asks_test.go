/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/director/api"
	"github.com/gentian-org/gentian-os/internal/director/authz"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/gitops"
)

// askingEgress is a catalog's profile that asks for a way out by host.
func askingEgress(name, request, host string) string {
	return profileNamed(name, "one") + "  requires:\n    privileges:\n      egress:\n        - name: " + request +
		"\n          reason: reaches the service it connects\n          hosts: [" + host + "]\n"
}

// startAsking is a director whose catalog offers a recorder that asks for a
// way out and comes with a relay that asks for one too.
func startAsking(t *testing.T, seed ...func(remote string)) (*harness, string) {
	t.Helper()
	recorder := askingEgress("recorder", "recordings", "api.recorder.example") + "  comesWith: [relay]\n"
	src := catalogues(t, served{"gentian": {"recorder": recorder, "relay": askingEgress("relay", "upstream", "relay.example")}})
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.ClaimPath: claimWith(gitops.CatalogueSource{Name: "gentian", URL: src.URL + "/gentian"}),
		})
		for _, more := range seed {
			more(remote)
		}
	}, withFetcher(src))
	return h, sha(recorder)
}

func asksPath(digest string) string {
	return "/v1/tenants/demo/catalogues/gentian/entries/recorder/asks?digest=" + digest
}

func waitingAsks(t *testing.T, out map[string]any) []string {
	t.Helper()
	var got []string
	for _, raw := range out["egress"].([]any) {
		e := raw.(map[string]any)
		got = append(got, fmt.Sprintf("%v %v %v", e["install"], e["privilege"], e["hosts"]))
	}
	return got
}

// What a build asks for is said before it is installed: its own requests and
// those of the apps it comes with, and whether the caller may approve them.
// Reading it writes nothing.
func TestWhatABuildAsksForIsSaidBeforeItIsInstalled(t *testing.T) {
	h, digest := startAsking(t)
	before := h.tip(t)
	code, out := h.do(t, "GET", asksPath(digest), h.token(t, "tenant-demo", "tom"), "")
	if code != http.StatusOK {
		t.Fatalf("asks = %d %v", code, out)
	}
	want := "recorder egress/recordings [api.recorder.example]|relay egress/upstream [relay.example]"
	if got := strings.Join(waitingAsks(t, out), "|"); got != want {
		t.Fatalf("asks:\n%s\nwant:\n%s", got, want)
	}
	if out["mayApprove"] != true {
		t.Errorf("the tenant's perimeter approver is not told they may approve: %v", out["mayApprove"])
	}
	if with := out["egress"].([]any)[1].(map[string]any)["cameWith"]; with != "recorder" {
		t.Errorf("the relay's request does not say what it comes with: %v", with)
	}
	if code, out := h.do(t, "GET", asksPath(digest), h.token(t, "tenant-demo", "mia"), ""); code != http.StatusOK || out["mayApprove"] != false {
		t.Errorf("a member: %d, mayApprove %v", code, out["mayApprove"])
	}
	if h.tip(t) != before {
		t.Fatal("reading what a build asks for moved the repository")
	}
	if code, _ := h.do(t, "GET", asksPath("sha256:"+strings.Repeat("0", 64)), h.token(t, "tenant-demo", "tom"), ""); code < 400 {
		t.Errorf("a digest the source does not serve answered %d", code)
	}
}

// An install names the requests its caller approves, and each is recorded
// as that person's grant, by the authority an approval afterwards has. What
// was approved no longer waits.
func TestAnInstallApprovesTheRequestsItNames(t *testing.T) {
	h, digest := startAsking(t)
	tom := h.token(t, "tenant-demo", "tom")
	body := fmt.Sprintf(`{"coordinate":"gentian/recorder","digest":%q,"approve":[`+
		`{"install":"recorder","privilege":"egress/recordings"},{"install":"relay","privilege":"egress/upstream"}]}`, digest)
	code, out := h.do(t, "POST", "/v1/tenants/demo/apps/recorder", tom, body)
	if code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	if approved, _ := out["approved"].([]any); len(approved) != 2 {
		t.Fatalf("approved = %v", out["approved"])
	}
	if entry := appEntryOf(t, h, "demo", "relay"); !strings.Contains(entry, "cameWith: recorder") {
		t.Fatalf("the relay did not come with the app:\n%q", entry)
	}
	_, list := h.do(t, "GET", "/v1/tenants/demo/privileges", tom, "")
	grants, _ := list["privileges"].([]any)
	if len(grants) != 2 {
		t.Fatalf("grants = %v", list["privileges"])
	}
	for _, raw := range grants {
		g := raw.(map[string]any)
		if g["approver"] != "tom" {
			t.Errorf("a grant's approver is %v, want the caller", g["approver"])
		}
		// Each records the hosts its request named, as the build stated them.
		want := map[string]string{"recorder": "[api.recorder.example]", "relay": "[relay.example]"}[g["install"].(string)]
		if got := fmt.Sprint(g["hosts"]); got != want {
			t.Errorf("the grant of %v records hosts %s, want %s", g["install"], got, want)
		}
	}
	if trailer := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%B", "main"); !strings.Contains(trailer, "can_approve_privilege tenant:demo") {
		t.Errorf("the grant's commit does not name the authority:\n%s", trailer)
	}
	if _, out := h.do(t, "GET", asksPath(digest), tom, ""); len(waitingAsks(t, out)) != 0 {
		t.Errorf("what was approved still waits: %v", out["egress"])
	}
}

// Approving with an install is the perimeter approver's, and names what the
// build asks for. Anything else refuses the install: no app is installed
// and nothing is granted.
func TestAnInstallThatMayNotApproveInstallsNothing(t *testing.T) {
	h, digest := startAsking(t)
	before := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")) + dt.RemoteFile(t, h.remote, dt.TenantPath("solo"))
	install := func(tenant, token, approve string) (int, map[string]any) {
		return h.do(t, "POST", "/v1/tenants/"+tenant+"/apps/recorder", token,
			fmt.Sprintf(`{"coordinate":"gentian/recorder","digest":%q,"approve":[%s]}`, digest, approve))
	}
	own := `{"install":"recorder","privilege":"egress/recordings"}`
	// tina administers solo and is not its perimeter approver.
	tina := h.token(t, "tenant-solo", "tina")
	if code, out := install("solo", tina, own); code != http.StatusForbidden {
		t.Errorf("an install by somebody who may not approve: %d %v", code, out)
	}
	tom := h.token(t, "tenant-demo", "tom")
	if code, out := install("demo", tom, `{"install":"recorder","privilege":"egress/something-else"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("an approval of a request the build does not state: %d %v", code, out)
	}
	if code, out := install("demo", tom, `{"install":"nextcloud","privilege":"egress/recordings"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("an approval for another app: %d %v", code, out)
	}
	if code, out := install("demo", tom, `{"install":"recorder","privilege":"podSecurity/run-as-root"}`); code != http.StatusForbidden {
		t.Errorf("an approval of a pod-security waiver by somebody who is not the security officer: %d %v", code, out)
	}
	if code, out := install("demo", tom, `{"install":"recorder","privilege":"apiExtensions/types"}`); code != http.StatusBadRequest {
		t.Errorf("an approval of what is break-glass's with an install: %d %v", code, out)
	}
	if after := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")) + dt.RemoteFile(t, h.remote, dt.TenantPath("solo")); after != before {
		t.Fatal("a refused install changed a tenant")
	}
	if _, list := h.do(t, "GET", "/v1/tenants/demo/privileges", tom, ""); len(list["privileges"].([]any)) != 0 {
		t.Fatalf("a refused install granted: %v", list["privileges"])
	}
	// Without approve the same person installs, and the requests wait.
	if code, out := h.do(t, "POST", "/v1/tenants/solo/apps/recorder", tina,
		fmt.Sprintf(`{"coordinate":"gentian/recorder","digest":%q}`, digest)); code != http.StatusAccepted {
		t.Fatalf("install without approve = %d %v", code, out)
	}
	code, list := h.do(t, "GET", "/v1/tenants/solo/privileges", tina, "")
	if granted, _ := list["privileges"].([]any); code != http.StatusOK || len(granted) != 0 {
		t.Errorf("an install without approve granted: %d %v", code, list)
	}
}

// A request the cluster's policy answers waits for nobody, and is not
// offered for approval: hosts in a domain it trusts.
func TestWhatPolicyAnswersIsNotOfferedForApproval(t *testing.T) {
	policy := func(spec string) func(string) {
		return func(remote string) {
			dt.Commit(t, remote, map[string]string{
				"clusters/" + dt.Cluster + "/kernel/claims/" + gitops.PlatformSecurityFile: "apiVersion: gentianos.io/v1alpha1\n" +
					"kind: PlatformSecurityPolicy\nmetadata:\n  name: default\nspec:\n" + spec,
			})
		}
	}
	h, digest := startAsking(t, policy("  trustedDomains: [recorder.example]\n"))
	_, out := h.do(t, "GET", asksPath(digest), h.token(t, "tenant-demo", "tom"), "")
	if got := strings.Join(waitingAsks(t, out), "|"); got != "relay egress/upstream [relay.example]" {
		t.Errorf("with one trusted domain: %s", got)
	}
}

// startConsuming is a director whose catalog offers a recorder that consumes
// the tenant's files and comes with a relay. The relay consumes a contract of
// the recorder, which the platform pre-approves among apps installed
// together, and one that names no capability, which has nothing to grant.
func startConsuming(t *testing.T) (*harness, string) {
	t.Helper()
	recorder := profileNamed("recorder", "one") + "  comesWith: [relay]\n" +
		"  integrations:\n    - contract: file-store\n      asPerson: true\n      capabilities: [webdav:read, webdav:write]\n"
	relay := profileNamed("relay", "one") +
		"  integrations:\n    - contract: recordings\n      provider: recorder\n      capabilities: [read]\n" +
		"    - contract: notes\n"
	src := catalogues(t, served{"gentian": {"recorder": recorder, "relay": relay}})
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.ClaimPath: claimWith(gitops.CatalogueSource{Name: "gentian", URL: src.URL + "/gentian"}),
		})
	}, withFetcher(src))
	return h, sha(recorder)
}

func ungrantedAsks(t *testing.T, out map[string]any) []string {
	t.Helper()
	var got []string
	for _, raw := range out["integrations"].([]any) {
		e := raw.(map[string]any)
		got = append(got, fmt.Sprintf("%v %v %v", e["install"], e["contract"], e["capabilities"]))
	}
	return got
}

func grantsOf(t *testing.T, h *harness, tenant string) string {
	t.Helper()
	return dt.RemoteFile(t, h.remote, "clusters/"+dt.Cluster+"/tenants/"+tenant+"/"+gitops.GrantsFile)
}

// The integrations a build consumes are said before it is installed, beside
// its egress requests, with whether the caller may grant them. What the
// platform answers itself is not offered.
func TestWhatABuildConsumesIsSaidBeforeItIsInstalled(t *testing.T) {
	h, digest := startConsuming(t)
	code, out := h.do(t, "GET", asksPath(digest), h.token(t, "tenant-demo", "tom"), "")
	if code != http.StatusOK {
		t.Fatalf("asks = %d %v", code, out)
	}
	if got := strings.Join(ungrantedAsks(t, out), "|"); got != "recorder file-store [webdav:read webdav:write]" {
		t.Fatalf("integrations: %s", got)
	}
	if out["mayGrant"] != true {
		t.Errorf("the tenant's administrator is not told they may grant: %v", out["mayGrant"])
	}
	if first := out["integrations"].([]any)[0].(map[string]any); first["asPerson"] != true {
		t.Errorf("the integration does not say it acts as the person: %v", first)
	}
	if code, out := h.do(t, "GET", asksPath(digest), h.token(t, "tenant-demo", "mia"), ""); code != http.StatusOK || out["mayGrant"] != false {
		t.Errorf("a member: %d, mayGrant %v", code, out["mayGrant"])
	}
}

// An install names the contracts its caller grants, and each is added to the
// app's grant with exactly what the build asks of it, under the caller's
// name. What was granted no longer waits.
func TestAnInstallGrantsTheContractsItNames(t *testing.T) {
	h, digest := startConsuming(t)
	tom := h.token(t, "tenant-demo", "tom")
	body := fmt.Sprintf(`{"coordinate":"gentian/recorder","digest":%q,"grant":[{"install":"recorder","contract":"file-store"}]}`, digest)
	code, out := h.do(t, "POST", "/v1/tenants/demo/apps/recorder", tom, body)
	if code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	if granted, _ := out["granted"].([]any); len(granted) != 1 {
		t.Fatalf("granted = %v", out["granted"])
	}
	grants := grantsOf(t, h, "demo")
	for _, want := range []string{"app: recorder", "contract: file-store", "- webdav:read", "- webdav:write", "grantedBy: tom", gitops.GrantedWithInstallReason} {
		if !strings.Contains(grants, want) {
			t.Errorf("the grant does not say %q:\n%s", want, grants)
		}
	}
	if !strings.Contains(grants, "contract: recordings") {
		t.Errorf("the contract among the apps installed together was not pre-approved:\n%s", grants)
	}
	if strings.Contains(grants, "contract: notes") {
		t.Errorf("a contract that names no capability was granted:\n%s", grants)
	}
	if log := dt.Git(t, "", "--git-dir", h.remote, "log", "--format=%B", "main"); !strings.Contains(log, "can_grant tenant:demo") {
		t.Errorf("no commit names the authority the grant was given under:\n%s", log)
	}
	if _, out := h.do(t, "GET", asksPath(digest), tom, ""); len(ungrantedAsks(t, out)) != 0 {
		t.Errorf("what was granted still waits: %v", out["integrations"])
	}
}

// Granting with an install is whoever may grant's, and names what the build
// consumes. Anything else refuses the install with nothing written.
func TestAnInstallThatMayNotGrantInstallsNothing(t *testing.T) {
	h, digest := startConsuming(t)
	before := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")) + dt.RemoteFile(t, h.remote, dt.TenantPath("solo"))
	install := func(tenant, token, grant string) (int, map[string]any) {
		return h.do(t, "POST", "/v1/tenants/"+tenant+"/apps/recorder", token,
			fmt.Sprintf(`{"coordinate":"gentian/recorder","digest":%q,"grant":[%s]}`, digest, grant))
	}
	own := `{"install":"recorder","contract":"file-store"}`
	// tina administers solo and may not grant there.
	if code, out := install("solo", h.token(t, "tenant-solo", "tina"), own); code != http.StatusForbidden {
		t.Errorf("an install by somebody who may not grant: %d %v", code, out)
	}
	tom := h.token(t, "tenant-demo", "tom")
	if code, out := install("demo", tom, `{"install":"recorder","contract":"calendar-store"}`); code != http.StatusUnprocessableEntity {
		t.Errorf("a grant of a contract the build does not consume: %d %v", code, out)
	}
	if code, out := install("demo", tom, `{"install":"recorder","contract":"Not A Name"}`); code != http.StatusBadRequest {
		t.Errorf("a grant that names no contract: %d %v", code, out)
	}
	if after := dt.RemoteFile(t, h.remote, dt.TenantPath("demo")) + dt.RemoteFile(t, h.remote, dt.TenantPath("solo")); after != before {
		t.Fatal("a refused install changed a tenant")
	}
}

// askingWaivers is a catalog's profile that asks for two pod-security
// waivers, a cluster role that writes and an API extension.
func askingWaivers(name string) string {
	return profileNamed(name, "one") + `  requires:
    privileges:
      podSecurity:
        - name: needs-root
          policy: gentian-require-non-root
          scope: ` + name + `
          reason: the office server starts as root
        - name: needs-caps
          policy: gentian-restrict-capabilities
          scope: ` + name + `
          reason: the office server mounts its fonts
      clusterRoles:
        - name: tenant-exports
          serviceAccount: ` + name + `
          reason: starts exports
`
}

// platformSecurityPath is where the cluster's waiver allowlist is declared.
const platformSecurityPath = "clusters/" + dt.Cluster + "/kernel/claims/" + gitops.PlatformSecurityFile

// startWaiving is a director whose catalog offers an app that comes with an
// office server asking for waivers. The cluster permits one of them already.
func startWaiving(t *testing.T) (*harness, string) {
	return startWaivingWith(t)
}

// also answers yes to its own facts and asks the director's checker the rest.
type also struct {
	authz.Checker
	facts dt.Table
}

func (a also) Check(ctx context.Context, requestID, user, relation, object string) (bool, error) {
	if a.facts[user+" "+relation+" "+object] {
		return true, nil
	}
	return a.Checker.Check(ctx, requestID, user, relation, object)
}

// officerInstalls lets ines, demo's security officer, install apps in demo
// as well: one person who installs and approves waivers.
func officerInstalls(cfg *api.Config) {
	cfg.Authz = also{Checker: cfg.Authz, facts: dt.Table{"user:tenant-demo/ines can_install_app tenant:demo": true}}
}

func startWaivingWith(t *testing.T, opts ...func(*api.Config)) (*harness, string) {
	t.Helper()
	app := profileNamed("drive", "one") + "  comesWith: [office]\n"
	src := catalogues(t, served{"gentian": {"drive": app, "office": askingWaivers("office")}})
	h := startSeeded(t, nil, func(remote string) {
		dt.Commit(t, remote, map[string]string{
			dt.ClaimPath: claimWith(gitops.CatalogueSource{Name: "gentian", URL: src.URL + "/gentian"}),
			platformSecurityPath: "apiVersion: gentianos.io/v1alpha1\nkind: PlatformSecurityPolicy\nmetadata:\n  name: default\nspec:\n" +
				"  allowedMacWaivers:\n  - profile: office\n    policy: gentian-require-non-root\n    scope: office\n",
		})
	}, append([]func(*api.Config){withFetcher(src)}, opts...)...)
	return h, sha(app)
}

func waiverAsks(t *testing.T, out map[string]any) []string {
	t.Helper()
	var got []string
	for _, raw := range out["waivers"].([]any) {
		e := raw.(map[string]any)
		line := fmt.Sprintf("%v %v %v", e["install"], e["privilege"], e["cameWith"])
		if a, ok := e["allowlist"].(map[string]any); ok {
			line += fmt.Sprintf(" allow %v/%v/%v", a["profile"], a["policy"], a["scope"])
		}
		got = append(got, line)
	}
	return got
}

// What a build and the apps it comes with ask of the security officer is
// said before it is installed: the pod-security waivers, each with the
// allowlist entry it still needs, and whether the caller may approve them.
// What is break-glass's is not offered.
func TestTheWaiversABuildAsksForAreSaidBeforeItIsInstalled(t *testing.T) {
	h, digest := startWaiving(t)
	path := "/v1/tenants/demo/catalogues/gentian/entries/drive/asks?digest=" + digest
	code, out := h.do(t, "GET", path, h.token(t, "tenant-demo", "ines"), "")
	if code != http.StatusOK {
		t.Fatalf("asks = %d %v", code, out)
	}
	want := "office podSecurity/needs-root drive|office podSecurity/needs-caps drive allow office/gentian-restrict-capabilities/office"
	if got := strings.Join(waiverAsks(t, out), "|"); got != want {
		t.Fatalf("waivers:\n%s\nwant:\n%s", got, want)
	}
	if out["mayApproveWaivers"] != true {
		t.Errorf("the security officer is not told they may approve: %v", out["mayApproveWaivers"])
	}
	if code, out := h.do(t, "GET", path, h.token(t, "tenant-demo", "tom"), ""); code != http.StatusOK || out["mayApproveWaivers"] != false || len(waiverAsks(t, out)) != 2 {
		t.Errorf("the tenant's administrator: %d, mayApproveWaivers %v, waivers %v", code, out["mayApproveWaivers"], out["waivers"])
	}
}

// The security officer approves the waivers with the install: the allowlist
// entry a waiver still needs first, then each grant, by them and by the
// authority an approval afterwards has. Nothing waits any more.
func TestTheSecurityOfficerApprovesTheWaiversWithTheInstall(t *testing.T) {
	h, digest := startWaivingWith(t, officerInstalls)
	ines := h.token(t, "tenant-demo", "ines")
	body := fmt.Sprintf(`{"coordinate":"gentian/drive","digest":%q,"approve":[`+
		`{"install":"office","privilege":"podSecurity/needs-root"},{"install":"office","privilege":"podSecurity/needs-caps"}]}`, digest)
	code, out := h.do(t, "POST", "/v1/tenants/demo/apps/drive", ines, body)
	if code != http.StatusAccepted {
		t.Fatalf("install = %d %v", code, out)
	}
	if approved, _ := out["approved"].([]any); len(approved) != 2 {
		t.Fatalf("approved = %v", out["approved"])
	}
	_, list := h.do(t, "GET", "/v1/tenants/demo/privileges", ines, "")
	grants, _ := list["privileges"].([]any)
	if len(grants) != 2 {
		t.Fatalf("grants = %v", list["privileges"])
	}
	for _, raw := range grants {
		if g := raw.(map[string]any); g["approver"] != "ines" || g["install"] != "office" {
			t.Errorf("grant = %v", g)
		}
	}
	if security := dt.RemoteFile(t, h.remote, platformSecurityPath); !strings.Contains(security, "gentian-restrict-capabilities") ||
		!strings.Contains(security, "gentian-require-non-root") {
		t.Errorf("the allowlist does not hold both waivers:\n%s", security)
	}
	if trailer := dt.Git(t, "", "--git-dir", h.remote, "log", "-1", "--format=%B", "main"); !strings.Contains(trailer, "can_approve cluster:"+dt.Cluster) {
		t.Errorf("the grant's commit does not name the authority:\n%s", trailer)
	}
	path := "/v1/tenants/demo/catalogues/gentian/entries/drive/asks?digest=" + digest
	if _, out := h.do(t, "GET", path, ines, ""); len(waiverAsks(t, out)) != 0 {
		t.Errorf("what was approved still waits: %v", out["waivers"])
	}
}
