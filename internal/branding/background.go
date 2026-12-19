/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package branding

import (
	"fmt"
	"net/http"
	"regexp"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
)

// The brand's images live in the kernel's object store, not in the Branding:
// a photo is larger than the whole object may be. One bucket, and in it one
// object per image, keyed by the image's hash, so a changed image is a new
// key and a page may keep one for as long as it likes.
const (
	// Bucket holds the brand's images.
	Bucket = "kernel-branding"
	// BackgroundPrefix is where the desktop backgrounds are, the one part
	// of the bucket a reader's key may read.
	BackgroundPrefix = "background"
	// MaxBackgroundBytes is the largest background stored: a photo at a
	// desktop's resolution, with room to spare.
	MaxBackgroundBytes = 10 << 20
)

// backgroundTypes are the images a background may be: pixels a browser
// draws, never a document it runs.
var backgroundTypes = map[string]bool{"image/jpeg": true, "image/png": true, "image/webp": true}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BackgroundKey is the object a background is stored as.
func BackgroundKey(sha256 string) string { return BackgroundPrefix + "/" + sha256 }

// ValidSHA256 says whether s names an image the way a key does.
func ValidSHA256(s string) bool { return sha256Hex.MatchString(s) }

// SniffBackground reads an image's type from its first bytes, never from what
// its sender says it is; "" for anything a background may not be.
func SniffBackground(head []byte) string {
	t := http.DetectContentType(head)
	if backgroundTypes[t] {
		return t
	}
	return ""
}

// BackgroundType says whether t is a type a background may be.
func BackgroundType(t string) bool { return backgroundTypes[t] }

// checkBackground refuses a background the pages could not show.
func checkBackground(bg *gentianov1alpha1.BrandBackground) error {
	switch {
	case !ValidSHA256(bg.SHA256):
		return fmt.Errorf("background: sha256 is not 64 lower-case hex digits")
	case !backgroundTypes[bg.Type]:
		return fmt.Errorf("background: %q is not a JPEG, PNG or WebP image", bg.Type)
	case bg.Size < 1 || bg.Size > MaxBackgroundBytes:
		return fmt.Errorf("background: %d bytes is not between 1 and %d", bg.Size, MaxBackgroundBytes)
	}
	return nil
}
