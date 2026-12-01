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

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFetchMaxAttachmentSize(t *testing.T) {
	t.Run("advertised limit", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/settings/public", r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uploads": map[string]any{"maxAttachmentSize": int64(15 << 20)},
			})
		}))
		t.Cleanup(srv.Close)

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, int64(15<<20), fetchMaxAttachmentSize(context.Background(), c))
	})

	t.Run("uploads absent on old hub", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"telemetryEnabled":false}`))
		}))
		t.Cleanup(srv.Close)

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, int64(0), fetchMaxAttachmentSize(context.Background(), c))
	})

	t.Run("zero or negative limit treated as absent", func(t *testing.T) {
		for _, val := range []int64{0, -100} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"uploads": map[string]any{"maxAttachmentSize": val},
				})
			}))
			t.Cleanup(srv.Close)

			c, err := hubclient.New(srv.URL)
			require.NoError(t, err)
			assert.Equal(t, int64(0), fetchMaxAttachmentSize(context.Background(), c))
		}
	})

	t.Run("hub HTTP error skips check", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		t.Cleanup(srv.Close)

		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		assert.Equal(t, int64(0), fetchMaxAttachmentSize(context.Background(), c))
	})

	t.Run("unreachable hub skips check", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := srv.URL
		srv.Close()

		c, err := hubclient.New(url)
		require.NoError(t, err)
		assert.Equal(t, int64(0), fetchMaxAttachmentSize(context.Background(), c))
	})

	t.Run("nil client skips check", func(t *testing.T) {
		assert.Equal(t, int64(0), fetchMaxAttachmentSize(context.Background(), nil))
	})
}

func TestStageAttachmentsWithLimit(t *testing.T) {
	t.Run("under limit succeeds", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-under")
		f := filepath.Join(work, "small.bin")
		require.NoError(t, os.WriteFile(f, bytes.Repeat([]byte("a"), 512), 0o644))

		staged, err := stageAttachmentsWithLimit([]string{f}, 1024)
		require.NoError(t, err)
		require.Len(t, staged, 1)
	})

	t.Run("exactly at limit succeeds", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-exact")
		f := filepath.Join(work, "exact.bin")
		require.NoError(t, os.WriteFile(f, bytes.Repeat([]byte("a"), 1024), 0o644))

		staged, err := stageAttachmentsWithLimit([]string{f}, 1024)
		require.NoError(t, err)
		require.Len(t, staged, 1)
	})

	t.Run("over limit rejected before staging", func(t *testing.T) {
		work, scratchpad := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-over")
		f := filepath.Join(work, "big.bin")
		require.NoError(t, os.WriteFile(f, bytes.Repeat([]byte("a"), 2048), 0o644))

		staged, err := stageAttachmentsWithLimit([]string{f}, 1024)
		require.Error(t, err)
		assert.Nil(t, staged)
		assert.Contains(t, err.Error(), "big.bin")
		assert.Contains(t, err.Error(), "2 KiB")
		assert.Contains(t, err.Error(), "1 KiB")
		assert.Equal(t, 1, exitCodeFor(err))
		assert.False(t, isUsageError(err))

		entries, readErr := os.ReadDir(filepath.Join(scratchpad, projectfs.AttachmentsDir, "size-over"))
		if readErr == nil {
			assert.Empty(t, entries, "staging directory must be cleaned up on rejection")
		}
	})

	t.Run("one byte over MiB limit shows unambiguous byte counts", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-mib-plus-one")
		const oneMiB = 1 << 20
		f := filepath.Join(work, "edge.bin")
		require.NoError(t, os.WriteFile(f, make([]byte, oneMiB+1), 0o644))

		_, err := stageAttachmentsWithLimit([]string{f}, oneMiB)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "edge.bin")
		assert.Contains(t, err.Error(), "1 MiB")
		assert.Contains(t, err.Error(), "1048577 bytes")
		assert.Contains(t, err.Error(), "1048576 bytes")
	})

	t.Run("limit absent skips check", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-absent")
		f := filepath.Join(work, "large.bin")
		require.NoError(t, os.WriteFile(f, bytes.Repeat([]byte("a"), 4096), 0o644))

		staged, err := stageAttachmentsWithLimit([]string{f}, 0)
		require.NoError(t, err)
		require.Len(t, staged, 1)
	})

	t.Run("multiple attachments with one over rejects all and stages none", func(t *testing.T) {
		work, scratchpad := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-multi")
		okFile := filepath.Join(work, "ok.txt")
		overFile := filepath.Join(work, "too-big.bin")
		require.NoError(t, os.WriteFile(okFile, []byte("small"), 0o644))
		require.NoError(t, os.WriteFile(overFile, bytes.Repeat([]byte("x"), 2048), 0o644))

		staged, err := stageAttachmentsWithLimit([]string{okFile, overFile}, 1024)
		require.Error(t, err)
		assert.Nil(t, staged)
		assert.Contains(t, err.Error(), "too-big.bin")
		assert.Contains(t, err.Error(), "2 KiB")
		assert.Contains(t, err.Error(), "1 KiB")

		entries, readErr := os.ReadDir(filepath.Join(scratchpad, projectfs.AttachmentsDir, "size-multi"))
		if readErr == nil {
			assert.Empty(t, entries, "no files may remain staged when any attachment exceeds the limit")
		}
	})

	t.Run("symlink to large file uses target size not link size", func(t *testing.T) {
		work, scratchpad := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-symlink")
		target := filepath.Join(work, "target-large.bin")
		link := filepath.Join(work, "link.bin")
		require.NoError(t, os.WriteFile(target, bytes.Repeat([]byte("z"), 2048), 0o644))
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		// The symlink itself is tiny (< 100 bytes), but its target is 2 KiB > 1 KiB.
		staged, err := stageAttachmentsWithLimit([]string{link}, 1024)
		require.Error(t, err)
		assert.Nil(t, staged)
		assert.Contains(t, err.Error(), "link.bin")
		assert.Contains(t, err.Error(), "2 KiB")
		assert.Contains(t, err.Error(), "1 KiB")

		entries, readErr := os.ReadDir(filepath.Join(scratchpad, projectfs.AttachmentsDir, "size-symlink"))
		if readErr == nil {
			assert.Empty(t, entries)
		}
	})

	t.Run("symlink to under-limit file succeeds", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "size-symlink-ok")
		target := filepath.Join(work, "target-small.bin")
		link := filepath.Join(work, "link-small.bin")
		require.NoError(t, os.WriteFile(target, bytes.Repeat([]byte("z"), 512), 0o644))
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}

		staged, err := stageAttachmentsWithLimit([]string{link}, 1024)
		require.NoError(t, err)
		require.Len(t, staged, 1)
	})
}

func TestStageAttachmentsWithWarning_RejectsOverLimitWithoutWarning(t *testing.T) {
	work, _ := withTempAttachmentDirs(t)
	t.Setenv("SCION_AGENT_NAME", "warn-over")
	f := filepath.Join(work, "huge.bin")
	require.NoError(t, os.WriteFile(f, bytes.Repeat([]byte("x"), 2048), 0o644))

	stderr := captureStderr(t, func() {
		_, err := stageAttachmentsWithWarning([]string{f}, `the hub answered "legacy"`, 1024)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "huge.bin")
		assert.Contains(t, err.Error(), "1 KiB")
	})
	assert.Empty(t, stderr)
}

func TestPrepareAttachmentUpload_EnforcesPublicMaxAttachmentSize(t *testing.T) {
	var limit int64 = 1024
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/chat/attachments":
			_ = json.NewEncoder(w).Encode(map[string]any{"uploads": "artifact"})
		case "/api/v1/settings/public":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uploads": map[string]any{"maxAttachmentSize": limit},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	c, err := hubclient.New(srv.URL)
	require.NoError(t, err)

	dir := t.TempDir()
	over := writeAttachFile(t, dir, "over.bin", string(bytes.Repeat([]byte("a"), 2048)))
	exact := writeAttachFile(t, dir, "exact.bin", string(bytes.Repeat([]byte("a"), 1024)))

	// Over limit rejected even when toAgent=false (no delivery_max_bytes).
	_, _, err = prepareAttachmentUpload(c, []string{over}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "over.bin")
	assert.Contains(t, err.Error(), "2 KiB")
	assert.Contains(t, err.Error(), "1 KiB")

	// At limit succeeds.
	upload, _, err := prepareAttachmentUpload(c, []string{exact}, false)
	require.NoError(t, err)
	require.NotNil(t, upload)
}
