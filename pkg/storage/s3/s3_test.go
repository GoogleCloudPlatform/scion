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
	"crypto/md5"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
)

func newTestS3Storage(t *testing.T, srv *fakeS3Server) *S3Storage {
	t.Helper()
	stor, err := NewClient(context.Background(), storage.Config{
		Provider:       storage.ProviderS3,
		Bucket:         srv.bucket,
		Region:         "us-east-1",
		Endpoint:       srv.url(),
		ForcePathStyle: true,
		Credentials: &storage.Credentials{
			AccessKeyID:     "test-access-key",
			SecretAccessKey: "test-secret-key",
		},
	})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	return stor
}

func TestS3Storage_OptionalInterfacesNotImplemented(t *testing.T) {
	var stor storage.Storage = (*S3Storage)(nil)
	if _, ok := stor.(storage.GenerationDeleter); ok {
		t.Fatal("S3Storage must NOT implement storage.GenerationDeleter")
	}
	if _, ok := stor.(storage.Composer); !ok {
		t.Fatal("S3Storage must implement storage.Composer")
	}
}

func TestS3Storage_RegisteredWithStorageNew(t *testing.T) {
	srv := newFakeS3Server("reg-bucket")
	defer srv.close()

	stor, err := storage.New(context.Background(), storage.Config{
		Provider:       storage.ProviderS3,
		Bucket:         "reg-bucket",
		Endpoint:       srv.url(),
		ForcePathStyle: true,
		Credentials: &storage.Credentials{
			AccessKeyID:     "ak",
			SecretAccessKey: "sk",
		},
	})
	if err != nil {
		t.Fatalf("storage.New(ProviderS3) failed: %v", err)
	}
	defer func() { _ = stor.Close() }()

	if stor.Provider() != storage.ProviderS3 {
		t.Fatalf("Provider() = %q, want %q", stor.Provider(), storage.ProviderS3)
	}
	if stor.Bucket() != "reg-bucket" {
		t.Fatalf("Bucket() = %q, want %q", stor.Bucket(), "reg-bucket")
	}
}

func TestS3Storage_ValidationAndConfig(t *testing.T) {
	ctx := context.Background()

	t.Run("bucket validation", func(t *testing.T) {
		badBuckets := []string{
			"",
			"a/b",
			`a\b`,
			"a..b",
			"bad bucket",
			"bad\tbucket",
			"bad\nbucket",
			"bad\x00bucket",
		}
		for _, b := range badBuckets {
			if err := ValidateBucket(b); err == nil {
				t.Errorf("ValidateBucket(%q) = nil, want error", b)
			}
		}
		goodBuckets := []string{"my-bucket", "scion.prod.bucket-1", "bucket_01"}
		for _, b := range goodBuckets {
			if err := ValidateBucket(b); err != nil {
				t.Errorf("ValidateBucket(%q) = %v, want nil", b, err)
			}
		}
	})

	t.Run("endpoint validation", func(t *testing.T) {
		badEndpoints := []string{
			"ftp://minio.local:9000",
			"file:///tmp/bucket",
			"https://user:pass@minio.local:9000",
			"https://user@minio.local:9000",
			"https://minio.local:9000?foo=bar",
			"https://minio.local:9000?",
			"https://minio.local:9000#frag",
			"http://",
			"not-a-url",
		}
		for _, ep := range badEndpoints {
			if err := ValidateEndpoint(ep); err == nil {
				t.Errorf("ValidateEndpoint(%q) = nil, want error", ep)
			}
		}
		goodEndpoints := []string{
			"",
			"https://s3.us-west-2.amazonaws.com",
			"http://minio.default.svc.cluster.local:9000",
			"https://123456.r2.cloudflarestorage.com",
		}
		for _, ep := range goodEndpoints {
			if err := ValidateEndpoint(ep); err != nil {
				t.Errorf("ValidateEndpoint(%q) = %v, want nil", ep, err)
			}
		}
	})

	t.Run("half-configured static credentials fail closed", func(t *testing.T) {
		_, err := NewClient(ctx, storage.Config{
			Provider: storage.ProviderS3,
			Bucket:   "my-bucket",
			Region:   "us-east-1",
			Credentials: &storage.Credentials{
				AccessKeyID: "only-id",
			},
		})
		if err == nil {
			t.Fatal("expected error for AccessKeyID without SecretAccessKey")
		}
		_, err = NewClient(ctx, storage.Config{
			Provider: storage.ProviderS3,
			Bucket:   "my-bucket",
			Region:   "us-east-1",
			Credentials: &storage.Credentials{
				SecretAccessKey: "only-secret",
			},
		})
		if err == nil {
			t.Fatal("expected error for SecretAccessKey without AccessKeyID")
		}
	})

	t.Run("custom endpoint defaults region to us-east-1 when unset", func(t *testing.T) {
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "")
		t.Setenv("AWS_CONFIG_FILE", "/nonexistent-aws-config")
		stor, err := NewClient(ctx, storage.Config{
			Provider: storage.ProviderS3,
			Bucket:   "my-bucket",
			Endpoint: "http://127.0.0.1:9000",
			Credentials: &storage.Credentials{
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if stor.region != "us-east-1" {
			t.Fatalf("region = %q, want us-east-1", stor.region)
		}
	})

	t.Run("no endpoint and no region fails clearly", func(t *testing.T) {
		t.Setenv("AWS_REGION", "")
		t.Setenv("AWS_DEFAULT_REGION", "")
		t.Setenv("AWS_CONFIG_FILE", "/nonexistent-aws-config")
		_, err := NewClient(ctx, storage.Config{
			Provider: storage.ProviderS3,
			Bucket:   "my-bucket",
			Credentials: &storage.Credentials{
				AccessKeyID:     "ak",
				SecretAccessKey: "sk",
			},
		})
		if err == nil {
			t.Fatal("expected error when region and endpoint are both unset")
		}
	})
}

func TestS3Storage_PathValidation(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	badPaths := []string{
		"",
		"/",
		"a/../b",
		"../secret",
		"..",
		`a\b`,
		"a\x00b",
	}
	for _, p := range badPaths {
		if _, err := stor.Upload(ctx, p, strings.NewReader("x"), storage.UploadOptions{}); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Upload(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, _, err := stor.Download(ctx, p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Download(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.Exists(ctx, p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Exists(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.GetObject(ctx, p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("GetObject(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if err := stor.Delete(ctx, p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Delete(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if err := stor.DeletePrefix(ctx, p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("DeletePrefix(%q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.Copy(ctx, p, "valid/dst"); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Copy(%q, valid) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.Copy(ctx, "valid/src", p); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("Copy(valid, %q) err = %v, want ErrInvalidPath", p, err)
		}
		if _, err := stor.GenerateSignedURL(ctx, p, storage.SignedURLOptions{Method: "GET"}); !errors.Is(err, storage.ErrInvalidPath) {
			t.Errorf("GenerateSignedURL(%q) err = %v, want ErrInvalidPath", p, err)
		}
	}
}

func TestS3Storage_CoreCRUDAndStreaming(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	// Upload with ReadSeeker
	obj, err := stor.Upload(ctx, "/hubs/h1/hello.txt", strings.NewReader("hello world"), storage.UploadOptions{
		ContentType:        "text/plain",
		ContentDisposition: "inline",
		CacheControl:       "max-age=60",
		Metadata:           map[string]string{"owner": "scion"},
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if obj.Name != "hubs/h1/hello.txt" || obj.Size != 11 || obj.Generation != 0 || obj.ETag == "" {
		t.Fatalf("unexpected Upload obj: %+v", obj)
	}

	// Upload with non-ReadSeeker streaming reader + Idempotent
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte("streamed-body"))
		_ = pw.Close()
	}()
	streamObj, err := stor.Upload(ctx, "hubs/h1/stream.bin", pr, storage.UploadOptions{
		ContentType: "application/octet-stream",
		Idempotent:  true,
	})
	if err != nil {
		t.Fatalf("streaming Upload failed: %v", err)
	}
	if streamObj.Size != 13 {
		t.Fatalf("streamObj.Size = %d, want 13", streamObj.Size)
	}

	// Exists + GetObject
	exists, err := stor.Exists(ctx, "hubs/h1/hello.txt")
	if err != nil || !exists {
		t.Fatalf("Exists = (%v, %v), want (true, nil)", exists, err)
	}
	missing, err := stor.Exists(ctx, "hubs/h1/does-not-exist")
	if err != nil || missing {
		t.Fatalf("Exists(missing) = (%v, %v), want (false, nil)", missing, err)
	}

	meta, err := stor.GetObject(ctx, "hubs/h1/hello.txt")
	if err != nil {
		t.Fatalf("GetObject failed: %v", err)
	}
	if meta.Size != 11 || meta.ContentType != "text/plain" || meta.Metadata["owner"] != "scion" || meta.Generation != 0 {
		t.Fatalf("unexpected GetObject: %+v", meta)
	}
	if _, err := stor.GetObject(ctx, "hubs/h1/missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("GetObject(missing) err = %v, want ErrNotFound", err)
	}

	// Download
	rc, dlObj, err := stor.Download(ctx, "hubs/h1/hello.txt")
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	data, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(data) != "hello world" || dlObj.Size != 11 || dlObj.ContentType != "text/plain" {
		t.Fatalf("unexpected Download: data=%q obj=%+v", string(data), dlObj)
	}
	if _, _, err := stor.Download(ctx, "hubs/h1/missing"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Download(missing) err = %v, want ErrNotFound", err)
	}

	// Copy (including keys with '+', space, '%', '&', '=', ';', and non-ASCII)
	specialKeys := []struct {
		src string
		dst string
	}{
		{"hubs/h1/with space+plus.txt", "hubs/h1/copied.txt"},
		{"hubs/h1/dir+1/a%20b&c=d;e-日本語.txt", "hubs/h1/copied-special.txt"},
	}
	for _, sk := range specialKeys {
		if _, err := stor.Upload(ctx, sk.src, strings.NewReader("copied!"), storage.UploadOptions{
			ContentType: "text/plain",
		}); err != nil {
			t.Fatalf("Upload special key %q failed: %v", sk.src, err)
		}
		copied, err := stor.Copy(ctx, sk.src, sk.dst)
		if err != nil {
			t.Fatalf("Copy(%q -> %q) failed: %v", sk.src, sk.dst, err)
		}
		if copied.Name != sk.dst || copied.Size != 7 {
			t.Fatalf("unexpected Copy obj for %q: %+v", sk.src, copied)
		}
	}
	if _, err := stor.Copy(ctx, "hubs/h1/nope", "hubs/h1/dst"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Copy(missing) err = %v, want ErrNotFound", err)
	}

	// Delete
	if err := stor.Delete(ctx, "hubs/h1/copied.txt"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	exists, err = stor.Exists(ctx, "hubs/h1/copied.txt")
	if err != nil || exists {
		t.Fatalf("Exists after Delete = (%v, %v), want (false, nil)", exists, err)
	}
	// Delete is idempotent
	if err := stor.Delete(ctx, "hubs/h1/copied.txt"); err != nil {
		t.Fatalf("second Delete failed: %v", err)
	}
}

func TestS3Storage_UploadNonSeekableSpoolAndSpill(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	// Isolate temp-file spill directory and use a small threshold so both paths
	// are exercised cleanly without large allocations.
	origThreshold := uploadSpoolMemThreshold
	origTempDir := uploadSpoolTempDir
	tmpDir := t.TempDir()
	uploadSpoolMemThreshold = 64
	uploadSpoolTempDir = tmpDir
	t.Cleanup(func() {
		uploadSpoolMemThreshold = origThreshold
		uploadSpoolTempDir = origTempDir
	})

	t.Run("in-memory spool for struct{io.Reader} payload <= threshold", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), 64)
		obj, err := stor.Upload(ctx, "spool/in-mem.bin", struct{ io.Reader }{bytes.NewReader(payload)}, storage.UploadOptions{
			ContentType: "application/octet-stream",
		})
		if err != nil {
			t.Fatalf("Upload(in-mem) failed: %v", err)
		}
		if obj.Size != int64(len(payload)) {
			t.Fatalf("Size = %d, want %d", obj.Size, len(payload))
		}
		rc, dlObj, err := stor.Download(ctx, "spool/in-mem.bin")
		if err != nil {
			t.Fatalf("Download(in-mem) failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) || dlObj.Size != int64(len(payload)) {
			t.Fatalf("downloaded mismatch: len=%d obj.Size=%d", len(got), dlObj.Size)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", tmpDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("unexpected temp files created for in-memory payload: %v", entries)
		}
	})

	t.Run("temp-file spill for io.Pipe payload > threshold with zero leaks", func(t *testing.T) {
		payload := bytes.Repeat([]byte("0123456789abcdef"), 16) // 256 bytes > 64-byte threshold
		pr, pw := io.Pipe()
		go func() {
			_, _ = pw.Write(payload)
			_ = pw.Close()
		}()
		obj, err := stor.Upload(ctx, "spool/spilled.bin", pr, storage.UploadOptions{
			ContentType: "application/octet-stream",
			Idempotent:  true,
		})
		if err != nil {
			t.Fatalf("Upload(spilled) failed: %v", err)
		}
		if obj.Size != int64(len(payload)) {
			t.Fatalf("Size = %d, want %d", obj.Size, len(payload))
		}
		rc, dlObj, err := stor.Download(ctx, "spool/spilled.bin")
		if err != nil {
			t.Fatalf("Download(spilled) failed: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, payload) || dlObj.Size != int64(len(payload)) {
			t.Fatalf("downloaded mismatch: len=%d obj.Size=%d", len(got), dlObj.Size)
		}
		entries, err := os.ReadDir(tmpDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", tmpDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("temp file leaked after Upload returned: %v", entries)
		}
	})

	t.Run("partially-read io.ReadSeeker uploads exact remaining bytes", func(t *testing.T) {
		rs := strings.NewReader("prefix-REMAINDER")
		if _, err := rs.Seek(7, io.SeekStart); err != nil {
			t.Fatalf("Seek: %v", err)
		}
		obj, err := stor.Upload(ctx, "spool/partial-seek.txt", rs, storage.UploadOptions{
			ContentType: "text/plain",
		})
		if err != nil {
			t.Fatalf("Upload(partial-seek) failed: %v", err)
		}
		if obj.Size != 9 {
			t.Fatalf("Size = %d, want 9", obj.Size)
		}
		rc, _, err := stor.Download(ctx, "spool/partial-seek.txt")
		if err != nil {
			t.Fatalf("Download: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "REMAINDER" {
			t.Fatalf("got %q, want %q", string(got), "REMAINDER")
		}
	})
}

func TestS3Storage_UploadIfGenerationMatch(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	zero := int64(0)
	if _, err := stor.Upload(ctx, "seg/1.jsonl", strings.NewReader("v1"), storage.UploadOptions{
		IfGenerationMatch: &zero,
	}); err != nil {
		t.Fatalf("first create-only Upload failed: %v", err)
	}

	// Second create-only upload must return ErrPreconditionFailed without overwriting.
	if _, err := stor.Upload(ctx, "seg/1.jsonl", strings.NewReader("v2"), storage.UploadOptions{
		IfGenerationMatch: &zero,
	}); !errors.Is(err, storage.ErrPreconditionFailed) {
		t.Fatalf("second create-only Upload err = %v, want ErrPreconditionFailed", err)
	}

	rc, _, err := stor.Download(ctx, "seg/1.jsonl")
	if err != nil {
		t.Fatalf("Download failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "v1" {
		t.Fatalf("content overwritten: got %q, want %q", string(got), "v1")
	}

	// Non-zero IfGenerationMatch is rejected.
	one := int64(1)
	if _, err := stor.Upload(ctx, "seg/2.jsonl", strings.NewReader("v1"), storage.UploadOptions{
		IfGenerationMatch: &one,
	}); err == nil {
		t.Fatal("expected error for non-zero IfGenerationMatch")
	}

	// HTTP 409 ConditionalRequestConflict maps to ErrPreconditionFailed,
	// whereas unrelated HTTP 409 codes (OperationAborted, BucketNotEmpty) do not.
	srv.setForceError(http.StatusConflict, "ConditionalRequestConflict")
	if _, err := stor.Upload(ctx, "seg/conflict.jsonl", strings.NewReader("v1"), storage.UploadOptions{
		IfGenerationMatch: &zero,
		Idempotent:        true,
	}); !errors.Is(err, storage.ErrPreconditionFailed) {
		t.Fatalf("409 ConditionalRequestConflict err = %v, want ErrPreconditionFailed", err)
	}

	for _, otherCode := range []string{"OperationAborted", "BucketNotEmpty"} {
		srv.setForceError(http.StatusConflict, otherCode)
		_, err := stor.Upload(ctx, "seg/other-conflict.jsonl", strings.NewReader("v1"), storage.UploadOptions{
			Idempotent: true,
		})
		if err == nil {
			t.Fatalf("409 %s: expected error, got nil", otherCode)
		}
		if errors.Is(err, storage.ErrPreconditionFailed) {
			t.Fatalf("409 %s must not map to ErrPreconditionFailed (got %v)", otherCode, err)
		}
	}
	srv.setForceError(0, "")
}

func TestS3Storage_AccessDeniedMapping(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	srv.setForceStatus(http.StatusForbidden)
	if _, err := stor.Upload(ctx, "a", strings.NewReader("x"), storage.UploadOptions{}); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Upload 403 err = %v, want ErrAccessDenied", err)
	}
	if _, _, err := stor.Download(ctx, "a"); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Download 403 err = %v, want ErrAccessDenied", err)
	}
	if _, err := stor.Exists(ctx, "a"); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Exists 403 err = %v, want ErrAccessDenied", err)
	}
	if _, err := stor.GetObject(ctx, "a"); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("GetObject 403 err = %v, want ErrAccessDenied", err)
	}
	if err := stor.Delete(ctx, "a"); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("Delete 403 err = %v, want ErrAccessDenied", err)
	}
	if _, err := stor.List(ctx, storage.ListOptions{Prefix: "a"}); !errors.Is(err, storage.ErrAccessDenied) {
		t.Errorf("List 403 err = %v, want ErrAccessDenied", err)
	}
}

func TestS3Storage_DeletePrefix(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	for i := range 5 {
		key := fmt.Sprintf("ws/a1/file-%02d.txt", i)
		if _, err := stor.Upload(ctx, key, strings.NewReader("data"), storage.UploadOptions{}); err != nil {
			t.Fatalf("Upload(%s) failed: %v", key, err)
		}
	}
	if _, err := stor.Upload(ctx, "ws/a2/keep.txt", strings.NewReader("keep"), storage.UploadOptions{}); err != nil {
		t.Fatalf("Upload keep failed: %v", err)
	}

	// Force multi-page ListObjectsV2 during DeletePrefix.
	srv.setCapMaxKeys(2)
	if err := stor.DeletePrefix(ctx, "ws/a1/"); err != nil {
		t.Fatalf("DeletePrefix failed: %v", err)
	}

	res, err := stor.List(ctx, storage.ListOptions{Prefix: "ws/"})
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	if len(res.Objects) != 1 || res.Objects[0].Name != "ws/a2/keep.txt" {
		t.Fatalf("unexpected remaining objects: %+v", res.Objects)
	}

	// Simulated DeleteObjects partial error must fail.
	srv.setDeleteErrors(map[string]string{"ws/a2/keep.txt": "AccessDenied"})
	if err := stor.DeletePrefix(ctx, "ws/a2/"); err == nil {
		t.Fatal("expected error when DeleteObjects reports Errors")
	}
}

func TestS3Storage_ListInclusivePagination(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	keys := []string{
		"ws/a1/files/a.txt",
		"ws/a1/files/b.txt",
		"ws/a1/files/c.txt",
		"ws/a1/files/d.txt",
		"ws/a1/files/e.txt",
	}
	for _, k := range keys {
		if _, err := stor.Upload(ctx, k, strings.NewReader(k), storage.UploadOptions{}); err != nil {
			t.Fatalf("Upload(%s): %v", k, err)
		}
	}

	// Multi-page pagination with MaxResults=2: verify no duplicates, no skips,
	// and every NextOffset starts with filesPrefix (matching handlers_workspace_download.go).
	const filesPrefix = "ws/a1/files/"
	var collected []string
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		res, err := stor.List(ctx, storage.ListOptions{
			Prefix:      filesPrefix,
			MaxResults:  2,
			StartOffset: cursor,
		})
		if err != nil {
			t.Fatalf("List page %d failed: %v", pages, err)
		}
		for _, o := range res.Objects {
			collected = append(collected, o.Name)
		}
		if res.NextOffset == "" {
			break
		}
		if !strings.HasPrefix(res.NextOffset, filesPrefix) {
			t.Fatalf("NextOffset %q does not start with %q", res.NextOffset, filesPrefix)
		}
		cursor = res.NextOffset
	}
	if len(collected) != len(keys) {
		t.Fatalf("collected %v, want %v", collected, keys)
	}
	for i := range keys {
		if collected[i] != keys[i] {
			t.Fatalf("collected[%d] = %q, want %q", i, collected[i], keys[i])
		}
	}

	// MaxResults=1 with inclusive StartOffset still peeks NextOffset properly.
	res1, err := stor.List(ctx, storage.ListOptions{
		Prefix:      filesPrefix,
		MaxResults:  1,
		StartOffset: "ws/a1/files/b.txt",
	})
	if err != nil {
		t.Fatalf("MaxResults=1 List failed: %v", err)
	}
	if len(res1.Objects) != 1 || res1.Objects[0].Name != "ws/a1/files/b.txt" || res1.NextOffset != "ws/a1/files/c.txt" {
		t.Fatalf("unexpected MaxResults=1 result: %+v", res1)
	}

	// Deleted cursor key between pages: StartOffset="ws/a1/files/c.txt" after deleting c.txt
	// should silently skip c.txt and return d.txt, e.txt.
	if err := stor.Delete(ctx, "ws/a1/files/c.txt"); err != nil {
		t.Fatalf("Delete c.txt: %v", err)
	}
	resAfterDel, err := stor.List(ctx, storage.ListOptions{
		Prefix:      filesPrefix,
		MaxResults:  2,
		StartOffset: "ws/a1/files/c.txt",
	})
	if err != nil {
		t.Fatalf("List with deleted cursor failed: %v", err)
	}
	if len(resAfterDel.Objects) != 2 || resAfterDel.Objects[0].Name != "ws/a1/files/d.txt" || resAfterDel.Objects[1].Name != "ws/a1/files/e.txt" || resAfterDel.NextOffset != "" {
		t.Fatalf("unexpected result after cursor deletion: %+v", resAfterDel)
	}
}

func TestS3Storage_ListDelimiterAndShortPages(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	keys := []string{
		"root/a.txt",
		"root/dir1/x.txt",
		"root/dir1/y.txt",
		"root/dir2/z.txt",
		"root/m.txt",
		"root/z.txt",
	}
	for _, k := range keys {
		if _, err := stor.Upload(ctx, k, strings.NewReader("v"), storage.UploadOptions{}); err != nil {
			t.Fatalf("Upload(%s): %v", k, err)
		}
	}

	// Force S3 to return at most 1 entry per ListObjectsV2 RPC while MaxResults=2,
	// exercising the ContinuationToken loop inside List.
	srv.setCapMaxKeys(1)

	var gotObjects []string
	var gotPrefixes []string
	cursor := ""
	for {
		res, err := stor.List(ctx, storage.ListOptions{
			Prefix:      "root/",
			Delimiter:   "/",
			MaxResults:  2,
			StartOffset: cursor,
		})
		if err != nil {
			t.Fatalf("List(delimiter) failed: %v", err)
		}
		if len(res.Objects)+len(res.Prefixes) > 2 {
			t.Fatalf("page exceeded MaxResults=2: objects=%v prefixes=%v", res.Objects, res.Prefixes)
		}
		for _, o := range res.Objects {
			gotObjects = append(gotObjects, o.Name)
		}
		gotPrefixes = append(gotPrefixes, res.Prefixes...)
		if res.NextOffset == "" {
			break
		}
		cursor = res.NextOffset
	}

	wantObjects := []string{"root/a.txt", "root/m.txt", "root/z.txt"}
	wantPrefixes := []string{"root/dir1/", "root/dir2/"}
	if fmt.Sprint(gotObjects) != fmt.Sprint(wantObjects) {
		t.Fatalf("gotObjects = %v, want %v", gotObjects, wantObjects)
	}
	if fmt.Sprint(gotPrefixes) != fmt.Sprint(wantPrefixes) {
		t.Fatalf("gotPrefixes = %v, want %v", gotPrefixes, wantPrefixes)
	}
}

func TestS3Storage_GenerateSignedURL(t *testing.T) {
	srv := newFakeS3Server("test-bucket")
	defer srv.close()
	stor := newTestS3Storage(t, srv)
	ctx := context.Background()

	t.Run("validation", func(t *testing.T) {
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{Method: "DELETE"}); err == nil {
			t.Error("expected error for DELETE method")
		}
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{Method: ""}); err == nil {
			t.Error("expected error for empty method")
		}
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{Method: "GET", Expires: -time.Second}); err == nil {
			t.Error("expected error for negative expiry")
		}
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{Method: "GET", Expires: 8 * 24 * time.Hour}); err == nil {
			t.Error("expected error for expiry > 7d")
		}
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{
			Method:             "PUT",
			ContentLengthRange: &storage.ContentLengthRange{Min: 1, Max: 10},
		}); err == nil {
			t.Error("expected error for ContentLengthRange with Min != Max")
		}
		one := int64(1)
		if _, err := stor.GenerateSignedURL(ctx, "a/b", storage.SignedURLOptions{
			Method:            "PUT",
			IfGenerationMatch: &one,
		}); err == nil {
			t.Error("expected error for non-zero IfGenerationMatch")
		}
	})

	t.Run("presigned PUT with Content-Length, Content-Type, Content-MD5, If-None-Match", func(t *testing.T) {
		payload := []byte("exact-payload-bytes")
		md5Sum := md5.Sum(payload)
		md5B64 := base64.StdEncoding.EncodeToString(md5Sum[:])
		zero := int64(0)

		signed, err := stor.GenerateSignedURL(ctx, "bundles/part-0.tgz", storage.SignedURLOptions{
			Method:             "PUT",
			Expires:            10 * time.Minute,
			ContentType:        "application/gzip",
			ContentMD5:         md5B64,
			ContentLengthRange: &storage.ContentLengthRange{Min: int64(len(payload)), Max: int64(len(payload))},
			IfGenerationMatch:  &zero,
		})
		if err != nil {
			t.Fatalf("GenerateSignedURL(PUT) failed: %v", err)
		}

		u, err := url.Parse(signed.URL)
		if err != nil {
			t.Fatalf("parse signed URL: %v", err)
		}
		q := u.Query()
		if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Signature") == "" || q.Get("X-Amz-Expires") != "600" {
			t.Fatalf("missing SigV4 params in %q", signed.URL)
		}
		if signed.Headers["Content-Type"] != "application/gzip" ||
			signed.Headers["Content-Length"] != fmt.Sprintf("%d", len(payload)) ||
			signed.Headers["Content-MD5"] != md5B64 ||
			signed.Headers["If-None-Match"] != "*" {
			t.Fatalf("unexpected signed.Headers: %+v", signed.Headers)
		}
		if _, hasHost := signed.Headers["Host"]; hasHost {
			t.Fatal("signed.Headers must not include Host")
		}

		// Execute the presigned PUT against fakeS3Server.
		req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		for k, v := range signed.Headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("presigned PUT failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("presigned PUT status = %d, want 200", resp.StatusCode)
		}

		// Re-executing the same If-None-Match: * PUT must fail with 412.
		req2, _ := http.NewRequestWithContext(ctx, signed.Method, signed.URL, bytes.NewReader(payload))
		for k, v := range signed.Headers {
			req2.Header.Set(k, v)
		}
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("second presigned PUT failed: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusPreconditionFailed {
			t.Fatalf("second presigned PUT status = %d, want 412", resp2.StatusCode)
		}
	})

	t.Run("presigned GET with response header overrides", func(t *testing.T) {
		signed, err := stor.GenerateSignedURL(ctx, "bundles/part-0.tgz", storage.SignedURLOptions{
			Method:                     "GET",
			Expires:                    5 * time.Minute,
			ResponseContentType:        "application/x-custom",
			ResponseContentDisposition: `attachment; filename="part-0.tgz"`,
		})
		if err != nil {
			t.Fatalf("GenerateSignedURL(GET) failed: %v", err)
		}

		u, _ := url.Parse(signed.URL)
		q := u.Query()
		if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Signature") == "" {
			t.Fatalf("missing SigV4 params in GET URL %q", signed.URL)
		}

		resp, err := http.Get(signed.URL) //nolint:gosec // test httptest server URL
		if err != nil {
			t.Fatalf("presigned GET failed: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "exact-payload-bytes" {
			t.Fatalf("GET status=%d body=%q", resp.StatusCode, string(body))
		}
		if resp.Header.Get("Content-Type") != "application/x-custom" {
			t.Fatalf("Content-Type = %q, want application/x-custom", resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("Content-Disposition") != `attachment; filename="part-0.tgz"` {
			t.Fatalf("Content-Disposition = %q", resp.Header.Get("Content-Disposition"))
		}
	})
}

// TestS3Storage_LiveSmoke runs an optional smoke test against a live S3-compatible
// endpoint (MinIO, R2, Ceph, AWS S3) when SCION_TEST_S3_BUCKET is set.
func TestS3Storage_LiveSmoke(t *testing.T) {
	bucket := os.Getenv("SCION_TEST_S3_BUCKET")
	if bucket == "" {
		t.Skip("SCION_TEST_S3_BUCKET not set")
	}
	endpoint := os.Getenv("SCION_TEST_S3_ENDPOINT")
	region := os.Getenv("SCION_TEST_S3_REGION")
	forcePathStyle := os.Getenv("SCION_TEST_S3_FORCE_PATH_STYLE") == "true"

	ctx := context.Background()
	stor, err := NewClient(ctx, storage.Config{
		Provider:       storage.ProviderS3,
		Bucket:         bucket,
		Region:         region,
		Endpoint:       endpoint,
		ForcePathStyle: forcePathStyle,
	})
	if err != nil {
		t.Fatalf("NewClient live failed: %v", err)
	}
	defer func() { _ = stor.Close() }()

	key := fmt.Sprintf("scion-smoke-test/%d.txt", time.Now().UnixNano())
	defer func() { _ = stor.Delete(ctx, key) }()

	if _, err := stor.Upload(ctx, key, strings.NewReader("live-ok"), storage.UploadOptions{
		ContentType: "text/plain",
	}); err != nil {
		t.Fatalf("live Upload failed: %v", err)
	}
	rc, _, err := stor.Download(ctx, key)
	if err != nil {
		t.Fatalf("live Download failed: %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "live-ok" {
		t.Fatalf("live Download got %q, want live-ok", string(got))
	}

	prefix := fmt.Sprintf("scion-smoke-test/compose-%d", time.Now().UnixNano())
	defer func() { _ = stor.DeletePrefix(ctx, prefix+"/") }()

	// 1. Single-source Compose (CopyObject with MetadataDirective: REPLACE).
	singleSrc := prefix + "/single-src"
	singleDst := prefix + "/single-dst"
	if _, err := stor.Upload(ctx, singleSrc, strings.NewReader("single-part-body"), storage.UploadOptions{
		ContentType: "application/octet-stream",
	}); err != nil {
		t.Fatalf("live Upload singleSrc failed: %v", err)
	}
	singleObj, err := stor.Compose(ctx, singleDst, []string{singleSrc}, storage.UploadOptions{
		ContentType: "text/plain",
		Metadata:    map[string]string{"origin": "live-smoke"},
	})
	if err != nil {
		t.Fatalf("live Compose single-source failed: %v", err)
	}
	if singleObj.Size != int64(len("single-part-body")) || singleObj.ContentType != "text/plain" {
		t.Fatalf("live Compose single-source obj = %+v", singleObj)
	}

	// 2. Multi-source < 5 MiB Compose (PutObject fallback).
	smallA := prefix + "/small-a"
	smallB := prefix + "/small-b"
	smallDst := prefix + "/small-dst"
	if _, err := stor.Upload(ctx, smallA, strings.NewReader("hello-"), storage.UploadOptions{}); err != nil {
		t.Fatalf("live Upload smallA failed: %v", err)
	}
	if _, err := stor.Upload(ctx, smallB, strings.NewReader("world"), storage.UploadOptions{}); err != nil {
		t.Fatalf("live Upload smallB failed: %v", err)
	}
	smallObj, err := stor.Compose(ctx, smallDst, []string{smallA, smallB}, storage.UploadOptions{
		ContentType: "text/plain",
	})
	if err != nil {
		t.Fatalf("live Compose <5MiB failed: %v", err)
	}
	if smallObj.Size != int64(len("hello-world")) {
		t.Fatalf("live Compose <5MiB size = %d, want %d", smallObj.Size, len("hello-world"))
	}

	// 3. Multi-source >= 5 MiB Compose (multipart UploadPartCopy with small tail).
	mpA := prefix + "/mp-a"
	mpB := prefix + "/mp-b"
	mpDst := prefix + "/mp-dst"
	partA := bytes.Repeat([]byte("A"), int(s3MinMultipartPartSize))
	partB := []byte("tail-bytes")
	if _, err := stor.Upload(ctx, mpA, bytes.NewReader(partA), storage.UploadOptions{}); err != nil {
		t.Fatalf("live Upload mpA failed: %v", err)
	}
	if _, err := stor.Upload(ctx, mpB, bytes.NewReader(partB), storage.UploadOptions{}); err != nil {
		t.Fatalf("live Upload mpB failed: %v", err)
	}
	mpObj, err := stor.Compose(ctx, mpDst, []string{mpA, mpB}, storage.UploadOptions{
		ContentType: "application/octet-stream",
	})
	if err != nil {
		t.Fatalf("live Compose >=5MiB failed: %v", err)
	}
	wantMPSize := int64(len(partA) + len(partB))
	if mpObj.Size != wantMPSize {
		t.Fatalf("live Compose >=5MiB size = %d, want %d", mpObj.Size, wantMPSize)
	}
}
