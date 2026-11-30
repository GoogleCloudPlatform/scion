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
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity" // register built-in antigravity converter
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/claude"      // register built-in claude converter
	"google.golang.org/protobuf/encoding/protowire"
	_ "modernc.org/sqlite"
)

func encodeE2EAntigravityStepMeta(tsSecs, input, output, reasoning, nonReason uint64, reqID string) []byte {
	var usage []byte
	usage = protowire.AppendTag(usage, 1, protowire.VarintType)
	usage = protowire.AppendVarint(usage, 1466)
	usage = protowire.AppendTag(usage, 2, protowire.VarintType)
	usage = protowire.AppendVarint(usage, input)
	usage = protowire.AppendTag(usage, 3, protowire.VarintType)
	usage = protowire.AppendVarint(usage, output)
	usage = protowire.AppendTag(usage, 9, protowire.VarintType)
	usage = protowire.AppendVarint(usage, reasoning)
	usage = protowire.AppendTag(usage, 10, protowire.VarintType)
	usage = protowire.AppendVarint(usage, nonReason)
	usage = protowire.AppendTag(usage, 11, protowire.BytesType)
	usage = protowire.AppendString(usage, reqID)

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
	return meta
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
	meta := encodeE2EAntigravityStepMeta(tsSecs, 17943, 283, 121, 162, "req-e2e-agy-1")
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

func buildE2EAntigravityRawCopyTarWithWAL(t *testing.T, tsSecs uint64) []byte {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "e2e-agy-wal.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;`); err != nil {
		t.Fatalf("enable wal: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	baseMeta := encodeE2EAntigravityStepMeta(tsSecs, 1000, 100, 30, 70, "req-e2e-wal-base")
	if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (1, 15, ?)`, baseMeta); err != nil {
		t.Fatalf("insert base step: %v", err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	walMeta := encodeE2EAntigravityStepMeta(tsSecs+10, 2500, 200, 50, 150, "req-e2e-wal-tail")
	if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (4, 15, ?)`, walMeta); err != nil {
		t.Fatalf("insert wal step: %v", err)
	}

	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatalf("read wal: %v", err)
	}
	if len(walBytes) == 0 {
		t.Fatal("expected non-empty -wal file")
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"db", dbBytes},
		{"wal", walBytes},
	} {
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg,
			Name:     entry.name,
			Size:     int64(len(entry.data)),
			Mode:     0o600,
			ModTime:  time.Unix(0, 0).UTC(),
			Format:   tar.FormatUSTAR,
		}); err != nil {
			t.Fatalf("write tar header %s: %v", entry.name, err)
		}
		if _, err := tw.Write(entry.data); err != nil {
			t.Fatalf("write tar body %s: %v", entry.name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

// TestAntigravityAndClaudeLocalStorageEndToEnd drives real Antigravity runs
// (one vacuum_into multi-segment snapshot + transcript, and one raw_copy_tar
// snapshot with WAL + transcript) alongside a Claude run end to end through
// convjob.Run and the real registryDispatchExecutor (which forwards job-side
// Kind, SnapshotMethod, Size, and WorkDir directly from convjob's snapshot
// reassembly path).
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
	agyTarWAL := buildE2EAntigravityRawCopyTarWithWAL(t, uint64(tCommit.Unix()))

	// 1. Claude run.
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-claude", runID: "run-claude-e2e",
		harness: "claude", relPath: ".claude/projects/-workspace/sess-alpha.jsonl",
		generation: 0, byteStart: 0, raw: claudeFixture, committedAt: tCommit, v2: true,
	})

	// 2. Antigravity run with vacuum_into snapshot (split into 2 segments) + transcript.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-vacuum",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/conversations/conv-e2e-vac.db",
		generation: 0, snapshotMethod: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		fullPayload: agyDB, chunkSize: len(agyDB)/2 + 1, committedAt: tCommit.Add(time.Minute),
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-vacuum",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/brain/conv-e2e-vac/.system_generated/logs/transcript_full.jsonl",
		generation: 0, byteStart: 0, raw: agyTranscript, committedAt: tCommit.Add(2 * time.Minute), v2: true,
	})

	// 3. Antigravity run with raw_copy_tar (db + wal) snapshot + transcript.
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-tarwal",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/conversations/conv-e2e-wal.db",
		generation: 0, snapshotMethod: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		fullPayload: agyTarWAL, chunkSize: len(agyTarWAL)/2 + 1, committedAt: tCommit.Add(3 * time.Minute),
	})
	writeRawSegment(t, loc, testSegmentSpec{
		hubID: hubID, projectID: "proj-e2e", agentID: "agent-agy", runID: "run-agy-tarwal",
		harness: "antigravity", relPath: ".gemini/antigravity-cli/brain/conv-e2e-wal/.system_generated/logs/transcript_full.jsonl",
		generation: 0, byteStart: 0, raw: agyTranscript, committedAt: tCommit.Add(4 * time.Minute), v2: true,
	})

	exec := &registryDispatchExecutor{}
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
	if sum.DiscoveredRuns != 3 || sum.ConvertedRuns != 3 || sum.ParseFailedRuns != 0 {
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

	// vacuum_into run: 2 snapshot segments + 1 transcript segment => InventorySeq = 3, 1 usage record.
	vacOut := byRun["run-agy-vacuum"]
	if vacOut.Status != RunStatusConverted || vacOut.Harness != "antigravity" || vacOut.ParserVersion != "antigravity-1" || vacOut.UsageRecordCount != 1 {
		t.Fatalf("unexpected antigravity vacuum_into outcome: %+v", vacOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-agy", "run-agy-vacuum", "antigravity", "antigravity-1", 3, vacOut.DT)

	// raw_copy_tar + WAL run: 2 snapshot segments + 1 transcript segment => InventorySeq = 3, 2 usage records (base + WAL).
	walOut := byRun["run-agy-tarwal"]
	if walOut.Status != RunStatusConverted || walOut.Harness != "antigravity" || walOut.ParserVersion != "antigravity-1" || walOut.UsageRecordCount != 2 {
		t.Fatalf("unexpected antigravity raw_copy_tar+WAL outcome: %+v", walOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-e2e", "agent-agy", "run-agy-tarwal", "antigravity", "antigravity-1", 3, walOut.DT)
}
