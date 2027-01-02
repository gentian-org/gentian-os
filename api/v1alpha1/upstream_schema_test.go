/*
Copyright The Gentian OS Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package v1alpha1_test

import "testing"

// spec.upstream says where an app comes from upstream (gentian-os#1881). Each
// source states how a new release is verified, and the rules hold that to
// what the source can offer: an asset only of a release, a digest only of an
// image or chart, a commit only of a tag. A hold says why.
func TestUpstreamRules(t *testing.T) {
	v := loadCRD(t, "gentianos.io_componentprofiles.yaml")

	if _, ok := v.schema.Properties["spec"].Properties["upstream"]; !ok {
		t.Fatal("the definition has no spec.upstream: a profile declaring it would be pruned, and say nothing")
	}

	app := "  classes: [app]\n  launch: none\n  trustTier: certified\n  upstream:\n"
	release := "    - name: wordcraft-web\n      source: github-releases\n      repository: storytold/wordcraft\n" +
		"      versionFile: images/wordcraft/versions.env\n      key: CRAFT_VERSION\n      maintainer: apps-team\n"
	image := "    - name: roundcube\n      source: oci\n      repository: docker.io/roundcube/roundcubemail\n" +
		"      versionFile: images/roundcube/versions.env\n      key: ROUNDCUBE_IMAGE\n      maintainer: apps-team\n"
	tag := "    - name: open-webui\n      source: github-tags\n      repository: open-webui/open-webui\n" +
		"      versionFile: images/open-webui/versions.env\n      key: OPEN_WEBUI_VERSION\n      maintainer: apps-team\n"

	chart := "    - name: openproject-chart\n      source: helm\n      repository: https://charts.openproject.org\n" +
		"      versionFile: charts/openproject/UPSTREAM\n      key: CHART_VERSION\n      maintainer: apps-team\n"

	for _, c := range []struct{ name, spec, want string }{
		{"a release with its asset and checksum file", app + release + "      asset: wordcraft-web-{version}.zip\n      checksum: upstream-checksum-file\n      checksumKey: CRAFT_WEB_SHA256\n      scheme: semver-0\n", ""},
		{"a release verified by the asset's own hash", app + release + "      checksum: sha256-of-asset\n      checksumKey: CRAFT_WEB_SHA256\n", ""},
		{"an asset hash with nowhere to pin it", app + release + "      checksum: sha256-of-asset\n", "name where, in checksumKey"},
		{"an image by digest, following one series", app + image + "      checksum: digest\n      series: 1.7.x\n", ""},
		{"a tag pinned to its commit", app + tag + "      checksum: commit\n      checksumKey: OPEN_WEBUI_COMMIT\n", ""},
		{"a signed image", app + image + "      checksum: cosign\n", ""},
		{"a chart named in its repository, verified by the package's own hash", app + chart + "      asset: openproject\n      checksum: sha256-of-asset\n      checksumKey: CHART_SHA256\n", ""},
		{"a chart by digest", app + chart + "      checksum: digest\n", ""},
		{"held, with a reason", app + release + "      checksum: sha256-of-asset\n      checksumKey: CRAFT_WEB_SHA256\n      hold: {reason: 0.21 drops the file API the host relies on}\n", ""},

		{"an asset of an image", app + image + "      asset: x.zip\n      checksum: digest\n", "asset is for source github-releases or helm"},
		{"a checksum file for a tag", app + tag + "      checksum: upstream-checksum-file\n", "needs source github-releases"},
		{"a checksum file for a chart", app + chart + "      asset: openproject\n      checksum: upstream-checksum-file\n      checksumKey: CHART_SHA256\n", "needs source github-releases"},
		{"an asset hash of an image", app + image + "      checksum: sha256-of-asset\n      checksumKey: X_SHA256\n", "needs source github-releases or helm"},
		{"a digest of a release", app + release + "      checksum: digest\n", "checksum digest is for source oci or helm"},
		{"a commit of an image", app + image + "      checksum: commit\n", "checksum commit is for source github-releases or github-tags"},
		{"no checksum", app + release, "checksum: Required value"},
		{"no maintainer", app + "    - name: x\n      source: oci\n      repository: r\n      versionFile: f\n      key: K\n      checksum: digest\n", "maintainer: Required value"},
		{"a hold without a reason", app + release + "      checksum: sha256-of-asset\n      checksumKey: CRAFT_WEB_SHA256\n      hold: {}\n", "reason: Required value"},
		{"a hold whose reason says nothing", app + release + "      checksum: sha256-of-asset\n      checksumKey: CRAFT_WEB_SHA256\n      hold: {reason: later}\n", "reason"},
		{"a series that is a version", app + image + "      checksum: digest\n      series: \"18.0\"\n", "series"},
		{"an absolute version file", app + "    - name: x\n      source: oci\n      repository: r\n      versionFile: /etc/x\n      key: K\n      checksum: digest\n      maintainer: m\n", "versionFile"},
		{"an unknown source", app + "    - name: x\n      source: gitlab\n      repository: r\n      versionFile: f\n      key: K\n      checksum: digest\n      maintainer: m\n", "source"},
	} {
		expect(t, c.name, v.check(t, profileHead+c.spec, ""), c.want)
	}
}
