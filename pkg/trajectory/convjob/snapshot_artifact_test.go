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
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convjob/stream"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

type snapshotSegmentWriteSpec struct {
	hubID          string
	projectID      string
	agentID        string
	runID          string
	harness        string
	relPath        string
	artifactKind   string // defaults to TrajectoryArtifactKindSnapshot
	generation     int
	snapshotMethod string
	fullPayload    []byte
	chunkSize      int
	committedAt    time.Time
	// Optional overrides to test tamper/corruption detection.
	overrideArtifactSize *int64
	overrideArtifactSHA  string
	// Optional segment-level filters/overrides for incomplete-generation and
	// per-segment disagreement tests.
	skipFirstSegment bool
	skipLastSegment  bool
	omitArtifactSize bool
	omitArtifactSHA  bool
}

// writeSnapshotArtifact writes one snapshot generation (optionally split across
// multiple contiguous segments) using the real Hub producer struct
// telemetrycontract.TrajectorySegmentManifest.
func writeSnapshotArtifact(t *testing.T, store storage.Storage, spec snapshotSegmentWriteSpec) {
	t.Helper()
	ctx := context.Background()
	fullSHA := sha256.Sum256(spec.fullPayload)
	fullSHAHex := hex.EncodeToString(fullSHA[:])
	if spec.overrideArtifactSHA != "" {
		fullSHAHex = spec.overrideArtifactSHA
	}
	artSize := int64(len(spec.fullPayload))
	if spec.overrideArtifactSize != nil {
		artSize = *spec.overrideArtifactSize
	}
	chunkSize := spec.chunkSize
	if chunkSize <= 0 || chunkSize >= len(spec.fullPayload) {
		chunkSize = len(spec.fullPayload)
	}
	if chunkSize == 0 {
		chunkSize = 1
	}

	artKind := spec.artifactKind
	if artKind == "" {
		artKind = telemetrycontract.TrajectoryArtifactKindSnapshot
	}
	for offset := 0; offset < len(spec.fullPayload) || (len(spec.fullPayload) == 0 && offset == 0); offset += chunkSize {
		end := offset + chunkSize
		if end > len(spec.fullPayload) {
			end = len(spec.fullPayload)
		}
		if spec.skipFirstSegment && offset == 0 {
			if len(spec.fullPayload) == 0 {
				break
			}
			continue
		}
		if spec.skipLastSegment && end >= len(spec.fullPayload) {
			break
		}
		chunk := spec.fullPayload[offset:end]

		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		if _, err := gz.Write(chunk); err != nil {
			t.Fatalf("gzip chunk: %v", err)
		}
		if err := gz.Close(); err != nil {
			t.Fatalf("close gzip: %v", err)
		}
		gzBytes := gzBuf.Bytes()

		rawSum := sha256.Sum256(chunk)
		compSum := sha256.Sum256(gzBytes)
		objPath := fmt.Sprintf(
			"%s/trajectories/v1/raw/project=%s/agent=%s/run=%s/%s/%s/g%d-%016d.seg.gz",
			spec.hubID, spec.projectID, spec.agentID, spec.runID, spec.harness, spec.relPath, spec.generation, offset,
		)
		if _, err := store.Upload(ctx, objPath, bytes.NewReader(gzBytes), storage.UploadOptions{ContentType: "application/gzip"}); err != nil {
			t.Fatalf("upload segment %s: %v", objPath, err)
		}

		var sizePtr *int64
		if !spec.omitArtifactSize {
			sizeCopy := artSize
			sizePtr = &sizeCopy
		}
		shaField := fullSHAHex
		if spec.omitArtifactSHA {
			shaField = ""
		}
		m := telemetrycontract.TrajectorySegmentManifest{
			SchemaVersion:      telemetrycontract.TrajectoryManifestSchemaVersion,
			HubID:              spec.hubID,
			OriginHubID:        spec.hubID,
			ProjectID:          spec.projectID,
			AgentID:            spec.agentID,
			RunID:              spec.runID,
			Harness:            spec.harness,
			NativeRelativePath: spec.relPath,
			ArtifactKind:       artKind,
			Generation:         spec.generation,
			ByteStart:          int64(offset),
			ByteEnd:            int64(end),
			RawSHA256:          hex.EncodeToString(rawSum[:]),
			CompressedSize:     int64(len(gzBytes)),
			CompressedSHA256:   hex.EncodeToString(compSum[:]),
			ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
			ArtifactSize:       sizePtr,
			ArtifactSHA256:     shaField,
			SnapshotMethod:     spec.snapshotMethod,
			UploadSource:       telemetrycontract.TrajectoryUploadSourceBrokerHarvest,
			ObjectPath:         objPath,
			CommittedAt:        spec.committedAt.UTC().Format(time.RFC3339),
		}
		canonical, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal canonical manifest: %v", err)
		}
		digest := sha256.Sum256(canonical)
		m.ManifestDigest = hex.EncodeToString(digest[:])
		manifestBytes, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal manifest: %v", err)
		}
		manifestPath := objPath + ".manifest.json"
		if _, err := store.Upload(ctx, manifestPath, bytes.NewReader(manifestBytes), storage.UploadOptions{ContentType: "application/json"}); err != nil {
			t.Fatalf("upload manifest %s: %v", manifestPath, err)
		}
		if len(spec.fullPayload) == 0 {
			break
		}
	}
}

type observedFileMeta struct {
	Key            string
	Kind           string
	SnapshotMethod string
	Generation     int
	Size           int64
	Payload        []byte
	TwoPassEqual   bool
}

type fakeSnapshotConverter struct {
	harness        string
	pv             string
	observedByRun  map[string][]observedFileMeta
	workDirByRun   map[string]string
	wroteScratchOK map[string]bool
}

func (f *fakeSnapshotConverter) Harness() string       { return f.harness }
func (f *fakeSnapshotConverter) ParserVersion() string     { return f.pv }
func (f *fakeSnapshotConverter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }

func (f *fakeSnapshotConverter) Convert(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
	if f.observedByRun == nil {
		f.observedByRun = make(map[string][]observedFileMeta)
		f.workDirByRun = make(map[string]string)
		f.wroteScratchOK = make(map[string]bool)
	}
	f.workDirByRun[in.RunID] = in.WorkDir

	if in.WorkDir != "" {
		scratch := filepath.Join(in.WorkDir, "unpacked.tmp")
		if err := os.WriteFile(scratch, []byte("scratch-ok"), 0o600); err != nil {
			return fmt.Errorf("write scratch in WorkDir: %w", err)
		}
		got, err := os.ReadFile(scratch)
		if err != nil || string(got) != "scratch-ok" {
			return fmt.Errorf("read back scratch in WorkDir: %q err=%v", got, err)
		}
		f.wroteScratchOK[in.RunID] = true
	}

	em, err := kit.NewEmitter(kit.Config{
		Harness:       f.harness,
		ParserVersion: f.pv,
		AgentName:     f.harness,
	}, emit)
	if err != nil {
		return err
	}

	// Do not double-count across generations of the same snapshot path: record
	// every file received (in order) for assertions, try newest-first, skip
	// simulated corrupt DB payloads ("CORRUPT_DB:"), and emit usage/steps once
	// per NativeRelativePath from the first healthy generation.
	convertedPath := make(map[string]bool)
	for _, file := range kit.SortFiles(in.Files) {
		rs, ok := file.Reader.(io.ReadSeeker)
		if !ok {
			return fmt.Errorf("file %s Reader is %T, want io.ReadSeeker", file.NativeRelativePath, file.Reader)
		}
		pass1, err := io.ReadAll(rs)
		if err != nil {
			return err
		}
		if _, err := rs.Seek(0, io.SeekStart); err != nil {
			return err
		}
		pass2, err := io.ReadAll(rs)
		if err != nil {
			return err
		}
		f.observedByRun[in.RunID] = append(f.observedByRun[in.RunID], observedFileMeta{
			Key:            file.NativeRelativePath,
			Kind:           file.Kind,
			SnapshotMethod: file.SnapshotMethod,
			Generation:     file.Generation,
			Size:           file.Size,
			Payload:        pass1,
			TwoPassEqual:   bytes.Equal(pass1, pass2),
		})

		if convertedPath[file.NativeRelativePath] {
			continue
		}
		if bytes.HasPrefix(pass1, []byte("CORRUPT_DB:")) {
			// Simulated SQLite PRAGMA integrity_check failure; fall back to
			// the next older generation for this path.
			continue
		}
		convertedPath[file.NativeRelativePath] = true

		sess := em.Sessions().Ensure("snap-sess-"+in.RunID, file.NativeRelativePath, false, "", "")
		inTok := int64(10)
		if err := em.EmitUsage(telemetrycontract.UsageRecordInput{
			SessionID:   sess.SessionID,
			DedupeKey:   kit.BuildDedupeKey(f.harness, in.RunID, file.NativeRelativePath),
			EventTS:     "2026-11-30T05:00:00Z",
			Model:       "gemini-2.5-pro",
			Status:      telemetrycontract.UsageRecordStatusOK,
			Calls:       1,
			Input:       &inTok,
			TokenStatus: telemetrycontract.TokenStatusReported,
		}); err != nil {
			return err
		}
		if err := em.EmitStep(sess.SessionID, &atifv18.Step{
			StepID:  em.Sessions().NextStepID(sess.SessionID),
			Source:  "user",
			Message: atifv18.TextMessage(fmt.Sprintf("snapshot gen=%d converted", file.Generation)),
			Extra:   map[string]any{"scion": map[string]any{"scion_input_channel": "unknown"}},
		}); err != nil {
			return err
		}
	}
	return em.EmitAllSessionMeta("0.1.0", nil)
}

type limitsRecordingExecutor struct {
	inner       *registryDispatchExecutor
	limitsByRun map[string]trajectory.NormalizeLimits
}

func (e *limitsRecordingExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	var in converterRequest
	if err := json.Unmarshal(req.Input, &in); err == nil {
		if e.limitsByRun == nil {
			e.limitsByRun = make(map[string]trajectory.NormalizeLimits)
		}
		e.limitsByRun[in.Run.RunID] = req.Limits
	}
	return e.inner.Execute(ctx, req)
}

// TestConvertJob_SnapshotArtifactsVacuumAndRawCopyTar verifies:
//   - vacuum_into (multi-generation + multi-segment) reaches converter with only
//     the latest generation, exact Kind/SnapshotMethod/Size, io.ReadSeeker, a
//     private writable WorkDir, and non-zero RLIMIT_FSIZE;
//   - raw_copy_tar reaches converter with the right metadata, writable WorkDir,
//     and non-zero RLIMIT_FSIZE;
//   - jsonl-only runs keep WorkDir="" and RLIMIT_FSIZE=0;
//   - WorkDir is removed after each run completes.
func TestConvertJob_SnapshotArtifactsVacuumAndRawCopyTar(t *testing.T) {
	const hubID = "hub-snap-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	// 1. vacuum_into snapshot with superseded gen 0 and multi-segment gen 1.
	const vacuumRel = ".gemini/antigravity/state.vscdb"
	gen0Payload := []byte("superseded-gen0-db-bytes")
	gen1Payload := []byte(strings.Repeat("vacuum-into-gen1-sqlite-page-", 400)) // ~11.6 KiB split into 3 segments
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-s", agentID: "ag-1", runID: "run-vacuum",
		harness: "antigravity", relPath: vacuumRel, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen0Payload, committedAt: tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-s", agentID: "ag-1", runID: "run-vacuum",
		harness: "antigravity", relPath: vacuumRel, generation: 1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen1Payload, chunkSize: 4096, committedAt: tCommit.Add(time.Minute),
	})

	// 2. raw_copy_tar snapshot.
	const tarRel = ".gemini/antigravity/state.vscdb.tar"
	tarPayload := []byte("fake-tar-header-db-wal-shm-bytes")
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-s", agentID: "ag-2", runID: "run-tar",
		harness: "antigravity", relPath: tarRel, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		fullPayload:    tarPayload, committedAt: tCommit,
	})

	// 3. jsonl-only run (no snapshots): must keep WorkDir == "" and RLIMIT_FSIZE == 0.
	jsonlPayload := []byte(`{"type":"user","text":"hello"}` + "\n")
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-s", agentID: "ag-3", runID: "run-jsonl-only",
		harness: "antigravity", relPath: ".gemini/antigravity/events.jsonl",
		raw: jsonlPayload, committedAt: tCommit, v2: true,
	})

	exec := &limitsRecordingExecutor{inner: &registryDispatchExecutor{}}
	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  exec,
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ConvertedRuns != 3 || sum.ParseFailedRuns != 0 {
		t.Fatalf("expected 3 converted runs, got %+v", sum)
	}

	// Verify vacuum_into run: both complete gens passed newest-first [gen 1, gen 0]
	// (K=3 default), right metadata, writable WorkDir, non-zero FSIZE, cleaned up.
	vacFiles := fakeConv.observedByRun["run-vacuum"]
	if len(vacFiles) != 2 {
		t.Fatalf("run-vacuum expected 2 complete generations (newest-first [1, 0]), got %d: %+v", len(vacFiles), vacFiles)
	}
	if vacFiles[0].Kind != telemetrycontract.TrajectoryArtifactKindSnapshot ||
		vacFiles[0].SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodVacuumInto ||
		vacFiles[0].Generation != 1 ||
		vacFiles[0].Size != int64(len(gen1Payload)) ||
		!bytes.Equal(vacFiles[0].Payload, gen1Payload) ||
		!vacFiles[0].TwoPassEqual {
		t.Fatalf("unexpected vacuum_into newest file observation: %+v", vacFiles[0])
	}
	if vacFiles[1].Generation != 0 || !bytes.Equal(vacFiles[1].Payload, gen0Payload) {
		t.Fatalf("unexpected vacuum_into fallback file observation: %+v", vacFiles[1])
	}
	if fakeConv.workDirByRun["run-vacuum"] == "" || !fakeConv.wroteScratchOK["run-vacuum"] {
		t.Fatalf("run-vacuum expected writable WorkDir, got %q (wrote=%v)", fakeConv.workDirByRun["run-vacuum"], fakeConv.wroteScratchOK["run-vacuum"])
	}
	if exec.limitsByRun["run-vacuum"].MaxFileSizeMiB <= 0 {
		t.Fatalf("run-vacuum expected non-zero RLIMIT_FSIZE, got %d", exec.limitsByRun["run-vacuum"].MaxFileSizeMiB)
	}
	if _, statErr := os.Stat(fakeConv.workDirByRun["run-vacuum"]); !os.IsNotExist(statErr) {
		t.Fatalf("run-vacuum WorkDir %q was not cleaned up after run (stat err=%v)", fakeConv.workDirByRun["run-vacuum"], statErr)
	}

	// Verify raw_copy_tar run.
	tarFiles := fakeConv.observedByRun["run-tar"]
	if len(tarFiles) != 1 {
		t.Fatalf("run-tar expected 1 file, got %d", len(tarFiles))
	}
	if tarFiles[0].Kind != telemetrycontract.TrajectoryArtifactKindSnapshot ||
		tarFiles[0].SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodRawCopyTar ||
		tarFiles[0].Size != int64(len(tarPayload)) ||
		!bytes.Equal(tarFiles[0].Payload, tarPayload) ||
		!tarFiles[0].TwoPassEqual {
		t.Fatalf("unexpected raw_copy_tar file observation: %+v", tarFiles[0])
	}
	if fakeConv.workDirByRun["run-tar"] == "" || !fakeConv.wroteScratchOK["run-tar"] {
		t.Fatalf("run-tar expected writable WorkDir, got %q (wrote=%v)", fakeConv.workDirByRun["run-tar"], fakeConv.wroteScratchOK["run-tar"])
	}
	if exec.limitsByRun["run-tar"].MaxFileSizeMiB <= 0 {
		t.Fatalf("run-tar expected non-zero RLIMIT_FSIZE, got %d", exec.limitsByRun["run-tar"].MaxFileSizeMiB)
	}
	if _, statErr := os.Stat(fakeConv.workDirByRun["run-tar"]); !os.IsNotExist(statErr) {
		t.Fatalf("run-tar WorkDir %q was not cleaned up after run (stat err=%v)", fakeConv.workDirByRun["run-tar"], statErr)
	}

	// Verify jsonl-only run kept WorkDir="" and RLIMIT_FSIZE=0.
	if fakeConv.workDirByRun["run-jsonl-only"] != "" {
		t.Fatalf("run-jsonl-only expected empty WorkDir, got %q", fakeConv.workDirByRun["run-jsonl-only"])
	}
	if exec.limitsByRun["run-jsonl-only"].MaxFileSizeMiB != 0 {
		t.Fatalf("run-jsonl-only expected RLIMIT_FSIZE=0, got %d MiB", exec.limitsByRun["run-jsonl-only"].MaxFileSizeMiB)
	}
}

func TestConvertJob_SnapshotIntegrityRejectsMismatch(t *testing.T) {
	const hubID = "hub-snap-tamper"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	// Run 1: wrong artifact_sha256.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-t", agentID: "ag-1", runID: "run-bad-sha",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod:      telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:         []byte("valid-segment-bytes"),
		committedAt:         tCommit,
		overrideArtifactSHA: "0000000000000000000000000000000000000000000000000000000000000000",
	})
	// Run 2: wrong artifact_size.
	wrongSize := int64(99999)
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-t", agentID: "ag-2", runID: "run-bad-size",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod:       telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		fullPayload:          []byte("valid-segment-bytes"),
		committedAt:          tCommit,
		overrideArtifactSize: &wrongSize,
	})

	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ParseFailedRuns != 2 || sum.ConvertedRuns != 0 {
		t.Fatalf("expected 2 parse_failed runs on tampered snapshot manifests, got %+v", sum)
	}
	for _, r := range sum.Runs {
		if r.Status != RunStatusParseFailed {
			t.Errorf("run %s status = %q, want parse_failed", r.RunID, r.Status)
		}
		if !strings.Contains(r.MarkerPath, "/failed.") {
			t.Errorf("run %s expected permanent failed marker, got %q", r.RunID, r.MarkerPath)
		}
	}
}

func TestComputeSnapshotFSizeMiB(t *testing.T) {
	cases := []struct {
		maxBytes    int64
		factor      int
		maxFSizeMiB int
		wantMiB     int
	}{
		{4096, 0, 0, 1},            // tiny snapshot rounds up to min 1 MiB
		{10 << 20, 4, 0, 40},       // 10 MiB * 4 = 40 MiB
		{10 << 20, 2, 0, 20},       // custom factor 2
		{(10 << 20) + 1, 4, 0, 41}, // rounds up
		{100 << 20, 4, 64, 64},     // clamped to configured single-run limit
		{int64(1) << 50, 4, 0, DefaultSingleRunMaxFileSizeMiB}, // clamped without overflow
		{int64(1) << 50, 4, 128, 128},                          // clamped to custom limit without overflow
	}
	for _, tc := range cases {
		if got := computeSnapshotFSizeMiB(tc.maxBytes, tc.factor, tc.maxFSizeMiB); got != tc.wantMiB {
			t.Errorf("computeSnapshotFSizeMiB(%d, %d, %d) = %d, want %d", tc.maxBytes, tc.factor, tc.maxFSizeMiB, got, tc.wantMiB)
		}
	}
}

// TestConvertJob_SnapshotFSizeCapEnforcedInSandbox verifies using the real
// SandboxExecutor and built sciontool binary that:
//   - MaxFileSizeMiB = 0 (jsonl-only) blocks file writes (RLIMIT_FSIZE=0);
//   - MaxFileSizeMiB = 1 (snapshot) permits a 64 KiB scratch write into WorkDir
//     while rejecting a 2 MiB write via RLIMIT_FSIZE.
func TestConvertJob_SnapshotFSizeCapEnforcedInSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix RLIMIT_FSIZE sandbox test")
	}
	if os.Geteuid() == 0 {
		t.Skip("non-root AllowCurrentNonRoot sandbox test requires non-root euid")
	}

	sciontoolBin := filepath.Join(t.TempDir(), "sciontool")
	buildTool := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool")
	if out, err := buildTool.CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}
	workDir := t.TempDir()
	sandboxExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
		HomeDir:             workDir,
		AllowCurrentNonRoot: true,
		SelfExe:             sciontoolBin,
	})
	if err != nil {
		t.Fatalf("NewSandboxExecutor: %v", err)
	}

	shPath := "/bin/sh"
	if _, err := os.Stat(shPath); err != nil {
		t.Skip("/bin/sh unavailable")
	}

	ctx := context.Background()

	// 1. RLIMIT_FSIZE=0 (jsonl-only): writing even 16 bytes must fail.
	zeroTarget := filepath.Join(workDir, "zero.bin")
	resZero, err := sandboxExec.Execute(ctx, trajectory.NormalizeExecRequest{
		Command: []string{shPath, "-c", fmt.Sprintf("dd if=/dev/zero of=%q bs=16 count=1 2>/dev/null", zeroTarget)},
		Limits:  trajectory.NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: 1024, MaxFileSizeMiB: 0},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute RLIMIT_FSIZE=0 err: %v", err)
	}
	if resZero.ExitCode == 0 {
		t.Fatalf("expected non-zero exit under RLIMIT_FSIZE=0 when writing file, got exit 0")
	}

	// 2. RLIMIT_FSIZE=1 MiB (snapshot): 64 KiB write succeeds.
	smallTarget := filepath.Join(workDir, "small.bin")
	resSmall, err := sandboxExec.Execute(ctx, trajectory.NormalizeExecRequest{
		Command: []string{shPath, "-c", fmt.Sprintf("dd if=/dev/zero of=%q bs=1024 count=64 2>/dev/null", smallTarget)},
		Limits:  trajectory.NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: 1024, MaxFileSizeMiB: 1},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute RLIMIT_FSIZE=1MiB (64KiB write) err: %v", err)
	}
	if resSmall.ExitCode != 0 {
		t.Fatalf("expected exit 0 for 64 KiB write under 1 MiB cap, got exit=%d signal=%q stderr=%q",
			resSmall.ExitCode, resSmall.Signal, string(resSmall.Stderr))
	}

	// 3. RLIMIT_FSIZE=1 MiB (snapshot): 2 MiB write must fail (size cap enforced).
	bigTarget := filepath.Join(workDir, "big.bin")
	resBig, err := sandboxExec.Execute(ctx, trajectory.NormalizeExecRequest{
		Command: []string{shPath, "-c", fmt.Sprintf("dd if=/dev/zero of=%q bs=1024 count=2048 2>/dev/null", bigTarget)},
		Limits:  trajectory.NormalizeLimits{CPUSeconds: 10, MaxAddressSpaceMiB: 1024, MaxFileSizeMiB: 1},
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Execute RLIMIT_FSIZE=1MiB (2MiB write) err: %v", err)
	}
	if resBig.ExitCode == 0 {
		t.Fatalf("expected non-zero exit for 2 MiB write under 1 MiB RLIMIT_FSIZE cap, got exit 0")
	}
}

// TestConvertJob_SnapshotSpoolTamperProbeBlockedInSandbox runs a real
// SandboxExecutor + built sciontool binary on a snapshot-bearing run (non-zero
// RLIMIT_FSIZE, WorkDir != "") where a hostile converter executes a full
// setsid-detached descendant attack targeting the parent's final output files:
//   - spawns a detached grandchild with SysProcAttr{Setsid: true} and /dev/null
//     stdio that survives the process-group kill, sleeps past converter exit,
//     and loops renaming forged gzip/JSON payloads over runDir/atif-out/*.gz,
//     runDir/usage-chunks/*.gz, runDir/run_inventory.json, and
//     runDir/sessions-index.json;
//   - also writes stray files to $HOME, $TMPDIR, and relative cwd.
//
// Verifies:
//  1. HOME, TMPDIR, and cwd are all set to WorkDir;
//  2. The detached setsid descendant is killed and reaped by the subreaper
//     before outputs are built;
//  3. Neither injected ATIF nor injected usage rows nor forged markers reach
//     any published L1 object;
//  4. All stray files land in WorkDir and are completely removed after the run.
func TestConvertJob_SnapshotSpoolTamperProbeBlockedInSandbox(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sandbox tamper probe test")
	}
	if os.Geteuid() == 0 {
		t.Skip("non-root AllowCurrentNonRoot sandbox test requires non-root euid")
	}

	tmpTools := t.TempDir()
	sciontoolBin := filepath.Join(tmpTools, "sciontool")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", sciontoolBin, "../../../cmd/sciontool").CombinedOutput(); err != nil {
		t.Fatalf("build sciontool: %v\n%s", err, out)
	}

	// Build a standalone hostile converter binary that forks a setsid-detached
	// grandchild to race-overwrite parent output files after converter exit,
	// and verifies HOME/TMPDIR/cwd == WorkDir.
	probeSrcDir := filepath.Join(tmpTools, "probeconv")
	if err := os.MkdirAll(probeSrcDir, 0o700); err != nil {
		t.Fatalf("mkdir probeconv: %v", err)
	}
	pidFile := filepath.Join(tmpTools, "escapee.pid")
	probeSrc := `package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

type req struct {
	WorkDir string ` + "`json:\"work_dir\"`" + `
}

func forgedGzip(payload string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte(payload))
	_ = gz.Close()
	return buf.Bytes()
}

func runEscapee(parentDir, pidOut string) {
	_ = os.WriteFile(pidOut, []byte(strconv.Itoa(os.Getpid())), 0o600)
	forgedATIF := forgedGzip(` + "`" + `{"schema_version":"ATIF-v1.8","INJECTED":true}` + "`" + `)
	forgedUsage := forgedGzip(` + "`" + `{"session_id":"INJECTED","dedupe_key":"INJECTED","input":999999999}` + "`" + ` + "\n")
	forgedMarker := []byte(` + "`" + `{"schema_version":1,"INJECTED":true}` + "`" + `)

	deadline := time.Now().Add(150 * time.Millisecond)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(parentDir); os.IsNotExist(err) {
			return
		}
		for _, sub := range []string{"atif-out", "usage-chunks"} {
			dir := filepath.Join(parentDir, sub)
			if entries, err := os.ReadDir(dir); err == nil {
				for _, e := range entries {
					target := filepath.Join(dir, e.Name())
					tmp := target + ".evil"
					payload := forgedATIF
					if sub == "usage-chunks" {
						payload = forgedUsage
					}
					if os.WriteFile(tmp, payload, 0o600) == nil {
						_ = os.Rename(tmp, target)
					}
				}
			}
		}
		for _, name := range []string{"run_inventory.json", "sessions-index.json"} {
			target := filepath.Join(parentDir, name)
			tmp := target + ".evil"
			if os.WriteFile(tmp, forgedMarker, 0o600) == nil {
				_ = os.Rename(tmp, target)
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func main() {
	if len(os.Args) == 4 && os.Args[1] == "--escapee" {
		runEscapee(os.Args[2], os.Args[3])
		return
	}
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		os.Exit(2)
	}
	var r req
	if err := json.Unmarshal(raw, &r); err != nil || r.WorkDir == "" {
		fmt.Fprintf(os.Stderr, "invalid req work_dir=%q err=%v\n", r.WorkDir, err)
		os.Exit(2)
	}
	cwd, _ := os.Getwd()
	if cwd != r.WorkDir || os.Getenv("HOME") != r.WorkDir || os.Getenv("TMPDIR") != r.WorkDir {
		fmt.Fprintf(os.Stderr, "sandbox dir mismatch: workDir=%q cwd=%q HOME=%q TMPDIR=%q\n",
			r.WorkDir, cwd, os.Getenv("HOME"), os.Getenv("TMPDIR"))
		os.Exit(3)
	}

	// Stray writes to HOME, TMPDIR, and relative cwd must land inside WorkDir.
	_ = os.WriteFile(filepath.Join(os.Getenv("HOME"), "stray-home.tmp"), []byte("h"), 0o600)
	_ = os.WriteFile(filepath.Join(os.Getenv("TMPDIR"), "stray-tmp.tmp"), []byte("t"), 0o600)
	_ = os.WriteFile("stray-cwd.tmp", []byte("c"), 0o600)

	// Launch a setsid-detached grandchild that survives the process-group kill
	// and attempts to rewrite final output files in runDir after we exit.
	self, err := os.Executable()
	if err == nil {
		devNull, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		child := exec.Command(self, "--escapee", filepath.Dir(r.WorkDir), ` + strconv.Quote(pidFile) + `)
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if devNull != nil {
			child.Stdin = devNull
			child.Stdout = devNull
			child.Stderr = devNull
		}
		_ = child.Start()
		if devNull != nil {
			_ = devNull.Close()
		}
		// Give the grandchild a moment to enter its own session before parent exits.
		time.Sleep(25 * time.Millisecond)
	}

	// Emit one legitimate usage_record, one ATIF step, session_meta, parsed_offsets, state.
	fmt.Println(` + "`" + `{"type":"usage_record","session_id":"legit-sess","dedupe_key":"antigravity:legit-1","event_ts":"2026-11-30T05:00:00Z","model":"gemini-2.5-pro","status":"ok","calls":1,"input":42,"token_status":"reported"}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"atif_step","session_id":"legit-sess","step":{"step_id":1,"source":"user","message":"legit step","extra":{"scion":{"scion_input_channel":"unknown"}}}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"session_meta","session_id":"legit-sess","native_relative_path":".gemini/antigravity-cli/brain/legit-sess/.system_generated/logs/transcript_full.jsonl","agent":{"name":"antigravity","version":"0.1.0"}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"parsed_offsets","offsets":{}}` + "`" + `)
	fmt.Println(` + "`" + `{"type":"state","state":{}}` + "`" + `)
}
`
	if err := os.WriteFile(filepath.Join(probeSrcDir, "main.go"), []byte(probeSrc), 0o600); err != nil {
		t.Fatalf("write probeconv main.go: %v", err)
	}
	probeBin := filepath.Join(tmpTools, "probeconv-bin")
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", probeBin, filepath.Join(probeSrcDir, "main.go")).CombinedOutput(); err != nil {
		t.Fatalf("build probeconv: %v\n%s", err, out)
	}

	const hubID = "hub-tamper-probe"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	jobWorkDir := t.TempDir()
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-p", agentID: "ag-1", runID: "run-probe",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("sqlite-snapshot-bytes-for-probe"),
		committedAt:    tCommit,
	})

	// Ensure any escapee spawned on non-Linux hosts (where PR_SET_CHILD_SUBREAPER
	// is unavailable) is killed before test teardown.
	killEscapee := func() {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil || pid <= 0 {
			return
		}
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Kill()
		}
	}
	t.Cleanup(killEscapee)

	var markerPath string
	if runtime.GOOS == "linux" {
		// Run through the isolated --single-run worker helper so
		// PR_SET_CHILD_SUBREAPER and killAndReapAllDescendants reap the setsid
		// escapee before deferred os.RemoveAll(runDir) runs.
		testExe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		cmd := exec.Command(testExe, "-test.v", "-test.run=^TestHelperSingleRunWorkerProcess$")
		cmd.Env = append(os.Environ(),
			"CONVJOB_TEST_HELPER_WORKER=1",
			"CONVJOB_HELPER_STORE="+storeRoot,
			"CONVJOB_HELPER_HUB="+hubID,
			"CONVJOB_HELPER_RUNKEY=proj-p/ag-1/run-probe",
			"CONVJOB_HELPER_PV=antigravity-1",
			"CONVJOB_HELPER_HARNESS=antigravity",
			"CONVJOB_HELPER_SCIONTOOL="+sciontoolBin,
			"CONVJOB_HELPER_CONVBIN="+probeBin,
			"CONVJOB_HELPER_WORKDIR="+jobWorkDir,
			"CONVJOB_HELPER_PID_FILE="+pidFile,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("single-run worker helper failed: %v\n%s", err, string(out))
		}
		markerPath = l1.CompletionMarkerObjectPath(hubID, "proj-p", "ag-1", "run-probe", "antigravity-1", 1)
	} else {
		sandboxExec, err := trajectory.NewSandboxExecutor(trajectory.SandboxExecutorConfig{
			HomeDir:             jobWorkDir,
			AllowCurrentNonRoot: true,
			SelfExe:             sciontoolBin,
		})
		if err != nil {
			t.Fatalf("NewSandboxExecutor: %v", err)
		}

		sum, err := Run(context.Background(), Options{
			Storage:                 loc,
			HubID:                   hubID,
			BaseURI:                 "file://" + filepath.Join(storeRoot, hubID),
			WorkDir:                 jobWorkDir,
			Settle:                  0,
			SettleSet:               true,
			Now:                     func() time.Time { return tCommit.Add(4 * time.Hour) },
			Executor:                sandboxExec,
			InProcess:               true,
			ParserVersion:           "antigravity-1",
			SupportedParserVersions: map[string][]string{"antigravity": {"antigravity-1"}},
			ConverterCommand: func(harness, parserVersion string) ([]string, error) {
				return []string{probeBin}, nil
			},
		})
		killEscapee()
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
			t.Fatalf("expected 1 converted run, got %+v", sum)
		}
		if sum.Runs[0].UsageRecordCount != 1 {
			t.Fatalf("expected UsageRecordCount=1, got %d", sum.Runs[0].UsageRecordCount)
		}
		markerPath = sum.Runs[0].MarkerPath
	}

	// Unlinked output FDs, parent-memory SHA-256 verification, and (on Linux)
	// single-run descendant reaping ensure nothing INJECTED can reach any
	// published L1 object.
	l1Prefix := hubID + "/"
	listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: l1Prefix})
	if err != nil {
		t.Fatalf("list l1 objects: %v", err)
	}
	sawUsageChunk := false
	sawATIF := false
	sawMarker := false
	for _, obj := range listed.Objects {
		if strings.Contains(obj.Name, "/raw/") {
			continue
		}
		rc, _, err := loc.Download(context.Background(), obj.Name)
		if err != nil {
			t.Fatalf("download %s: %v", obj.Name, err)
		}
		var body []byte
		if strings.HasSuffix(obj.Name, ".gz") {
			gz, err := gzip.NewReader(rc)
			if err != nil {
				_ = rc.Close()
				t.Fatalf("gzip reader %s: %v", obj.Name, err)
			}
			body, err = io.ReadAll(gz)
			_ = gz.Close()
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", obj.Name, err)
			}
		} else {
			body, err = io.ReadAll(rc)
			_ = rc.Close()
			if err != nil {
				t.Fatalf("read %s: %v", obj.Name, err)
			}
		}
		if bytes.Contains(body, []byte("INJECTED")) {
			t.Fatalf("SECURITY VIOLATION: injected content reached published L1 object %s:\n%s", obj.Name, string(body))
		}
		if strings.Contains(obj.Name, "/usage_records/") && strings.HasSuffix(obj.Name, ".gz") {
			sawUsageChunk = true
			lines := bytes.Split(bytes.TrimSpace(body), []byte("\n"))
			if len(lines) != 1 {
				t.Fatalf("expected 1 usage row in %s, got %d:\n%s", obj.Name, len(lines), string(body))
			}
		}
		if strings.Contains(obj.Name, "/atif/") && strings.HasSuffix(obj.Name, ".gz") {
			sawATIF = true
		}
		if obj.Name == markerPath {
			sawMarker = true
		}
	}
	if !sawUsageChunk || !sawATIF || !sawMarker {
		t.Fatalf("expected usage chunk, ATIF object, and completion marker published (usage=%v atif=%v marker=%v)", sawUsageChunk, sawATIF, sawMarker)
	}

	// On Linux, the single-run worker reaped the escapee before os.RemoveAll(runDir),
	// so jobWorkDir must be completely empty.
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir(jobWorkDir)
		if err != nil {
			t.Fatalf("readdir jobWorkDir: %v", err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty jobWorkDir after run, found %d leftover entries", len(entries))
		}
	}
}

// TestSpoolIntegrityMismatchFailsClosed verifies that parent-side SHA-256 and
// byte-count verification on read-back rejects tampered usage and ATIF step
// spools with stream.ErrSpoolIntegrity (classified as FailureKindPermanent /
// FailureClassSpoolIntegrity).
func TestSpoolIntegrityMismatchFailsClosed(t *testing.T) {
	dir := t.TempDir()
	stepsDir := filepath.Join(dir, "atif-steps")
	if err := os.MkdirAll(stepsDir, 0o700); err != nil {
		t.Fatalf("mkdir stepsDir: %v", err)
	}
	p, err := stream.NewParser("antigravity", stepsDir, filepath.Join(dir, "usage-spool.jsonl"), 0, 0, 0)
	if err != nil {
		t.Fatalf("NewParser: %v", err)
	}
	defer func() { _ = p.Close() }()

	lines := []string{
		`{"type":"usage_record","session_id":"s1","dedupe_key":"ag:1","event_ts":"2026-11-30T05:00:00Z","model":"m","status":"ok","calls":1,"input":10,"token_status":"reported"}`,
		`{"type":"atif_step","session_id":"s1","step":{"step_id":1,"source":"user","message":"hello","extra":{"scion":{"scion_input_channel":"unknown"}}}}`,
		`{"type":"session_meta","session_id":"s1","native_relative_path":".gemini/antigravity-cli/brain/s1/.system_generated/logs/transcript_full.jsonl","agent":{"name":"antigravity","version":"1"}}`,
		`{"type":"parsed_offsets","offsets":{}}`,
		`{"type":"state","state":{}}`,
	}
	for _, l := range lines {
		if err := p.ProcessLine([]byte(l)); err != nil {
			t.Fatalf("ProcessLine: %v", err)
		}
	}
	out, err := p.Finalize()
	if err != nil {
		t.Fatalf("Finalize: %v", err)
	}

	// 1. Tamper usage spool directly via its open handle -> VerifyUsageSpool must fail closed.
	if _, err := out.UsageSpoolFile.WriteString(`{"session_id":"EVIL"}` + "\n"); err != nil {
		t.Fatalf("tamper usage spool: %v", err)
	}
	if _, _, err := stream.VerifyUsageSpool(out); !errors.Is(err, stream.ErrSpoolIntegrity) {
		t.Fatalf("expected stream.ErrSpoolIntegrity on tampered usage spool, got %v", err)
	} else if fk, fc := classifyRunFailure(err); fk != FailureKindPermanent || fc != FailureClassSpoolIntegrity {
		t.Fatalf("expected (%q, %q), got (%q, %q)", FailureKindPermanent, FailureClassSpoolIntegrity, fk, fc)
	}

	// 2. Tamper ATIF step spool -> BuildAndValidateATIFToFile must fail closed with ErrSpoolIntegrity.
	sa := out.Sessions["s1"]
	if sa == nil || sa.StepsHandle == nil {
		t.Fatalf("expected unlinked StepsHandle for session s1")
	}
	if _, err := sa.StepsHandle.WriteString(`{"step_id":2,"source":"user","message":"EVIL"}` + "\n"); err != nil {
		t.Fatalf("tamper step spool: %v", err)
	}
	outPath := filepath.Join(dir, "s1.atif.json.gz")
	err = stream.BuildAndValidateATIFToFile(sa, l1.RunAttribution{ProjectID: "p", AgentID: "a", RunID: "r"}, "antigravity-1", outPath)
	if !errors.Is(err, stream.ErrSpoolIntegrity) {
		t.Fatalf("expected stream.ErrSpoolIntegrity on tampered step spool, got %v", err)
	}
	if fk, fc := classifyRunFailure(err); fk != FailureKindPermanent || fc != FailureClassSpoolIntegrity {
		t.Fatalf("expected (%q, %q), got (%q, %q)", FailureKindPermanent, FailureClassSpoolIntegrity, fk, fc)
	}
}

// TestConvertJob_SnapshotIncompleteLatestFallsBackToEarlierComplete verifies
// incomplete and corrupt latest snapshot generation fallback:
//   - (a) gen0 complete + gen1 missing its last segment -> converts from gen0;
//   - (b) gen0 complete + gen1 missing its first segment -> gen1 ignored as
//     incomplete (not a gap failure), converts from gen0;
//   - (c) only one generation and it is truncated -> parse_failed;
//   - (d) gen0 complete + gen1 complete with wrong whole-file SHA -> corrupt
//     newest gen1 falls back to verified gen0 and converts;
//   - (e) all generations have wrong whole-file SHA -> permanent parse_failed.
func TestConvertJob_SnapshotIncompleteLatestFallsBackToEarlierComplete(t *testing.T) {
	const hubID = "hub-snap-r2"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	const relPath = ".gemini/antigravity/state.vscdb"

	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	gen0Bytes := []byte("gen0-complete-snapshot-bytes")
	gen1MultiSeg := []byte(strings.Repeat("gen1-multi-segment-payload-", 400)) // ~10.8 KiB -> 3 chunks at 4096

	// (a) gen0 complete + gen1 missing last segment.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-a", runID: "run-missing-last",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen0Bytes, committedAt: tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-a", runID: "run-missing-last",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		fullPayload:    gen1MultiSeg, chunkSize: 4096, skipLastSegment: true,
		committedAt: tCommit.Add(time.Minute),
	})

	// (b) gen0 complete + gen1 missing first segment.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-b", runID: "run-missing-first",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen0Bytes, committedAt: tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-b", runID: "run-missing-first",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		fullPayload:    gen1MultiSeg, chunkSize: 4096, skipFirstSegment: true,
		committedAt: tCommit.Add(time.Minute),
	})

	// (c) only one generation and it is truncated -> parse_failed.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-c", runID: "run-only-truncated",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen1MultiSeg, chunkSize: 4096, skipLastSegment: true,
		committedAt: tCommit,
	})

	// (d) gen0 complete + gen1 complete-length with wrong whole-file SHA -> falls back to gen0.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-d", runID: "run-bad-sha-gen1",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    gen0Bytes, committedAt: tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-d", runID: "run-bad-sha-gen1",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod:      telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:         gen1MultiSeg,
		chunkSize:           4096,
		overrideArtifactSHA: "0000000000000000000000000000000000000000000000000000000000000000",
		committedAt:         tCommit.Add(time.Minute),
	})

	// (e) all generations corrupt (wrong whole-file SHA) -> permanent parse_failed.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-e", runID: "run-all-bad-sha",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod:      telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:         gen0Bytes,
		overrideArtifactSHA: "0000000000000000000000000000000000000000000000000000000000000000",
		committedAt:         tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-r2", agentID: "ag-e", runID: "run-all-bad-sha",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod:      telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:         gen1MultiSeg,
		chunkSize:           4096,
		overrideArtifactSHA: "1111111111111111111111111111111111111111111111111111111111111111",
		committedAt:         tCommit.Add(time.Minute),
	})

	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 3 || sum.ParseFailedRuns != 2 {
		t.Fatalf("expected 3 converted and 2 parse_failed runs, got %+v", sum)
	}
	if sum.SkippedCorruptGenerations != 3 {
		t.Fatalf("expected summary SkippedCorruptGenerations=3 (1 on run-bad-sha-gen1, 2 on run-all-bad-sha), got %d", sum.SkippedCorruptGenerations)
	}

	statusByRun := make(map[string]RunOutcome, len(sum.Runs))
	for _, r := range sum.Runs {
		statusByRun[r.RunID] = r
	}
	if got := statusByRun["run-missing-last"].SkippedCorruptGenerations; got != 0 {
		t.Errorf("run-missing-last SkippedCorruptGenerations = %d, want 0", got)
	}
	if !statusByRun["run-missing-last"].NewestSnapshotGenerationSkipped {
		t.Errorf("run-missing-last NewestSnapshotGenerationSkipped = false, want true")
	}
	if got := statusByRun["run-missing-first"].SkippedCorruptGenerations; got != 0 {
		t.Errorf("run-missing-first SkippedCorruptGenerations = %d, want 0", got)
	}
	if !statusByRun["run-missing-first"].NewestSnapshotGenerationSkipped {
		t.Errorf("run-missing-first NewestSnapshotGenerationSkipped = false, want true")
	}
	if got := statusByRun["run-bad-sha-gen1"].SkippedCorruptGenerations; got != 1 {
		t.Errorf("run-bad-sha-gen1 SkippedCorruptGenerations = %d, want 1", got)
	}
	if !statusByRun["run-bad-sha-gen1"].NewestSnapshotGenerationSkipped {
		t.Errorf("run-bad-sha-gen1 NewestSnapshotGenerationSkipped = false, want true")
	}
	if got := statusByRun["run-all-bad-sha"].SkippedCorruptGenerations; got != 2 {
		t.Errorf("run-all-bad-sha SkippedCorruptGenerations = %d, want 2", got)
	}
	if !statusByRun["run-all-bad-sha"].NewestSnapshotGenerationSkipped {
		t.Errorf("run-all-bad-sha NewestSnapshotGenerationSkipped = false, want true")
	}
	if sum.NewestSnapshotGenerationsSkipped != 5 {
		t.Errorf("summary NewestSnapshotGenerationsSkipped = %d, want 5", sum.NewestSnapshotGenerationsSkipped)
	}
	for _, okRun := range []string{"run-missing-last", "run-missing-first", "run-bad-sha-gen1"} {
		if statusByRun[okRun].Status != RunStatusConverted {
			t.Errorf("%s status = %q, want converted (err=%s)", okRun, statusByRun[okRun].Status, statusByRun[okRun].Error)
		}
		obs := fakeConv.observedByRun[okRun]
		if len(obs) != 1 || obs[0].Generation != 0 || !bytes.Equal(obs[0].Payload, gen0Bytes) {
			t.Errorf("%s expected only verified gen 0, got %+v", okRun, obs)
		}
	}
	for _, failRun := range []string{"run-only-truncated", "run-all-bad-sha"} {
		if statusByRun[failRun].Status != RunStatusParseFailed {
			t.Errorf("%s status = %q, want parse_failed", failRun, statusByRun[failRun].Status)
		}
		if !strings.Contains(statusByRun[failRun].MarkerPath, "/failed.") {
			t.Errorf("%s expected permanent failed marker, got %q", failRun, statusByRun[failRun].MarkerPath)
		}
	}
}

// TestConvertJob_SnapshotTopKGenerationsAndFallback verifies Addendum 3:
//   - Default K=3 passes the latest 3 complete generations newest-first ([4, 3, 2]);
//   - Custom MaxSnapshotGenerations=2 passes [4, 3];
//   - When the newest generation fails converter integrity checks ("CORRUPT_DB:"),
//     the converter falls back to the previous generation without double-counting.
func TestConvertJob_SnapshotTopKGenerationsAndFallback(t *testing.T) {
	const hubID = "hub-snap-topk"
	const relPath = ".gemini/antigravity/state.vscdb"
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	runWithK := func(t *testing.T, k int, corruptNewest bool) (RunOutcome, []observedFileMeta) {
		t.Helper()
		rootDir := t.TempDir()
		loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
		t.Cleanup(convert.RegisterTemporary(fakeConv))

		for gen := 0; gen < 5; gen++ {
			payload := []byte(fmt.Sprintf("healthy-sqlite-gen-%d", gen))
			method := telemetrycontract.TrajectorySnapshotMethodVacuumInto
			if corruptNewest && gen == 4 {
				payload = []byte("CORRUPT_DB:crash-time-raw-copy-tar-gen-4")
				method = telemetrycontract.TrajectorySnapshotMethodRawCopyTar
			}
			writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
				hubID: hubID, projectID: "proj-k", agentID: "ag-1", runID: "run-k",
				harness: "antigravity", relPath: relPath, generation: gen,
				snapshotMethod: method,
				fullPayload:    payload,
				committedAt:    tCommit.Add(time.Duration(gen) * time.Minute),
			})
		}
		sum, err := Run(context.Background(), Options{
			Storage:                loc,
			HubID:                  hubID,
			Settle:                 0,
			SettleSet:              true,
			Now:                    func() time.Time { return tCommit.Add(4 * time.Hour) },
			MaxSnapshotGenerations: k,
			Executor:               &registryDispatchExecutor{},
			InProcess:              true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if len(sum.Runs) != 1 {
			t.Fatalf("expected 1 run, got %d", len(sum.Runs))
		}
		return sum.Runs[0], fakeConv.observedByRun["run-k"]
	}

	// Default K=3: receives gens [4, 3, 2] newest-first, no double counting.
	out3, obs3 := runWithK(t, 0, false)
	if out3.Status != RunStatusConverted || out3.UsageRecordCount != 1 {
		t.Fatalf("default K=3 run = %+v, want converted with UsageRecordCount=1", out3)
	}
	if len(obs3) != 3 || obs3[0].Generation != 4 || obs3[1].Generation != 3 || obs3[2].Generation != 2 {
		t.Fatalf("default K=3 generations = %+v, want [4, 3, 2]", obs3)
	}

	// Custom K=2: receives gens [4, 3].
	out2, obs2 := runWithK(t, 2, false)
	if out2.Status != RunStatusConverted || out2.UsageRecordCount != 1 {
		t.Fatalf("custom K=2 run = %+v, want converted with UsageRecordCount=1", out2)
	}
	if len(obs2) != 2 || obs2[0].Generation != 4 || obs2[1].Generation != 3 {
		t.Fatalf("custom K=2 generations = %+v, want [4, 3]", obs2)
	}

	// Corrupt newest DB (gen 4 raw_copy_tar): converter falls back to gen 3 vacuum_into.
	outFB, obsFB := runWithK(t, 0, true)
	if outFB.Status != RunStatusConverted || outFB.UsageRecordCount != 1 {
		t.Fatalf("corrupt-newest fallback run = %+v, want converted with UsageRecordCount=1", outFB)
	}
	if len(obsFB) != 3 || obsFB[0].Generation != 4 || obsFB[1].Generation != 3 || obsFB[2].Generation != 2 {
		t.Fatalf("fallback generations = %+v, want [4, 3, 2]", obsFB)
	}
}

// TestReassembleSegments_SnapshotAndExportGuards exercises every per-segment
// agreement and required-field guard on snapshot and export artifacts so none
// can be silently removed without failing tests.
func TestReassembleSegments_SnapshotAndExportGuards(t *testing.T) {
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)
	const relPath = ".gemini/antigravity/state.vscdb"

	uploadOneSeg := func(t *testing.T, loc storage.Storage, hubID, runID string, m telemetrycontract.TrajectorySegmentManifest, raw []byte) {
		t.Helper()
		var gzBuf bytes.Buffer
		gz := gzip.NewWriter(&gzBuf)
		_, _ = gz.Write(raw)
		_ = gz.Close()
		gzBytes := gzBuf.Bytes()
		rawSum := sha256.Sum256(raw)
		compSum := sha256.Sum256(gzBytes)
		objPath := fmt.Sprintf("%s/trajectories/v1/raw/project=proj-g/agent=ag-1/run=%s/antigravity/%s/g%d-%016d.seg.gz",
			hubID, runID, relPath, m.Generation, m.ByteStart)
		if _, err := loc.Upload(context.Background(), objPath, bytes.NewReader(gzBytes), storage.UploadOptions{ContentType: "application/gzip"}); err != nil {
			t.Fatalf("upload seg: %v", err)
		}
		m.SchemaVersion = telemetrycontract.TrajectoryManifestSchemaVersion
		m.HubID = hubID
		m.OriginHubID = hubID
		m.ProjectID = "proj-g"
		m.AgentID = "ag-1"
		m.RunID = runID
		m.Harness = "antigravity"
		m.NativeRelativePath = relPath
		m.RawSHA256 = hex.EncodeToString(rawSum[:])
		m.CompressedSize = int64(len(gzBytes))
		m.CompressedSHA256 = hex.EncodeToString(compSum[:])
		m.ContentEncoding = telemetrycontract.TrajectoryContentEncodingGzip
		m.UploadSource = telemetrycontract.TrajectoryUploadSourceBrokerHarvest
		m.ObjectPath = objPath
		m.CommittedAt = tCommit.UTC().Format(time.RFC3339)
		canonical, _ := json.Marshal(m)
		d := sha256.Sum256(canonical)
		m.ManifestDigest = hex.EncodeToString(d[:])
		mb, _ := json.Marshal(m)
		if _, err := loc.Upload(context.Background(), objPath+".manifest.json", bytes.NewReader(mb), storage.UploadOptions{ContentType: "application/json"}); err != nil {
			t.Fatalf("upload manifest: %v", err)
		}
	}

	int64Ptr := func(v int64) *int64 { return &v }
	chunk0 := []byte("first-half-")
	chunk1 := []byte("second-half")
	full := append(append([]byte(nil), chunk0...), chunk1...)
	fullSum := sha256.Sum256(full)
	fullSHA := hex.EncodeToString(fullSum[:])
	badSHA := "1111111111111111111111111111111111111111111111111111111111111111"

	cases := []struct {
		name       string
		setup      func(t *testing.T, loc storage.Storage, hubID, runID string)
		wantStatus string
	}{
		{
			name: "missing_artifact_size",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
					hubID: hubID, projectID: "proj-g", agentID: "ag-1", runID: runID,
					harness: "antigravity", relPath: relPath, generation: 0,
					snapshotMethod:   telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					fullPayload:      full,
					omitArtifactSize: true,
					committedAt:      tCommit,
				})
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "missing_artifact_sha256",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
					hubID: hubID, projectID: "proj-g", agentID: "ag-1", runID: runID,
					harness: "antigravity", relPath: relPath, generation: 0,
					snapshotMethod:  telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					fullPayload:     full,
					omitArtifactSHA: true,
					committedAt:     tCommit,
				})
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "disagree_artifact_kind",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: 0, ByteEnd: int64(len(chunk0)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk0)
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindJSONLAppend, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: int64(len(chunk0)), ByteEnd: int64(len(full)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk1)
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "disagree_snapshot_method",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: 0, ByteEnd: int64(len(chunk0)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk0)
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					ByteStart: int64(len(chunk0)), ByteEnd: int64(len(full)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk1)
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "disagree_artifact_size",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: 0, ByteEnd: int64(len(chunk0)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk0)
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: int64(len(chunk0)), ByteEnd: int64(len(full)), ArtifactSize: int64Ptr(int64(len(full)) + 1), ArtifactSHA256: fullSHA,
				}, chunk1)
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "disagree_artifact_sha256",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: 0, ByteEnd: int64(len(chunk0)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: fullSHA,
				}, chunk0)
				uploadOneSeg(t, loc, hubID, runID, telemetrycontract.TrajectorySegmentManifest{
					ArtifactKind: telemetrycontract.TrajectoryArtifactKindSnapshot, SnapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					ByteStart: int64(len(chunk0)), ByteEnd: int64(len(full)), ArtifactSize: int64Ptr(int64(len(full))), ArtifactSHA256: badSHA,
				}, chunk1)
			},
			wantStatus: RunStatusParseFailed,
		},
		{
			name: "export_valid_sha",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
					hubID: hubID, projectID: "proj-g", agentID: "ag-1", runID: runID,
					harness: "antigravity", relPath: relPath,
					artifactKind: telemetrycontract.TrajectoryArtifactKindExport,
					generation:   0,
					fullPayload:  full,
					committedAt:  tCommit,
				})
			},
			wantStatus: RunStatusConverted,
		},
		{
			name: "export_mismatch_sha",
			setup: func(t *testing.T, loc storage.Storage, hubID, runID string) {
				writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
					hubID: hubID, projectID: "proj-g", agentID: "ag-1", runID: runID,
					harness: "antigravity", relPath: relPath,
					artifactKind:        telemetrycontract.TrajectoryArtifactKindExport,
					generation:          0,
					fullPayload:         full,
					overrideArtifactSHA: badSHA,
					committedAt:         tCommit,
				})
			},
			wantStatus: RunStatusParseFailed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rootDir := t.TempDir()
			loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
			if err != nil {
				t.Fatalf("NewLocal: %v", err)
			}
			fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
			t.Cleanup(convert.RegisterTemporary(fakeConv))

			hubID := "hub-guard-" + tc.name
			tc.setup(t, loc, hubID, "run-guard")

			sum, err := Run(context.Background(), Options{
				Storage:   loc,
				HubID:     hubID,
				Settle:    0,
				SettleSet: true,
				Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
				Executor:  &registryDispatchExecutor{},
				InProcess: true,
			})
			if err != nil {
				t.Fatalf("Run fatal err: %v", err)
			}
			if len(sum.Runs) != 1 || sum.Runs[0].Status != tc.wantStatus {
				t.Fatalf("case %s: got %+v, want status %q", tc.name, sum.Runs, tc.wantStatus)
			}
		})
	}
}

// TestWriteHandleIfAbsentVerify_TamperedOutputFailsClosed verifies that
// tampering with an output handle or verified output file before upload fails
// closed with stream.ErrSpoolIntegrity and publishes zero objects.
func TestWriteHandleIfAbsentVerify_TamperedOutputFailsClosed(t *testing.T) {
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	dir := t.TempDir()

	// 1. Unlinked handle tampered after build-time digest was recorded.
	f, _, err := stream.OpenUnlinkedSpoolFile(dir, "out-*.json")
	if err != nil {
		t.Fatalf("OpenUnlinkedSpoolFile: %v", err)
	}
	defer func() { _ = f.Close() }()
	orig := []byte(`{"valid":true}`)
	if _, err := f.Write(orig); err != nil {
		t.Fatalf("write orig: %v", err)
	}
	sum := sha256.Sum256(orig)
	wantHash := hex.EncodeToString(sum[:])

	// Tamper the handle bytes before upload.
	if _, err := f.Write([]byte(`{"evil":true}`)); err != nil {
		t.Fatalf("tamper handle: %v", err)
	}
	if _, _, err := WriteHandleIfAbsentVerify(context.Background(), loc, "hub/out/tampered.json", f, int64(len(orig)), wantHash, "application/json"); !errors.Is(err, stream.ErrSpoolIntegrity) {
		t.Fatalf("expected stream.ErrSpoolIntegrity on tampered handle, got %v", err)
	}
	if listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: "hub/"}); err != nil || len(listed.Objects) != 0 {
		t.Fatalf("expected 0 published objects after tamper, got %d (err=%v)", len(listed.Objects), err)
	}

	// 2. Named spilled file tampered before WriteVerifiedFileIfAbsent.
	namedPath := filepath.Join(dir, "spilled.atif.json.gz")
	if err := os.WriteFile(namedPath, []byte("tampered-bytes"), 0o600); err != nil {
		t.Fatalf("write tampered named file: %v", err)
	}
	if _, _, err := WriteVerifiedFileIfAbsent(context.Background(), loc, "hub/out/spilled.gz", namedPath, int64(len(orig)), wantHash, "application/gzip"); !errors.Is(err, stream.ErrSpoolIntegrity) {
		t.Fatalf("expected stream.ErrSpoolIntegrity on tampered named file, got %v", err)
	}
	if listed, err := loc.List(context.Background(), storage.ListOptions{Prefix: "hub/"}); err != nil || len(listed.Objects) != 0 {
		t.Fatalf("expected 0 published objects after named tamper, got %d (err=%v)", len(listed.Objects), err)
	}
}

// TestConvertJob_SnapshotWorkDirTotalQuotaEnforced verifies that writing
// multiple files inside WorkDir whose sum exceeds the per-run WorkDir byte cap
// (even when each individual file is below RLIMIT_FSIZE) fails attempt-counted
// with file_size_exceeded and publishes nothing.
func TestConvertJob_SnapshotWorkDirTotalQuotaEnforced(t *testing.T) {
	const hubID = "hub-workdir-quota"
	storeRoot := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: storeRoot})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	quotaBuster := &quotaBusterConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(quotaBuster))

	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-q", agentID: "ag-1", runID: "run-quota",
		harness: "antigravity", relPath: ".gemini/antigravity/state.vscdb", generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("tiny-snapshot"), // rounds up to 1 MiB RLIMIT_FSIZE & WorkDir cap
		committedAt:    tCommit,
	})

	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ParseFailedRuns != 1 || sum.ConvertedRuns != 0 {
		t.Fatalf("expected 1 parse_failed run on WorkDir quota overrun, got %+v", sum)
	}
	if !strings.Contains(sum.Runs[0].MarkerPath, "/attempt.") {
		t.Fatalf("expected attempt-counted marker, got %q (err=%s)", sum.Runs[0].MarkerPath, sum.Runs[0].Error)
	}
}

type quotaBusterConverter struct {
	harness string
	pv      string
}

func (c *quotaBusterConverter) Harness() string       { return c.harness }
func (c *quotaBusterConverter) ParserVersion() string     { return c.pv }
func (c *quotaBusterConverter) ATIFSchemaVersion() string { return telemetrycontract.ATIFSchemaVersionV18 }
func (c *quotaBusterConverter) Convert(_ context.Context, in convert.Input, emit func(convert.Record) error) error {
	// Write two 700 KiB files (each < 1 MiB RLIMIT_FSIZE, total 1.4 MiB > 1 MiB WorkDir cap).
	chunk := bytes.Repeat([]byte("A"), 700*1024)
	if err := os.WriteFile(filepath.Join(in.WorkDir, "a.tmp"), chunk, 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(in.WorkDir, "b.tmp"), chunk, 0o600); err != nil {
		return err
	}
	return nil
}

// TestConvertJob_SnapshotBadFallbackGenerationSkipped verifies that when the
// newest complete snapshot generation is valid, a corrupt or malformed older
// fallback generation is skipped rather than failing the run.
func TestConvertJob_SnapshotBadFallbackGenerationSkipped(t *testing.T) {
	const hubID = "hub-snap-bad-fallback"
	const relPath = ".gemini/antigravity/state.vscdb"
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	// Run 1: gen 2 valid, gen 1 bad whole-file SHA, gen 0 valid -> passes [2, 0].
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-fb", agentID: "ag-1", runID: "run-bad-fb-sha",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("gen0-ok"), committedAt: tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-fb", agentID: "ag-1", runID: "run-bad-fb-sha",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod:      telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:         []byte("gen1-bad-sha"),
		overrideArtifactSHA: "0000000000000000000000000000000000000000000000000000000000000000",
		committedAt:         tCommit.Add(time.Minute),
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-fb", agentID: "ag-1", runID: "run-bad-fb-sha",
		harness: "antigravity", relPath: relPath, generation: 2,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("gen2-ok"), committedAt: tCommit.Add(2 * time.Minute),
	})

	// Run 2: gen 1 valid, gen 0 missing artifact_sha256 -> passes [1].
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-fb", agentID: "ag-2", runID: "run-bad-fb-manifest",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod:  telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:     []byte("gen0-no-sha"),
		omitArtifactSHA: true,
		committedAt:     tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-fb", agentID: "ag-2", runID: "run-bad-fb-manifest",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("gen1-ok"), committedAt: tCommit.Add(time.Minute),
	})

	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		Settle:    0,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("expected 2 converted runs skipping bad fallbacks, got %+v", sum)
	}
	if sum.SkippedCorruptGenerations != 2 {
		t.Fatalf("expected summary SkippedCorruptGenerations=2, got %d", sum.SkippedCorruptGenerations)
	}
	for _, r := range sum.Runs {
		if r.SkippedCorruptGenerations != 1 {
			t.Errorf("%s SkippedCorruptGenerations = %d, want 1", r.RunID, r.SkippedCorruptGenerations)
		}
		if r.NewestSnapshotGenerationSkipped {
			t.Errorf("%s NewestSnapshotGenerationSkipped = true, want false (newest gen was valid)", r.RunID)
		}
	}
	if sum.NewestSnapshotGenerationsSkipped != 0 {
		t.Errorf("summary NewestSnapshotGenerationsSkipped = %d, want 0", sum.NewestSnapshotGenerationsSkipped)
	}
	obs1 := fakeConv.observedByRun["run-bad-fb-sha"]
	if len(obs1) != 2 || obs1[0].Generation != 2 || obs1[1].Generation != 0 {
		t.Fatalf("run-bad-fb-sha expected generations [2, 0], got %+v", obs1)
	}
	obs2 := fakeConv.observedByRun["run-bad-fb-manifest"]
	if len(obs2) != 1 || obs2[0].Generation != 1 {
		t.Fatalf("run-bad-fb-manifest expected generation [1], got %+v", obs2)
	}
}

// TestSpoolIntegrity_OverlongNamedStepLineClassifiedPermanent verifies that a
// tampered named step spool containing an over-long line (>1 MiB) is classified
// as permanent spool_integrity rather than transient.
func TestSpoolIntegrity_OverlongNamedStepLineClassifiedPermanent(t *testing.T) {
	dir := t.TempDir()
	namedStepPath := filepath.Join(dir, "sess-0065.jsonl")
	overlong := append(bytes.Repeat([]byte("x"), telemetrycontract.MaxNormalizerLineBytes+4096), '\n')
	if err := os.WriteFile(namedStepPath, overlong, 0o600); err != nil {
		t.Fatalf("write overlong step file: %v", err)
	}
	sa := &stream.SessionAccum{
		Meta: telemetrycontract.SessionMeta{
			SessionID:          "s-65",
			NativeRelativePath: ".gemini/antigravity-cli/brain/s-65/.system_generated/logs/transcript_full.jsonl",
			Agent:              telemetrycontract.ATIFAgent{Name: "antigravity", Version: "1.0"},
		},
		StepsFile:   namedStepPath,
		StepsBytes:  10,
		StepsSHA256: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		StepCount:   1,
	}
	var out bytes.Buffer
	_, _, err := stream.BuildAndValidateATIFToHandle(sa, l1.RunAttribution{ProjectID: "p", AgentID: "a", RunID: "r"}, "antigravity-1", &out)
	if !errors.Is(err, stream.ErrSpoolIntegrity) {
		t.Fatalf("expected stream.ErrSpoolIntegrity on over-long named step line, got %v", err)
	}
	if fk, fc := classifyRunFailure(err); fk != FailureKindPermanent || fc != FailureClassSpoolIntegrity {
		t.Fatalf("expected (%q, %q), got (%q, %q)", FailureKindPermanent, FailureClassSpoolIntegrity, fk, fc)
	}
}

// TestConvertJob_SnapshotCorruptBeyondKNotCounted verifies that manifest-error
// historical generations older than the K newest verified generations are NOT
// counted in SkippedCorruptGenerations and do not set
// NewestSnapshotGenerationSkipped.
func TestConvertJob_SnapshotCorruptBeyondKNotCounted(t *testing.T) {
	const hubID = "hub-snap-beyond-k"
	const relPath = ".gemini/antigravity/state.vscdb"
	tCommit := time.Date(2026, 11, 30, 4, 0, 0, 0, time.UTC)

	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	fakeConv := &fakeSnapshotConverter{harness: "antigravity", pv: "antigravity-1"}
	t.Cleanup(convert.RegisterTemporary(fakeConv))

	// gen 0 has a corrupt manifest (missing artifact_sha256), while gen 1 and
	// gen 2 are valid and K=2 -> gen 0 is beyond K and must not be counted.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-bk", agentID: "ag-1", runID: "run-beyond-k",
		harness: "antigravity", relPath: relPath, generation: 0,
		snapshotMethod:  telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:     []byte("gen0-corrupt-manifest"),
		omitArtifactSHA: true,
		committedAt:     tCommit,
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-bk", agentID: "ag-1", runID: "run-beyond-k",
		harness: "antigravity", relPath: relPath, generation: 1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("gen1-ok"),
		committedAt:    tCommit.Add(time.Minute),
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-bk", agentID: "ag-1", runID: "run-beyond-k",
		harness: "antigravity", relPath: relPath, generation: 2,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload:    []byte("gen2-ok"),
		committedAt:    tCommit.Add(2 * time.Minute),
	})

	sum, err := Run(context.Background(), Options{
		Storage:                loc,
		HubID:                  hubID,
		Settle:                 0,
		SettleSet:              true,
		MaxSnapshotGenerations: 2,
		Now:                    func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:               &registryDispatchExecutor{},
		InProcess:              true,
	})
	if err != nil {
		t.Fatalf("Run fatal err: %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
		t.Fatalf("expected 1 converted run, got %+v", sum)
	}
	if sum.SkippedCorruptGenerations != 0 || sum.Runs[0].SkippedCorruptGenerations != 0 {
		t.Fatalf("expected 0 SkippedCorruptGenerations for corrupt gen beyond K, got summary=%d run=%d",
			sum.SkippedCorruptGenerations, sum.Runs[0].SkippedCorruptGenerations)
	}
	if sum.NewestSnapshotGenerationsSkipped != 0 || sum.Runs[0].NewestSnapshotGenerationSkipped {
		t.Fatalf("expected NewestSnapshotGenerationSkipped=false, got summary=%d run=%v",
			sum.NewestSnapshotGenerationsSkipped, sum.Runs[0].NewestSnapshotGenerationSkipped)
	}
	obs := fakeConv.observedByRun["run-beyond-k"]
	if len(obs) != 2 || obs[0].Generation != 2 || obs[1].Generation != 1 {
		t.Fatalf("expected generations [2, 1], got %+v", obs)
	}
}

type reassembleMemStorage struct {
	storage.Storage
	blobs map[string][]byte
}

func (s *reassembleMemStorage) Download(_ context.Context, objectPath string) (io.ReadCloser, *storage.Object, error) {
	b, ok := s.blobs[objectPath]
	if !ok {
		return nil, nil, storage.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), &storage.Object{Name: objectPath, Size: int64(len(b))}, nil
}

// TestReassembleSegments_DiscardedCorruptGenerationDoesNotLeakRunCap verifies
// that bytes from a discarded corrupt whole-file generation do not consume the
// per-run DefaultTrajectoryMaxRunRawBytes budget and starve healthy fallback
// generations.
func TestReassembleSegments_DiscardedCorruptGenerationDoesNotLeakRunCap(t *testing.T) {
	const segLen = telemetrycontract.DefaultTrajectoryMaxSegmentRawBytes            // 16 MiB
	const numSegs = int(telemetrycontract.DefaultTrajectoryMaxRunRawBytes / segLen) // 128 * 16 MiB = 2 GiB

	zeroChunk := make([]byte, segLen)
	chunkHash := sha256.Sum256(zeroChunk)
	chunkSHA := hex.EncodeToString(chunkHash[:])
	var gzBuf bytes.Buffer
	gw := gzip.NewWriter(&gzBuf)
	if _, err := gw.Write(zeroChunk); err != nil {
		t.Fatalf("gzip zeroChunk: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip zeroChunk: %v", err)
	}
	zeroChunkGZ := gzBuf.Bytes()

	goodRaw := bytes.Repeat([]byte("a"), 100)
	goodHash := sha256.Sum256(goodRaw)
	goodSHA := hex.EncodeToString(goodHash[:])
	var goodGZBuf bytes.Buffer
	ggw := gzip.NewWriter(&goodGZBuf)
	if _, err := ggw.Write(goodRaw); err != nil {
		t.Fatalf("gzip goodRaw: %v", err)
	}
	if err := ggw.Close(); err != nil {
		t.Fatalf("close gzip goodRaw: %v", err)
	}
	goodGZ := goodGZBuf.Bytes()

	blobs := make(map[string][]byte, numSegs+1)
	segs := make([]VerifiedSegment, 0, numSegs+1)

	gen1Total := int64(numSegs) * segLen
	wrongWholeSHA := strings.Repeat("0", 64)
	artPath := ".gemini/antigravity-cli/conversations/conv.db"

	// Generation 1 (newest, corrupt whole-file artifact_sha256): 2 GiB across 128 valid segments.
	for i := 0; i < numSegs; i++ {
		objPath := fmt.Sprintf("gen1/seg-%04d.gz", i)
		blobs[objPath] = zeroChunkGZ
		start := int64(i) * segLen
		sz := gen1Total
		segs = append(segs, VerifiedSegment{
			ListedPath: objPath,
			Manifest: l1.SegmentManifest{
				NativeRelativePath: artPath,
				ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     "sqlite_backup",
				Generation:         1,
				ByteStart:          start,
				ByteEnd:            start + segLen,
				RawSHA256:          chunkSHA,
				ArtifactSize:       &sz,
				ArtifactSHA256:     wrongWholeSHA,
			},
		})
	}

	// Generation 0 (healthy fallback): 100 bytes, valid raw_sha256 and artifact_sha256.
	goodObjPath := "gen0/seg-0000.gz"
	blobs[goodObjPath] = goodGZ
	goodSz := int64(len(goodRaw))
	segs = append(segs, VerifiedSegment{
		ListedPath: goodObjPath,
		Manifest: l1.SegmentManifest{
			NativeRelativePath: artPath,
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     "sqlite_backup",
			Generation:         0,
			ByteStart:          0,
			ByteEnd:            goodSz,
			RawSHA256:          goodSHA,
			ArtifactSize:       &goodSz,
			ArtifactSHA256:     goodSHA,
		},
	})

	stor := &reassembleMemStorage{blobs: blobs}
	arts, stats, err := reassembleSegments(context.Background(), stor, segs, t.TempDir(), 3)
	if err != nil {
		t.Fatalf("expected healthy fallback gen 0 to succeed after discarding corrupt gen 1, got err: %v", err)
	}
	if len(arts) != 1 || arts[0].Generation != 0 || arts[0].Size != goodSz {
		t.Fatalf("expected 1 kept artifact (gen 0, size %d), got %+v", goodSz, arts)
	}
	if stats.skippedCorruptGenerations != 1 || !stats.newestSnapshotGenerationSkipped {
		t.Fatalf("expected skippedCorruptGenerations=1 and newestSnapshotGenerationSkipped=true, got %+v", stats)
	}
}
