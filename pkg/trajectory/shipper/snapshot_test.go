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

//go:build unix

package shipper

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	_ "modernc.org/sqlite"
)

type recordingUploader struct {
	segments []Segment
	fn       func(ctx context.Context, seg Segment) (ShipResult, error)
}

func newRecordingUploader(fn func(ctx context.Context, seg Segment) (ShipResult, error)) *recordingUploader {
	return &recordingUploader{fn: fn}
}

func (u *recordingUploader) Ship(ctx context.Context, seg Segment) (ShipResult, error) {
	u.segments = append(u.segments, seg)
	if u.fn != nil {
		return u.fn(ctx, seg)
	}
	return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-ok"}, nil
}

func createTestSQLiteDB(t *testing.T, dbPath string, rows []string, walMode bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	if walMode {
		_, err = db.Exec(`PRAGMA journal_mode=WAL;`)
		require.NoError(t, err)
	}
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY AUTOINCREMENT, body TEXT NOT NULL);`)
	require.NoError(t, err)
	for _, r := range rows {
		_, err = db.Exec(`INSERT INTO events(body) VALUES (?);`, r)
		require.NoError(t, err)
	}
}

func insertSQLiteRow(t *testing.T, dbPath, body string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.Exec(`INSERT INTO events(body) VALUES (?);`, body)
	require.NoError(t, err)
}

func decompressSegments(t *testing.T, segs []Segment, gen int) []byte {
	t.Helper()
	var buf bytes.Buffer
	var expectedStart int64
	for _, s := range segs {
		if s.Generation != gen {
			continue
		}
		require.Equal(t, expectedStart, s.ByteStart, "segments must be contiguous")
		gz, err := gzip.NewReader(bytes.NewReader(s.Compressed))
		require.NoError(t, err)
		raw, err := io.ReadAll(gz)
		require.NoError(t, gz.Close())
		require.NoError(t, err)
		require.Equal(t, s.RawSize, int64(len(raw)))
		buf.Write(raw)
		expectedStart = s.ByteEnd
	}
	return buf.Bytes()
}

func testSnapshotProducer() SnapshotProducer {
	if os.Geteuid() == 0 {
		return VacuumSQLiteSnapshotInCurrentProcess
	}
	return nil
}

func genericSnapshotSpec() *HarnessSpec {
	return &HarnessSpec{
		Name: "antigravity",
		Rules: []ArtifactRule{
			{
				Root:                ".gemini/antigravity-cli/conversations",
				Suffix:              ".db",
				PathPattern:         "*.db",
				Kind:                ArtifactKindSnapshot,
				SnapshotMinInterval: DefaultSnapshotMinInterval,
			},
		},
	}
}

func TestDiscover_AntigravityAndOpenCodeRules(t *testing.T) {
	home := t.TempDir()

	// Antigravity files: matching top-level canonical lowercase UUID .db,
	// matching brain transcript_full.jsonl, and non-matching files (non-UUID
	// top-level DBs, uppercase UUID, nested subdirectory .db, standalone WAL/SHM
	// sidecars) that must be ignored.
	const validUUID = "8b810649-6799-4a39-80eb-136c0a95b575"
	agyDB := filepath.Join(home, ".gemini/antigravity-cli/conversations/"+validUUID+".db")
	agyDBWAL := filepath.Join(home, ".gemini/antigravity-cli/conversations/"+validUUID+".db-wal")
	agyDBSHM := filepath.Join(home, ".gemini/antigravity-cli/conversations/"+validUUID+".db-shm")
	agyDBNonUUID1 := filepath.Join(home, ".gemini/antigravity-cli/conversations/auth.db")
	agyDBNonUUID2 := filepath.Join(home, ".gemini/antigravity-cli/conversations/tokens.db")
	agyDBNonUUID3 := filepath.Join(home, ".gemini/antigravity-cli/conversations/sess-1.db")
	agyDBUpperUUID := filepath.Join(home, ".gemini/antigravity-cli/conversations/8B810649-6799-4A39-80EB-136C0A95B575.db")
	agyDBNestedSkip := filepath.Join(home, ".gemini/antigravity-cli/conversations/sub/"+validUUID+".db")
	agyBrainOK := filepath.Join(home, ".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl")
	agyBrainSkip := filepath.Join(home, ".gemini/antigravity-cli/brain/conv-1/other.jsonl")
	agyBrainDeepSkip := filepath.Join(home, ".gemini/antigravity-cli/brain/a/b/.system_generated/logs/transcript_full.jsonl")
	for _, p := range []string{
		agyDB, agyDBWAL, agyDBSHM,
		agyDBNonUUID1, agyDBNonUUID2, agyDBNonUUID3, agyDBUpperUUID, agyDBNestedSkip,
		agyBrainOK, agyBrainSkip, agyBrainDeepSkip,
	} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x\n"), 0o600))
	}

	agySpec, ok := HarnessSpecFor("antigravity")
	require.True(t, ok)
	res, err := Discover(home, agySpec)
	require.NoError(t, err)
	require.Len(t, res.Artifacts, 2)
	assert.Equal(t, ".gemini/antigravity-cli/brain/conv-1/.system_generated/logs/transcript_full.jsonl", res.Artifacts[0].NativeRelativePath)
	assert.Equal(t, ArtifactKindJSONLAppend, res.Artifacts[0].Kind)
	assert.Equal(t, ".gemini/antigravity-cli/conversations/"+validUUID+".db", res.Artifacts[1].NativeRelativePath)
	assert.Equal(t, ArtifactKindSnapshot, res.Artifacts[1].Kind)
	assert.Equal(t, SchemaProfileAntigravity, res.Artifacts[1].SchemaProfile)

	// OpenCode files: only opencode.db matches; opencode-dev.db, opencode-next.db,
	// auth.json, other.db, and sub/opencode.db do not.
	ocOK := filepath.Join(home, ".local/share/opencode/opencode.db")
	ocSkip1 := filepath.Join(home, ".local/share/opencode/opencode-dev.db")
	ocSkip2 := filepath.Join(home, ".local/share/opencode/opencode-next.db")
	ocSkip3 := filepath.Join(home, ".local/share/opencode/auth.json")
	ocSkip4 := filepath.Join(home, ".local/share/opencode/other.db")
	ocSkip5 := filepath.Join(home, ".local/share/opencode/sub/opencode.db")
	for _, p := range []string{ocOK, ocSkip1, ocSkip2, ocSkip3, ocSkip4, ocSkip5} {
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o600))
	}

	ocSpec, ok := HarnessSpecFor("opencode")
	require.True(t, ok)
	ocRes, err := Discover(home, ocSpec)
	require.NoError(t, err)
	require.Len(t, ocRes.Artifacts, 1)
	assert.Equal(t, ".local/share/opencode/opencode.db", ocRes.Artifacts[0].NativeRelativePath)
	assert.Equal(t, ArtifactKindSnapshot, ocRes.Artifacts[0].Kind)
	assert.Equal(t, []string{"session_v2", "session_message", "session_part"}, ocRes.Artifacts[0].AllowedTables)
}

func TestSnapshotRoundTrip_ReassemblesByteIdenticallyAndOpens(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-rt.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	up := newRecordingUploader(nil)
	now := time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-snap-1",
		Spec:             genericSnapshotSpec(),
		MaxSegmentBytes:  4096, // force multiple segments
		MaxRoundBytes:    1 << 20,
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
		Now:              func() time.Time { return now },
	})
	require.NoError(t, err)
	_, err = s.Baseline(context.Background())
	require.NoError(t, err)

	// Create DB after baseline with enough data to exceed 4 KiB.
	var rows []string
	for i := 0; i < 40; i++ {
		rows = append(rows, strings.Repeat("payload-row-", 20)+string(rune('A'+i%26)))
	}
	createTestSQLiteDB(t, dbPath, rows, true)

	res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, res.ArtifactErrors)
	require.Greater(t, res.SegmentsShipped, 1, "expected multi-segment snapshot")

	// Every segment must carry artifact_size, artifact_sha256, snapshot_method, incomplete_tail=false.
	var wantSize int64
	var wantHash string
	for _, seg := range up.segments {
		assert.Equal(t, ArtifactKindSnapshot, seg.ArtifactKind)
		assert.Equal(t, 0, seg.Generation)
		assert.False(t, seg.IncompleteTail)
		assert.Equal(t, SnapshotMethodVacuumInto, seg.SnapshotMethod)
		require.NotNil(t, seg.ArtifactSize)
		assert.Greater(t, *seg.ArtifactSize, int64(0))
		assert.Len(t, seg.ArtifactSHA256, 64)
		if wantSize == 0 {
			wantSize = *seg.ArtifactSize
			wantHash = seg.ArtifactSHA256
		} else {
			assert.Equal(t, wantSize, *seg.ArtifactSize)
			assert.Equal(t, wantHash, seg.ArtifactSHA256)
		}
	}

	// Reassemble generation 0 and verify exact hash, size, and SQLite readability.
	reassembled := decompressSegments(t, up.segments, 0)
	require.Equal(t, wantSize, int64(len(reassembled)))
	sum := sha256.Sum256(reassembled)
	require.Equal(t, wantHash, hex.EncodeToString(sum[:]))

	outDB := filepath.Join(t.TempDir(), "reassembled.db")
	require.NoError(t, os.WriteFile(outDB, reassembled, 0o600))
	opened, err := sql.Open("sqlite", outDB)
	require.NoError(t, err)
	defer func() { _ = opened.Close() }()
	var count int
	require.NoError(t, opened.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&count))
	assert.Equal(t, len(rows), count)

	// Temp directory must be empty after completion.
	entries, err := os.ReadDir(TmpDir(home))
	require.NoError(t, err)
	assert.Empty(t, entries, "temp dir should be clean after snapshot commit")
}

func TestSnapshotDedupeAndIntervalRules(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-dedupe.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	var vacuumCalls atomic.Int32
	up := newRecordingUploader(nil)
	now := time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC)

	s, err := New(Config{
		HomeDir:  home,
		RunID:    "run-snap-2",
		Spec:     genericSnapshotSpec(),
		Uploader: up,
		SnapshotProducer: func(ctx context.Context, srcPath, dstPath string) error {
			vacuumCalls.Add(1)
			if os.Geteuid() == 0 {
				return VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath)
			}
			return VacuumSQLiteSnapshot(ctx, srcPath, dstPath)
		},
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)
	_, err = s.Baseline(context.Background())
	require.NoError(t, err)

	createTestSQLiteDB(t, dbPath, []string{"initial-row"}, false)

	// Round 1: ships generation 0.
	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 1, r1.SegmentsShipped)
	assert.Equal(t, int32(1), vacuumCalls.Load())

	// Round 2 (unchanged stat, even after interval): ships nothing and doesn't even run VACUUM.
	now = now.Add(10 * time.Minute)
	r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r2.SegmentsShipped)
	assert.Equal(t, int32(1), vacuumCalls.Load())

	// Touch mtime without changing DB content: runs VACUUM, dedupes by hash, ships nothing!
	future := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(dbPath, future, future))
	r3, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r3.SegmentsShipped)
	assert.Equal(t, int32(2), vacuumCalls.Load())

	// O3: Touch mtime again only 1 minute after the deduped attempt (< 5m):
	// rate-limited from SnapshotAttemptedAt so VACUUM is NOT re-run!
	now = now.Add(1 * time.Minute)
	future2 := future.Add(time.Minute)
	require.NoError(t, os.Chtimes(dbPath, future2, future2))
	r3b, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r3b.SegmentsShipped)
	assert.Equal(t, int32(2), vacuumCalls.Load(), "attempt rate limit must prevent repeated VACUUM on deduped touches")

	// Modify DB content after interval has passed (> 5m since last attempt): ships generation 1!
	now = now.Add(6 * time.Minute)
	insertSQLiteRow(t, dbPath, "second-row")
	r4, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Greater(t, r4.SegmentsShipped, 0)
	assert.Equal(t, int32(3), vacuumCalls.Load())

	// Modify DB content again, but only 1 minute elapsed (< 5m SnapshotMinInterval): periodic skips!
	insertSQLiteRow(t, dbPath, "third-row")
	now = now.Add(1 * time.Minute)
	r5, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r5.SegmentsShipped)
	assert.Equal(t, int32(3), vacuumCalls.Load())

	// session_end ignores SnapshotMinInterval and ships generation 2 immediately!
	r6, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd})
	require.NoError(t, err)
	assert.Greater(t, r6.SegmentsShipped, 0)
	assert.Equal(t, int32(4), vacuumCalls.Load())

	st, exists, err := LoadState(home)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, 2, st.Artifacts[rel].Generation)

	// session_end when unchanged still keeps change detection and ships nothing!
	r7, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd})
	require.NoError(t, err)
	assert.Equal(t, 0, r7.SegmentsShipped)
	assert.Equal(t, int32(4), vacuumCalls.Load())
}

func TestSnapshotCrashMidGenerationResumeAndAbandon(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-resume.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	var vacuumCalls atomic.Int32
	var shipCalls atomic.Int32
	failSecond := true

	up := newRecordingUploader(func(_ context.Context, _ Segment) (ShipResult, error) {
		n := shipCalls.Add(1)
		if failSecond && n == 2 {
			return ShipResult{Outcome: OutcomeRetryable, Message: "simulated crash mid-generation"}, errors.New("network drop")
		}
		return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-ok"}, nil
	})
	now := time.Date(2026, 11, 28, 23, 0, 0, 0, time.UTC)
	s, err := New(Config{
		HomeDir:         home,
		RunID:           "run-resume",
		Spec:            genericSnapshotSpec(),
		MaxSegmentBytes: 4096,
		MaxRoundBytes:   1 << 20,
		Uploader:        up,
		SnapshotProducer: func(ctx context.Context, srcPath, dstPath string) error {
			vacuumCalls.Add(1)
			if os.Geteuid() == 0 {
				return VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath)
			}
			return VacuumSQLiteSnapshot(ctx, srcPath, dstPath)
		},
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)
	_, err = s.Baseline(context.Background())
	require.NoError(t, err)

	var rows []string
	for i := 0; i < 40; i++ {
		rows = append(rows, strings.Repeat("resume-payload-", 20))
	}
	createTestSQLiteDB(t, dbPath, rows, false)

	// Round 1: commits chunk 0, fails on chunk 1 -> SnapshotInProgress remains.
	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 1, r1.SegmentsShipped)
	assert.Contains(t, r1.ArtifactErrors, rel)
	assert.Equal(t, int32(1), vacuumCalls.Load())

	st, exists, err := LoadState(home)
	require.NoError(t, err)
	require.True(t, exists)
	require.NotNil(t, st.Artifacts[rel].SnapshotInProgress)
	assert.Equal(t, int64(4096), st.Artifacts[rel].RawCommittedOffset)

	// Round 2: resumes from chunk 1 without re-running VACUUM INTO and completes generation 0!
	failSecond = false
	r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, r2.ArtifactErrors)
	assert.Greater(t, r2.SegmentsShipped, 0)
	assert.Equal(t, int32(1), vacuumCalls.Load(), "resume must reuse verified temp file without re-vacuuming")

	st, _, err = LoadState(home)
	require.NoError(t, err)
	assert.Nil(t, st.Artifacts[rel].SnapshotInProgress)
	assert.Equal(t, 0, st.Artifacts[rel].Generation)

	// Now test abandon: modify DB, fail chunk 1 of generation 1, delete temp file ->
	// next round must abandon generation 1 (bump to generation 2) and produce a fresh snapshot.
	insertSQLiteRow(t, dbPath, "trigger-gen-1")
	now = now.Add(10 * time.Minute)
	shipCalls.Store(0)
	failSecond = true
	_, err = s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)

	st, _, err = LoadState(home)
	require.NoError(t, err)
	require.NotNil(t, st.Artifacts[rel].SnapshotInProgress)
	assert.Equal(t, 1, st.Artifacts[rel].Generation)
	// Remove the temp file to simulate container restart / missing temp file.
	require.NoError(t, os.Remove(filepath.Join(TmpDir(home), st.Artifacts[rel].SnapshotInProgress.TempName)))

	failSecond = false
	r3, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, r3.ArtifactErrors)
	assert.Greater(t, r3.SegmentsShipped, 0)

	st, _, err = LoadState(home)
	require.NoError(t, err)
	assert.Nil(t, st.Artifacts[rel].SnapshotInProgress)
	assert.Equal(t, 2, st.Artifacts[rel].Generation, "abandoned generation 1 must bump to generation 2")
}

func TestExportArtifact_FakeRunnerCapAndTimeout(t *testing.T) {
	home := t.TempDir()

	triggerRel := ".fake-export/state.marker"
	triggerPath := filepath.Join(home, filepath.FromSlash(triggerRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(triggerPath), 0o755))
	require.NoError(t, os.WriteFile(triggerPath, []byte("v1"), 0o600))

	spec := &HarnessSpec{
		Name: "fake-export",
		Rules: []ArtifactRule{
			{
				Root:                ".fake-export",
				Suffix:              ".marker",
				Kind:                ArtifactKindExport,
				SnapshotMinInterval: 5 * time.Minute,
				ExportCommand:       []string{"fake-export", "--out={out}"},
			},
		},
	}

	var gotArgv []string
	up := newRecordingUploader(nil)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-exp-1",
		Spec:             spec,
		BackfillExisting: true,
		MaxRunBytes:      10 * 1024, // 10 KiB cap
		Uploader:         up,
		ExportRunner: func(_ context.Context, argv []string, dstPath string, _ int64) error {
			expanded, eerr := ExpandExportCommand(argv, dstPath)
			if eerr != nil {
				return eerr
			}
			gotArgv = expanded
			return os.WriteFile(dstPath, []byte("{\"exported\":true,\"msg\":\"hello\"}\n"), 0o600)
		},
	})
	require.NoError(t, err)

	// 1. Normal export succeeds, expands {out}, ships ArtifactKindExport.
	res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Empty(t, res.ArtifactErrors)
	require.Len(t, gotArgv, 2)
	assert.Equal(t, "fake-export", gotArgv[0])
	assert.True(t, strings.HasPrefix(gotArgv[1], "--out="+TmpDir(home)))
	require.Len(t, up.segments, 1)
	assert.Equal(t, ArtifactKindExport, up.segments[0].ArtifactKind)
	assert.Empty(t, up.segments[0].SnapshotMethod)
	assert.False(t, up.segments[0].IncompleteTail)
	require.NotNil(t, up.segments[0].ArtifactSize)
	got := decompressSegments(t, up.segments, 0)
	assert.Equal(t, "{\"exported\":true,\"msg\":\"hello\"}\n", string(got))

	// 2. Output exceeding MaxRunBytes fails with ErrSnapshotCapExceeded and cleans up temp file.
	homeBig := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(homeBig, ".fake-export"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeBig, ".fake-export/state.marker"), []byte("v1"), 0o600))
	sBig, err := New(Config{
		HomeDir:          homeBig,
		RunID:            "run-exp-big",
		Spec:             spec,
		BackfillExisting: true,
		MaxRunBytes:      4 * 1024, // 4 KiB < 20 KiB output
		Uploader:         newRecordingUploader(nil),
		ExportRunner: func(_ context.Context, _ []string, dstPath string, _ int64) error {
			return os.WriteFile(dstPath, make([]byte, 20*1024), 0o600)
		},
	})
	require.NoError(t, err)
	rBig, err := sBig.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Contains(t, rBig.ArtifactErrors, triggerRel)
	assert.ErrorIs(t, rBig.ArtifactErrors[triggerRel], ErrSnapshotCapExceeded)
	tmpEntries, _ := os.ReadDir(TmpDir(homeBig))
	assert.Empty(t, tmpEntries)

	// 3. Missing ExportRunner fails closed with ErrExportRunnerNotConfigured.
	homeNoRunner := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(homeNoRunner, ".fake-export"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(homeNoRunner, ".fake-export/state.marker"), []byte("v1"), 0o600))
	sNoRunner, err := New(Config{
		HomeDir:          homeNoRunner,
		RunID:            "run-exp-none",
		Spec:             spec,
		BackfillExisting: true,
		Uploader:         newRecordingUploader(nil),
	})
	require.NoError(t, err)
	rNone, err := sNoRunner.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Contains(t, rNone.ArtifactErrors, triggerRel)
	assert.ErrorIs(t, rNone.ArtifactErrors[triggerRel], ErrExportRunnerNotConfigured)
}

func TestRootRefusesInProcessSQLite(t *testing.T) {
	orig := geteuidFn
	geteuidFn = func() int { return 0 }
	defer func() { geteuidFn = orig }()

	err := VacuumSQLiteSnapshot(context.Background(), "/tmp/a.db", "/tmp/b.db")
	assert.ErrorIs(t, err, ErrRootSQLiteRefused)
}

func TestSnapshotTempDiskCap_AggregateAcrossMultipleDBs(t *testing.T) {
	home := t.TempDir()
	// Create 5 SQLite DBs (~50-120 KiB each) with MaxRunBytes = 200_000 and an
	// uploader that always returns OutcomeRetryable so each produced snapshot
	// remains in-progress in tmp/.
	var rows []string
	for i := 0; i < 200; i++ {
		rows = append(rows, strings.Repeat("temp-cap-payload-", 25))
	}
	for i := 0; i < 5; i++ {
		p := filepath.Join(home, ".gemini/antigravity-cli/conversations", "conv-"+string(rune('a'+i))+".db")
		createTestSQLiteDB(t, p, rows, false)
	}

	const runCap int64 = 200_000
	up := newRecordingUploader(func(_ context.Context, _ Segment) (ShipResult, error) {
		return ShipResult{Outcome: OutcomeRetryable, Message: "hub unreachable"}, errors.New("hub unreachable")
	})
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-temp-cap",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		MaxRunBytes:      runCap,
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)

	for round := 0; round < 3; round++ {
		_, err = s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)

		entries, rerr := os.ReadDir(TmpDir(home))
		require.NoError(t, rerr)
		var totalBytes int64
		for _, e := range entries {
			fi, ierr := e.Info()
			require.NoError(t, ierr)
			totalBytes += fi.Size()
		}
		assert.LessOrEqual(t, totalBytes, runCap,
			"round %d: aggregate tmp/ size (%d) must not exceed MaxRunBytes (%d)", round, totalBytes, runCap)
		assert.Greater(t, totalBytes, int64(0), "at least one snapshot temp file should be retained for retry")
	}
}

func TestFinalRound_ShipsJSONLBeforeSnapshotAndRespectsShortDeadline(t *testing.T) {
	home := t.TempDir()
	// Use a spec where the snapshot path (".a-snap/...") sorts lexicographically
	// BEFORE the jsonl_append path (".z-jsonl/..."), so a mutant that removes
	// final-round JSONL-first partitioning would ship snapshot first and fail.
	dbRel := ".a-snap/conv-order.db"
	jsonlRel := ".z-jsonl/transcript.jsonl"
	dbPath := filepath.Join(home, filepath.FromSlash(dbRel))
	jsonlPath := filepath.Join(home, filepath.FromSlash(jsonlRel))

	createTestSQLiteDB(t, dbPath, []string{"order-test"}, false)
	require.NoError(t, os.MkdirAll(filepath.Dir(jsonlPath), 0o755))
	require.NoError(t, os.WriteFile(jsonlPath, []byte("{\"turn\":1}"), 0o600)) // no trailing newline -> final tail

	spec := &HarnessSpec{
		Name: "order-test",
		Rules: []ArtifactRule{
			{Root: ".a-snap", Suffix: ".db", Kind: ArtifactKindSnapshot, SnapshotMinInterval: 5 * time.Minute},
			{Root: ".z-jsonl", Suffix: ".jsonl", Kind: ArtifactKindJSONLAppend},
		},
	}

	var shippedOrder []ArtifactKind
	up := newRecordingUploader(func(_ context.Context, seg Segment) (ShipResult, error) {
		shippedOrder = append(shippedOrder, seg.ArtifactKind)
		return ShipResult{Outcome: OutcomeCommitted, SegmentID: "seg-ok"}, nil
	})
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-order",
		Spec:             spec,
		BackfillExisting: true,
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)

	// 1. PreStop/Final round with ample deadline: JSONL ships BEFORE snapshot even though ".a-snap" < ".z-jsonl".
	r1, err := s.RunRound(context.Background(), RoundOptions{Final: true, Reason: ReasonPreStop})
	require.NoError(t, err)
	require.Equal(t, 2, r1.SegmentsShipped)
	require.Equal(t, []ArtifactKind{ArtifactKindJSONLAppend, ArtifactKindSnapshot}, shippedOrder)

	// 2. Short remaining deadline (< MinSnapshotProductionDeadline): snapshot
	//    production is skipped cleanly without error, while JSONL still ships.
	insertSQLiteRow(t, dbPath, "after-short-deadline")
	f, err := os.OpenFile(jsonlPath, os.O_WRONLY|os.O_APPEND, 0)
	require.NoError(t, err)
	_, err = f.WriteString("\n{\"turn\":2}")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	shippedOrder = nil
	shortCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	r2, err := s.RunRound(shortCtx, RoundOptions{Final: true, Reason: ReasonPreStop})
	require.NoError(t, err)
	require.Empty(t, r2.ArtifactErrors)
	assert.Equal(t, []ArtifactKind{ArtifactKindJSONLAppend}, shippedOrder, "short deadline should ship JSONL and skip new snapshot production")
}

func TestSnapshotDeadlineCancellation_NotCountedAsArtifactFailure(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-deadline.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))
	createTestSQLiteDB(t, dbPath, []string{"deadline-row"}, false)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-deadline",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		Uploader:         newRecordingUploader(nil),
		SnapshotProducer: func(pctx context.Context, _, _ string) error {
			// Simulate round deadline expiring mid-VACUUM.
			cancel()
			<-pctx.Done()
			return pctx.Err()
		},
	})
	require.NoError(t, err)

	res, err := s.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic})
	assert.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, res.ArtifactErrors, "context cancellation must not be recorded as an artifact error")

	st, exists, lerr := LoadState(home)
	require.NoError(t, lerr)
	if exists && st.Artifacts[rel] != nil {
		assert.Equal(t, 0, st.Artifacts[rel].ConsecutiveFailures, "context cancellation must not increment ConsecutiveFailures")
		assert.Empty(t, st.Artifacts[rel].LastError)
	}
}

func TestSnapshotOversizedSource_PreCheckTooLargeNoVacuumAndNoRetry(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-huge.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	// Build a ~216 KiB database with MaxRunBytes = 20_000 (matching the review probe).
	var rows []string
	for i := 0; i < 400; i++ {
		rows = append(rows, strings.Repeat("oversized-probe-row-", 25))
	}
	createTestSQLiteDB(t, dbPath, rows, false)

	var vacuumCalls atomic.Int32
	now := time.Date(2026, 11, 29, 4, 0, 0, 0, time.UTC)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-too-large",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		MaxRunBytes:      20_000,
		Uploader:         newRecordingUploader(nil),
		SnapshotProducer: func(ctx context.Context, srcPath, dstPath string) error {
			vacuumCalls.Add(1)
			if os.Geteuid() == 0 {
				return VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath)
			}
			return VacuumSQLiteSnapshot(ctx, srcPath, dstPath)
		},
		Now: func() time.Time { return now },
	})
	require.NoError(t, err)

	// Round 1: pre-check rejects before VACUUM INTO, reports ErrSnapshotCapExceeded once,
	// persists SnapshotTooLarge=true, and leaves tmp/ empty (0 bytes peak).
	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Contains(t, r1.ArtifactErrors, rel)
	assert.ErrorIs(t, r1.ArtifactErrors[rel], ErrSnapshotCapExceeded)
	assert.Equal(t, int32(0), vacuumCalls.Load(), "oversized source must be rejected before VACUUM INTO")
	_, tmpErr := os.Stat(TmpDir(home))
	assert.True(t, os.IsNotExist(tmpErr), "tmp dir should not even be populated for pre-checked oversized DB")

	st, _, err := LoadState(home)
	require.NoError(t, err)
	require.True(t, st.Artifacts[rel].SnapshotTooLarge)

	// Rounds 2 & 3 (6 minutes apart, unchanged source): skipped silently with 0 VACUUM calls.
	for i := 0; i < 2; i++ {
		now = now.Add(6 * time.Minute)
		rn, rerr := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, rerr)
		assert.Empty(t, rn.ArtifactErrors, "too_large should only be reported once while unchanged")
		assert.Equal(t, 0, rn.SegmentsShipped)
		assert.Equal(t, int32(0), vacuumCalls.Load())
	}
}

func TestSnapshotTooLarge_PreservesCommittedFingerprintAndShipsWhenCapOpens(t *testing.T) {
	rel := ".gemini/antigravity-cli/conversations/conv-n-r1.db"
	bigRows := make([]string, 50)
	for i := range bigRows {
		bigRows[i] = fmt.Sprintf("row-%02d-%s", i, strings.Repeat("Z", 4096))
	}

	// Case 1: Run A ships gen 0, DB grows past cap and is marked too_large,
	// then Run B starts with ample cap (ResetForRun) and source unchanged -> gen 1 must ship.
	t.Run("new_run_with_larger_cap", func(t *testing.T) {
		home := t.TempDir()
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"initial-small-row"}, false)

		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 5, 0, 0, 0, time.UTC)
		sA, err := New(Config{
			HomeDir:          home,
			RunID:            "run-A",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: true,
			MaxRunBytes:      40_000,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)

		r0, err := sA.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		require.Equal(t, 1, r0.SegmentsShipped)
		st0, _, err := LoadState(home)
		require.NoError(t, err)
		gen0SHA := st0.Artifacts[rel].SnapshotSHA256
		gen0SrcSize := st0.Artifacts[rel].SnapshotSourceSize
		require.NotEmpty(t, gen0SHA)

		// Grow the DB past the remaining cap and advance clock past min interval.
		createTestSQLiteDB(t, dbPath, bigRows, false)
		now = now.Add(6 * time.Minute)
		rTooBig, err := sA.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		require.Contains(t, rTooBig.ArtifactErrors, rel)
		assert.ErrorIs(t, rTooBig.ArtifactErrors[rel], ErrSnapshotCapExceeded)

		stTooBig, _, err := LoadState(home)
		require.NoError(t, err)
		entry := stTooBig.Artifacts[rel]
		require.True(t, entry.SnapshotTooLarge)
		assert.Equal(t, gen0SrcSize, entry.SnapshotSourceSize, "too_large must not overwrite committed SnapshotSourceSize")
		assert.Equal(t, gen0SHA, entry.SnapshotSHA256)
		assert.Greater(t, entry.SnapshotTooLargeSourceSize, gen0SrcSize)

		// Start Run B with ample cap, ResetForRun("run-B"), source untouched.
		sB, err := New(Config{
			HomeDir:          home,
			RunID:            "run-B",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: true,
			MaxRunBytes:      1 << 30,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		require.NoError(t, sB.ResetForRun(context.Background(), "run-B"))

		rB, err := sB.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Empty(t, rB.ArtifactErrors)
		assert.GreaterOrEqual(t, rB.SegmentsShipped, 1, "gen 1 must ship in Run B without touching the source")

		stB, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, 1, stB.Artifacts[rel].Generation)
		assert.NotEqual(t, gen0SHA, stB.Artifacts[rel].SnapshotSHA256)
		assert.False(t, stB.Artifacts[rel].SnapshotTooLarge)
	})

	// Case 2: Within the same run, cap headroom frees up while source is unchanged -> gen 1 must ship.
	t.Run("cap_freed_in_same_run", func(t *testing.T) {
		home := t.TempDir()
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"initial-small-row"}, false)

		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 5, 30, 0, 0, time.UTC)
		sSmall, err := New(Config{
			HomeDir:          home,
			RunID:            "run-C",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: true,
			MaxRunBytes:      40_000,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)

		r0, err := sSmall.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		require.Equal(t, 1, r0.SegmentsShipped)
		st0, _, err := LoadState(home)
		require.NoError(t, err)
		gen0SHA := st0.Artifacts[rel].SnapshotSHA256

		createTestSQLiteDB(t, dbPath, bigRows, false)
		now = now.Add(6 * time.Minute)
		rTooBig, err := sSmall.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.ErrorIs(t, rTooBig.ArtifactErrors[rel], ErrSnapshotCapExceeded)

		// Same run_id, cap headroom opens up, source untouched.
		now = now.Add(6 * time.Minute)
		sAmple, err := New(Config{
			HomeDir:          home,
			RunID:            "run-C",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: true,
			MaxRunBytes:      1 << 30,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		rFreed, err := sAmple.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, rFreed.ArtifactErrors)
		assert.GreaterOrEqual(t, rFreed.SegmentsShipped, 1, "gen 1 must ship once cap headroom frees up in the same run")

		stFreed, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, 1, stFreed.Artifacts[rel].Generation)
		assert.NotEqual(t, gen0SHA, stFreed.Artifacts[rel].SnapshotSHA256)
		assert.False(t, stFreed.Artifacts[rel].SnapshotTooLarge)
	})
}

func TestDiscover_PathPatternPrunesSubtreeDescent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root ReadDir")
	}
	home := t.TempDir()
	ocRoot := filepath.Join(home, ".local/share/opencode")
	require.NoError(t, os.MkdirAll(filepath.Join(ocRoot, "storage", "deep"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ocRoot, "snapshot", "objects"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ocRoot, "opencode.db"), []byte("db"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(ocRoot, "storage", "deep", "opencode.db"), []byte("ignored"), 0o600))

	// Make storage/ and snapshot/ unreadable; if Discover descended into them,
	// it would record RefusedPaths errors. With PathPattern pruning, it skips them cleanly.
	require.NoError(t, os.Chmod(filepath.Join(ocRoot, "storage"), 0o000))
	require.NoError(t, os.Chmod(filepath.Join(ocRoot, "snapshot"), 0o000))
	t.Cleanup(func() {
		_ = os.Chmod(filepath.Join(ocRoot, "storage"), 0o755)
		_ = os.Chmod(filepath.Join(ocRoot, "snapshot"), 0o755)
	})

	spec, ok := HarnessSpecFor("opencode")
	require.True(t, ok)
	res, err := Discover(home, spec)
	require.NoError(t, err)
	assert.Empty(t, res.Refused, "pruned storage/ and snapshot/ subtrees must not be read or refused")
	require.Len(t, res.Artifacts, 1)
	assert.Equal(t, ".local/share/opencode/opencode.db", res.Artifacts[0].NativeRelativePath)
}

func TestSnapshotS3a_PreBaselineGapNeverShipsAndPostBaselineShips(t *testing.T) {
	// 1. OpenCode DB existing at baseline -> never shipped, gap recorded,
	//    still never shipped even after modification.
	t.Run("opencode_pre_baseline_gapped_even_after_change", func(t *testing.T) {
		home := t.TempDir()
		rel := ".local/share/opencode/opencode.db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"pre-baseline-secret-session"}, false)

		var vacuumCalls atomic.Int32
		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-s3a-oc",
			Harness:          "opencode",
			BackfillExisting: false,
			Uploader:         up,
			SnapshotProducer: func(ctx context.Context, srcPath, dstPath string) error {
				vacuumCalls.Add(1)
				return VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath)
			},
			Now: func() time.Time { return now },
		})
		require.NoError(t, err)

		// Baseline sees the pre-existing DB and records SnapshotGap="pre_baseline_content".
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		st0, _, err := LoadState(home)
		require.NoError(t, err)
		require.Contains(t, st0.Artifacts, rel)
		assert.Equal(t, SnapshotGapPreBaselineContent, st0.Artifacts[rel].SnapshotGap)
		require.NotNil(t, st0.Artifacts[rel].SnapshotGapRecordedAt)

		// Round 1: unchanged -> never shipped, GapArtifacts == 1, logged once for run.
		r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Equal(t, 0, r1.SegmentsShipped)
		assert.Equal(t, 1, r1.GapArtifacts)
		assert.Empty(t, r1.ArtifactErrors)
		assert.Equal(t, int32(0), vacuumCalls.Load())

		st1, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, "run-s3a-oc", st1.Artifacts[rel].SnapshotGapLoggedRunID)

		// Modify the pre-existing DB after baseline and advance clock past min interval:
		// must STILL never ship (pre-baseline rows are inseparable).
		createTestSQLiteDB(t, dbPath, []string{"pre-baseline-secret-session", "post-baseline-session"}, false)
		now = now.Add(10 * time.Minute)
		r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, r2.SegmentsShipped)
		assert.Equal(t, 1, r2.GapArtifacts)
		assert.Empty(t, r2.ArtifactErrors)
		assert.Equal(t, int32(0), vacuumCalls.Load())
		assert.Empty(t, up.segments)
	})

	// 2. Antigravity: pre-existing conversation DB is gapped, while a new
	//    conversation DB created after baseline ships normally.
	t.Run("antigravity_new_conversation_post_baseline_ships", func(t *testing.T) {
		home := t.TempDir()
		oldRel := ".gemini/antigravity-cli/conversations/old-conv.db"
		newRel := ".gemini/antigravity-cli/conversations/new-conv.db"
		createTestSQLiteDB(t, filepath.Join(home, filepath.FromSlash(oldRel)), []string{"old-history"}, false)

		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 7, 15, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-s3a-agy",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: false,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		// Create a new conversation DB after baseline and also mutate the old one.
		createTestSQLiteDB(t, filepath.Join(home, filepath.FromSlash(oldRel)), []string{"old-history", "mutated"}, false)
		createTestSQLiteDB(t, filepath.Join(home, filepath.FromSlash(newRel)), []string{"new-post-baseline-turn"}, false)
		now = now.Add(10 * time.Minute)

		r, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Equal(t, 1, r.GapArtifacts)
		assert.GreaterOrEqual(t, r.SegmentsShipped, 1)
		for _, seg := range up.segments {
			assert.Equal(t, newRel, seg.NativeRelativePath, "pre-baseline DB must never be shipped")
		}

		st, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, SnapshotGapPreBaselineContent, st.Artifacts[oldRel].SnapshotGap)
		assert.Empty(t, st.Artifacts[newRel].SnapshotGap)
		assert.NotEmpty(t, st.Artifacts[newRel].SnapshotSHA256)
	})

	// 3. Export marker existing at baseline -> gapped, export runner never invoked.
	t.Run("export_marker_pre_baseline_gapped", func(t *testing.T) {
		home := t.TempDir()
		markerRel := ".fake-export/state.marker"
		markerPath := filepath.Join(home, filepath.FromSlash(markerRel))
		require.NoError(t, os.MkdirAll(filepath.Dir(markerPath), 0o755))
		require.NoError(t, os.WriteFile(markerPath, []byte("pre-baseline"), 0o600))

		spec := &HarnessSpec{
			Name: "fake-export",
			Rules: []ArtifactRule{{
				Root:          ".fake-export",
				Suffix:        ".marker",
				Kind:          ArtifactKindExport,
				ExportCommand: []string{"/bin/true", "{out}"},
			}},
		}
		var exportCalls atomic.Int32
		now := time.Date(2026, 11, 29, 7, 30, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-s3a-exp",
			Spec:             spec,
			BackfillExisting: false,
			Uploader:         newRecordingUploader(nil),
			ExportRunner: func(_ context.Context, _ []string, _ string, _ int64) error {
				exportCalls.Add(1)
				return nil
			},
			Now: func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		// Mutate marker after baseline; export must still never run.
		require.NoError(t, os.WriteFile(markerPath, []byte("post-baseline-change"), 0o600))
		now = now.Add(10 * time.Minute)
		r, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, r.SegmentsShipped)
		assert.Equal(t, 1, r.GapArtifacts)
		assert.Equal(t, int32(0), exportCalls.Load())
	})
}

func TestSnapshotResume_AbandonsCompromisedTmpFile(t *testing.T) {
	rel := ".gemini/antigravity-cli/conversations/conv-resume-guard.db"
	secretBytes := []byte("ROOT_SECRET_CONTENT_MUST_NEVER_SHIP")
	secretSum := sha256.Sum256(secretBytes)
	secretSHA := hex.EncodeToString(secretSum[:])

	for _, mode := range []string{"symlink", "hardlink", "wrong_owner"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			realRoot := os.Geteuid() == 0
			const homeUID, homeGID = 65534, 65534
			tmpName := "snap-inprog.db"

			if realRoot {
				require.NoError(t, os.Chmod(home, 0o755))
				require.NoError(t, os.Chown(home, homeUID, homeGID))
			} else {
				origEUID, origStat, origFchown := geteuidFn, statOwnerFn, fchownFD
				t.Cleanup(func() { geteuidFn, statOwnerFn, fchownFD = origEUID, origStat, origFchown })
				geteuidFn = func() int { return 0 }
				fchownFD = func(_ int, _, _ int, _ string) error { return nil }
				statOwnerFn = func(p string, _ *unix.Stat_t) (uint32, uint32) {
					if mode == "wrong_owner" && filepath.Base(p) == tmpName {
						return 0, 0
					}
					return homeUID, homeGID
				}
			}

			dbPath := filepath.Join(home, filepath.FromSlash(rel))
			createTestSQLiteDB(t, dbPath, []string{"legit-db-row"}, false)
			if realRoot {
				for _, p := range []string{
					filepath.Join(home, ".gemini"),
					filepath.Join(home, ".gemini/antigravity-cli"),
					filepath.Join(home, ".gemini/antigravity-cli/conversations"),
					dbPath,
				} {
					require.NoError(t, os.Chown(p, homeUID, homeGID))
				}
			}

			tmpDir, err := ensureTmpDir(home)
			require.NoError(t, err)

			// Seed state with an in-progress snapshot generation whose expected
			// size+SHA matches secretBytes, so if Step A's openTmpFileNoFollow
			// guard were missing, it would happily ship secretBytes!
			now := time.Date(2026, 11, 29, 7, 45, 0, 0, time.UTC)
			st := &State{
				Version:          StateVersion,
				Harness:          "antigravity",
				Baselined:        true,
				BackfillExisting: true,
				Artifacts: map[string]*ArtifactState{
					rel: {
						NativeRelativePath: rel,
						ArtifactKind:       ArtifactKindSnapshot,
						Generation:         0,
						SnapshotInProgress: &InProgressSnapshot{
							TempName:       tmpName,
							ArtifactSize:   int64(len(secretBytes)),
							ArtifactSHA256: secretSHA,
							SnapshotMethod: SnapshotMethodVacuumInto,
						},
					},
				},
			}
			require.NoError(t, SaveState(home, st))

			// Place the compromised temp file at tmpName.
			tmpPath := filepath.Join(tmpDir, tmpName)
			switch mode {
			case "symlink":
				target := filepath.Join(t.TempDir(), "root-secret")
				require.NoError(t, os.WriteFile(target, secretBytes, 0o600))
				require.NoError(t, os.Symlink(target, tmpPath))
			case "hardlink":
				target := filepath.Join(home, "hl-secret")
				require.NoError(t, os.WriteFile(target, secretBytes, 0o600))
				if realRoot {
					require.NoError(t, os.Chown(target, homeUID, homeGID))
				}
				require.NoError(t, os.Link(target, tmpPath))
			case "wrong_owner":
				require.NoError(t, os.WriteFile(tmpPath, secretBytes, 0o600))
				if realRoot {
					require.NoError(t, os.Chown(tmpPath, 0, 0))
				}
			}

			up := newRecordingUploader(nil)
			s, err := New(Config{
				HomeDir:          home,
				RunID:            "run-resume-guard",
				Spec:             genericSnapshotSpec(),
				BackfillExisting: true,
				Uploader:         up,
				SnapshotProducer: func(ctx context.Context, srcPath, dstPath string) error {
					if err := VacuumSQLiteSnapshotInCurrentProcess(ctx, srcPath, dstPath); err != nil {
						return err
					}
					if realRoot {
						return os.Chown(dstPath, homeUID, homeGID)
					}
					return nil
				},
				Now: func() time.Time { return now },
			})
			require.NoError(t, err)

			r, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
			require.NoError(t, err)
			assert.Equal(t, 1, r.GenerationBumps, "compromised in-progress temp file must be abandoned")
			for _, seg := range up.segments {
				assert.Equal(t, 1, seg.Generation, "generation 0 must be abandoned; only fresh generation 1 may ship")
				assert.NotEqual(t, secretSHA, seg.ArtifactSHA256, "swapped secret must never be shipped")
			}
		})
	}
}

// TestAbsentBaselineArtifacts_MovedAsideAndRestoredNeverShipPreBaseline pins
// Pass 5 R1: because state entries are never pruned, a gapped pre-baseline
// opencode DB or a baselined claude JSONL moved aside for 3+ rounds and then
// restored with the same inode must never ship pre-baseline content.
func TestAbsentBaselineArtifacts_MovedAsideAndRestoredNeverShipPreBaseline(t *testing.T) {
	t.Run("opencode_gapped_db_moved_aside_and_restored", func(t *testing.T) {
		home := t.TempDir()
		rel := ".local/share/opencode/opencode.db"
		ocDir := filepath.Join(home, ".local/share/opencode")
		ocBak := filepath.Join(home, ".local/share/opencode.bak")
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"pre-baseline-secret-history"}, false)

		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-r1-oc",
			Harness:          "opencode",
			BackfillExisting: false,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		// Move opencode dir aside for 4 full-scan rounds.
		require.NoError(t, os.Rename(ocDir, ocBak))
		for i := 0; i < 4; i++ {
			now = now.Add(time.Minute)
			_, rerr := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
			require.NoError(t, rerr)
		}

		// Move back (same inode) and run a final session_end round.
		require.NoError(t, os.Rename(ocBak, ocDir))
		now = now.Add(10 * time.Minute)
		rFinal, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, rFinal.SegmentsShipped, "restored pre-baseline DB must never ship")
		assert.Equal(t, 1, rFinal.GapArtifacts)
		assert.Empty(t, up.segments)

		st, _, err := LoadState(home)
		require.NoError(t, err)
		require.Contains(t, st.Artifacts, rel)
		assert.Equal(t, SnapshotGapPreBaselineContent, st.Artifacts[rel].SnapshotGap)
	})

	t.Run("claude_jsonl_moved_aside_and_restored", func(t *testing.T) {
		home := t.TempDir()
		rel := ".claude/projects/p/s1.jsonl"
		projDir := filepath.Join(home, ".claude/projects/p")
		projBak := filepath.Join(home, "claude-proj-bak")
		jsonlPath := filepath.Join(home, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(projDir, 0o755))
		require.NoError(t, os.WriteFile(jsonlPath, []byte("{\"pre_baseline\":true}\n"), 0o600))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-r1-claude",
			Harness:          "claude",
			BackfillExisting: false,
			Uploader:         up,
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		// Move directory aside for 4 full-scan rounds.
		require.NoError(t, os.Rename(projDir, projBak))
		for i := 0; i < 4; i++ {
			_, rerr := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
			require.NoError(t, rerr)
		}

		// Restore with the same inode and run a final round -> nothing pre-baseline ships.
		require.NoError(t, os.Rename(projBak, projDir))
		rFinal, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, rFinal.SegmentsShipped, "restored pre-baseline JSONL must never ship from byte 0")
		assert.Empty(t, up.segments)
	})
}

// TestSnapshotS3a_RebaselineAndUpgradedEntryBackfillsGap pins Pass 5 O1:
// an entry with Baseline=true and empty SnapshotGap (created by Rebaseline or
// loaded from a pre-S3a state.json) must be backfilled with
// SnapshotGap="pre_baseline_content" and never ship on subsequent mutations.
func TestSnapshotS3a_RebaselineAndUpgradedEntryBackfillsGap(t *testing.T) {
	rel := ".gemini/antigravity-cli/conversations/conv-o1.db"

	t.Run("rebaseline_backfills_gap_on_present_db", func(t *testing.T) {
		home := t.TempDir()
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"during-refusal-window"}, false)

		up := newRecordingUploader(nil)
		now := time.Date(2026, 11, 29, 8, 10, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-o1-rebaseline",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: false,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Rebaseline(context.Background(), "capture_accepted")
		require.NoError(t, err)

		// Mutate the DB after rebaseline; S3a gap backfill must prevent shipping.
		createTestSQLiteDB(t, dbPath, []string{"during-refusal-window", "post-rebaseline"}, false)
		now = now.Add(10 * time.Minute)
		r, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, r.SegmentsShipped)
		assert.Equal(t, 1, r.GapArtifacts)
		assert.Empty(t, up.segments)

		st, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, SnapshotGapPreBaselineContent, st.Artifacts[rel].SnapshotGap)
		assert.NotNil(t, st.Artifacts[rel].SnapshotGapRecordedAt)
	})

	t.Run("upgraded_pre_s3a_baseline_entry_backfills_gap", func(t *testing.T) {
		home := t.TempDir()
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createTestSQLiteDB(t, dbPath, []string{"pre-s3a-row", "mutated-row"}, false)

		// Seed a pre-S3a state.json where Baseline=true but SnapshotGap is empty.
		st0 := &State{
			Version:          StateVersion,
			Harness:          "antigravity",
			Baselined:        true,
			BackfillExisting: false,
			Artifacts: map[string]*ArtifactState{
				rel: {
					NativeRelativePath: rel,
					ArtifactKind:       ArtifactKindSnapshot,
					Baseline:           true,
					BaselineSet:        true,
					SnapshotSourceSize: 1, // stale fingerprint so change detection would otherwise trigger
				},
			},
		}
		require.NoError(t, SaveState(home, st0))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-o1-upgrade",
			Spec:             genericSnapshotSpec(),
			BackfillExisting: false,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)

		r, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonSessionEnd, Final: true})
		require.NoError(t, err)
		assert.Equal(t, 0, r.SegmentsShipped)
		assert.Equal(t, 1, r.GapArtifacts)
		assert.Empty(t, up.segments)

		st, _, err := LoadState(home)
		require.NoError(t, err)
		assert.Equal(t, SnapshotGapPreBaselineContent, st.Artifacts[rel].SnapshotGap)
		assert.NotNil(t, st.Artifacts[rel].SnapshotGapRecordedAt)
	})
}

// TestSnapshotSourceDeletedMidGeneration_ReleasesTmpAndInProgressState pins
// Pass 5 O2: when a snapshot's source DB is deleted mid-generation, the next
// full scan abandons the generation, deletes the temp file, clears
// SnapshotInProgress, and frees its temp-cap accounting.
func TestSnapshotSourceDeletedMidGeneration_ReleasesTmpAndInProgressState(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-del-midgen.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	var rows []string
	for i := 0; i < 40; i++ {
		rows = append(rows, strings.Repeat("midgen-delete-payload-", 20))
	}
	createTestSQLiteDB(t, dbPath, rows, false)

	up := newRecordingUploader(nil)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-o2-del",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		MaxSegmentBytes:  4096,
		MaxRoundBytes:    4096, // commit chunk 0, leaving SnapshotInProgress != nil
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)

	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r1.SegmentsShipped)

	st1, _, err := LoadState(home)
	require.NoError(t, err)
	require.NotNil(t, st1.Artifacts[rel].SnapshotInProgress)
	require.Greater(t, inProgressTempBytes(st1), int64(0))

	// Delete the source DB mid-generation and run another full-scan round.
	require.NoError(t, os.Remove(dbPath))
	r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 1, r2.GenerationBumps)

	st2, _, err := LoadState(home)
	require.NoError(t, err)
	require.Contains(t, st2.Artifacts, rel)
	assert.Nil(t, st2.Artifacts[rel].SnapshotInProgress)
	assert.Equal(t, int64(0), inProgressTempBytes(st2))
	assert.Equal(t, 1, st2.Artifacts[rel].Generation)

	entries, err := os.ReadDir(TmpDir(home))
	require.NoError(t, err)
	assert.Empty(t, entries, "temp file must be deleted when source is removed mid-generation")
}

// TestSnapshotGap_ReleasesInProgressTempFile pins Pass 6 O1: if an entry with
// an in-progress snapshot generation later records a SnapshotGap (for example
// after markRebaselineSkipped followed by deferred baseline completion), its
// temp file and SnapshotInProgress state are released so temp-cap accounting
// returns to 0.
func TestSnapshotGap_ReleasesInProgressTempFile(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/conv-gap-inprog.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	var rows []string
	for i := 0; i < 40; i++ {
		rows = append(rows, strings.Repeat("gap-inprog-payload-", 20))
	}
	createTestSQLiteDB(t, dbPath, rows, false)

	up := newRecordingUploader(nil)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-o1-gap-inprog",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		MaxSegmentBytes:  4096,
		MaxRoundBytes:    4096, // commit chunk 0, leaving SnapshotInProgress != nil
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)

	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r1.SegmentsShipped)

	st1, _, err := LoadState(home)
	require.NoError(t, err)
	require.NotNil(t, st1.Artifacts[rel].SnapshotInProgress)
	require.Greater(t, inProgressTempBytes(st1), int64(0))

	// Simulate markRebaselineSkipped leaving SnapshotInProgress intact with
	// NeedsBaseline=true and Baseline=true (and BackfillExisting=false).
	st1.BackfillExisting = false
	var skipped []RefusedPath
	markRebaselineSkipped(st1, DiscoveredArtifact{
		NativeRelativePath: rel,
		Kind:               ArtifactKindSnapshot,
	}, st1.Artifacts[rel], errors.New("transient stat failure"), time.Now().UTC(), &skipped)
	require.NoError(t, SaveState(home, st1))

	// Next round completes deferred baseline, records SnapshotGap, and releases
	// the temp file and SnapshotInProgress state.
	sNoBackfill, err := New(Config{
		HomeDir:          home,
		RunID:            "run-o1-gap-inprog",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: false,
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)
	r2, err := sNoBackfill.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 0, r2.SegmentsShipped)
	assert.Equal(t, 1, r2.GapArtifacts)

	st2, _, err := LoadState(home)
	require.NoError(t, err)
	assert.Equal(t, SnapshotGapPreBaselineContent, st2.Artifacts[rel].SnapshotGap)
	assert.Nil(t, st2.Artifacts[rel].SnapshotInProgress, "gapped entry must release SnapshotInProgress")
	assert.Equal(t, int64(0), inProgressTempBytes(st2), "gapped entry must release temp-cap accounting")

	entries, err := os.ReadDir(TmpDir(home))
	require.NoError(t, err)
	assert.Empty(t, entries, "gapped entry's temp file must be removed from tmp/")
}

func TestSnapshotResume_HashCacheHitMissAndEviction(t *testing.T) {
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/cache.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	var rows []string
	for i := 0; i < 60; i++ {
		rows = append(rows, strings.Repeat("hash-cache-payload-", 20))
	}
	createTestSQLiteDB(t, dbPath, rows, false)

	var hashCalls atomic.Int32
	origHash := hashFileSHA256Fn
	hashFileSHA256Fn = func(f *os.File) (string, int64, error) {
		hashCalls.Add(1)
		return origHash(f)
	}
	t.Cleanup(func() { hashFileSHA256Fn = origHash })

	up := newRecordingUploader(nil)
	cfg := Config{
		HomeDir:          home,
		RunID:            "run-hash-cache",
		Spec:             genericSnapshotSpec(),
		BackfillExisting: true,
		MaxSegmentBytes:  4096,
		MaxRoundBytes:    4096, // 1 chunk per round so multiple resume rounds occur
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	}
	s, err := New(cfg)
	require.NoError(t, err)

	// Round 1: produces snapshot (hashes once) and ships chunk 0.
	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r1.SegmentsShipped)
	assert.Equal(t, int32(1), hashCalls.Load(), "initial snapshot production must hash once")

	st1, _, err := LoadState(home)
	require.NoError(t, err)
	require.NotNil(t, st1.Artifacts[rel].SnapshotInProgress)
	tmpName := st1.Artifacts[rel].SnapshotInProgress.TempName

	// Round 2 (same Shipper): resumes via cache without re-hashing.
	r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r2.SegmentsShipped)
	assert.Equal(t, int32(1), hashCalls.Load(), "same-process resume must hit hash cache")

	// Round 3 (fresh Shipper simulating process restart): cache miss -> hashes once.
	sRestart, err := New(cfg)
	require.NoError(t, err)
	r3, err := sRestart.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r3.SegmentsShipped)
	assert.Equal(t, int32(2), hashCalls.Load(), "first resume after restart must verify hash once")

	// Round 4 (same restarted Shipper): cache hit -> no re-hash.
	r4, err := sRestart.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	require.Equal(t, 1, r4.SegmentsShipped)
	assert.Equal(t, int32(2), hashCalls.Load(), "subsequent resume after restart must hit hash cache")

	// Corrupt temp file in-place with same size and bumped mtime: cache must
	// miss, re-hash, detect mismatch, and abandon the generation.
	tmpPath := filepath.Join(TmpDir(home), tmpName)
	data, err := os.ReadFile(tmpPath)
	require.NoError(t, err)
	data[0] ^= 0xff
	require.NoError(t, os.WriteFile(tmpPath, data, 0o600))
	bumpedTime := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(tmpPath, bumpedTime, bumpedTime))

	// Allow remaining chunks to finish in one round after fresh snapshot.
	sRestart.cfg.MaxRoundBytes = 1024 * 1024
	r5, err := sRestart.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Equal(t, 1, r5.GenerationBumps, "corrupted temp file must miss cache and abandon generation")
	assert.GreaterOrEqual(t, hashCalls.Load(), int32(4), "must re-hash corrupted temp file and hash fresh snapshot")

	stFinal, _, err := LoadState(home)
	require.NoError(t, err)
	assert.Nil(t, stFinal.Artifacts[rel].SnapshotInProgress)

	sRestart.mu.RLock()
	cacheLen := len(sRestart.snapshotHashCache)
	sRestart.mu.RUnlock()
	assert.Equal(t, 0, cacheLen, "completed snapshot must evict its hash cache entry")
}

func TestSnapshotAllowlistCopy_LifecycleDedupeAndResume(t *testing.T) {
	home := t.TempDir()
	rel := ".local/share/opencode/opencode.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	const (
		credCanary1 = "CANARY_OC2_INITIAL_TOKEN_1111"
		credCanary2 = "CANARY_OC2_REFRESHED_TOKEN_2222"
		credCanary3 = "CANARY_OC2_RESUMED_TOKEN_3333"
	)

	up := newRecordingUploader(nil)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	newShipper := func(runID string) *Shipper {
		s, err := New(Config{
			HomeDir:          home,
			RunID:            runID,
			Harness:          "opencode",
			MaxSegmentBytes:  4096,
			MaxRoundBytes:    1 << 20,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		return s
	}

	s := newShipper("run-oc2-1")
	_, err := s.Baseline(context.Background())
	require.NoError(t, err)

	// 1. DB initially contains ONLY credential (zero allowlisted tables):
	//    RunRound succeeds cleanly with 0 segments shipped, 0 ArtifactErrors,
	//    and records the source stat fingerprint.
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		PRAGMA journal_mode = WAL;
		CREATE TABLE credential (provider TEXT PRIMARY KEY, token TEXT);
		INSERT INTO credential VALUES ('anthropic', '` + credCanary1 + `');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	r0, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, r0.ArtifactErrors)
	assert.Equal(t, 0, r0.SegmentsShipped)
	assert.Equal(t, 0, r0.GenerationBumps)
	assert.Empty(t, up.segments)

	// 2. Write allowlisted tables (project, session_v2, session_message, session_part).
	//    Advance clock past SnapshotMinInterval and ship generation 0.
	now = now.Add(10 * time.Minute)
	db, err = sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE project (id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT, title TEXT);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, seq INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, session_id TEXT, type TEXT, data TEXT, PRIMARY KEY (message_id, ordinal));
		INSERT INTO project VALUES ('p1', 'scion');
		INSERT INTO session_v2 VALUES ('s1', 'p1', 'initial');
		INSERT INTO session_message VALUES ('m1', 's1', 1, '{"tokens":10}');
		INSERT INTO session_part VALUES ('m1', 0, 's1', 'text', '{"text":"hello"}');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	r1, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, r1.ArtifactErrors)
	require.GreaterOrEqual(t, r1.SegmentsShipped, 1)
	assert.Equal(t, 0, r1.GenerationBumps)

	gen0Bytes := reassembleSnapshotGen(t, up.segments, 0)
	for _, seg := range up.segments {
		assert.Equal(t, ArtifactKindSnapshot, seg.ArtifactKind)
		assert.Equal(t, SnapshotMethodAllowlistCopy, seg.SnapshotMethod)
	}
	assert.False(t, bytes.Contains(gen0Bytes, []byte(credCanary1)), "gen 0 must not contain credential canary")
	assertSQLiteContainsSession(t, gen0Bytes, "s1", "initial", 1)

	// 3. Credential-only mutation (OAuth token refresh): changes mtime/WAL,
	//    triggers re-snapshot, produces byte-identical stripped DB, and dedupes
	//    via SHA-256 without bumping generation or shipping new segments.
	now = now.Add(10 * time.Minute)
	db, err = sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE credential SET token = '` + credCanary2 + `' WHERE provider = 'anthropic';`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	prevSegCount := len(up.segments)
	r2, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, r2.ArtifactErrors)
	assert.Equal(t, 0, r2.SegmentsShipped, "credential-only write must SHA-256 dedupe without shipping")
	assert.Equal(t, 0, r2.GenerationBumps, "credential-only write must not bump generation")
	assert.Len(t, up.segments, prevSegCount)

	// 4. Resume / re-capture across a new Shipper instance (new RunID) + ResumeCatchup:
	//    further session + credential writes ship generation 1 with zero credential bytes.
	now = now.Add(10 * time.Minute)
	db, err = sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	_, err = db.Exec(`
		INSERT INTO session_v2 VALUES ('s2', 'p1', 'after-resume');
		INSERT INTO credential VALUES ('openai', '` + credCanary3 + `');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	sResumed := newShipper("run-oc2-2")
	r3, err := sResumed.ResumeCatchup(context.Background())
	require.NoError(t, err)
	assert.Empty(t, r3.ArtifactErrors)
	require.GreaterOrEqual(t, r3.SegmentsShipped, 1)
	assert.Equal(t, 1, r3.GenerationBumps)

	gen1Bytes := reassembleSnapshotGen(t, up.segments, 1)
	for _, canary := range []string{credCanary1, credCanary2, credCanary3} {
		assert.False(t, bytes.Contains(gen1Bytes, []byte(canary)),
			"gen 1 after resume must not contain credential canary %q", canary)
	}
	assertSQLiteContainsSession(t, gen1Bytes, "s2", "after-resume", 2)
}

func reassembleSnapshotGen(t *testing.T, segs []Segment, gen int) []byte {
	t.Helper()
	var buf bytes.Buffer
	var count int
	for _, seg := range segs {
		if seg.Generation != gen {
			continue
		}
		count++
		gz, err := gzip.NewReader(bytes.NewReader(seg.Compressed))
		require.NoError(t, err)
		raw, err := io.ReadAll(gz)
		require.NoError(t, gz.Close())
		require.NoError(t, err)
		buf.Write(raw)
	}
	require.Greater(t, count, 0, "expected at least one segment for generation %d", gen)
	return buf.Bytes()
}

func assertSQLiteContainsSession(t *testing.T, dbBytes []byte, wantID, wantTitle string, wantCount int) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "reassembled.db")
	require.NoError(t, os.WriteFile(p, dbBytes, 0o600))
	db, err := sql.Open("sqlite", p)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	var credTbl int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'credential'`).Scan(&credTbl))
	assert.Equal(t, 0, credTbl, "credential table must not exist in reassembled DB")

	var cnt int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM session_v2`).Scan(&cnt))
	assert.Equal(t, wantCount, cnt)

	var title string
	require.NoError(t, db.QueryRow(`SELECT title FROM session_v2 WHERE id = ?`, wantID).Scan(&title))
	assert.Equal(t, wantTitle, title)
}

func TestOpencodeSnapshot_AllowlistExcludesExtraFileAndExtraTables(t *testing.T) {
	home := t.TempDir()
	opencodeDir := filepath.Join(home, ".local/share/opencode")
	require.NoError(t, os.MkdirAll(opencodeDir, 0o755))

	up := newRecordingUploader(nil)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-oc-allowlist",
		Harness:          "opencode",
		MaxSegmentBytes:  64 * 1024,
		MaxRoundBytes:    1 << 20,
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
		Now:              func() time.Time { return now },
	})
	require.NoError(t, err)
	_, err = s.Baseline(context.Background())
	require.NoError(t, err)

	// Create the allowlisted opencode.db with the 3 converter-read tables plus
	// two non-allowlisted tables (project and an unexpected extra table).
	const (
		projectSentinel = "SENTINEL_UNLISTED_PROJECT_ROW_11547"
		extraSentinel   = "SENTINEL_UNLISTED_EXTRA_TABLE_ROW_11547"
	)
	mainDB := filepath.Join(opencodeDir, "opencode.db")
	db, err := sql.Open("sqlite", mainDB)
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE project (id TEXT PRIMARY KEY, name TEXT);
		CREATE TABLE extra_unlisted (id TEXT PRIMARY KEY, payload TEXT);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT, title TEXT);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT, seq INTEGER, data TEXT);
		CREATE TABLE session_part (message_id TEXT, ordinal INTEGER, session_id TEXT, type TEXT, data TEXT, PRIMARY KEY (message_id, ordinal));
		INSERT INTO project VALUES ('p1', '` + projectSentinel + `');
		INSERT INTO extra_unlisted VALUES ('e1', '` + extraSentinel + `');
		INSERT INTO session_v2 VALUES ('s1', 'p1', 'allowlisted-session');
		INSERT INTO session_message VALUES ('m1', 's1', 1, '{"tokens":42}');
		INSERT INTO session_part VALUES ('m1', 0, 's1', 'text', '{"text":"kept"}');
	`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	// Also create a non-allowlisted sibling DB matching the old opencode*.db glob.
	extraDB := filepath.Join(opencodeDir, "opencode-extra.db")
	edb, err := sql.Open("sqlite", extraDB)
	require.NoError(t, err)
	_, err = edb.Exec(`
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, title TEXT);
		INSERT INTO session_v2 VALUES ('s-extra', 'must-not-ship');
	`)
	require.NoError(t, err)
	require.NoError(t, edb.Close())

	res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, res.ArtifactErrors)
	require.GreaterOrEqual(t, res.SegmentsShipped, 1)

	for _, seg := range up.segments {
		assert.Equal(t, ".local/share/opencode/opencode.db", seg.NativeRelativePath,
			"non-allowlisted DB file must not be shipped")
		assert.Equal(t, SnapshotMethodAllowlistCopy, seg.SnapshotMethod)
	}

	snapBytes := reassembleSnapshotGen(t, up.segments, 0)
	assert.False(t, bytes.Contains(snapBytes, []byte(projectSentinel)), "project table data must not be shipped")
	assert.False(t, bytes.Contains(snapBytes, []byte(extraSentinel)), "extra_unlisted table data must not be shipped")

	snapPath := filepath.Join(t.TempDir(), "shipped.db")
	require.NoError(t, os.WriteFile(snapPath, snapBytes, 0o600))
	outDB, err := sql.Open("sqlite", snapPath)
	require.NoError(t, err)
	defer func() { _ = outDB.Close() }()

	rows, err := outDB.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name ASC`)
	require.NoError(t, err)
	var gotTables []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		gotTables = append(gotTables, name)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, []string{"session_message", "session_part", "session_v2"}, gotTables)

	var partData string
	require.NoError(t, outDB.QueryRow(`SELECT data FROM session_part WHERE message_id = 'm1'`).Scan(&partData))
	assert.Equal(t, `{"text":"kept"}`, partData)
}

func createPinnedAntigravityTestDB(t *testing.T, dbPath string, walMode bool) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	db, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	if walMode {
		_, err = db.Exec(`PRAGMA journal_mode=WAL;`)
		require.NoError(t, err)
	}
	_, err = db.Exec(`
		CREATE TABLE battle_mode_infos (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE executor_metadata (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB, size INTEGER NOT NULL DEFAULT 0);
		CREATE TABLE parent_references (idx INTEGER PRIMARY KEY, data BLOB);
		CREATE TABLE steps (
			idx INTEGER PRIMARY KEY,
			step_type INTEGER NOT NULL DEFAULT 0,
			status INTEGER NOT NULL DEFAULT 0,
			has_subtrajectory NUMERIC NOT NULL DEFAULT false,
			metadata BLOB,
			error_details BLOB,
			permissions BLOB,
			task_details BLOB,
			render_info BLOB,
			step_payload BLOB,
			step_format INTEGER NOT NULL DEFAULT 0
		);
		CREATE TABLE trajectory_meta (
			trajectory_id TEXT PRIMARY KEY,
			cascade_id TEXT,
			trajectory_type INTEGER,
			source INTEGER
		);
		CREATE TABLE trajectory_metadata_blob (
			id TEXT PRIMARY KEY DEFAULT "main",
			data BLOB
		);
		INSERT INTO trajectory_meta(trajectory_id, cascade_id, trajectory_type, source) VALUES ('traj-1', 'casc-1', 1, 1);
		INSERT INTO steps(idx, step_type, status, has_subtrajectory, metadata, step_format) VALUES (0, 15, 1, 0, X'0102', 1);
	`)
	require.NoError(t, err)
}

func captureSlogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	origSlog := slog.Default()
	origLogWriter := log.Default().Writer()
	origLogFlags := log.Default().Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(origSlog)
		log.Default().SetOutput(origLogWriter)
		log.Default().SetFlags(origLogFlags)
	})
	return &buf
}

func TestAntigravityFilenameAllowlist(t *testing.T) {
	spec, ok := HarnessSpecFor("antigravity")
	require.True(t, ok)

	valid := []string{
		".gemini/antigravity-cli/conversations/8b810649-6799-4a39-80eb-136c0a95b575.db",
		".gemini/antigravity-cli/conversations/c7056d3a-2c69-451f-8fb8-3403aeccac62.db",
		".gemini/antigravity-cli/conversations/00000000-0000-0000-0000-000000000000.db",
	}
	for _, rel := range valid {
		kind, err := ValidateNativeRelativePath(rel, spec)
		require.NoError(t, err, "expected valid path %s", rel)
		assert.Equal(t, ArtifactKindSnapshot, kind)
	}

	invalid := []string{
		".gemini/antigravity-cli/conversations/auth.db",
		".gemini/antigravity-cli/conversations/tokens.db",
		".gemini/antigravity-cli/conversations/state.db",
		".gemini/antigravity-cli/conversations/cache.db",
		".gemini/antigravity-cli/conversations/conv-1.db",
		".gemini/antigravity-cli/conversations/8B810649-6799-4A39-80EB-136C0A95B575.db",
		".gemini/antigravity-cli/conversations/sub/8b810649-6799-4a39-80eb-136c0a95b575.db",
		".gemini/antigravity-cli/conversations/8b810649-6799-4a39-80eb-136c0a95b575.db-wal",
		".gemini/antigravity-cli/conversations/8b810649-6799-4a39-80eb-136c0a95b575.db-shm",
		".gemini/antigravity-cli/conversations/8b810649-6799-4a39-80eb-136c0a95b575-extra.db",
	}
	for _, rel := range invalid {
		_, err := ValidateNativeRelativePath(rel, spec)
		assert.Error(t, err, "expected path %s to be rejected", rel)
	}
}

func TestAntigravitySnapshot_RuntimeSchemaCheck(t *testing.T) {
	const (
		validUUID   = "8b810649-6799-4a39-80eb-136c0a95b575"
		siblingUUID = "c7056d3a-2c69-451f-8fb8-3403aeccac62"
	)

	t.Run("matching_schema_with_wal_snapshotted", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		now := time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-ok",
			Harness:          "antigravity",
			MaxSegmentBytes:  64 * 1024,
			MaxRoundBytes:    1 << 20,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, true)
		// Also create an unexpected top-level DB that must not be picked up.
		createTestSQLiteDB(t, filepath.Join(home, ".gemini/antigravity-cli/conversations/auth.db"), []string{"skip-me"}, false)

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(0), s.SchemaMismatchSkipped())
		require.GreaterOrEqual(t, res.SegmentsShipped, 1)
		assert.NotContains(t, logBuf.String(), "schema mismatch")

		for _, seg := range up.segments {
			assert.Equal(t, rel, seg.NativeRelativePath)
			assert.Equal(t, SnapshotMethodVacuumInto, seg.SnapshotMethod)
		}

		raw := decompressSegments(t, up.segments, 0)
		reassembled := filepath.Join(t.TempDir(), "reassembled.db")
		require.NoError(t, os.WriteFile(reassembled, raw, 0o600))
		require.NoError(t, ValidateSQLiteSchema(context.Background(), reassembled, PinnedAntigravitySQLiteSchema()))
		outDB, err := sql.Open("sqlite", reassembled)
		require.NoError(t, err)
		defer func() { _ = outDB.Close() }()
		var tid string
		require.NoError(t, outDB.QueryRow(`SELECT trajectory_id FROM trajectory_meta`).Scan(&tid))
		assert.Equal(t, "traj-1", tid)
	})

	t.Run("extra_table_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		badRel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		goodRel := ".gemini/antigravity-cli/conversations/" + siblingUUID + ".db"
		badPath := filepath.Join(home, filepath.FromSlash(badRel))
		goodPath := filepath.Join(home, filepath.FromSlash(goodRel))

		up := newRecordingUploader(nil)
		now := time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-extra-table",
			Harness:          "antigravity",
			MaxSegmentBytes:  64 * 1024,
			MaxRoundBytes:    1 << 20,
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
			Now:              func() time.Time { return now },
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, badPath, false)
		db, err := sql.Open("sqlite", badPath)
		require.NoError(t, err)
		_, err = db.Exec(`CREATE TABLE unexpected_extra (id INTEGER PRIMARY KEY, val TEXT);`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		createPinnedAntigravityTestDB(t, goodPath, false)

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "schema mismatch")
		assert.Contains(t, logBuf.String(), "unexpected_extra")

		// Sibling valid DB must still be snapshotted; bad DB must not be shipped.
		require.GreaterOrEqual(t, res.SegmentsShipped, 1)
		for _, seg := range up.segments {
			assert.Equal(t, goodRel, seg.NativeRelativePath, "mismatched DB must not be shipped")
		}

		// Parked as Rejected so broker harvest mode also skips it.
		st, exists, err := LoadState(home)
		require.NoError(t, err)
		require.True(t, exists)
		require.NotNil(t, st.Artifacts[badRel])
		assert.True(t, st.Artifacts[badRel].Rejected)
	})

	t.Run("missing_table_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-missing-table",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`DROP TABLE executor_metadata;`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "executor_metadata")
	})

	t.Run("extra_column_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-extra-col",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`ALTER TABLE steps ADD COLUMN extra_unpinned_col TEXT;`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "extra_unpinned_col")
	})

	t.Run("missing_column_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-missing-col",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`ALTER TABLE steps DROP COLUMN render_info;`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "render_info")
	})

	t.Run("unexpected_view_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-extra-view",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`CREATE VIEW extra_unpinned_view AS SELECT idx FROM steps;`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "extra_unpinned_view")
	})

	t.Run("unexpected_trigger_refused_with_warn_and_counter", func(t *testing.T) {
		logBuf := captureSlogOutput(t)
		home := t.TempDir()
		rel := ".gemini/antigravity-cli/conversations/" + validUUID + ".db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-agy-extra-trigger",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(context.Background())
		require.NoError(t, err)

		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`CREATE TRIGGER extra_unpinned_trigger AFTER INSERT ON steps BEGIN SELECT 1; END;`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		res, err := s.RunRound(context.Background(), RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
		assert.Contains(t, logBuf.String(), "level=WARN")
		assert.Contains(t, logBuf.String(), "extra_unpinned_trigger")
	})
}

func TestAntigravitySnapshot_PostVacuumTOCTOUCheck(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "8b810649-6799-4a39-80eb-136c0a95b575.db")
	dstPath := filepath.Join(dir, "snapshot.db")

	createPinnedAntigravityTestDB(t, srcPath, false)

	origHook := afterPreValidateSchemaHook
	t.Cleanup(func() { afterPreValidateSchemaHook = origHook })
	hookCalled := false
	afterPreValidateSchemaHook = func(_ context.Context, path string) error {
		hookCalled = true
		db, err := sql.Open("sqlite", path)
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()
		_, err = db.Exec(`CREATE TABLE toctou_injected (id INTEGER PRIMARY KEY, val TEXT);`)
		return err
	}

	err := VacuumSQLiteSnapshotInCurrentProcess(
		WithSnapshotSchemaProfile(ctx, SchemaProfileAntigravity),
		srcPath,
		dstPath,
	)
	require.True(t, hookCalled, "expected afterPreValidateSchemaHook to run")
	require.ErrorIs(t, err, ErrSnapshotSchemaMismatch)
	assert.Contains(t, err.Error(), "toctou_injected")

	_, statErr := os.Stat(dstPath)
	assert.True(t, os.IsNotExist(statErr), "expected mismatched snapshot dstPath to be removed, got stat err=%v", statErr)
}

func TestAntigravitySnapshot_ResumePathRefusesDriftedCopy(t *testing.T) {
	logBuf := captureSlogOutput(t)
	ctx := context.Background()
	home := t.TempDir()
	rel := ".gemini/antigravity-cli/conversations/8b810649-6799-4a39-80eb-136c0a95b575.db"
	dbPath := filepath.Join(home, filepath.FromSlash(rel))

	up := newRecordingUploader(nil)
	s, err := New(Config{
		HomeDir:          home,
		RunID:            "run-agy-resume-drift",
		Harness:          "antigravity",
		Uploader:         up,
		SnapshotProducer: testSnapshotProducer(),
	})
	require.NoError(t, err)
	_, err = s.Baseline(ctx)
	require.NoError(t, err)

	// Live DB matches the pinned schema, so only the resumed in-progress temp
	// copy is drifted (simulating a pre-existing SnapshotInProgress temp file
	// resumed/retried via Step A -> Step C).
	createPinnedAntigravityTestDB(t, dbPath, false)

	resolvedHome, err := filepath.EvalSymlinks(home)
	require.NoError(t, err)
	tmpDir, err := ensureTmpDir(resolvedHome)
	require.NoError(t, err)
	const tmpName = "snap-resumed-drifted.db"
	tmpPath := filepath.Join(tmpDir, tmpName)
	createPinnedAntigravityTestDB(t, tmpPath, false)
	driftedDB, err := sql.Open("sqlite", tmpPath)
	require.NoError(t, err)
	_, err = driftedDB.Exec(`CREATE TABLE resumed_drifted_table (id INTEGER PRIMARY KEY);`)
	require.NoError(t, err)
	require.NoError(t, driftedDB.Close())

	f, err := os.Open(tmpPath)
	require.NoError(t, err)
	tmpSHA, tmpSize, err := hashFileSHA256Fn(f)
	require.NoError(t, f.Close())
	require.NoError(t, err)

	st, ok, err := LoadState(home)
	require.NoError(t, err)
	require.True(t, ok)
	st.Artifacts[rel] = &ArtifactState{
		NativeRelativePath: rel,
		ArtifactKind:       ArtifactKindSnapshot,
		SnapshotInProgress: &InProgressSnapshot{
			TempName:       tmpName,
			ArtifactSize:   tmpSize,
			ArtifactSHA256: tmpSHA,
			SnapshotMethod: SnapshotMethodVacuumInto,
		},
	}
	require.NoError(t, SaveState(home, st))

	res, err := s.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic})
	require.NoError(t, err)
	assert.Empty(t, res.ArtifactErrors)
	assert.Equal(t, 0, res.SegmentsShipped)
	assert.Empty(t, up.segments)
	assert.Equal(t, 1, res.SchemaMismatchSkipped)
	assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
	assert.Contains(t, logBuf.String(), "level=WARN")
	assert.Contains(t, logBuf.String(), "resumed_drifted_table")

	_, statErr := os.Stat(tmpPath)
	assert.True(t, os.IsNotExist(statErr), "expected drifted resumed temp file to be removed")

	stAfter, ok, err := LoadState(home)
	require.NoError(t, err)
	require.True(t, ok)
	require.NotNil(t, stAfter.Artifacts[rel])
	assert.Nil(t, stAfter.Artifacts[rel].SnapshotInProgress)
	assert.True(t, stAfter.Artifacts[rel].Rejected)
}

func TestShipper_LimitReachedMergePreservesSchemaProfileAndAllowedTables(t *testing.T) {
	t.Run("antigravity_schema_profile_preserved", func(t *testing.T) {
		ctx := context.Background()
		home := t.TempDir()
		convDir := filepath.Join(home, ".gemini/antigravity-cli/conversations")
		require.NoError(t, os.MkdirAll(convDir, 0o755))

		// Create filler files sorting before zzz... so maxDiscoverEntries=2
		// triggers LimitReached before walking the tracked UUID DB.
		for _, name := range []string{"000-filler-a.txt", "000-filler-b.txt", "000-filler-c.txt"} {
			require.NoError(t, os.WriteFile(filepath.Join(convDir, name), []byte("x"), 0o600))
		}
		rel := ".gemini/antigravity-cli/conversations/ffffffff-ffff-ffff-ffff-ffffffffffff.db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		createPinnedAntigravityTestDB(t, dbPath, false)
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`CREATE TABLE merged_unexpected (id INTEGER PRIMARY KEY);`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-limit-agy",
			Harness:          "antigravity",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(ctx)
		require.NoError(t, err)

		// Pre-track the artifact in state.json (not baseline-gapped) so the
		// LimitReached merge path supplies it to RunRound.
		st, ok, err := LoadState(home)
		require.NoError(t, err)
		require.True(t, ok)
		st.Artifacts[rel] = &ArtifactState{
			NativeRelativePath: rel,
			ArtifactKind:       ArtifactKindSnapshot,
		}
		require.NoError(t, SaveState(home, st))

		origMax := maxDiscoverEntries
		t.Cleanup(func() { maxDiscoverEntries = origMax })
		maxDiscoverEntries = 2

		res, err := s.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		assert.Equal(t, 0, res.SegmentsShipped)
		assert.Empty(t, up.segments)
		assert.Equal(t, 1, res.SchemaMismatchSkipped)
		assert.Equal(t, int64(1), s.SchemaMismatchSkipped())
	})

	t.Run("opencode_allowed_tables_preserved", func(t *testing.T) {
		ctx := context.Background()
		home := t.TempDir()
		ocDir := filepath.Join(home, ".local/share/opencode")
		require.NoError(t, os.MkdirAll(ocDir, 0o755))

		for _, name := range []string{"000-filler-a.txt", "000-filler-b.txt", "000-filler-c.txt"} {
			require.NoError(t, os.WriteFile(filepath.Join(ocDir, name), []byte("x"), 0o600))
		}
		rel := ".local/share/opencode/opencode.db"
		dbPath := filepath.Join(home, filepath.FromSlash(rel))
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		_, err = db.Exec(`
			CREATE TABLE session_v2 (id TEXT PRIMARY KEY, body TEXT);
			INSERT INTO session_v2 VALUES ('s1', 'ok');
			CREATE TABLE excluded_extra (id TEXT PRIMARY KEY, secret TEXT);
			INSERT INTO excluded_extra VALUES ('x1', 'must-not-copy');
		`)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		up := newRecordingUploader(nil)
		s, err := New(Config{
			HomeDir:          home,
			RunID:            "run-limit-oc",
			Harness:          "opencode",
			Uploader:         up,
			SnapshotProducer: testSnapshotProducer(),
		})
		require.NoError(t, err)
		_, err = s.Baseline(ctx)
		require.NoError(t, err)

		st, ok, err := LoadState(home)
		require.NoError(t, err)
		require.True(t, ok)
		st.Artifacts[rel] = &ArtifactState{
			NativeRelativePath: rel,
			ArtifactKind:       ArtifactKindSnapshot,
		}
		require.NoError(t, SaveState(home, st))

		origMax := maxDiscoverEntries
		t.Cleanup(func() { maxDiscoverEntries = origMax })
		maxDiscoverEntries = 2

		res, err := s.RunRound(ctx, RoundOptions{Reason: ReasonPeriodic})
		require.NoError(t, err)
		assert.Empty(t, res.ArtifactErrors)
		require.GreaterOrEqual(t, res.SegmentsShipped, 1)
		for _, seg := range up.segments {
			assert.Equal(t, SnapshotMethodAllowlistCopy, seg.SnapshotMethod)
		}

		raw := decompressSegments(t, up.segments, 0)
		outPath := filepath.Join(t.TempDir(), "out.db")
		require.NoError(t, os.WriteFile(outPath, raw, 0o600))
		outDB, err := sql.Open("sqlite", sqliteReadOnlyDSN(outPath))
		require.NoError(t, err)
		defer func() { _ = outDB.Close() }()
		var cnt int
		require.NoError(t, outDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='session_v2'`).Scan(&cnt))
		assert.Equal(t, 1, cnt)
		require.NoError(t, outDB.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='excluded_extra'`).Scan(&cnt))
		assert.Equal(t, 0, cnt)
	})
}
