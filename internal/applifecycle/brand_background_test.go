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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gentian-org/gentian-os/internal/branding"
)

// A background is stored under its hash in the brand's bucket, which is made
// on the first upload; it is read back as the image it is.
func TestABackgroundIsStoredUnderItsHash(t *testing.T) {
	store, admin := clusterStorage(t)
	s, _ := sourcesService(t, admin)
	image := "\xff\xd8\xff\xe0\x00\x10JFIF\x00" + strings.Repeat("p", 4096)

	bg, err := s.StoreBackground(context.Background(), strings.NewReader(image))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(image))
	if bg.SHA256 != hex.EncodeToString(sum[:]) || bg.Type != "image/jpeg" || bg.Size != int64(len(image)) {
		t.Fatalf("stored as %+v", bg)
	}
	if got := store.Get(branding.Bucket, "background/"+bg.SHA256); string(got) != image {
		t.Fatalf("the bucket holds %d bytes", len(got))
	}

	h := &HTTPServer{Service: s}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/branding/backgrounds/"+bg.SHA256, nil)
	req.SetPathValue("sha256", bg.SHA256)
	h.handleBackground(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != image || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("read back: %d %s, %d bytes", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
	}
}

// What is no JPEG, PNG or WebP, or is past the limit, is never stored.
func TestABackgroundThatIsNoImageOrTooLargeIsRefused(t *testing.T) {
	store, admin := clusterStorage(t)
	s, _ := sourcesService(t, admin)
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"an SVG":    {`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`, errBackgroundType},
		"a GIF":     {"GIF89a\x01\x00\x01\x00", errBackgroundType},
		"too large": {"\x89PNG\r\n\x1a\n" + strings.Repeat("x", branding.MaxBackgroundBytes), errBackgroundTooLarge},
	} {
		if _, err := s.StoreBackground(context.Background(), strings.NewReader(tc.body)); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if keys := store.Keys(branding.Bucket); len(keys) != 0 {
		t.Fatalf("stored %v", keys)
	}
}
