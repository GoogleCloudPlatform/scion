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

package convjob

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
)

func sha256HexBytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func writeTempPayloadFile(t *testing.T, data []byte) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "upload-verify-*")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.Write(data); err != nil {
		t.Fatalf("write payload: %v", err)
	}
	return f
}

func TestWriteHandleIfAbsentVerify_LocalProviderAbortsOnInStreamMismatch(t *testing.T) {
	ctx := context.Background()
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	valid := bytes.Repeat([]byte("valid-payload-chunk-"), 2048) // ~40 KiB
	validHash := sha256HexBytes(valid)

	// 1. Valid payload commits cleanly.
	fOK := writeTempPayloadFile(t, valid)
	written, gotHash, err := WriteHandleIfAbsentVerify(ctx, loc, "hub/ok.bin", fOK, int64(len(valid)), validHash, "application/octet-stream")
	if err != nil || !written || gotHash != validHash {
		t.Fatalf("valid upload failed: written=%v hash=%q err=%v", written, gotHash, err)
	}

	// 2. Tampered same-size, truncated (short), and grown (long) payloads must
	// fail with stream.ErrSpoolIntegrity and NEVER commit or leave temp files.
	tampered := append([]byte(nil), valid...)
	tampered[len(tampered)-1] ^= 0xff

	cases := []struct {
		name    string
		objPath string
		actual  []byte
	}{
		{name: "same_size_mismatch", objPath: "hub/tampered.bin", actual: tampered},
		{name: "truncated_short", objPath: "hub/short.bin", actual: valid[:len(valid)-100]},
		{name: "grown_long", objPath: "hub/long.bin", actual: append(append([]byte(nil), valid...), []byte("extra")...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := writeTempPayloadFile(t, tc.actual)
			written, _, err := WriteHandleIfAbsentVerify(ctx, loc, tc.objPath, f, int64(len(valid)), validHash, "application/octet-stream")
			if written {
				t.Fatalf("expected written=false on %s", tc.name)
			}
			if !errors.Is(err, stream.ErrSpoolIntegrity) {
				t.Fatalf("expected stream.ErrSpoolIntegrity on %s, got %v", tc.name, err)
			}
			if exists, exErr := loc.Exists(ctx, tc.objPath); exErr != nil || exists {
				t.Fatalf("object %s must not exist after aborted upload (exists=%v err=%v)", tc.objPath, exists, exErr)
			}
			entries, rErr := os.ReadDir(filepath.Join(storeRoot, "hub"))
			if rErr != nil {
				t.Fatalf("readdir store hub dir: %v", rErr)
			}
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), storage.UploadTempPrefix) {
					t.Fatalf("leftover upload temp file %q after aborted upload", e.Name())
				}
			}
		})
	}
}

func TestWriteHandleIfAbsentVerify_GCSProviderAbortsOnInStreamMismatch(t *testing.T) {
	ctx := context.Background()

	// Use a payload large enough (> 64 KiB) that the HTTP upload streams body
	// chunks and observes the reader error before completing the request body.
	valid := bytes.Repeat([]byte("gcs-payload-block-0123456789abcd"), 4096) // 128 KiB
	validHash := sha256HexBytes(valid)

	tampered := append([]byte(nil), valid...)
	tampered[len(tampered)-1] ^= 0xff

	cases := []struct {
		name       string
		actual     []byte
		wantCommit bool
	}{
		{name: "valid_commits", actual: valid, wantCommit: true},
		{name: "same_size_mismatch_aborts", actual: tampered, wantCommit: false},
		{name: "truncated_short_aborts", actual: valid[:len(valid)-512], wantCommit: false},
		{name: "grown_long_aborts", actual: append(append([]byte(nil), valid...), []byte("tail-bytes")...), wantCommit: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var completed int32
			var requests int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/upload/") {
					atomic.AddInt32(&requests, 1)
					if _, err := io.Copy(io.Discard, r.Body); err == nil {
						atomic.AddInt32(&completed, 1)
					} else {
						// Body aborted mid-stream by client CloseWithError.
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"bucket":"b","name":"hub/obj.bin","generation":"1","size":"131072","contentType":"application/octet-stream"}`))
			}))
			defer srv.Close()

			t.Setenv("STORAGE_EMULATOR_HOST", srv.URL)
			gcsStore, err := storage.NewGCS(ctx, storage.Config{Bucket: "b"})
			if err != nil {
				t.Fatalf("NewGCS: %v", err)
			}
			defer func() { _ = gcsStore.Close() }()

			f := writeTempPayloadFile(t, tc.actual)
			written, _, err := WriteHandleIfAbsentVerify(ctx, gcsStore, "hub/obj.bin", f, int64(len(valid)), validHash, "application/octet-stream")
			// Wait for all in-flight server handlers to finish before checking counters.
			srv.Close()

			if tc.wantCommit {
				if err != nil || !written {
					t.Fatalf("expected valid GCS upload to succeed: written=%v err=%v", written, err)
				}
				if got := atomic.LoadInt32(&completed); got != 1 {
					t.Fatalf("expected 1 completed GCS upload, got %d", got)
				}
				return
			}

			if written {
				t.Fatalf("expected written=false on %s", tc.name)
			}
			if !errors.Is(err, stream.ErrSpoolIntegrity) {
				t.Fatalf("expected stream.ErrSpoolIntegrity on %s, got %v", tc.name, err)
			}
			if got := atomic.LoadInt32(&completed); got != 0 {
				t.Fatalf("GCS server finalized %d upload(s) despite in-stream reader error", got)
			}
			if got := atomic.LoadInt32(&requests); got != 1 {
				t.Fatalf("expected exactly 1 upload attempt (no retries on ErrSpoolIntegrity), got %d", got)
			}
		})
	}
}
