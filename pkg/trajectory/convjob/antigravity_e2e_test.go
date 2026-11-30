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
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/trajectory"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity" // register built-in antigravity converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"      // register built-in claude converter
	"google.golang.org/protobuf/encoding/protowire"
	_ "modernc.org/sqlite"
)

// snapshotAwareDispatchExecutor mirrors registryDispatchExecutor while also
// supplying convert.Input.WorkDir and convert.File.Kind/Size for snapshot runs
// (matching the convsnap converter interface).
type snapshotAwareDispatchExecutor struct {
	workDir string
}

func (e *snapshotAwareDispatchExecutor) Execute(ctx context.Context, req trajectory.NormalizeExecRequest) (*trajectory.NormalizeExecResult, error) {
	var in converterRequest
	if err := json.Unmarshal(req.Input, &in); err != nil {
		return nil, fmt.Errorf("decode request: %w", err)
	}
	conv, ok := convert.Lookup(in.Harness, in.ParserVersion)
	if !ok {
		return &trajectory.NormalizeExecResult{
			ExitCode: 1,
			Stderr:   []byte(fmt.Sprintf("no converter registered for harness %q parser_version %q", in.Harness, in.ParserVersion)),
		}, nil
	}

	var files []convert.File
	var opened []*os.File
	defer func() {
		for _, f := range opened {
			_ = f.Close()
		}
	}()
	offsets := make(map[string]int64, len(in.Artifacts))
	hasSnapshot := false
	for _, art := range in.Artifacts {
		f, err := os.Open(art.Path)
		if err != nil {
			return &trajectory.NormalizeExecResult{ExitCode: 1, Stderr: []byte(err.Error())}, nil
		}
		opened = append(opened, f)
		kind := art.Kind
		if strings.HasSuffix(art.Key, ".db") {
			kind = telemetrycontract.TrajectoryArtifactKindSnapshot
			hasSnapshot = true
		}
		files = append(files, convert.File{
			NativeRelativePath: art.Key,
			Kind:               kind,
			Generation:         art.Generation,
			Size:               art.EndOffset,
			Reader:             f,
			EndOffset:          art.EndOffset,
		})
		offsets[art.Key] = art.EndOffset
	}

	var outLines [][]byte
	emitLine := func(b []byte) error {
		if len(b) == 0 {
			return nil
		}
		if req.OnStdoutLine != nil {
			return req.OnStdoutLine(b)
		}
		outLines = append(outLines, b)
		return nil
	}

	convIn := convert.Input{
		Files:          files,
		HarnessVersion: in.HarnessVersion,
		RunID:          in.Run.RunID,
		AgentID:        in.Run.AgentID,
	}
	if hasSnapshot {
		convIn.WorkDir = e.workDir
	}
	err := conv.Convert(ctx, convIn, func(rec convert.Record) error {
		b, err := convert.MarshalRecord(rec)
		if err != nil {
			return err
		}
		return emitLine(b)
	})
	if err != nil {
		return &trajectory.NormalizeExecResult{ExitCode: 1, Stderr: []byte(err.Error())}, nil
	}

	po, _ := json.Marshal(map[string]any{"type": "parsed_offsets", "offsets": offsets})
	if err := emitLine(po); err != nil {
		return nil, err
	}
	st, _ := json.Marshal(map[string]any{"type": "state", "state": map[string]any{}})
	if err := emitLine(st); err != nil {
		return nil, err
	}

	return &trajectory.NormalizeExecResult{ExitCode: 0, StdoutLines: outLines}, nil
}

func buildE2EAntigravityDB(t *testing.T, tsSecs uint64) []byte {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "e2e-agy.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	// Build minimal agy 1.5.18 step_metadata protobuf for step idx=1.
	var usage []byte
	usage = protowire.AppendTag(usage, 1, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 1466)
	usage = protowire.AppendTag(usage, 2, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 17943)
	usage = protowire.AppendTag(usage, 3, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 283)
	usage = protowire.AppendTag(usage, 9, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 121)
	usage = protowire.AppendTag(usage, 10, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 162)
	usage = protowire.AppendTag(usage, 11, protowire.BytesType)
	usage = protowire.AppendString(usage, "req-e2e-agy-1")

	var ts []byte
	ts = protowire.AppendTag(ts, 1, protowire.VarintType)
	ts = protowire.AppendVarint(ts, tsSecs)

	var modelMsg []byte
	modelMsg = protowire.AppendTag(modelMsg, 1, protowire.VarintType)
	modelMsg = protowire.AppendVarint(modelMsg, 1466)
	modelMsg = protowire.AppendTag(modelMsg, 12, protowire.BytesType)
	modelMsg = protowire.AppendString(modelMsg, "gemini-4-neon")

	var meta []byte
	meta = protowire.AppendTag(meta, 1, protowire.BytesType)
	meta = protowire.AppendBytes(meta, ts)
	meta = protowire.AppendTag(meta, 9, protowire.BytesType)
	meta = protowire.AppendBytes(meta, usage)
	meta = protowire.AppendTag(meta, 24, protowire.BytesType)
	meta = protowire.AppendBytes(meta, modelMsg)

	if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (1, 15, ?)`, meta); err != nil {
		t.Fatalf("insert step: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	b, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read sqlite: %v", err)
	}
	return b
}

// TestAntigravityAndClaudeLocalStorageEndToEnd converts a real Antigravity run
// (SQLite conversation DB + brain transcript_full.jsonl) alongside a Claude run
// end to end through convjob.Run over LocalStorage.
func TestAntigravityAndClaudeLocalStorageEndToEnd(t *testing.T) {
	const hubID = "hub-agy-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	claudeFixture, err := os.ReadFile(filepath.Join("..", "convert", "claude", "testdata", "sess-alpha.jsonl"))
	if err != nil {
		t.Fatalf("read claude fixture: %v", err)
	}
	agyTranscript, err := os.ReadFile(filepath.Join("..", "convert", "antigravity", "testdata", "transcript_session.jsonl"))
	if err != nil {
		t.Fatalf("read antigravity fixture: %v", err)
	}
	tCommit := time.Date(2026, 11, 26, 13, 33, 25, 0, time.UTC)
	agyDB := buildE2EAntigravityDB(t, uint64(tCommit.Unix()))

	// 1. Claude run.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeFixture, committedAt: tCommit, v2: true,
	})

	// 2. Antigravity run (SQLite DB snapshot + transcript_full.jsonl).
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-e2e",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/conversations/conv-e2e-1.db",
		generation: 0, byteStart: 0, raw: agyDB, committedAt: tCommit.Add(time.Minute), v2: true,
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-e2e",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/brain/conv-e2e-1/.system_generated/logs/transcript_full.jsonl",
		generation: 0, byteStart: 0, raw: agyTranscript, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	exec := &snapshotAwareDispatchExecutor{workDir: t.TempDir()}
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
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary counts: discovered=%d converted=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	claudeOut := byRun["run-claude-e2e"]
	if claudeOut.Status != RunStatusConverted || claudeOut.Harness != "claude" || claudeOut.ParserVersion != "claude-1" {
		t.Fatalf("unexpected claude outcome: %+v", claudeOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-claude", "run-claude-e2e", "claude", "claude-1", 1, claudeOut.DT)

	agyOut := byRun["run-agy-e2e"]
	if agyOut.Status != RunStatusConverted || agyOut.Harness != "antigravity" || agyOut.ParserVersion != "antigravity-1" || agyOut.UsageRecordCount != 1 {
		t.Fatalf("unexpected antigravity outcome: %+v", agyOut)
	}
	// InventorySeq is 2 (two raw segments: .db + transcript_full.jsonl).
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-agy", "run-agy-e2e", "antigravity", "antigravity-1", 2, agyOut.DT)
}
