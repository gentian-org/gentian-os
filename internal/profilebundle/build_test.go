/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package profilebundle

import (
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

const buildWiki = `apiVersion: gentianos.io/v1alpha1
kind: ComponentProfile
metadata:
  name: wiki
  labels:
    gentianos.io/profile-name: wiki
spec:
  classes: [app]
  launch: none
  trustTier: certified
  version: "1.0.0"
  package:
    chart:
      repository: oci://example.invalid/wiki
      name: wiki
      version: "1.0.0"
`

func buildOf(t *testing.T, bundle string) *gentianov1alpha1.ProfileBuild {
	t.Helper()
	p := &gentianov1alpha1.ComponentProfile{}
	if err := yaml.Unmarshal([]byte(bundle), p); err != nil {
		t.Fatal(err)
	}
	digest := Digest([]byte(bundle))
	_ = p
	return &gentianov1alpha1.ProfileBuild{
		ObjectMeta: metav1.ObjectMeta{Name: BuildName("wiki", digest)},
		Spec: gentianov1alpha1.ProfileBuildSpec{Profile: "wiki", Digest: digest, Origin: "cluster/gentian",
			Bundle: Encode([]byte(bundle))},
	}
}

func TestABuildNameIsTheProfileAndTwelveHexOfTheDigest(t *testing.T) {
	if got := BuildName("wiki", "sha256:0123456789abcdef0123456789abcdef"); got != "wiki-0123456789ab" {
		t.Fatalf("BuildName = %q", got)
	}
}

func TestTheProfileOfABuildIsReadWithItsBundleAndOrigin(t *testing.T) {
	profile, bundle, refusal := FromBuild(buildOf(t, buildWiki))
	if refusal != nil {
		t.Fatalf("refused: %s %s", refusal.Reason, refusal.Message)
	}
	if profile.Name != "wiki" || profile.Spec.Package.Chart.Version != "1.0.0" || string(bundle) != buildWiki {
		t.Fatalf("profile %s at %s, bundle %q", profile.Name, profile.Spec.Package.Chart.Version, bundle)
	}
	if profile.Annotations[Annotation] != Encode([]byte(buildWiki)) || profile.Annotations[OriginAnnotation] != "cluster/gentian" {
		t.Fatalf("annotations = %v", profile.Annotations)
	}
	// What it carries verifies as the profile on the cluster would.
	if r := Verify(profile, Digest([]byte(buildWiki))); r != nil {
		t.Fatalf("the build's profile does not verify against its own digest: %s", r.Message)
	}
}

func TestABuildThatIsNotWhatItSaysIsRefused(t *testing.T) {
	other := strings.ReplaceAll(buildWiki, `version: "1.0.0"`, `version: "2.0.0"`)

	tampered := buildOf(t, buildWiki)
	tampered.Spec.Bundle = Encode([]byte(other))
	if _, _, r := FromBuild(tampered); r == nil || r.Reason != ReasonMismatch {
		t.Fatalf("a bundle of another digest: %+v", r)
	}

	misnamed := buildOf(t, buildWiki)
	misnamed.Name = "wiki-000000000000"
	if _, _, r := FromBuild(misnamed); r == nil || r.Reason != ReasonMismatch {
		t.Fatalf("a build not named for its digest: %+v", r)
	}

	garbage := buildOf(t, buildWiki)
	garbage.Spec.Bundle = "not base64!"
	if _, _, r := FromBuild(garbage); r == nil || r.Reason != ReasonUnverifiable {
		t.Fatalf("a bundle that does not decode: %+v", r)
	}
}

// A build an earlier release wrote, of a profile in a shape this one no
// longer has, is refused rather than read: its spec could not be stored on
// the status, and one an earlier operator stored there keeps the build's
// object from being applied again. A field this release dropped and nothing
// requires is no refusal: the API server drops it too.
func TestABuildOfAProfileThisSchemaRefusesIsRefused(t *testing.T) {
	oldBridge := strings.Replace(buildWiki, "classes: [app]", "classes: [bridge]", 1) + `  bridge:
    kind: external
    app: {profile: nextcloud-base-ce}
    protocols:
    - {name: caldav, paths: [/remote.php/dav/calendars/]}
`
	_, _, r := FromBuild(buildOf(t, oldBridge))
	if r == nil || r.Reason != ReasonRefused || !strings.Contains(r.Message, "spec.bridge.ways: Required value") {
		t.Fatalf("a bridge of the old shape: %+v", r)
	}

	dropped := strings.Replace(buildWiki, `  launch: none
`, `  launch: none
  somethingThisReleaseDropped: true
`, 1)
	if _, _, r := FromBuild(buildOf(t, dropped)); r != nil {
		t.Fatalf("a profile with a dropped field: %s %s", r.Reason, r.Message)
	}
}

// What FromBuild keeps of a build is the caller's to change: the next caller
// is handed the build as it is, not as the last one left it.
func TestABuildReadAgainIsNotWhatACallerMadeOfIt(t *testing.T) {
	build := buildOf(t, buildWiki)
	first, bundle, refusal := FromBuild(build)
	if refusal != nil {
		t.Fatalf("refused: %s", refusal.Message)
	}
	first.Spec.Version = "changed"
	first.Annotations[OriginAnnotation] = "changed"
	bundle[0] = 'X'

	again, bundleAgain, refusal := FromBuild(build)
	if refusal != nil {
		t.Fatalf("refused: %s", refusal.Message)
	}
	if again.Spec.Version != "1.0.0" || again.Annotations[OriginAnnotation] != "cluster/gentian" || string(bundleAgain) != buildWiki {
		t.Fatalf("read again: version %q, origin %q, bundle %q", again.Spec.Version, again.Annotations[OriginAnnotation], bundleAgain)
	}
}

// A build that was read and verified does not answer for another under its
// name: the bundle is part of what is asked.
func TestABuildChangedAfterItWasReadIsReadAnew(t *testing.T) {
	build := buildOf(t, buildWiki)
	if _, _, refusal := FromBuild(build); refusal != nil {
		t.Fatalf("refused: %s", refusal.Message)
	}

	other := strings.ReplaceAll(buildWiki, `version: "1.0.0"`, `version: "2.0.0"`)
	tampered := build.DeepCopy()
	tampered.Spec.Bundle = Encode([]byte(other))
	if _, _, refusal := FromBuild(tampered); refusal == nil || refusal.Reason != ReasonMismatch {
		t.Fatalf("a bundle that is not its digest's, under the name of a build already read: %v", refusal)
	}
	// Refused each time, and the refusal a caller changed is not the next one's.
	_, _, refusal := FromBuild(tampered)
	if refusal == nil {
		t.Fatal("refused once and then not")
	}
	refusal.Message = "changed"
	if _, _, again := FromBuild(tampered); again == nil || again.Message == "changed" {
		t.Fatalf("the refusal read again: %v", again)
	}

	moved := build.DeepCopy()
	moved.Spec.Origin = "cluster/other"
	profile, _, refusal := FromBuild(moved)
	if refusal != nil {
		t.Fatalf("refused: %s", refusal.Message)
	}
	if profile.Annotations[OriginAnnotation] != "cluster/other" {
		t.Fatalf("origin = %q", profile.Annotations[OriginAnnotation])
	}
	// And the build as it was still reads as it was.
	if profile, _, refusal := FromBuild(build); refusal != nil || profile.Annotations[OriginAnnotation] != "cluster/gentian" {
		t.Fatalf("the first build read again: %v %v", profile, refusal)
	}
}

func TestWhatIsKeptOfBuildsIsBounded(t *testing.T) {
	kept := &buildsRead{m: map[string]*readOf{}}
	for i := 0; i < maxBuildsKept+10; i++ {
		kept.put(&readOf{name: BuildName("wiki", strings.Repeat("0", 6)+fmt.Sprintf("%06d", i))})
	}
	if len(kept.m) > maxBuildsKept {
		t.Fatalf("%d kept, the bound is %d", len(kept.m), maxBuildsKept)
	}
}
