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
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// capturingExecutor wraps a NormalizeExecutor and records the decoded
// converterRequest passed on stdin for each invocation.
type capturingExecutor struct {
	inner trajectory.NormalizeExecutor
	reqs  []converterRequest
}

func (c *capturingExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	var decoded converterRequest
	if err := json.Unmarshal(req.Input, &decoded); err == nil {
		c.reqs = append(c.reqs, decoded)
	}
	return c.inner.Execute(ctx, req)
}

// TestConvertJob_ResumedAndMultiInvocationJSONL verifies that jsonl_append
// generations starting at byte_start > 0 (resumed sessions, multi-invocation
// transcripts sharing a path across runs, and rebaselined later generations)
// reassemble and convert cleanly while reporting accurate FileOffsetBase,
// ParsedOffset, Size, and EndOffset.
func TestConvertJob_ResumedAndMultiInvocationJSONL(t *testing.T) {
	const hubID = "hub-resumed"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)

	line1 := []byte(`{"kind":"user","text":"resume turn 1"}` + "\n")
	line2 := []byte(`{"kind":"assistant","req_id":"r1","msg_id":"m1","ts":"2026-12-09T09:58:00Z","input":12,"output":6,"cache_read":0,"text":"ok1"}` + "\n")
	line3 := []byte(`{"kind":"user","text":"invocation 2"}` + "\n")
	line4 := []byte(`{"kind":"assistant","req_id":"r2","msg_id":"m2","ts":"2026-12-09T09:59:00Z","input":20,"output":8,"cache_read":4,"text":"ok2"}` + "\n")

	// Case 1: Resumed run with gen 0 starting at byte_start=4096 across two
	// contiguous delta segments.
	const resumeBase int64 = 4096
	resumedRel := ".claude/projects/-workspace/resumed-session.jsonl"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-resumed", runID: "run-resumed",
		harness: "claude", relPath: resumedRel, generation: 0, byteStart: resumeBase,
		raw: line1, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-resumed", runID: "run-resumed",
		harness: "claude", relPath: resumedRel, generation: 0, byteStart: resumeBase + int64(len(line1)),
		raw: line2, committedAt: tCommit.Add(time.Minute), v2: true,
	})

	// Case 2: Multi-invocation agent where two runs share the same native path:
	// run-inv-1 writes [0, len(inv1)), and run-inv-2 resumes at byte_start=len(inv1)
	// across two contiguous segments.
	sharedRel := ".claude/projects/-workspace/shared-multi-inv.jsonl"
	inv1 := append(append([]byte{}, line1...), line2...)
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-multi", runID: "run-inv-1",
		harness: "claude", relPath: sharedRel, generation: 0, byteStart: 0,
		raw: inv1, committedAt: tCommit, v2: true,
	})
	inv2Base := int64(len(inv1))
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-multi", runID: "run-inv-2",
		harness: "claude", relPath: sharedRel, generation: 0, byteStart: inv2Base,
		raw: line3, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-multi", runID: "run-inv-2",
		harness: "claude", relPath: sharedRel, generation: 0, byteStart: inv2Base + int64(len(line3)),
		raw: line4, committedAt: tCommit.Add(3 * time.Minute), v2: true,
	})

	// Case 3: Multi-generation jsonl_append where both gen 0 (resumed) and
	// gen 1 (e.g. policy-refusal rebaseline) start at non-zero byte offsets.
	rebasedRel := ".claude/projects/-workspace/rebased-session.jsonl"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-rebased", runID: "run-rebased",
		harness: "claude", relPath: rebasedRel, generation: 0, byteStart: 1000,
		raw: line1, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-rebased", runID: "run-rebased",
		harness: "claude", relPath: rebasedRel, generation: 1, byteStart: 5000,
		raw: line2, committedAt: tCommit.Add(time.Minute), v2: true,
	})

	capExec := &capturingExecutor{inner: &fakeClaudeExecutor{}}
	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         capExec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if sum.ConvertedRuns != 4 || sum.ParseFailedRuns != 0 || sum.ExitCode() != ExitCodeOK {
		t.Fatalf("expected 4 converted runs and 0 failures, got %+v", sum)
	}

	byRun := make(map[string]converterRequest, len(capExec.reqs))
	for _, r := range capExec.reqs {
		byRun[r.Run.RunID] = r
	}

	// Verify resumed run artifact metadata.
	resumedReq, ok := byRun["run-resumed"]
	if !ok || len(resumedReq.Artifacts) != 1 {
		t.Fatalf("run-resumed artifacts = %+v, want 1", resumedReq.Artifacts)
	}
	art := resumedReq.Artifacts[0]
	wantSize := int64(len(line1) + len(line2))
	if art.FileOffsetBase != resumeBase || art.ParsedOffset != resumeBase {
		t.Errorf("run-resumed offsets: FileOffsetBase=%d ParsedOffset=%d, want both %d", art.FileOffsetBase, art.ParsedOffset, resumeBase)
	}
	if art.Size != wantSize {
		t.Errorf("run-resumed Size=%d, want %d", art.Size, wantSize)
	}
	if art.EndOffset != resumeBase+wantSize {
		t.Errorf("run-resumed EndOffset=%d, want %d", art.EndOffset, resumeBase+wantSize)
	}

	// Verify second invocation artifact metadata.
	inv2Req, ok := byRun["run-inv-2"]
	if !ok || len(inv2Req.Artifacts) != 1 {
		t.Fatalf("run-inv-2 artifacts = %+v, want 1", inv2Req.Artifacts)
	}
	inv2Art := inv2Req.Artifacts[0]
	wantInv2Size := int64(len(line3) + len(line4))
	if inv2Art.FileOffsetBase != inv2Base || inv2Art.ParsedOffset != inv2Base || inv2Art.Size != wantInv2Size || inv2Art.EndOffset != inv2Base+wantInv2Size {
		t.Errorf("run-inv-2 artifact = %+v, want base=%d size=%d end=%d", inv2Art, inv2Base, wantInv2Size, inv2Base+wantInv2Size)
	}

	// Verify rebaselined run preserves ascending generation order and per-gen bases.
	rebasedReq, ok := byRun["run-rebased"]
	if !ok || len(rebasedReq.Artifacts) != 2 {
		t.Fatalf("run-rebased artifacts = %+v, want 2", rebasedReq.Artifacts)
	}
	if rebasedReq.Artifacts[0].Generation != 0 || rebasedReq.Artifacts[0].FileOffsetBase != 1000 || rebasedReq.Artifacts[0].Size != int64(len(line1)) {
		t.Errorf("run-rebased gen 0 = %+v", rebasedReq.Artifacts[0])
	}
	if rebasedReq.Artifacts[1].Generation != 1 || rebasedReq.Artifacts[1].FileOffsetBase != 5000 || rebasedReq.Artifacts[1].Size != int64(len(line2)) {
		t.Errorf("run-rebased gen 1 = %+v", rebasedReq.Artifacts[1])
	}
}

func makeTestGzipBlob(t *testing.T, raw []byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	sum := sha256.Sum256(raw)
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

// TestReassembleSegments_ResumedJSONLContiguityEnforcement verifies that
// accepting a non-zero starting byte_start for jsonl_append does not weaken
// detection of gaps, overlaps, duplicate offsets, inverted byte ranges,
// negative offsets, or incomplete whole-file snapshots.
func TestReassembleSegments_ResumedJSONLContiguityEnforcement(t *testing.T) {
	segA := []byte(`{"kind":"user","text":"alpha"}` + "\n")
	segB := []byte(`{"kind":"user","text":"beta"}` + "\n")
	gzA, shaA := makeTestGzipBlob(t, segA)
	gzB, shaB := makeTestGzipBlob(t, segB)
	lenA := int64(len(segA))
	lenB := int64(len(segB))
	const base int64 = 4096
	const relPath = ".claude/projects/-workspace/session.jsonl"

	t.Run("contiguous_resumed_succeeds", func(t *testing.T) {
		blobs := map[string][]byte{"g0/a.gz": gzA, "g0/b.gz": gzB}
		// Supply segments in reverse slice order to verify sorting + contiguity.
		segs := []VerifiedSegment{
			{
				ListedPath: "g0/b.gz",
				Manifest: l1.SegmentManifest{
					NativeRelativePath: relPath,
					ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Generation:         0,
					ByteStart:          base + lenA,
					ByteEnd:            base + lenA + lenB,
					RawSHA256:          shaB,
				},
			},
			{
				ListedPath: "g0/a.gz",
				Manifest: l1.SegmentManifest{
					NativeRelativePath: relPath,
					ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Generation:         0,
					ByteStart:          base,
					ByteEnd:            base + lenA,
					RawSHA256:          shaA,
				},
			},
		}
		arts, _, err := reassembleSegments(context.Background(), &reassembleMemStorage{blobs: blobs}, segs, t.TempDir(), 3)
		if err != nil {
			t.Fatalf("expected contiguous resumed segments to succeed, got: %v", err)
		}
		if len(arts) != 1 {
			t.Fatalf("got %d artifacts, want 1", len(arts))
		}
		if arts[0].FileOffsetBase != base || arts[0].ParsedOffset != base || arts[0].Size != lenA+lenB || arts[0].EndOffset != base+lenA+lenB {
			t.Fatalf("unexpected artifact metadata: %+v", arts[0])
		}
	})

	cases := []struct {
		name       string
		segs       []VerifiedSegment
		wantSubstr string
	}{
		{
			name: "gap_inside_resumed_run",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base + lenA,
						RawSHA256:          shaA,
					},
				},
				{
					ListedPath: "g0/b.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base + lenA + 10,
						ByteEnd:            base + lenA + 10 + lenB,
						RawSHA256:          shaB,
					},
				},
			},
			wantSubstr: "contiguity error",
		},
		{
			name: "overlap_inside_resumed_run",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base + lenA,
						RawSHA256:          shaA,
					},
				},
				{
					ListedPath: "g0/b.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base + lenA - 5,
						ByteEnd:            base + lenA - 5 + lenB,
						RawSHA256:          shaB,
					},
				},
			},
			wantSubstr: "contiguity error",
		},
		{
			name: "duplicate_byte_start_inside_resumed_run",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base + lenA,
						RawSHA256:          shaA,
					},
				},
				{
					ListedPath: "g0/b.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base + lenB,
						RawSHA256:          shaB,
					},
				},
			},
			wantSubstr: "contiguity error",
		},
		{
			name: "inverted_byte_range",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base - 1,
						RawSHA256:          shaA,
					},
				},
			},
			wantSubstr: "invalid byte range",
		},
		{
			name: "negative_byte_start",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: relPath,
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Generation:         0,
						ByteStart:          -10,
						ByteEnd:            lenA - 10,
						RawSHA256:          shaA,
					},
				},
			},
			wantSubstr: "negative byte_start",
		},
		{
			name: "snapshot_nonzero_byte_start_still_rejected",
			segs: []VerifiedSegment{
				{
					ListedPath: "g0/a.gz",
					Manifest: l1.SegmentManifest{
						NativeRelativePath: ".gemini/state.vscdb",
						ArtifactKind:       telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     "vacuum_into",
						Generation:         0,
						ByteStart:          base,
						ByteEnd:            base + lenA,
						RawSHA256:          shaA,
						ArtifactSize:       &lenA,
						ArtifactSHA256:     shaA,
					},
				},
			},
			wantSubstr: "has no complete generation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blobs := map[string][]byte{"g0/a.gz": gzA, "g0/b.gz": gzB}
			_, _, err := reassembleSegments(context.Background(), &reassembleMemStorage{blobs: blobs}, tc.segs, t.TempDir(), 3)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			var ce *classifiedRunError
			if !errors.As(err, &ce) || ce.kind != FailureKindPermanent || ce.class != FailureClassReassemblyInvalid {
				t.Fatalf("expected permanent FailureClassReassemblyInvalid, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}

// TestConvertJob_ResumedJSONL_ATIFV2 verifies that resumed / mid-file
// jsonl_append generations (byte_start > 0) reassemble and convert cleanly
// under ATIF-v2.0 (claude-2) without assuming a session header at byte 0.
func TestConvertJob_ResumedJSONL_ATIFV2(t *testing.T) {
	const (
		hubID      = "hub-resumed-v2"
		resumeBase = int64(8192)
		relPath    = ".claude/projects/-workspace/resumed-v2.jsonl"
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)

	seg1 := []byte(`{"type":"user","uuid":"u1","sessionId":"sess-resumed-v2","timestamp":"2026-12-10T13:55:00Z","message":{"role":"user","content":"continue work"}}` + "\n")
	seg2 := []byte(`{"type":"assistant","uuid":"a1","requestId":"req_011CV1ResumeV2Test000001","sessionId":"sess-resumed-v2","timestamp":"2026-12-10T13:55:01Z","message":{"id":"msg_resv2","role":"assistant","model":"claude-sonnet-4-6","stop_reason":"end_turn","content":[{"type":"text","text":"continuing"}],"usage":{"input_tokens":80,"output_tokens":12,"cache_read_input_tokens":40,"cache_creation_input_tokens":10}}}` + "\n")

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-resumed-v2", runID: "run-resumed-v2",
		harness: "claude", relPath: relPath, generation: 0, byteStart: resumeBase,
		raw: seg1, committedAt: tCommit, v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a-resumed-v2", runID: "run-resumed-v2",
		harness: "claude", relPath: relPath, generation: 0, byteStart: resumeBase + int64(len(seg1)),
		raw: seg2, committedAt: tCommit.Add(time.Minute), v2: true,
	})

	capExec := &capturingExecutor{inner: &registryDispatchExecutor{}}
	sum, err := Run(context.Background(), Options{
		Storage:          loc,
		HubID:            hubID,
		ATIFVersion:      "v2.0",
		Settle:           time.Hour,
		SettleSet:        true,
		Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:         capExec,
		ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/in-process", h, pv}, nil },
	})
	if err != nil {
		t.Fatalf("Run(v2.0 resumed): %v", err)
	}
	if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
		t.Fatalf("expected 1 converted run, got %+v", sum)
	}
	if sum.Runs[0].ParserVersion != "claude-2" {
		t.Fatalf("parser_version = %q, want claude-2", sum.Runs[0].ParserVersion)
	}
	if len(capExec.reqs) != 1 || len(capExec.reqs[0].Artifacts) != 1 {
		t.Fatalf("unexpected captured requests: %+v", capExec.reqs)
	}
	art := capExec.reqs[0].Artifacts[0]
	wantSize := int64(len(seg1) + len(seg2))
	if art.FileOffsetBase != resumeBase || art.ParsedOffset != resumeBase || art.Size != wantSize || art.EndOffset != resumeBase+wantSize {
		t.Fatalf("resumed v2 artifact = %+v, want base=%d size=%d end=%d", art, resumeBase, wantSize, resumeBase+wantSize)
	}
	markerPath := l1.CompletionMarkerObjectPath(hubID, "p1", "a-resumed-v2", "run-resumed-v2", "claude-2", 2)
	var idx l1.SessionIndex
	if err := json.Unmarshal(readStorageObject(t, loc, markerPath), &idx); err != nil {
		t.Fatalf("unmarshal v2 SessionIndex: %v", err)
	}
	if idx.ATIFSchemaVersion != telemetrycontract.ATIFSchemaVersionV20 || idx.FileFormat != telemetrycontract.ATIFFileFormatJSONL {
		t.Fatalf("unexpected v2 SessionIndex metadata: schema=%q format=%q", idx.ATIFSchemaVersion, idx.FileFormat)
	}
	if len(idx.Sessions) != 1 || idx.Sessions[0].StepCount != 2 || idx.Sessions[0].ATIFObject == nil || !strings.HasSuffix(*idx.Sessions[0].ATIFObject, ".atif.jsonl.gz") {
		t.Fatalf("unexpected v2 resumed session entry: %+v", idx.Sessions)
	}
}
