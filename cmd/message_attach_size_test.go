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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/GoogleCloudPlatform/scion/pkg/projectfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeSparseFile creates a regular file of the given size in bytes using
// os.Truncate so multi-MiB limit tests stay fast and lightweight.
func writeSparseFile(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	p := filepath.Join(dir, name)
	f, err := os.Create(p)
	require.NoError(t, err)
	require.NoError(t, f.Truncate(size))
	require.NoError(t, f.Close())
	return p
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
		assert.Contains(t, err.Error(), "2.0 KiB")
		assert.Contains(t, err.Error(), "1.0 KiB")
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
		f := writeSparseFile(t, work, "edge.bin", oneMiB+1)

		_, err := stageAttachmentsWithLimit([]string{f}, oneMiB)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "edge.bin")
		assert.Contains(t, err.Error(), "1.0 MiB")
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
		assert.Contains(t, err.Error(), "2.0 KiB")
		assert.Contains(t, err.Error(), "1.0 KiB")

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
		assert.Contains(t, err.Error(), "2.0 KiB")
		assert.Contains(t, err.Error(), "1.0 KiB")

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
		assert.Contains(t, err.Error(), "1.0 KiB")
	})
	assert.Empty(t, stderr)
}

func TestAttachSizeLimit_PathSpecificFromProbe(t *testing.T) {
	const (
		fiveMiB   = int64(5 << 20)
		eightMiB  = int64(8 << 20)
		tenMiB    = int64(10 << 20)
		twentyMiB = int64(20 << 20)
		thirtyTwo = int64(32 << 20)
	)

	newProbeOnlyHub := func(t *testing.T, status int, payload map[string]any) (hubclient.Client, *atomic.Int32) {
		t.Helper()
		var publicSettingsHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/chat/attachments":
				if status != 0 {
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "x", "message": "refused"}})
					return
				}
				_ = json.NewEncoder(w).Encode(payload)
			case "/api/v1/settings/public":
				publicSettingsHits.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		c, err := hubclient.New(srv.URL)
		require.NoError(t, err)
		return c, &publicSettingsHits
	}

	t.Run("artifacts on upload path uses 32 MiB artifact limit", func(t *testing.T) {
		c, pubHits := newProbeOnlyHub(t, 0, map[string]any{
			"uploads":        "artifact",
			"max_file_bytes": thirtyTwo,
		})
		dir := t.TempDir()
		ok20 := writeSparseFile(t, dir, "ok20.bin", twentyMiB)
		exact32 := writeSparseFile(t, dir, "exact32.bin", thirtyTwo)
		over32 := writeSparseFile(t, dir, "over32.bin", thirtyTwo+1)

		upload, staged, _, maxBytes, err := resolveAttachMode(c, []string{ok20}, false)
		require.NoError(t, err)
		require.NotNil(t, upload)
		assert.Nil(t, staged)
		assert.Equal(t, thirtyTwo, maxBytes)

		upload, _, _, _, err = resolveAttachMode(c, []string{exact32}, false)
		require.NoError(t, err)
		require.NotNil(t, upload)

		_, _, _, _, err = resolveAttachMode(c, []string{over32}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "over32.bin")
		assert.Contains(t, err.Error(), "32.0 MiB")
		assert.Zero(t, pubHits.Load(), "must not query /api/v1/settings/public")
	})

	t.Run("artifacts on with staged legacy probe uses 10 MiB uploads limit", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "legacy-10m")
		c, pubHits := newProbeOnlyHub(t, 0, map[string]any{
			"uploads":        "legacy",
			"max_file_bytes": tenMiB,
		})
		f20 := writeSparseFile(t, work, "twenty.bin", twentyMiB)

		upload, staged, fallback, maxBytes, err := resolveAttachMode(c, []string{f20}, true)
		require.NoError(t, err)
		assert.Nil(t, upload)
		assert.Equal(t, []string{f20}, staged)
		assert.Equal(t, tenMiB, maxBytes)

		_, err = stageAttachmentsWithWarning(staged, fallback, maxBytes)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "twenty.bin")
		assert.Contains(t, err.Error(), "10.0 MiB")
		assert.Zero(t, pubHits.Load(), "must not fall back to /api/v1/settings/public")
	})

	t.Run("artifacts off legacy probe uses uploads limit", func(t *testing.T) {
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "off-10m")
		c, pubHits := newProbeOnlyHub(t, 0, map[string]any{
			"uploads":        "legacy",
			"max_file_bytes": tenMiB,
		})
		okFile := writeSparseFile(t, work, "ok.bin", 2048)
		overFile := writeSparseFile(t, work, "over.bin", tenMiB+1)

		_, staged, fallback, maxBytes, err := resolveAttachMode(c, []string{okFile}, false)
		require.NoError(t, err)
		assert.Equal(t, tenMiB, maxBytes)
		_, stderr := captureStdoutStderr(t, func() {
			out, stageErr := stageAttachmentsWithWarning(staged, fallback, maxBytes)
			require.NoError(t, stageErr)
			require.Len(t, out, 1)
		})
		assert.Contains(t, stderr, `the hub answered "legacy"`)

		_, staged, fallback, maxBytes, err = resolveAttachMode(c, []string{overFile}, false)
		require.NoError(t, err)
		_, err = stageAttachmentsWithWarning(staged, fallback, maxBytes)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "over.bin")
		assert.Contains(t, err.Error(), "10.0 MiB")
		assert.Zero(t, pubHits.Load())
	})

	t.Run("admin lowers artifact limit below uploads limit", func(t *testing.T) {
		// Artifact path enforces 5 MiB; 8 MiB is rejected on upload.
		cArtifact, _ := newProbeOnlyHub(t, 0, map[string]any{
			"uploads":        "artifact",
			"max_file_bytes": fiveMiB,
		})
		dir := t.TempDir()
		f8 := writeSparseFile(t, dir, "eight.bin", eightMiB)
		_, _, _, _, err := resolveAttachMode(cArtifact, []string{f8}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "eight.bin")
		assert.Contains(t, err.Error(), "5.0 MiB")

		// Legacy/staged path enforces 10 MiB; 8 MiB is accepted and staged.
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "lowered-artifact")
		cLegacy, pubHits := newProbeOnlyHub(t, 0, map[string]any{
			"uploads":        "legacy",
			"max_file_bytes": tenMiB,
		})
		staged8 := writeSparseFile(t, work, "eight-staged.bin", eightMiB)
		upload, staged, fallback, maxBytes, err := resolveAttachMode(cLegacy, []string{staged8}, false)
		require.NoError(t, err)
		assert.Nil(t, upload)
		assert.Equal(t, tenMiB, maxBytes)
		_, _ = captureStdoutStderr(t, func() {
			out, stageErr := stageAttachmentsWithWarning(staged, fallback, maxBytes)
			require.NoError(t, stageErr)
			require.Len(t, out, 1)
		})
		assert.Zero(t, pubHits.Load())
	})

	t.Run("limit absent on old hub skips check for both paths", func(t *testing.T) {
		// Old hub omitting max_file_bytes on "artifact".
		cArt, pubHits1 := newProbeOnlyHub(t, 0, map[string]any{"uploads": "artifact"})
		dir := t.TempDir()
		big := writeSparseFile(t, dir, "big.bin", thirtyTwo+1024)
		upload, _, _, maxBytes, err := resolveAttachMode(cArt, []string{big}, false)
		require.NoError(t, err)
		require.NotNil(t, upload)
		assert.Zero(t, maxBytes)
		assert.Zero(t, pubHits1.Load())

		// Old hub omitting max_file_bytes on "legacy".
		work, _ := withTempAttachmentDirs(t)
		t.Setenv("SCION_AGENT_NAME", "old-legacy")
		cLeg, pubHits2 := newProbeOnlyHub(t, 0, map[string]any{"uploads": "legacy"})
		bigStaged := writeSparseFile(t, work, "big-staged.bin", 4096)
		_, staged, _, maxBytes, err := resolveAttachMode(cLeg, []string{bigStaged}, false)
		require.NoError(t, err)
		assert.Zero(t, maxBytes)
		out, err := stageAttachmentsWithLimit(staged, maxBytes)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.Zero(t, pubHits2.Load())

		// Old hub refusing probe with 404.
		c404, pubHits3 := newProbeOnlyHub(t, http.StatusNotFound, nil)
		_, staged, _, maxBytes, err = resolveAttachMode(c404, []string{bigStaged}, false)
		require.NoError(t, err)
		assert.Zero(t, maxBytes)
		out, err = stageAttachmentsWithLimit(staged, maxBytes)
		require.NoError(t, err)
		require.Len(t, out, 1)
		assert.Zero(t, pubHits3.Load())

		// Non-positive max_file_bytes treated as absent.
		cNeg, _ := newProbeOnlyHub(t, 0, map[string]any{"uploads": "legacy", "max_file_bytes": -100})
		_, _, _, maxBytes, err = resolveAttachMode(cNeg, []string{bigStaged}, false)
		require.NoError(t, err)
		assert.Zero(t, maxBytes)
	})
}

// TestMessageCmd_RunE_StagedAttachmentSizeLimit exercises the full messageCmd.RunE
// wiring for staged attachments (cmd/message.go), ensuring an over-limit file is
// rejected with exit code 1 before staging or sending, while an under-limit file
// succeeds.
func TestMessageCmd_RunE_StagedAttachmentSizeLimit(t *testing.T) {
	setupCmdEnv := func(t *testing.T, probeMaxBytes int64) (work, scratchpad string, sendCount *atomic.Int32) {
		t.Helper()
		orig := saveMessageTestState()
		t.Cleanup(orig.restore)
		clearHubContextEnv(t)
		t.Setenv("HOME", t.TempDir())
		t.Chdir(t.TempDir())
		work, scratchpad = withTempAttachmentDirs(t)

		var sends atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/healthz":
				_ = json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
			case r.URL.Path == "/api/v1/chat/attachments" && r.Method == http.MethodGet:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"uploads":        "legacy",
					"max_file_bytes": probeMaxBytes,
				})
			case r.URL.Path == "/api/v1/settings/public":
				t.Errorf("unexpected call to /api/v1/settings/public")
				w.WriteHeader(http.StatusInternalServerError)
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects/own-project-id/agents/target-agent/message":
				sends.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"message_id": "msg-1", "status": "dispatched"})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)

		t.Setenv("SCION_HUB_ENDPOINT", srv.URL)
		t.Setenv("SCION_AGENT_NAME", "sender-agent")
		t.Setenv("SCION_PROJECT", "own-project")
		t.Setenv("SCION_PROJECT_ID", "own-project-id")
		t.Setenv("SCION_AUTH_TOKEN", "test-agent-token")
		return work, scratchpad, &sends
	}

	t.Run("over limit exits 1, stages nothing, sends nothing", func(t *testing.T) {
		work, scratchpad, sends := setupCmdEnv(t, 1024)
		over := filepath.Join(work, "too-big.bin")
		require.NoError(t, os.WriteFile(over, bytes.Repeat([]byte("x"), 2048), 0o644))
		msgAttach = []string{over}

		err := messageCmd.RunE(messageCmd, []string{"target-agent", "hello"})
		require.Error(t, err)
		assert.Equal(t, 1, exitCodeFor(err))
		assert.Contains(t, err.Error(), "too-big.bin")
		assert.Contains(t, err.Error(), "2.0 KiB")
		assert.Contains(t, err.Error(), "1.0 KiB")
		assert.Zero(t, sends.Load(), "must not send message when staged attachment exceeds limit")

		entries, readErr := os.ReadDir(filepath.Join(scratchpad, projectfs.AttachmentsDir, "sender-agent"))
		if readErr == nil {
			assert.Empty(t, entries, "must not leave staged files behind on rejection")
		}
	})

	t.Run("under limit stages and sends", func(t *testing.T) {
		work, _, sends := setupCmdEnv(t, 1024)
		okFile := filepath.Join(work, "small.bin")
		require.NoError(t, os.WriteFile(okFile, bytes.Repeat([]byte("a"), 512), 0o644))
		msgAttach = []string{okFile}

		var runErr error
		_, _ = captureStdoutStderr(t, func() {
			runErr = messageCmd.RunE(messageCmd, []string{"target-agent", "hello"})
		})
		require.NoError(t, runErr)
		assert.Equal(t, int32(1), sends.Load())
	})
}
