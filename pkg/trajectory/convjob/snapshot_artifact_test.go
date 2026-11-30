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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
)

type snapshotSegmentWriteSpec struct {
	hubID          string
	projectID      string
	agentID        string
	runID          string
	harness        string
	relPath        string
	generation     int
	snapshotMethod string
	fullPayload    []byte
	chunkSize      int
	committedAt    time.Time
	// Optional overrides to test tamper/corruption detection.
	overrideArtifactSize *int64
	overrideArtifactSHA  string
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

	for offset := 0; offset < len(spec.fullPayload) || (len(spec.fullPayload) == 0 && offset == 0); offset += chunkSize {
		end := offset + chunkSize
		if end > len(spec.fullPayload) {
			end = len(spec.fullPayload)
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

		sizeCopy := artSize
		m := telemetrycontract.TrajectorySegmentManifest{
			SchemaVersion:      telemetrycontract.TrajectoryManifestSchemaVersion,
			HubID:              spec.hubID,
			OriginHubID:        spec.hubID,
			ProjectID:          spec.projectID,
			AgentID:            spec.agentID,
			RunID:              spec.runID,
			Harness:            spec.harness,
			NativeRelativePath: spec.relPath,
			ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
			Generation:         spec.generation,
			ByteStart:          int64(offset),
			ByteEnd:            int64(end),
			RawSHA256:          hex.EncodeToString(rawSum[:]),
			CompressedSize:     int64(len(gzBytes)),
			CompressedSHA256:   hex.EncodeToString(compSum[:]),
			ContentEncoding:    telemetrycontract.TrajectoryContentEncodingGzip,
			ArtifactSize:       &sizeCopy,
			ArtifactSHA256:     fullSHAHex,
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
func (f *fakeSnapshotConverter) ParserVersion() string { return f.pv }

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
			Message: atifv18.TextMessage("snapshot converted"),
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
		Settle:    time.Hour,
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

	// Verify vacuum_into run: only gen 1 passed, right metadata, writable WorkDir, non-zero FSIZE, cleaned up.
	vacFiles := fakeConv.observedByRun["run-vacuum"]
	if len(vacFiles) != 1 {
		t.Fatalf("run-vacuum expected 1 file (latest gen 1 only), got %d: %+v", len(vacFiles), vacFiles)
	}
	if vacFiles[0].Kind != telemetrycontract.TrajectoryArtifactKindSnapshot ||
		vacFiles[0].SnapshotMethod != telemetrycontract.TrajectorySnapshotMethodVacuumInto ||
		vacFiles[0].Generation != 1 ||
		vacFiles[0].Size != int64(len(gen1Payload)) ||
		!bytes.Equal(vacFiles[0].Payload, gen1Payload) ||
		!vacFiles[0].TwoPassEqual {
		t.Fatalf("unexpected vacuum_into file observation: %+v", vacFiles[0])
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
		Settle:    time.Hour,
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
		maxBytes int64
		factor   int
		wantMiB  int
	}{
		{4096, 0, 1},            // tiny snapshot rounds up to min 1 MiB
		{10 << 20, 4, 40},       // 10 MiB * 4 = 40 MiB
		{10 << 20, 2, 20},       // custom factor 2
		{(10 << 20) + 1, 4, 41}, // rounds up
		{int64(1) << 50, 4, DefaultSingleRunMaxFileSizeMiB}, // clamped without overflow
	}
	for _, tc := range cases {
		if got := computeSnapshotFSizeMiB(tc.maxBytes, tc.factor); got != tc.wantMiB {
			t.Errorf("computeSnapshotFSizeMiB(%d, %d) = %d, want %d", tc.maxBytes, tc.factor, got, tc.wantMiB)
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
