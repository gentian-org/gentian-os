/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gentian-org/gentian-os/internal/branding"
	dt "github.com/gentian-org/gentian-os/internal/director/directortest"
	"github.com/gentian-org/gentian-os/internal/director/lifecycle"
)

// imageOperator stands in for the operator's brand store: it keeps what it
// is given, refuses what is too large, and serves what it keeps.
type imageOperator struct {
	*httptest.Server
	mu     sync.Mutex
	stored map[string][]byte
	sizes  []int
}

func startImageOperator(t *testing.T) *imageOperator {
	t.Helper()
	op := &imageOperator{stored: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/branding/backgrounds", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		op.mu.Lock()
		op.sizes = append(op.sizes, len(body))
		op.mu.Unlock()
		if len(body) > branding.MaxBackgroundBytes {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": "a background is at most 10485760 bytes"})
			return
		}
		sum := sha256.Sum256(body)
		key := hex.EncodeToString(sum[:])
		op.mu.Lock()
		op.stored[key] = body
		op.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"background": map[string]any{"sha256": key, "type": "image/png", "size": len(body)}})
	})
	mux.HandleFunc("GET /v1/branding/backgrounds/{sha256}", func(w http.ResponseWriter, r *http.Request) {
		op.mu.Lock()
		body, ok := op.stored[r.PathValue("sha256")]
		op.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(body)
	})
	op.Server = httptest.NewServer(mux)
	t.Cleanup(op.Close)
	return op
}

const backgroundPath = "/v1/clusters/" + dt.Cluster + "/branding/background"

// The image goes to the operator, the commit names what it stored, an edit
// of the rest of the brand keeps it, and removing it is a commit of its own.
func TestABackgroundIsStoredByTheOperatorAndNamedByACommit(t *testing.T) {
	op := startImageOperator(t)
	h := startWith(t, lifecycle.New(op.URL, func() string { return operatorToken }))
	alice := h.token(t, "gentian", "alice")
	image := "\x89PNG\r\n\x1a\n" + strings.Repeat("x", 2<<20)
	sum := sha256.Sum256([]byte(image))
	hash := hex.EncodeToString(sum[:])

	code, body := h.do(t, http.MethodPut, backgroundPath, alice, image)
	if code != http.StatusAccepted || body["commit"] != h.tip(t) {
		t.Fatalf("set: %d %v", code, body)
	}
	if bg, _ := body["background"].(map[string]any); bg["sha256"] != hash {
		t.Fatalf("answered background %v", body["background"])
	}
	doc := dt.RemoteFile(t, h.remote, "clusters/"+dt.Cluster+"/kernel/claims/branding.yaml")
	if !strings.Contains(doc, "sha256: "+hash) || strings.Contains(doc, "xxxx") {
		t.Fatalf("branding.yaml:\n%s", doc)
	}

	// The preview is the stored image.
	req, _ := http.NewRequest(http.MethodGet, h.URL+backgroundPath, nil)
	req.Header.Set("Authorization", "Bearer "+alice)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(got) != image || resp.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("preview: %d %s, %d bytes", resp.StatusCode, resp.Header.Get("Content-Type"), len(got))
	}

	// An edit of the colors that sends no background keeps it.
	if code, body := h.do(t, http.MethodPut, "/v1/clusters/"+dt.Cluster+"/branding", alice, `{"identity":{"name":"Acme Cloud"}}`); code != http.StatusAccepted {
		t.Fatalf("edit: %d %v", code, body)
	}
	if doc := dt.RemoteFile(t, h.remote, "clusters/"+dt.Cluster+"/kernel/claims/branding.yaml"); !strings.Contains(doc, "sha256: "+hash) {
		t.Fatalf("the edit dropped the background:\n%s", doc)
	}

	if code, body := h.do(t, http.MethodDelete, backgroundPath, alice, ""); code != http.StatusAccepted {
		t.Fatalf("remove: %d %v", code, body)
	}
	if doc := dt.RemoteFile(t, h.remote, "clusters/"+dt.Cluster+"/kernel/claims/branding.yaml"); strings.Contains(doc, "sha256") || !strings.Contains(doc, "Acme Cloud") {
		t.Fatalf("after the removal:\n%s", doc)
	}
	if code, _ := h.do(t, http.MethodGet, backgroundPath, alice, ""); code != http.StatusNotFound {
		t.Fatalf("preview without a background: %d", code)
	}
}

// An image past the limit reaches the operator one byte past it, is refused
// as too large, and commits nothing.
func TestABackgroundPastTheLimitIsRefused(t *testing.T) {
	op := startImageOperator(t)
	h := startWith(t, lifecycle.New(op.URL, func() string { return operatorToken }))
	alice := h.token(t, "gentian", "alice")
	before := h.tip(t)

	code, body := h.do(t, http.MethodPut, backgroundPath, alice, strings.Repeat("x", branding.MaxBackgroundBytes+4096))
	if code != http.StatusRequestEntityTooLarge || h.tip(t) != before {
		t.Fatalf("too large: %d %v", code, body)
	}
	if len(op.sizes) != 1 || op.sizes[0] != branding.MaxBackgroundBytes+1 {
		t.Fatalf("the operator was sent %v bytes", op.sizes)
	}
}
