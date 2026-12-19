/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package branding

import (
	"strings"
	"testing"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

const aHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// brand.json names the background by its hash and type, and nothing of where
// it is stored: the desktop reads it from the store with a key of its own.
func TestBrandJSONNamesTheBackground(t *testing.T) {
	spec := &gentianov1alpha1.BrandingSpec{Identity: gentianov1alpha1.BrandIdentity{
		Background: &gentianov1alpha1.BrandBackground{SHA256: aHash, Type: "image/webp", Size: 1234},
	}}
	files, err := Render(spec)
	if err != nil {
		t.Fatal(err)
	}
	want := `"background":{"sha256":"` + aHash + `","type":"image/webp"}`
	if !strings.Contains(files.Text[IdentityFile], want) {
		t.Fatalf("brand.json = %s", files.Text[IdentityFile])
	}
	if files, _ := Render(&gentianov1alpha1.BrandingSpec{}); strings.Contains(files.Text[IdentityFile], "background") {
		t.Fatalf("a brand without a background names one: %s", files.Text[IdentityFile])
	}
}

// A background the pages could not show is refused before it is committed.
func TestABackgroundThePagesCannotShowIsRefused(t *testing.T) {
	for name, bg := range map[string]gentianov1alpha1.BrandBackground{
		"upper-case hash": {SHA256: strings.ToUpper(aHash), Type: "image/png", Size: 1},
		"short hash":      {SHA256: aHash[:63], Type: "image/png", Size: 1},
		"an SVG":          {SHA256: aHash, Type: "image/svg+xml", Size: 1},
		"empty":           {SHA256: aHash, Type: "image/png", Size: 0},
		"too large":       {SHA256: aHash, Type: "image/png", Size: MaxBackgroundBytes + 1},
	} {
		spec := &gentianov1alpha1.BrandingSpec{Identity: gentianov1alpha1.BrandIdentity{Background: &bg}}
		if _, err := Render(spec); err == nil {
			t.Errorf("%s: rendered", name)
		}
	}
}

// The type is read from the bytes: what a sender calls an image does not make
// it one.
func TestABackgroundsTypeIsReadFromItsBytes(t *testing.T) {
	for head, want := range map[string]string{
		"\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR":       "image/png",
		"\xff\xd8\xff\xe0\x00\x10JFIF\x00":          "image/jpeg",
		"RIFF\x00\x00\x00\x00WEBPVP8 ":              "image/webp",
		"<svg xmlns='http://www.w3.org/2000/svg'/>": "",
		"GIF89a\x01\x00\x01\x00":                    "",
		"just text":                                 "",
	} {
		if got := SniffBackground([]byte(head)); got != want {
			t.Errorf("%q: %q, want %q", head, got, want)
		}
	}
}
