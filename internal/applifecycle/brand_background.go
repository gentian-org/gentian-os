/*
Copyright The Gentian OS Authors.

This Source Code Form is subject to the terms of the Mozilla Public
License, v. 2.0. If a copy of the MPL was not distributed with this
file, You can obtain one at https://mozilla.org/MPL/2.0/.

SPDX-License-Identifier: MPL-2.0
*/

package applifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	gentianov1alpha1 "github.com/gentian-org/gentian-os/api/v1alpha1"
	"github.com/gentian-org/gentian-os/internal/branding"
)

// The brand's default desktop background is stored here, with the access to
// the kernel's object store the operator already has: the director relays
// the upload and commits the Branding that names the stored image, and holds
// no key to the store itself.

var (
	errBackgroundTooLarge = fmt.Errorf("a background is at most %d bytes", branding.MaxBackgroundBytes)
	errBackgroundType     = errors.New("a background is a JPEG, PNG or WebP image")
	errNoBackground       = errors.New("no such background")
)

// StoreBackground stores one image as a background and answers what the
// Branding names it by. The image is read whole: its hash is its key, and
// it is bounded.
func (s *Service) StoreBackground(ctx context.Context, body io.Reader) (*gentianov1alpha1.BrandBackground, error) {
	image, err := io.ReadAll(io.LimitReader(body, branding.MaxBackgroundBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read the background: %w", err)
	}
	if len(image) > branding.MaxBackgroundBytes {
		return nil, errBackgroundTooLarge
	}
	kind := branding.SniffBackground(image)
	if kind == "" {
		return nil, errBackgroundType
	}
	sum := sha256.Sum256(image)
	bg := &gentianov1alpha1.BrandBackground{SHA256: hex.EncodeToString(sum[:]), Type: kind, Size: int64(len(image))}
	mc, err := s.bundleClient(ctx, &gentianov1alpha1.BundleRef{})
	if err != nil {
		return nil, err
	}
	if err := ensureBrandBucket(ctx, mc); err != nil {
		return nil, err
	}
	if _, err := mc.PutObject(ctx, branding.Bucket, branding.BackgroundKey(bg.SHA256), bytes.NewReader(image), bg.Size,
		minio.PutObjectOptions{ContentType: kind}); err != nil {
		return nil, fmt.Errorf("store the background: %w", err)
	}
	return bg, nil
}

// OpenBackground opens a stored background, for a console's preview.
func (s *Service) OpenBackground(ctx context.Context, sum string) (*minio.Object, minio.ObjectInfo, error) {
	if !branding.ValidSHA256(sum) {
		return nil, minio.ObjectInfo{}, errNoBackground
	}
	mc, err := s.bundleClient(ctx, &gentianov1alpha1.BundleRef{})
	if err != nil {
		return nil, minio.ObjectInfo{}, err
	}
	obj, err := mc.GetObject(ctx, branding.Bucket, branding.BackgroundKey(sum), minio.GetObjectOptions{})
	if err != nil {
		return nil, minio.ObjectInfo{}, err
	}
	info, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		if resp := minio.ToErrorResponse(err); resp.Code == "NoSuchKey" || resp.Code == "NoSuchBucket" {
			return nil, minio.ObjectInfo{}, errNoBackground
		}
		return nil, minio.ObjectInfo{}, err
	}
	return obj, info, nil
}

// ensureBrandBucket makes the brand's bucket when it is not there yet.
func ensureBrandBucket(ctx context.Context, mc *minio.Client) error {
	if err := mc.MakeBucket(ctx, branding.Bucket, minio.MakeBucketOptions{}); err != nil {
		if exists, eerr := mc.BucketExists(ctx, branding.Bucket); eerr != nil || !exists {
			return fmt.Errorf("the brand's bucket: %w", err)
		}
	}
	return nil
}

func (h *HTTPServer) registerBrandingRoutes(mux router) {
	mux.HandleFunc("POST /v1/branding/backgrounds", h.handleStoreBackground)
	mux.HandleFunc("GET /v1/branding/backgrounds/{sha256}", h.handleBackground)
}

func (h *HTTPServer) handleStoreBackground(w http.ResponseWriter, r *http.Request) {
	// A photo takes longer to arrive than the requests the server's read
	// deadline is for; its size is what bounds it.
	_ = http.NewResponseController(w).SetReadDeadline(time.Time{})
	bg, err := h.Service.StoreBackground(r.Context(), r.Body)
	switch {
	case errors.Is(err, errBackgroundTooLarge):
		writeErr(w, http.StatusRequestEntityTooLarge, err)
	case errors.Is(err, errBackgroundType):
		writeErr(w, http.StatusUnsupportedMediaType, err)
	case err != nil:
		writeErr(w, http.StatusBadGateway, err)
	default:
		ctrllog.FromContext(r.Context()).Info("stored a brand background", "sha256", bg.SHA256, "type", bg.Type, "size", bg.Size, "actor", r.Header.Get("X-Gentian-Actor"))
		writeJSON(w, http.StatusCreated, map[string]any{"background": bg})
	}
}

func (h *HTTPServer) handleBackground(w http.ResponseWriter, r *http.Request) {
	obj, info, err := h.Service.OpenBackground(r.Context(), r.PathValue("sha256"))
	switch {
	case errors.Is(err, errNoBackground):
		writeErr(w, http.StatusNotFound, err)
		return
	case err != nil:
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	defer func() { _ = obj.Close() }()
	// Served as what its bytes are, read again here rather than taken from
	// what the store recorded: only an image a background may be goes out
	// as one.
	head := make([]byte, 512)
	n, err := io.ReadFull(obj, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadGateway, err)
		return
	}
	kind := branding.SniffBackground(head[:n])
	if kind == "" {
		writeErr(w, http.StatusNotFound, errNoBackground)
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size, 10))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(head[:n])
	_, _ = io.Copy(w, obj)
}
