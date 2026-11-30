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
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/l1"
)

// TestConvertJob_SessionKeyCollisionDisambiguatesDeterministically verifies
// contract-v3 §G: when two ATIF-emitting sessions in one run share a
// native_relative_path, the first in deterministic order keeps
// sha256(path)[:16] and the second uses sha256(path + "\x00" + session_id)[:16].
// Both ATIF objects are written, kittest accepts the stream, and ordering +
// output bytes are identical across 20 runs.
func TestConvertJob_SessionKeyCollisionDisambiguatesDeterministically(t *testing.T) {
	const (
		hubID   = "hub-sk-disambig"
		relPath = ".claude/projects/-workspace/shared.jsonl"
	)

	// Build a valid two-session stream sharing relPath via kit.Emitter.
	var encodedLines [][]byte
	var rawLines []string
	em, err := kit.NewEmitter(kit.Config{
		Harness:       "claude",
		ParserVersion: "claude-1",
		AgentName:     "claude-code",
	}, func(rec convert.Record) error {
		b, mErr := convert.MarshalRecord(rec)
		if mErr != nil {
			return mErr
		}
		encodedLines = append(encodedLines, b)
		rawLines = append(rawLines, string(b))
		return nil
	})
	if err != nil {
		t.Fatalf("NewEmitter: %v", err)
	}
	sessB := em.Sessions().Ensure("sess-b", relPath, false, "", "")
	sessA := em.Sessions().Ensure("sess-a", relPath, false, "", "")
	if err := em.EmitStep(sessB.SessionID, &atifv18.Step{
		StepID:  em.Sessions().NextStepID(sessB.SessionID),
		Source:  "user",
		Message: atifv18.TextMessage("hello from B"),
	}); err != nil {
		t.Fatalf("EmitStep B: %v", err)
	}
	if err := em.EmitStep(sessA.SessionID, &atifv18.Step{
		StepID:  em.Sessions().NextStepID(sessA.SessionID),
		Source:  "user",
		Message: atifv18.TextMessage("hello from A"),
	}); err != nil {
		t.Fatalf("EmitStep A: %v", err)
	}
	if err := em.EmitAllSessionMeta("2.1.0", nil); err != nil {
		t.Fatalf("EmitAllSessionMeta: %v", err)
	}

	// kittest must accept the stream via the shared convjob/stream oracle.
	kittest.ValidateOutputLines(t, "claude", encodedLines, &kittest.ConformanceOptions{
		ParserVersion: "claude-1",
	})

	allLines := append(append([]string(nil), rawLines...),
		`{"type":"parsed_offsets","offsets":{}}`,
		`{"type":"state","state":{}}`,
	)

	tCommit := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	wantKeyA := l1.SessionKey(relPath)
	wantKeyB := l1.SessionKeyWithSessionID(relPath, "sess-b")
	if wantKeyA == wantKeyB {
		t.Fatalf("expected distinct keys, both %q", wantKeyA)
	}

	var refMarkerBytes []byte
	var refATIFBytes [2][]byte
	const runs = 20
	for iter := 0; iter < runs; iter++ {
		loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: t.TempDir()})
		if err != nil {
			t.Fatalf("NewLocal: %v", err)
		}
		writeRawSegment(t, loc, testSegmentSpec{
			hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-shared",
			harness: "claude", relPath: relPath,
			raw: []byte(sectionFProbeRaw), committedAt: tCommit, v2: true,
		})
		sum, err := Run(context.Background(), Options{
			Storage:          loc,
			HubID:            hubID,
			Settle:           time.Hour,
			SettleSet:        true,
			Now:              func() time.Time { return tCommit.Add(4 * time.Hour) },
			Executor:         &staticLinesExecutor{lines: allLines},
			ConverterCommand: func(h, pv string) ([]string, error) { return []string{"/fake"}, nil },
			InProcess:        true,
		})
		if err != nil {
			t.Fatalf("iter %d: Run failed: %v", iter, err)
		}
		if sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
			t.Fatalf("iter %d: unexpected summary %+v", iter, sum)
		}
		markerBytes := readAllObject(t, loc, sum.Runs[0].MarkerPath)
		var marker l1.SessionIndex
		if err := json.Unmarshal(markerBytes, &marker); err != nil {
			t.Fatalf("iter %d: unmarshal marker: %v", iter, err)
		}
		if len(marker.Sessions) != 2 {
			t.Fatalf("iter %d: expected 2 sessions, got %+v", iter, marker.Sessions)
		}
		// OrderSessions sorts by (NativeRelativePath, HasMeta, SessionID), so
		// sess-a is always first and keeps sha256(path)[:16]; sess-b is second
		// and gets sha256(path + "\x00" + "sess-b")[:16].
		if marker.Sessions[0].SessionID != "sess-a" || marker.Sessions[1].SessionID != "sess-b" {
			t.Fatalf("iter %d: unexpected session order: [%s, %s]", iter, marker.Sessions[0].SessionID, marker.Sessions[1].SessionID)
		}
		for i, wantKey := range []string{wantKeyA, wantKeyB} {
			s := marker.Sessions[i]
			if s.ATIFObject == nil || !strings.Contains(*s.ATIFObject, "/"+wantKey+".pclaude-1.s1.atif.json.gz") {
				t.Fatalf("iter %d: session[%d] (%s) ATIFObject = %v, want key %q", iter, i, s.SessionID, s.ATIFObject, wantKey)
			}
			if s.NormalizeStatus != telemetrycontract.NormalizeStatusOK || s.StepCount != 1 {
				t.Fatalf("iter %d: session[%d] (%s) unexpected status/steps: %+v", iter, i, s.SessionID, s)
			}
			atifBytes := readAllObject(t, loc, *s.ATIFObject)
			if iter == 0 {
				refATIFBytes[i] = atifBytes
			} else if !bytes.Equal(refATIFBytes[i], atifBytes) {
				t.Fatalf("iter %d: ATIF bytes for session %s diverged from iter 0", iter, s.SessionID)
			}
		}
		if iter == 0 {
			refMarkerBytes = markerBytes
		} else if !bytes.Equal(refMarkerBytes, markerBytes) {
			t.Fatalf("iter %d: marker bytes diverged from iter 0", iter)
		}
	}
}

// TestConvertJob_ClaudeMidFileSessionSwitchEndToEnd drives a real Claude
// transcript containing a mid-file sessionId switch through convjob.Run and
// verifies both sessions get valid, distinct ATIF objects while a
// non-colliding single-session run keeps its exact legacy key.
func TestConvertJob_ClaudeMidFileSessionSwitchEndToEnd(t *testing.T) {
	const (
		hubID   = "hub-claude-switch"
		relPath = ".claude/projects/-workspace/sess-alpha.jsonl"
	)
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	// Mid-file sessionId switch: sess-alpha -> sess-beta in the same file.
	switchRaw := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-alpha","timestamp":"2026-11-29T11:50:00Z","version":"2.1.296","message":{"role":"user","content":"first session prompt"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-alpha","requestId":"req_01AAAAAAAAAAAAAAAA","timestamp":"2026-11-29T11:50:05Z","version":"2.1.296","message":{"id":"msg_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"first session reply"}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","uuid":"u2","sessionId":"sess-beta","timestamp":"2026-11-29T11:51:00Z","version":"2.1.296","message":{"role":"user","content":"second session prompt"}}`,
		`{"type":"assistant","uuid":"a2","sessionId":"sess-beta","requestId":"req_01BBBBBBBBBBBBBBBB","timestamp":"2026-11-29T11:51:05Z","version":"2.1.296","message":{"id":"msg_2","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"second session reply"}],"usage":{"input_tokens":20,"output_tokens":8}}}`,
	}, "\n") + "\n"

	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-switch",
		harness: "claude", relPath: relPath,
		raw: []byte(switchRaw), committedAt: tCommit, v2: true,
	})

	// Also write a non-colliding single-session run in the same batch.
	singleRel := ".claude/projects/-workspace/sess-single.jsonl"
	singleRaw := strings.Join([]string{
		`{"type":"user","uuid":"u1","sessionId":"sess-single","timestamp":"2026-11-29T11:50:00Z","version":"2.1.296","message":{"role":"user","content":"solo prompt"}}`,
		`{"type":"assistant","uuid":"a1","sessionId":"sess-single","requestId":"req_01CCCCCCCCCCCCCCCC","timestamp":"2026-11-29T11:50:05Z","version":"2.1.296","message":{"id":"msg_3","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"solo reply"}],"usage":{"input_tokens":7,"output_tokens":3}}}`,
	}, "\n") + "\n"
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "p1", agentID: "a1", runID: "run-single",
		harness: "claude", relPath: singleRel,
		raw: []byte(singleRaw), committedAt: tCommit, v2: true,
	})

	// Ensure claude converter is registered and use the registry-dispatching
	// in-process executor from multi_harness_e2e_test.go.
	_ = claude.New()
	sum, err := Run(context.Background(), Options{
		Storage:   loc,
		HubID:     hubID,
		BaseURI:   "file://" + filepath.Join(rootDir, hubID),
		Settle:    time.Hour,
		SettleSet: true,
		Now:       func() time.Time { return tCommit.Add(4 * time.Hour) },
		Executor:  &registryDispatchExecutor{},
		InProcess: true,
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("expected 2 converted runs, got %+v", sum)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	// Verify mid-file switch run wrote BOTH ATIF objects.
	var swMarker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, byRun["run-switch"].MarkerPath), &swMarker); err != nil {
		t.Fatalf("unmarshal switch marker: %v", err)
	}
	if len(swMarker.Sessions) != 2 {
		t.Fatalf("expected 2 sessions for mid-file switch, got %+v", swMarker.Sessions)
	}
	wantAlphaKey := l1.SessionKey(relPath)
	wantBetaKey := l1.SessionKeyWithSessionID(relPath, "sess-beta")
	for i, tc := range []struct {
		sid string
		key string
	}{
		{"sess-alpha", wantAlphaKey},
		{"sess-beta", wantBetaKey},
	} {
		s := swMarker.Sessions[i]
		if s.SessionID != tc.sid {
			t.Fatalf("session[%d].SessionID = %q, want %q", i, s.SessionID, tc.sid)
		}
		if s.ATIFObject == nil || !strings.Contains(*s.ATIFObject, "/"+tc.key+".pclaude-1.s1.atif.json.gz") {
			t.Fatalf("session[%d] (%s) ATIFObject = %v, want key %q", i, s.SessionID, s.ATIFObject, tc.key)
		}
		if s.NormalizeStatus != telemetrycontract.NormalizeStatusOK || s.StepCount != 2 {
			t.Fatalf("session[%d] (%s) unexpected status/steps: %+v", i, s.SessionID, s)
		}
		gzBytes := readAllObject(t, loc, *s.ATIFObject)
		gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
		if err != nil {
			t.Fatalf("gzip reader %s: %v", *s.ATIFObject, err)
		}
		rawATIF, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("read ATIF %s: %v", *s.ATIFObject, err)
		}
		if err := atifv18.ValidateTrajectoryJSON(rawATIF); err != nil {
			t.Fatalf("ATIF validation failed for %s: %v", s.SessionID, err)
		}
	}

	// Verify non-colliding single-session run keeps legacy sha256(path)[:16].
	var singleMarker l1.SessionIndex
	if err := json.Unmarshal(readAllObject(t, loc, byRun["run-single"].MarkerPath), &singleMarker); err != nil {
		t.Fatalf("unmarshal single marker: %v", err)
	}
	if len(singleMarker.Sessions) != 1 || singleMarker.Sessions[0].ATIFObject == nil {
		t.Fatalf("unexpected single-session marker: %+v", singleMarker.Sessions)
	}
	wantSingleKey := l1.SessionKey(singleRel)
	if !strings.Contains(*singleMarker.Sessions[0].ATIFObject, "/"+wantSingleKey+".pclaude-1.s1.atif.json.gz") {
		t.Fatalf("non-colliding run ATIFObject = %q, want legacy key %q", *singleMarker.Sessions[0].ATIFObject, wantSingleKey)
	}
}
