// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package s3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func filledBytes(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((int(seed) + i) % 251)
	}
	return b
}

func mustDownloadBytes(t *testing.T, stor *S3Storage, key string) ([]byte, *storage.Object) {
	t.Helper()
	rc, obj, err := stor.Download(context.Background(), key)
	if err != nil {
		t.Fatalf("Download(%q) failed: %v", key, err)
	}
	defer func() { _ = rc.Close() }()
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll(%q) failed: %v", key, err)
	}
	return got, obj
}

func TestS3Storage_Compose_SingleSourceCopyAndReplaceMetadata(t *testing.T) {
	srv := newFakeS3Server("compose-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	payload := []byte("single-source-payload-bytes")
	srcKey := "uploads-staging/hub-1/sid/p00000-tok+with space"
	dstKey := "hubs/hub-1/blobs/ab/cd/digest"

	if _, err := stor.Upload(ctx, srcKey, bytes.NewReader(payload), storage.UploadOptions{
		ContentType: "application/octet-stream",
		Metadata:    map[string]string{"stale": "yes"},
	}); err != nil {
		t.Fatalf("Upload src failed: %v", err)
	}

	srv.mu.Lock()
	srv.getCalls = 0
	srv.copyCalls = 0
	srv.createMultipartCalls = 0
	srv.mu.Unlock()

	obj, err := stor.Compose(ctx, dstKey, []string{srcKey}, storage.UploadOptions{
		ContentType:        "image/png",
		ContentDisposition: `inline; filename="photo.png"`,
		CacheControl:       "public, max-age=3600",
		Metadata:           map[string]string{"kind": "attachment"},
	})
	if err != nil {
		t.Fatalf("Compose single-source failed: %v", err)
	}
	if obj.Name != dstKey {
		t.Errorf("Name = %q, want %q", obj.Name, dstKey)
	}
	if obj.Size != int64(len(payload)) {
		t.Errorf("Size = %d, want %d", obj.Size, len(payload))
	}
	if obj.ContentType != "image/png" {
		t.Errorf("ContentType = %q, want image/png", obj.ContentType)
	}
	if obj.ETag == "" {
		t.Errorf("ETag is empty")
	}
	if obj.Metadata["kind"] != "attachment" || obj.Metadata["stale"] != "" {
		t.Errorf("Metadata = %v, want only kind=attachment", obj.Metadata)
	}

	srv.mu.Lock()
	copyCalls := srv.copyCalls
	getCalls := srv.getCalls
	mpCalls := srv.createMultipartCalls
	dstObj := srv.objects[dstKey]
	srv.mu.Unlock()

	if copyCalls != 1 {
		t.Errorf("copyCalls = %d, want 1", copyCalls)
	}
	if getCalls != 0 {
		t.Errorf("getCalls = %d, want 0", getCalls)
	}
	if mpCalls != 0 {
		t.Errorf("createMultipartCalls = %d, want 0", mpCalls)
	}
	if dstObj.contentDisposition != `inline; filename="photo.png"` {
		t.Errorf("ContentDisposition = %q", dstObj.contentDisposition)
	}
	if dstObj.cacheControl != "public, max-age=3600" {
		t.Errorf("CacheControl = %q", dstObj.cacheControl)
	}

	got, _ := mustDownloadBytes(t, stor, dstKey)
	if !bytes.Equal(got, payload) {
		t.Fatalf("composed bytes mismatch")
	}

	// Self-copy (src == dst) with MetadataDirective: REPLACE must also succeed.
	selfObj, err := stor.Compose(ctx, dstKey, []string{dstKey}, storage.UploadOptions{
		ContentType: "application/pdf",
		Metadata:    map[string]string{"updated": "true"},
	})
	if err != nil {
		t.Fatalf("Compose self-copy failed: %v", err)
	}
	if selfObj.ContentType != "application/pdf" || selfObj.Size != int64(len(payload)) {
		t.Errorf("self-copy obj = %+v", selfObj)
	}
}

func TestS3Storage_Compose_MultiSourceZeroCopyMultipart(t *testing.T) {
	srv := newFakeS3Server("compose-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	part0 := filledBytes(int(s3MinMultipartPartSize), 1)   // 5 MiB
	part1 := filledBytes(int(s3MinMultipartPartSize)+7, 2) // 5 MiB + 7 B
	part2 := filledBytes(64*1024, 3)                       // 64 KiB final tail (< 5 MiB allowed)

	srcs := []string{
		"uploads-staging/hub-1/s1/p00000",
		"uploads-staging/hub-1/s1/p00001",
		"uploads-staging/hub-1/s1/p00002",
	}
	for i, data := range [][]byte{part0, part1, part2} {
		if _, err := stor.Upload(ctx, srcs[i], bytes.NewReader(data), storage.UploadOptions{
			ContentType: "application/octet-stream",
		}); err != nil {
			t.Fatalf("Upload part %d failed: %v", i, err)
		}
	}

	srv.mu.Lock()
	srv.getCalls = 0
	srv.uploadPartCalls = 0
	srv.uploadPartCopyCalls = 0
	srv.createMultipartCalls = 0
	srv.completeMultipartCalls = 0
	srv.mu.Unlock()

	dstKey := "hubs/hub-1/blobs/mp-zero-copy"
	obj, err := stor.Compose(ctx, dstKey, srcs, storage.UploadOptions{
		ContentType:        "application/octet-stream",
		ContentDisposition: `attachment; filename="archive.bin"`,
		CacheControl:       "private, max-age=60",
		Metadata:           map[string]string{"mode": "zero-copy"},
	})
	if err != nil {
		t.Fatalf("Compose multipart zero-copy failed: %v", err)
	}

	want := make([]byte, 0, len(part0)+len(part1)+len(part2))
	want = append(want, part0...)
	want = append(want, part1...)
	want = append(want, part2...)

	if obj.Size != int64(len(want)) {
		t.Errorf("Size = %d, want %d", obj.Size, len(want))
	}
	if obj.ETag == "" {
		t.Errorf("ETag is empty")
	}
	if obj.ContentType != "application/octet-stream" {
		t.Errorf("ContentType = %q", obj.ContentType)
	}
	if obj.Metadata["mode"] != "zero-copy" {
		t.Errorf("Metadata = %v", obj.Metadata)
	}

	srv.mu.Lock()
	getCalls := srv.getCalls
	upCalls := srv.uploadPartCalls
	upcCalls := srv.uploadPartCopyCalls
	createCalls := srv.createMultipartCalls
	completeCalls := srv.completeMultipartCalls
	dstObj := srv.objects[dstKey]
	srv.mu.Unlock()

	if getCalls != 0 {
		t.Errorf("getCalls = %d, want 0 (must be 100%% zero-copy)", getCalls)
	}
	if upCalls != 0 {
		t.Errorf("uploadPartCalls = %d, want 0", upCalls)
	}
	if upcCalls != 3 {
		t.Errorf("uploadPartCopyCalls = %d, want 3", upcCalls)
	}
	if createCalls != 1 || completeCalls != 1 {
		t.Errorf("create=%d complete=%d, want 1, 1", createCalls, completeCalls)
	}
	if dstObj.contentDisposition != `attachment; filename="archive.bin"` || dstObj.cacheControl != "private, max-age=60" {
		t.Errorf("headers mismatch: cd=%q cc=%q", dstObj.contentDisposition, dstObj.cacheControl)
	}

	got, _ := mustDownloadBytes(t, stor, dstKey)
	if !bytes.Equal(got, want) {
		t.Fatalf("composed bytes mismatch (got %d bytes, want %d bytes)", len(got), len(want))
	}
}

func TestS3Storage_Compose_SmallTotalPutObjectFallback(t *testing.T) {
	srv := newFakeS3Server("compose-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	p0 := filledBytes(128*1024, 10)
	p1 := filledBytes(256*1024, 20)
	p2 := filledBytes(17, 30)

	srcs := []string{"s/p0", "s/p1", "s/p2"}
	for i, data := range [][]byte{p0, p1, p2} {
		if _, err := stor.Upload(ctx, srcs[i], bytes.NewReader(data), storage.UploadOptions{}); err != nil {
			t.Fatalf("Upload %d: %v", i, err)
		}
	}

	srv.mu.Lock()
	srv.createMultipartCalls = 0
	srv.putAttempts = 0
	srv.mu.Unlock()

	dstKey := "composed/small"
	obj, err := stor.Compose(ctx, dstKey, srcs, storage.UploadOptions{
		ContentType:        "text/plain",
		ContentDisposition: "inline",
		CacheControl:       "no-cache",
		Metadata:           map[string]string{"small": "yes"},
	})
	if err != nil {
		t.Fatalf("Compose <5MiB failed: %v", err)
	}

	want := append(append(append([]byte(nil), p0...), p1...), p2...)
	if obj.Size != int64(len(want)) {
		t.Errorf("Size = %d, want %d", obj.Size, len(want))
	}
	if obj.ContentType != "text/plain" || obj.Metadata["small"] != "yes" || obj.ETag == "" {
		t.Errorf("unexpected obj metadata: %+v", obj)
	}

	srv.mu.Lock()
	mpCalls := srv.createMultipartCalls
	putAttempts := srv.putAttempts
	srv.mu.Unlock()

	if mpCalls != 0 {
		t.Errorf("createMultipartCalls = %d, want 0", mpCalls)
	}
	if putAttempts != 1 {
		t.Errorf("putAttempts = %d, want 1", putAttempts)
	}

	got, _ := mustDownloadBytes(t, stor, dstKey)
	if !bytes.Equal(got, want) {
		t.Fatalf("small composed bytes mismatch")
	}
}

func TestS3Storage_Compose_CoalescingSmallNonFinalRuns(t *testing.T) {
	spoolDir := t.TempDir()
	origSpoolDir := uploadSpoolTempDir
	uploadSpoolTempDir = spoolDir
	defer func() { uploadSpoolTempDir = origSpoolDir }()

	t.Run("leading small run coalesced then large copyPart", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)
		ctx := context.Background()

		// [2 MiB, 2 MiB, 2 MiB, 5 MiB] -> Part 1: coalesced 6 MiB (UploadPart), Part 2: 5 MiB (UploadPartCopy)
		c0 := filledBytes(2<<20, 1)
		c1 := filledBytes(2<<20, 2)
		c2 := filledBytes(2<<20, 3)
		c3 := filledBytes(5<<20, 4)

		srcs := []string{"run1/0", "run1/1", "run1/2", "run1/3"}
		for i, data := range [][]byte{c0, c1, c2, c3} {
			if _, err := stor.Upload(ctx, srcs[i], bytes.NewReader(data), storage.UploadOptions{}); err != nil {
				t.Fatalf("Upload %d: %v", i, err)
			}
		}

		srv.mu.Lock()
		srv.uploadPartCalls = 0
		srv.uploadPartCopyCalls = 0
		srv.getCalls = 0
		srv.mu.Unlock()

		dstKey := "composed/coalesce-leading"
		obj, err := stor.Compose(ctx, dstKey, srcs, storage.UploadOptions{
			ContentType: "application/octet-stream",
		})
		if err != nil {
			t.Fatalf("Compose failed: %v", err)
		}

		want := make([]byte, 0, len(c0)+len(c1)+len(c2)+len(c3))
		want = append(want, c0...)
		want = append(want, c1...)
		want = append(want, c2...)
		want = append(want, c3...)

		if obj.Size != int64(len(want)) {
			t.Errorf("Size = %d, want %d", obj.Size, len(want))
		}

		srv.mu.Lock()
		upCalls := srv.uploadPartCalls
		upcCalls := srv.uploadPartCopyCalls
		getCalls := srv.getCalls
		srv.mu.Unlock()

		if upCalls != 1 || upcCalls != 1 || getCalls != 3 {
			t.Errorf("upCalls=%d upcCalls=%d getCalls=%d, want 1, 1, 3", upCalls, upcCalls, getCalls)
		}

		got, _ := mustDownloadBytes(t, stor, dstKey)
		if !bytes.Equal(got, want) {
			t.Fatalf("composed bytes mismatch")
		}

		// Verify temp spool files were cleaned up immediately.
		entries, err := os.ReadDir(spoolDir)
		if err != nil {
			t.Fatalf("ReadDir(spoolDir): %v", err)
		}
		if len(entries) != 0 {
			t.Errorf("leftover spool files: %d", len(entries))
		}
	})

	t.Run("large copyPart then trailing small run coalesced", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)
		ctx := context.Background()

		// [5 MiB, 2 MiB, 2 MiB] -> Part 1: 5 MiB (UploadPartCopy), Part 2: coalesced 4 MiB final part (UploadPart)
		c0 := filledBytes(5<<20, 5)
		c1 := filledBytes(2<<20, 6)
		c2 := filledBytes(2<<20, 7)

		srcs := []string{"run2/0", "run2/1", "run2/2"}
		for i, data := range [][]byte{c0, c1, c2} {
			if _, err := stor.Upload(ctx, srcs[i], bytes.NewReader(data), storage.UploadOptions{}); err != nil {
				t.Fatalf("Upload %d: %v", i, err)
			}
		}

		srv.mu.Lock()
		srv.uploadPartCalls = 0
		srv.uploadPartCopyCalls = 0
		srv.getCalls = 0
		srv.mu.Unlock()

		dstKey := "composed/coalesce-trailing"
		obj, err := stor.Compose(ctx, dstKey, srcs, storage.UploadOptions{
			ContentType: "application/octet-stream",
		})
		if err != nil {
			t.Fatalf("Compose failed: %v", err)
		}

		want := make([]byte, 0, len(c0)+len(c1)+len(c2))
		want = append(want, c0...)
		want = append(want, c1...)
		want = append(want, c2...)

		if obj.Size != int64(len(want)) {
			t.Errorf("Size = %d, want %d", obj.Size, len(want))
		}

		srv.mu.Lock()
		upCalls := srv.uploadPartCalls
		upcCalls := srv.uploadPartCopyCalls
		getCalls := srv.getCalls
		srv.mu.Unlock()

		if upCalls != 1 || upcCalls != 1 || getCalls != 2 {
			t.Errorf("upCalls=%d upcCalls=%d getCalls=%d, want 1, 1, 2", upCalls, upcCalls, getCalls)
		}

		got, _ := mustDownloadBytes(t, stor, dstKey)
		if !bytes.Equal(got, want) {
			t.Fatalf("composed bytes mismatch")
		}
	})
}

func TestS3Storage_Compose_ZeroByteSourcesAndDuplicatesAndOverwrite(t *testing.T) {
	srv := newFakeS3Server("compose-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	if _, err := stor.Upload(ctx, "z/empty1", bytes.NewReader(nil), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload empty1: %v", err)
	}
	if _, err := stor.Upload(ctx, "z/empty2", bytes.NewReader(nil), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload empty2: %v", err)
	}
	big := filledBytes(int(s3MinMultipartPartSize), 9)
	if _, err := stor.Upload(ctx, "z/big", bytes.NewReader(big), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload big: %v", err)
	}
	tail := []byte("tail")
	if _, err := stor.Upload(ctx, "z/tail", bytes.NewReader(tail), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload tail: %v", err)
	}

	// Pre-populate dst to verify overwrite behavior.
	if _, err := stor.Upload(ctx, "z/dst", bytes.NewReader([]byte("old-value")), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload old dst: %v", err)
	}

	// 1. All 0-byte sources -> 0-byte object.
	obj0, err := stor.Compose(ctx, "z/dst", []string{"z/empty1", "z/empty2"}, storage.UploadOptions{ContentType: "text/plain"})
	if err != nil {
		t.Fatalf("Compose all-empty failed: %v", err)
	}
	if obj0.Size != 0 {
		t.Errorf("all-empty Size = %d, want 0", obj0.Size)
	}

	// 2. Single non-empty source among 0-byte sources -> CopyObject fast path.
	srv.mu.Lock()
	srv.copyCalls = 0
	srv.getCalls = 0
	srv.mu.Unlock()

	obj1, err := stor.Compose(ctx, "z/dst", []string{"z/empty1", "z/big", "z/empty2"}, storage.UploadOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatalf("Compose empty+big+empty failed: %v", err)
	}
	if obj1.Size != int64(len(big)) {
		t.Errorf("empty+big+empty Size = %d, want %d", obj1.Size, len(big))
	}
	srv.mu.Lock()
	if srv.copyCalls != 1 || srv.getCalls != 0 {
		t.Errorf("copyCalls=%d getCalls=%d, want 1, 0", srv.copyCalls, srv.getCalls)
	}
	srv.mu.Unlock()

	// 3. Multiple non-empty sources with 0-byte sources interspersed.
	obj2, err := stor.Compose(ctx, "z/dst", []string{"z/empty1", "z/big", "z/empty2", "z/tail"}, storage.UploadOptions{ContentType: "application/octet-stream"})
	if err != nil {
		t.Fatalf("Compose mixed empty+big+tail failed: %v", err)
	}
	want2 := append(append([]byte(nil), big...), tail...)
	if obj2.Size != int64(len(want2)) {
		t.Errorf("mixed Size = %d, want %d", obj2.Size, len(want2))
	}
	got2, _ := mustDownloadBytes(t, stor, "z/dst")
	if !bytes.Equal(got2, want2) {
		t.Fatalf("mixed bytes mismatch")
	}

	// 4. Duplicate source keys deduplicate HeadObject calls.
	srv.mu.Lock()
	srv.headCalls = 0
	srv.mu.Unlock()

	objDup, err := stor.Compose(ctx, "z/dup", []string{"z/tail", "z/tail"}, storage.UploadOptions{})
	if err != nil {
		t.Fatalf("Compose duplicate srcs failed: %v", err)
	}
	if objDup.Size != int64(2*len(tail)) {
		t.Errorf("dup Size = %d, want %d", objDup.Size, 2*len(tail))
	}
	srv.mu.Lock()
	if srv.headCalls != 1 {
		t.Errorf("headCalls = %d, want 1 (unique source key deduplication)", srv.headCalls)
	}
	srv.mu.Unlock()
	gotDup, _ := mustDownloadBytes(t, stor, "z/dup")
	if string(gotDup) != "tailtail" {
		t.Errorf("dup body = %q, want tailtail", string(gotDup))
	}
}

func TestS3Storage_Compose_ValidationAndErrorMapping(t *testing.T) {
	srv := newFakeS3Server("compose-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	if _, err := stor.Upload(ctx, "ok/src", bytes.NewReader([]byte("data")), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload ok/src: %v", err)
	}

	badPaths := []string{"", "/", "../escape", "a/../b", "a\x00b", `a\b`}
	for _, p := range badPaths {
		if _, err := stor.Compose(ctx, p, []string{"ok/src"}, storage.UploadOptions{}); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Compose(dst=%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.Compose(ctx, "ok/dst", []string{p}, storage.UploadOptions{}); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Compose(src=%q) err = %v, want ErrInvalidPath", p, err)
		}
	}

	if _, err := stor.Compose(ctx, "ok/dst", nil, storage.UploadOptions{}); !errors.Is(err, storage.ErrInvalidPath) {
		t.Errorf("Compose(srcs=nil) err = %v, want ErrInvalidPath", err)
	}
	if _, err := stor.Compose(ctx, "ok/dst", []string{}, storage.UploadOptions{}); !errors.Is(err, storage.ErrInvalidPath) {
		t.Errorf("Compose(srcs=[]) err = %v, want ErrInvalidPath", err)
	}

	// Missing source (single-source).
	if _, err := stor.Compose(ctx, "ok/dst", []string{"missing/src"}, storage.UploadOptions{}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Compose single missing err = %v, want ErrNotFound", err)
	}

	// Missing source (multi-source) must fail fast during HeadObject without creating a multipart upload.
	srv.mu.Lock()
	srv.createMultipartCalls = 0
	srv.mu.Unlock()
	if _, err := stor.Compose(ctx, "ok/dst", []string{"ok/src", "missing/src"}, storage.UploadOptions{}); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("Compose multi missing err = %v, want ErrNotFound", err)
	}
	srv.mu.Lock()
	if srv.createMultipartCalls != 0 {
		t.Errorf("createMultipartCalls = %d, want 0 on missing source", srv.createMultipartCalls)
	}
	srv.mu.Unlock()

	// Access denied (403).
	srv.setForceStatus(http.StatusForbidden)
	defer srv.setForceStatus(0)
	if _, err := stor.Compose(ctx, "ok/dst", []string{"ok/src"}, storage.UploadOptions{}); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Compose single 403 err = %v, want ErrAccessDenied", err)
	}
	if _, err := stor.Compose(ctx, "ok/dst", []string{"ok/src", "ok/src"}, storage.UploadOptions{}); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Compose multi 403 err = %v, want ErrAccessDenied", err)
	}
}

func TestS3Storage_Compose_AbortsMultipartOnFailureAndCancellation(t *testing.T) {
	ctx := context.Background()
	big0 := filledBytes(int(s3MinMultipartPartSize), 11)
	big1 := filledBytes(int(s3MinMultipartPartSize), 12)

	t.Run("UploadPartCopy error triggers AbortMultipartUpload", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)

		_, _ = stor.Upload(ctx, "f/0", bytes.NewReader(big0), storage.UploadOptions{})
		_, _ = stor.Upload(ctx, "f/1", bytes.NewReader(big1), storage.UploadOptions{})

		srv.mu.Lock()
		srv.failUploadPartCopyPart = 2
		srv.mu.Unlock()

		_, err := stor.Compose(ctx, "f/dst", []string{"f/0", "f/1"}, storage.UploadOptions{})
		if err == nil {
			t.Fatal("expected error from failed UploadPartCopy, got nil")
		}

		srv.mu.Lock()
		aborted := len(srv.abortedUploadIDs)
		remaining := len(srv.uploads)
		srv.mu.Unlock()

		if aborted != 1 || remaining != 0 {
			t.Errorf("aborted=%d remaining=%d, want 1, 0", aborted, remaining)
		}
	})

	t.Run("UploadPart error triggers AbortMultipartUpload", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)

		small0 := filledBytes(2<<20, 13)
		small1 := filledBytes(2<<20, 14)
		_, _ = stor.Upload(ctx, "u/0", bytes.NewReader(big0), storage.UploadOptions{})
		_, _ = stor.Upload(ctx, "u/1", bytes.NewReader(small0), storage.UploadOptions{})
		_, _ = stor.Upload(ctx, "u/2", bytes.NewReader(small1), storage.UploadOptions{})

		srv.mu.Lock()
		srv.failUploadPartPart = 2
		srv.mu.Unlock()

		_, err := stor.Compose(ctx, "u/dst", []string{"u/0", "u/1", "u/2"}, storage.UploadOptions{})
		if err == nil {
			t.Fatal("expected error from failed UploadPart, got nil")
		}

		srv.mu.Lock()
		aborted := len(srv.abortedUploadIDs)
		remaining := len(srv.uploads)
		srv.mu.Unlock()

		if aborted != 1 || remaining != 0 {
			t.Errorf("aborted=%d remaining=%d, want 1, 0", aborted, remaining)
		}
	})

	t.Run("CompleteMultipartUpload error triggers AbortMultipartUpload", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)

		_, _ = stor.Upload(ctx, "c/0", bytes.NewReader(big0), storage.UploadOptions{})
		_, _ = stor.Upload(ctx, "c/1", bytes.NewReader(big1), storage.UploadOptions{})

		srv.mu.Lock()
		srv.failCompleteMultipart = true
		srv.mu.Unlock()

		_, err := stor.Compose(ctx, "c/dst", []string{"c/0", "c/1"}, storage.UploadOptions{})
		if err == nil {
			t.Fatal("expected error from failed CompleteMultipartUpload, got nil")
		}

		srv.mu.Lock()
		aborted := len(srv.abortedUploadIDs)
		remaining := len(srv.uploads)
		srv.mu.Unlock()

		if aborted != 1 || remaining != 0 {
			t.Errorf("aborted=%d remaining=%d, want 1, 0", aborted, remaining)
		}
	})

	t.Run("context cancellation still aborts via detached context", func(t *testing.T) {
		srv := newFakeS3Server("compose-bucket")
		defer srv.close()
		stor := newTestS3Storage(t, srv)

		_, _ = stor.Upload(ctx, "x/0", bytes.NewReader(big0), storage.UploadOptions{})
		_, _ = stor.Upload(ctx, "x/1", bytes.NewReader(big1), storage.UploadOptions{})

		cancelCtx, cancel := context.WithCancel(ctx)
		srv.mu.Lock()
		srv.onAfterUploadPartCopy = func(partNum int) {
			if partNum == 1 {
				cancel()
			}
		}
		srv.mu.Unlock()

		_, err := stor.Compose(cancelCtx, "x/dst", []string{"x/0", "x/1"}, storage.UploadOptions{})
		if err == nil {
			t.Fatal("expected cancellation error, got nil")
		}

		srv.mu.Lock()
		aborted := len(srv.abortedUploadIDs)
		remaining := len(srv.uploads)
		srv.mu.Unlock()

		if aborted != 1 || remaining != 0 {
			t.Errorf("aborted=%d remaining=%d, want 1, 0 (detached abort context)", aborted, remaining)
		}
	})
}

// stubArtifactHost and stubArtifactStore implement the narrow subset of
// artifacts.Host and artifacts.Store invoked by CreateAttachmentFromStaged.
type stubArtifactHost struct {
	artifacts.Host
	kind string
	ref  string
}

func (h stubArtifactHost) Principal(context.Context) (string, string, string, bool) {
	return h.kind, h.ref, "", true
}

type stubArtifactStore struct {
	artifacts.Store
	touched   map[string]bool
	published map[string]*artifacts.Artifact
}

func (s *stubArtifactStore) GetAttachment(_ context.Context, id string) (*artifacts.Artifact, error) {
	if a, ok := s.published[id]; ok {
		return a, nil
	}
	return nil, artifacts.ErrNotFound
}

func (s *stubArtifactStore) TouchBlob(_ context.Context, digest string, _ time.Time) error {
	s.touched[digest] = true
	return nil
}

func (s *stubArtifactStore) CreatePublished(_ context.Context, a *artifacts.Artifact, _ *artifacts.Version, files []artifacts.File, _ []artifacts.Grant, _ ...*artifacts.PublishExpiry) error {
	if len(files) != 1 {
		return fmt.Errorf("expected 1 file, got %d", len(files))
	}
	s.published[a.ID] = a
	return nil
}

func TestS3Storage_Compose_CreateAttachmentFromStagedEndToEnd(t *testing.T) {
	srv := newFakeS3Server("artifacts-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	st := &stubArtifactStore{
		touched:   make(map[string]bool),
		published: make(map[string]*artifacts.Artifact),
	}
	svc := artifacts.NewService(stubArtifactHost{kind: artifacts.PrincipalKindUser, ref: "user-1"})
	svc.SetStore(st)
	svc.SetBlobStorage(stor, "hub-1")
	svc.SetLimits(func(context.Context) artifacts.Limits {
		return artifacts.Limits{
			MaxFileBytes:   64 << 20,
			MaxBundleBytes: 64 << 20,
		}
	})

	cases := []struct {
		name      string
		chunks    [][]byte
		mediaType string
	}{
		{
			name:      "multipart zero-copy (>=5MiB + tail)",
			chunks:    [][]byte{filledBytes(int(s3MinMultipartPartSize), 21), filledBytes(32*1024, 22)},
			mediaType: "application/pdf",
		},
		{
			name:      "small multi-chunk (<5MiB PutObject fallback)",
			chunks:    [][]byte{[]byte("chunk-one-"), []byte("chunk-two")},
			mediaType: "text/plain",
		},
		{
			name:      "single chunk (CopyObject)",
			chunks:    [][]byte{[]byte("single-staged-attachment")},
			mediaType: "image/png",
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("uploads-staging/hub-1/upl_%d", idx)
			parts := make([]string, len(tc.chunks))
			var full []byte
			for i, chunk := range tc.chunks {
				partKey := fmt.Sprintf("%s/p%05d-tok%d", prefix, i, i)
				parts[i] = partKey
				full = append(full, chunk...)
				if _, err := stor.Upload(ctx, partKey, bytes.NewReader(chunk), storage.UploadOptions{
					ContentType: "application/octet-stream",
					Idempotent:  true,
				}); err != nil {
					t.Fatalf("stage part %d: %v", i, err)
				}
			}

			sum := sha256.Sum256(full)
			digest := hex.EncodeToString(sum[:])
			preID := uuid.NewString()

			info, err := svc.CreateAttachmentFromStaged(ctx, artifacts.StagedAttachment{
				ArtifactID:    preID,
				Name:          "file.bin",
				MediaType:     tc.mediaType,
				Size:          int64(len(full)),
				SHA256:        digest,
				Parts:         parts,
				StagingPrefix: prefix,
			})
			if err != nil {
				t.Fatalf("CreateAttachmentFromStaged failed: %v", err)
			}
			if info.ID != preID || info.Size != int64(len(full)) || info.SHA256 != digest || info.MediaType != tc.mediaType {
				t.Fatalf("unexpected AttachmentInfo: %+v", info)
			}

			// Verify composed content-addressed blob matches exact bytes and MediaType.
			blobPath := artifacts.BlobPath("hub-1", digest)
			got, obj := mustDownloadBytes(t, stor, blobPath)
			if !bytes.Equal(got, full) {
				t.Fatalf("blob bytes mismatch")
			}
			if obj.ContentType != tc.mediaType {
				t.Errorf("blob ContentType = %q, want %q", obj.ContentType, tc.mediaType)
			}

			// Staging prefix should have been cleaned up best-effort.
			exists, err := stor.Exists(ctx, parts[0])
			if err != nil {
				t.Fatalf("Exists(parts[0]): %v", err)
			}
			if exists {
				t.Errorf("staged part %q still exists after finalize", parts[0])
			}
		})
	}
}

func TestFakeS3Server_EnforcesEntityTooSmallOnNonFinalPart(t *testing.T) {
	srv := newFakeS3Server("entity-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	createOut, err := stor.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(srv.bucket),
		Key:    aws.String("too-small"),
	})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	p1, err := stor.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(srv.bucket),
		Key:           aws.String("too-small"),
		UploadId:      createOut.UploadId,
		PartNumber:    aws.Int32(1),
		Body:          bytes.NewReader([]byte("tiny-non-final")),
		ContentLength: aws.Int64(int64(len("tiny-non-final"))),
	})
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	p2, err := stor.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket:        aws.String(srv.bucket),
		Key:           aws.String("too-small"),
		UploadId:      createOut.UploadId,
		PartNumber:    aws.Int32(2),
		Body:          bytes.NewReader([]byte("final")),
		ContentLength: aws.Int64(int64(len("final"))),
	})
	if err != nil {
		t.Fatalf("UploadPart 2: %v", err)
	}

	_, err = stor.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(srv.bucket),
		Key:      aws.String("too-small"),
		UploadId: createOut.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{
				{PartNumber: aws.Int32(1), ETag: p1.ETag},
				{PartNumber: aws.Int32(2), ETag: p2.ETag},
			},
		},
	})
	if err == nil {
		t.Fatal("expected EntityTooSmall error, got nil")
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "EntityTooSmall" {
		t.Fatalf("err = %v, want EntityTooSmall", err)
	}
}

func TestPartitionComposeParts_GuaranteesNonFinalPartMinimum(t *testing.T) {
	const mib = int64(1 << 20)
	cases := []struct {
		name         string
		sizes        []int64
		wantParts    int
		wantCoalesce []bool
	}{
		{
			name:         "all >= 5 MiB + small tail",
			sizes:        []int64{8 * mib, 8 * mib, 1 * mib},
			wantParts:    3,
			wantCoalesce: []bool{false, false, false},
		},
		{
			name:         "small + large + small",
			sizes:        []int64{2 * mib, 8 * mib, 2 * mib},
			wantParts:    2,
			wantCoalesce: []bool{true, false},
		},
		{
			name:         "six 1 MiB chunks coalesce into 5 MiB + 1 MiB copy tail",
			sizes:        []int64{mib, mib, mib, mib, mib, mib},
			wantParts:    2,
			wantCoalesce: []bool{true, false},
		},
		{
			name:         "five 1 MiB chunks coalesce into single 5 MiB part",
			sizes:        []int64{mib, mib, mib, mib, mib},
			wantParts:    1,
			wantCoalesce: []bool{true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := make([]string, len(tc.sizes))
			sizeByKey := make(map[string]int64, len(tc.sizes))
			for i, sz := range tc.sizes {
				k := fmt.Sprintf("k%d", i)
				keys[i] = k
				sizeByKey[k] = sz
			}
			parts := partitionComposeParts(keys, tc.sizes)
			if len(parts) != tc.wantParts {
				t.Fatalf("len(parts) = %d, want %d", len(parts), tc.wantParts)
			}
			for i, p := range parts {
				if p.coalesce != tc.wantCoalesce[i] {
					t.Errorf("part[%d].coalesce = %v, want %v", i, p.coalesce, tc.wantCoalesce[i])
				}
				var sum int64
				for _, k := range p.srcKeys {
					sum += sizeByKey[k]
				}
				if i < len(parts)-1 && sum < s3MinMultipartPartSize {
					t.Errorf("non-final part[%d] size = %d < %d", i, sum, s3MinMultipartPartSize)
				}
			}
		})
	}
}
