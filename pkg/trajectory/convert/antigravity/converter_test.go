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

package antigravity_test

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"google.golang.org/protobuf/encoding/protowire"
	_ "modernc.org/sqlite"
)

var updateGolden = flag.Bool("update", false, "update golden testdata files")

// Synthetic protobuf builders matching the real agy 1.5.18 SQLite wire schema
// (see pkg/trajectory/agydecode/fixture_test.go). All data is synthetic.

type testPBUsage struct {
	modelID    uint64
	hasInput   bool
	input      uint64
	hasOutput  bool
	output     uint64
	hasCacheWr bool
	cacheWrite uint64
	hasCacheRd bool
	cacheRead  uint64
	hasReason  bool
	reasoning  uint64
	hasNonReas bool
	nonReason  uint64
	id7        string
	id11       string
	id12       string
}

func encodeTestTS(secs uint64) []byte {
	var b []byte
	if secs > 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, secs)
	}
	return b
}

func encodeTestUsage(u testPBUsage) []byte {
	var b []byte
	if u.modelID > 0 {
		b = protowire.AppendTag(b, 1, protowire.VarintType)
		b = protowire.AppendVarint(b, u.modelID)
	}
	if u.hasInput {
		b = protowire.AppendTag(b, 2, protowire.VarintType)
		b = protowire.AppendVarint(b, u.input)
	}
	if u.hasOutput {
		b = protowire.AppendTag(b, 3, protowire.VarintType)
		b = protowire.AppendVarint(b, u.output)
	}
	if u.hasCacheWr {
		b = protowire.AppendTag(b, 4, protowire.VarintType)
		b = protowire.AppendVarint(b, u.cacheWrite)
	}
	if u.hasCacheRd {
		b = protowire.AppendTag(b, 5, protowire.VarintType)
		b = protowire.AppendVarint(b, u.cacheRead)
	}
	if u.id7 != "" {
		b = protowire.AppendTag(b, 7, protowire.BytesType)
		b = protowire.AppendString(b, u.id7)
	}
	if u.hasReason {
		b = protowire.AppendTag(b, 9, protowire.VarintType)
		b = protowire.AppendVarint(b, u.reasoning)
	}
	if u.hasNonReas {
		b = protowire.AppendTag(b, 10, protowire.VarintType)
		b = protowire.AppendVarint(b, u.nonReason)
	}
	if u.id11 != "" {
		b = protowire.AppendTag(b, 11, protowire.BytesType)
		b = protowire.AppendString(b, u.id11)
	}
	if u.id12 != "" {
		b = protowire.AppendTag(b, 12, protowire.BytesType)
		b = protowire.AppendString(b, u.id12)
	}
	return b
}

func encodeTestRetry(u testPBUsage) []byte {
	var b []byte
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendBytes(b, encodeTestUsage(u))
	return b
}

type testGenMetaRow struct {
	idx       int64
	modelID   uint64
	modelName string
	tsSecs    uint64
	primary   *testPBUsage
	retries   []testPBUsage
}

func encodeTestGenMeta(g testGenMetaRow) []byte {
	var d []byte
	if g.modelID > 0 {
		d = protowire.AppendTag(d, 3, protowire.VarintType)
		d = protowire.AppendVarint(d, g.modelID)
	}
	if g.primary != nil {
		d = protowire.AppendTag(d, 4, protowire.BytesType)
		d = protowire.AppendBytes(d, encodeTestUsage(*g.primary))
	}
	if g.tsSecs > 0 {
		var f9 []byte
		f9 = protowire.AppendTag(f9, 4, protowire.BytesType)
		f9 = protowire.AppendBytes(f9, encodeTestTS(g.tsSecs))
		d = protowire.AppendTag(d, 9, protowire.BytesType)
		d = protowire.AppendBytes(d, f9)
	}
	for _, r := range g.retries {
		d = protowire.AppendTag(d, 17, protowire.BytesType)
		d = protowire.AppendBytes(d, encodeTestRetry(r))
	}
	if g.modelName != "" {
		d = protowire.AppendTag(d, 19, protowire.BytesType)
		d = protowire.AppendString(d, g.modelName)
	}
	var root []byte
	root = protowire.AppendTag(root, 1, protowire.BytesType)
	root = protowire.AppendBytes(root, d)
	return root
}

type testStepRow struct {
	idx       int64
	stepType  int
	modelID   uint64
	modelName string
	startSecs uint64
	primary   *testPBUsage
	retries   []testPBUsage
}

func encodeTestStepMeta(s testStepRow) []byte {
	var d []byte
	if s.startSecs > 0 {
		d = protowire.AppendTag(d, 1, protowire.BytesType)
		d = protowire.AppendBytes(d, encodeTestTS(s.startSecs))
	}
	if s.primary != nil {
		d = protowire.AppendTag(d, 9, protowire.BytesType)
		d = protowire.AppendBytes(d, encodeTestUsage(*s.primary))
	}
	if s.modelID > 0 || s.modelName != "" {
		var m []byte
		if s.modelID > 0 {
			m = protowire.AppendTag(m, 1, protowire.VarintType)
			m = protowire.AppendVarint(m, s.modelID)
		}
		if s.modelName != "" {
			m = protowire.AppendTag(m, 12, protowire.BytesType)
			m = protowire.AppendString(m, s.modelName)
		}
		d = protowire.AppendTag(d, 24, protowire.BytesType)
		d = protowire.AppendBytes(d, m)
	}
	for _, r := range s.retries {
		d = protowire.AppendTag(d, 28, protowire.BytesType)
		d = protowire.AppendBytes(d, encodeTestRetry(r))
	}
	return d
}

// buildSyntheticDBBytes creates a real SQLite DB matching agy 1.5.18 schema
// and returns its raw bytes (equivalent to VACUUM INTO).
func buildSyntheticDBBytes(t testing.TB, genRows []testGenMetaRow, stepRows []testStepRow) []byte {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "conv.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	schema := `
CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB);
CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);
`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	for _, g := range genRows {
		if _, err := db.Exec(`INSERT INTO gen_metadata (idx, data) VALUES (?, ?)`, g.idx, encodeTestGenMeta(g)); err != nil {
			t.Fatalf("insert gen_metadata: %v", err)
		}
	}
	for _, s := range stepRows {
		var blob []byte
		if s.primary != nil || len(s.retries) > 0 || s.modelID > 0 || s.modelName != "" || s.startSecs > 0 {
			blob = encodeTestStepMeta(s)
		}
		if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, ?, ?)`, s.idx, s.stepType, blob); err != nil {
			t.Fatalf("insert steps: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	b, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read sqlite bytes: %v", err)
	}
	return b
}

// buildSyntheticRawCopyTar builds a deterministic POSIX USTAR tar matching
// pkg/trajectory/shipper/snapshot_harvest.go ("db" and optional "wal").
func buildSyntheticRawCopyTar(t testing.TB, dbBytes, walBytes []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	writeEntry := func(name string, data []byte) {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     int64(len(data)),
			Mode:     0o600,
			Uid:      0,
			Gid:      0,
			ModTime:  time.Unix(0, 0).UTC(),
			Format:   tar.FormatUSTAR,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	writeEntry("db", dbBytes)
	if walBytes != nil {
		writeEntry("wal", walBytes)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	return buf.Bytes()
}

// buildSyntheticWALDBPair creates a WAL-mode SQLite DB where baseRows are
// checkpointed into the main DB file and walRows live ONLY in the companion
// -wal file (using wal_autocheckpoint=0). Returns (dbBytes, walBytes).
func buildSyntheticWALDBPair(t testing.TB, baseRows, walRows []testStepRow) ([]byte, []byte) {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "walconv.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open wal sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	if _, err := db.Exec(`PRAGMA journal_mode=WAL; PRAGMA wal_autocheckpoint=0;`); err != nil {
		t.Fatalf("enable wal: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	for _, s := range baseRows {
		if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, ?, ?)`, s.idx, s.stepType, encodeTestStepMeta(s)); err != nil {
			t.Fatalf("insert base step: %v", err)
		}
	}
	// Checkpoint base rows into main db file.
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
		t.Fatalf("checkpoint base: %v", err)
	}
	// Insert walRows without checkpointing so they reside strictly in -wal.
	for _, s := range walRows {
		if _, err := db.Exec(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, ?, ?)`, s.idx, s.stepType, encodeTestStepMeta(s)); err != nil {
			t.Fatalf("insert wal step: %v", err)
		}
	}
	// Copy db and -wal BEFORE closing (closing cleanly checkpoints the WAL!).
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read db: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + "-wal")
	if err != nil {
		t.Fatalf("read wal: %v", err)
	}
	if len(walBytes) == 0 {
		t.Fatal("expected non-empty -wal file before close")
	}
	return dbBytes, walBytes
}

func standardJoinedDB(t testing.TB) []byte {
	t.Helper()
	baseSec := uint64(time.Date(2026, 11, 26, 13, 33, 25, 0, time.UTC).Unix())
	return buildSyntheticDBBytes(t,
		[]testGenMetaRow{
			{
				idx:       0,
				modelID:   1466,
				modelName: "gemini-4-neon",
				tsSecs:    baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 17943, hasOutput: true, output: 283,
					hasReason: true, reasoning: 121, hasNonReas: true, nonReason: 162,
					id11: "req-joined-1", id12: "req-joined-1", id7: "req-joined-1",
				},
			},
		},
		[]testStepRow{
			{idx: 0, stepType: 1}, // user step (NULL metadata)
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 17943, hasOutput: true, output: 283,
					hasReason: true, reasoning: 121, hasNonReas: true, nonReason: 162,
					id11: "req-joined-1", id12: "req-joined-1", id7: "req-joined-1",
				},
			},
			{
				idx: 4, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 10,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 2091, hasOutput: true, output: 295,
					hasCacheRd: true, cacheRead: 17772,
					hasReason: true, reasoning: 120, hasNonReas: true, nonReason: 175,
					id11: "req-joined-2", id12: "req-joined-2", id7: "req-joined-2",
				},
			},
		},
	)
}

func TestAntigravityConverter_JoinedGoldenAndConformance(t *testing.T) {
	transcriptBytes, err := os.ReadFile(filepath.Join("testdata", "transcript_session.jsonl"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	dbBytes := standardJoinedDB(t)

	workDir := t.TempDir()
	conv := antigravity.New()
	makeInput := func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			RunID:          "run-agy-golden",
			AgentID:        "agent-agy-golden",
			WorkDir:        workDir,
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-joined-1.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         0,
					Size:               int64(len(dbBytes)),
					Reader:             bytes.NewReader(dbBytes),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/brain/conv-joined-1/.system_generated/logs/transcript_full.jsonl",
					Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Generation:         0,
					Size:               int64(len(transcriptBytes)),
					Reader:             bytes.NewReader(transcriptBytes),
				},
			},
		}
	}

	res := kittest.CheckConformance(t, conv, makeInput, nil)
	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2", len(res.Usage))
	}
	// Step 1 (USER_INPUT), Step 2 (PLANNER_RESPONSE with tool_call + GENERIC observation), Step 3 (PLANNER_RESPONSE final).
	// The RUNNING snapshot for step_index=1 was tombstoned by DONE.
	if len(res.Steps) != 3 {
		t.Fatalf("step count = %d, want 3", len(res.Steps))
	}
	if len(res.Metas) != 1 {
		t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
	}
	if res.Metas[0].SessionID != "conv-joined-1" {
		t.Errorf("session_id = %q, want conv-joined-1", res.Metas[0].SessionID)
	}
	if res.Metas[0].Agent.Version != "1.5.18" {
		t.Errorf("agent.version = %q, want 1.5.18", res.Metas[0].Agent.Version)
	}

	// Verify DB metrics joined onto step 2 and step 3.
	if res.Steps[1].Metrics == nil || res.Steps[1].Metrics.PromptTokens == nil || *res.Steps[1].Metrics.PromptTokens != 17943 {
		t.Errorf("step 2 metrics = %+v, want prompt_tokens=17943", res.Steps[1].Metrics)
	}
	if res.Steps[1].Observation == nil || len(res.Steps[1].Observation.Results) != 1 {
		t.Errorf("step 2 observation = %+v, want 1 tool observation", res.Steps[1].Observation)
	}
	if res.Steps[2].Metrics == nil || res.Steps[2].Metrics.PromptTokens == nil || *res.Steps[2].Metrics.PromptTokens != 2091+17772 {
		t.Errorf("step 3 metrics = %+v, want prompt_tokens=%d", res.Steps[2].Metrics, 2091+17772)
	}

	// Build full ATIF-v1.8 Trajectory for golden check (validated by CI=true hack/check-atif-schema.sh).
	sid := res.Metas[0].SessionID
	traj := atifv18.Trajectory{
		SchemaVersion: atifv18.SchemaVersionV18,
		SessionID:     &sid,
		Agent:         res.Metas[0].Agent,
		Steps:         res.Steps,
	}
	atifJSON, err := json.MarshalIndent(traj, "", "  ")
	if err != nil {
		t.Fatalf("marshal golden atif: %v", err)
	}
	atifJSON = append(atifJSON, '\n')
	if err := atifv18.ValidateTrajectoryJSON(atifJSON); err != nil {
		t.Fatalf("golden ATIF failed Go schema validation: %v", err)
	}

	usageJSON, err := json.MarshalIndent(res.Usage, "", "  ")
	if err != nil {
		t.Fatalf("marshal golden usage: %v", err)
	}
	usageJSON = append(usageJSON, '\n')

	goldenDir := filepath.Join("testdata", "golden")
	atifPath := filepath.Join(goldenDir, "session_joined.atif.json")
	usagePath := filepath.Join(goldenDir, "session_joined.usage.json")
	if *updateGolden {
		if err := os.MkdirAll(goldenDir, 0o755); err != nil {
			t.Fatalf("mkdir golden: %v", err)
		}
		if err := os.WriteFile(atifPath, atifJSON, 0o644); err != nil {
			t.Fatalf("write golden atif: %v", err)
		}
		if err := os.WriteFile(usagePath, usageJSON, 0o644); err != nil {
			t.Fatalf("write golden usage: %v", err)
		}
		return
	}

	wantATIF, err := os.ReadFile(atifPath)
	if err != nil {
		t.Fatalf("read golden atif (run with -update to generate): %v", err)
	}
	if !bytes.Equal(atifJSON, wantATIF) {
		t.Errorf("golden ATIF mismatch:\ngot:\n%s\nwant:\n%s", atifJSON, wantATIF)
	}
	wantUsage, err := os.ReadFile(usagePath)
	if err != nil {
		t.Fatalf("read golden usage (run with -update to generate): %v", err)
	}
	if !bytes.Equal(usageJSON, wantUsage) {
		t.Errorf("golden usage mismatch:\ngot:\n%s\nwant:\n%s", usageJSON, wantUsage)
	}
}

func TestAntigravityConverter_ForkedDBsNoDoubleCount(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 14, 0, 0, 0, time.UTC).Unix())

	sharedCall := testStepRow{
		idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
		primary: &testPBUsage{
			modelID: 1466, hasInput: true, input: 1000, hasOutput: true, output: 100,
			id11: "req-shared-1", id12: "req-shared-1", id7: "req-shared-1",
		},
	}
	forkOnlyCall := testStepRow{
		idx: 2, stepType: 15, modelID: 333, modelName: "claude-sonnet-4-5", startSecs: baseSec + 15,
		primary: &testPBUsage{
			modelID: 333, hasInput: true, input: 500, hasOutput: true, output: 50,
			hasCacheWr: true, cacheWrite: 200,
			id11: "req-fork-only", id12: "req-fork-only", id7: "req-fork-only",
		},
	}

	origDB := buildSyntheticDBBytes(t, nil, []testStepRow{sharedCall})
	forkDB := buildSyntheticDBBytes(t, nil, []testStepRow{sharedCall, forkOnlyCall})

	for _, tc := range []struct {
		name       string
		version    string
		wantStatus string
	}{
		{"verified_version", "1.5.18", telemetrycontract.TokenStatusReported},
		{"unknown_version", "", telemetrycontract.TokenStatusUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: tc.version,
					WorkDir:        workDir,
					Files: []convert.File{
						{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-orig.db",
							Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
							SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
							Generation:         0,
							Size:               int64(len(origDB)),
							Reader:             bytes.NewReader(origDB),
						},
						{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
							Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
							SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
							Generation:         0,
							Size:               int64(len(forkDB)),
							Reader:             bytes.NewReader(forkDB),
						},
					},
				}
			}, nil)

			if len(res.Usage) != 2 {
				t.Fatalf("usage count = %d, want 2 (shared call must not double-count)", len(res.Usage))
			}
			var totalIn, totalOut int64
			for _, u := range res.Usage {
				if u.TokenStatus != tc.wantStatus {
					t.Errorf("token_status = %q, want %q", u.TokenStatus, tc.wantStatus)
				}
				if u.Input != nil {
					totalIn += *u.Input
				}
				if u.Output != nil {
					totalOut += *u.Output
				}
			}
			if totalIn != 1500 || totalOut != 150 {
				t.Errorf("totals = (in=%d, out=%d), want (1500, 150)", totalIn, totalOut)
			}
			if len(res.Metas) != 2 {
				t.Fatalf("session_meta count = %d, want 2", len(res.Metas))
			}
		})
	}
}

func TestAntigravityConverter_LatestGenerationOnly(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC).Unix())

	// Gen 0 has an obsolete call that does NOT exist in gen 1.
	gen0DB := buildSyntheticDBBytes(t, nil, []testStepRow{
		{
			idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
			primary: &testPBUsage{
				modelID: 1466, hasInput: true, input: 9999, hasOutput: true, output: 999,
				id11: "req-obsolete-gen0",
			},
		},
	})
	// Gen 1 is the complete latest snapshot.
	gen1DB := buildSyntheticDBBytes(t, nil, []testStepRow{
		{
			idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5,
			primary: &testPBUsage{
				modelID: 1466, hasInput: true, input: 420, hasOutput: true, output: 42,
				id11: "req-latest-gen1",
			},
		},
	})

	workDir := t.TempDir()
	res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        workDir,
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-gen.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         0,
					Size:               int64(len(gen0DB)),
					Reader:             bytes.NewReader(gen0DB),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-gen.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         1,
					Size:               int64(len(gen1DB)),
					Reader:             bytes.NewReader(gen1DB),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 1 {
		t.Fatalf("usage count = %d, want 1 (only latest generation)", len(res.Usage))
	}
	if res.Usage[0].Input == nil || *res.Usage[0].Input != 420 {
		t.Errorf("usage input = %v, want 420 from gen 1", res.Usage[0].Input)
	}
}

func TestAntigravityConverter_RawCopyTarWithAndWithoutWAL(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 16, 0, 0, 0, time.UTC).Unix())

	t.Run("without_wal", func(t *testing.T) {
		dbBytes := standardJoinedDB(t)
		tarBytes := buildSyntheticRawCopyTar(t, dbBytes, nil)
		workDir := t.TempDir()

		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-tar-nowal.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Generation:         0,
					Size:               int64(len(tarBytes)),
					Reader:             bytes.NewReader(tarBytes),
				}},
			}
		}, nil)
		if len(res.Usage) != 2 {
			t.Fatalf("usage count = %d, want 2", len(res.Usage))
		}
	})

	t.Run("with_wal_replay", func(t *testing.T) {
		baseRows := []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 10,
					id11: "req-wal-base",
				},
			},
		}
		walRows := []testStepRow{
			{
				idx: 2, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 10,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 250, hasOutput: true, output: 25,
					id11: "req-wal-uncheckpointed",
				},
			},
		}
		dbBytes, walBytes := buildSyntheticWALDBPair(t, baseRows, walRows)
		tarBytes := buildSyntheticRawCopyTar(t, dbBytes, walBytes)
		workDir := t.TempDir()

		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-tar-wal.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Generation:         0,
					Size:               int64(len(tarBytes)),
					Reader:             bytes.NewReader(tarBytes),
				}},
			}
		}, nil)
		if len(res.Usage) != 2 {
			t.Fatalf("usage count = %d, want 2 (base + WAL row)", len(res.Usage))
		}
		var sumIn int64
		for _, u := range res.Usage {
			if u.Input != nil {
				sumIn += *u.Input
			}
		}
		if sumIn != 350 {
			t.Errorf("sum input = %d, want 350 (100 base + 250 WAL)", sumIn)
		}
	})
}

func TestAntigravityConverter_RefusedTarMembersAndIntegrityFailure(t *testing.T) {
	validDB := standardJoinedDB(t)

	makeTar := func(t *testing.T, entries []struct {
		name     string
		typeflag byte
		linkname string
		data     []byte
	}) []byte {
		t.Helper()
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, e := range entries {
			tf := e.typeflag
			if tf == 0 {
				tf = tar.TypeReg
			}
			hdr := &tar.Header{
				Typeflag: tf,
				Name:     e.name,
				Linkname: e.linkname,
				Size:     int64(len(e.data)),
				Mode:     0o600,
				ModTime:  time.Unix(0, 0).UTC(),
				Format:   tar.FormatUSTAR,
			}
			if tf != tar.TypeReg {
				hdr.Size = 0
			}
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatalf("write header %s: %v", e.name, err)
			}
			if tf == tar.TypeReg && len(e.data) > 0 {
				if _, err := tw.Write(e.data); err != nil {
					t.Fatalf("write body %s: %v", e.name, err)
				}
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar: %v", err)
		}
		return buf.Bytes()
	}

	cases := []struct {
		name  string
		bytes []byte
	}{
		{
			name: "extra_member",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "db", data: validDB},
				{name: "evil.txt", data: []byte("nope")},
			}),
		},
		{
			name: "path_traversal",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "../db", data: validDB},
			}),
		},
		{
			name: "dot_slash_prefix",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "./db", data: validDB},
			}),
		},
		{
			name: "symlink_member",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "db", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			}),
		},
		{
			name: "hardlink_member",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "db", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
			}),
		},
		{
			name: "duplicate_db_member",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "db", data: validDB},
				{name: "db", data: validDB},
			}),
		},
		{
			name: "missing_db_member",
			bytes: makeTar(t, []struct {
				name     string
				typeflag byte
				linkname string
				data     []byte
			}{
				{name: "wal", data: []byte("wal-only")},
			}),
		},
		{
			name: "integrity_check_corrupt_sqlite",
			bytes: func() []byte {
				corrupt := append([]byte(nil), validDB...)
				// Corrupt bytes past the 100-byte SQLite header so header magic
				// passes but PRAGMA integrity_check fails.
				for i := 4096; i < len(corrupt); i++ {
					corrupt[i] ^= 0xFF
				}
				return corrupt
			}(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: "1.5.18",
					WorkDir:        workDir,
					Files: []convert.File{{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-bad.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						Generation:         0,
						Size:               int64(len(tc.bytes)),
						Reader:             bytes.NewReader(tc.bytes),
					}},
				}
			}, nil)

			if len(res.Usage) != 0 {
				t.Fatalf("expected 0 usage records on %s, got %d", tc.name, len(res.Usage))
			}
			if len(res.Metas) != 1 {
				t.Fatalf("expected 1 session_meta on %s, got %d", tc.name, len(res.Metas))
			}
			pe, ok := res.Metas[0].Stats["parse_error"].(map[string]any)
			if !ok || pe["count"] == nil {
				t.Fatalf("expected stats.parse_error on %s, got stats=%+v", tc.name, res.Metas[0].Stats)
			}
		})
	}

	t.Run("oversize_tar_refused", func(t *testing.T) {
		tarBytes := buildSyntheticRawCopyTar(t, validDB, nil)
		workDir := t.TempDir()
		conv := antigravity.NewWithOptions(antigravity.Options{
			MaxSnapshotBytes: 1024, // smaller than validDB
		})
		res := kittest.CheckConformance(t, conv, func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-big.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Generation:         0,
					Size:               int64(len(tarBytes)),
					Reader:             bytes.NewReader(tarBytes),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage records on oversize tar, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error on oversize tar, got %+v", res.Metas[0].Stats)
		}
	})

	t.Run("empty_workdir_parse_error_no_writes", func(t *testing.T) {
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        "", // empty WorkDir must produce counted parse error
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-noworkdir.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         0,
					Size:               int64(len(validDB)),
					Reader:             bytes.NewReader(validDB),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage records when WorkDir is empty, got %d", len(res.Usage))
		}
		pe, ok := res.Metas[0].Stats["parse_error"].(map[string]any)
		if !ok || pe["first_error"] == nil || !strings.Contains(pe["first_error"].(string), "WorkDir") {
			t.Fatalf("expected WorkDir parse_error, got stats=%+v", res.Metas[0].Stats)
		}
	})

	t.Run("unsupported_snapshot_methods_and_kind", func(t *testing.T) {
		tarBytes := buildSyntheticRawCopyTar(t, validDB, nil)
		workDir := t.TempDir()
		subcases := []struct {
			name   string
			kind   string
			method string
			data   []byte
		}{
			{"raw_copy_rejected", telemetrycontract.TrajectoryArtifactKindSnapshot, telemetrycontract.TrajectorySnapshotMethodRawCopy, validDB},
			{"unknown_method_rejected", telemetrycontract.TrajectoryArtifactKindSnapshot, "unknown_method", validDB},
			{"vacuum_into_rejects_tar", telemetrycontract.TrajectoryArtifactKindSnapshot, telemetrycontract.TrajectorySnapshotMethodVacuumInto, tarBytes},
			{"raw_copy_tar_rejects_sqlite", telemetrycontract.TrajectoryArtifactKindSnapshot, telemetrycontract.TrajectorySnapshotMethodRawCopyTar, validDB},
			{"export_kind_rejected", telemetrycontract.TrajectoryArtifactKindExport, "", validDB},
		}
		for _, sc := range subcases {
			t.Run(sc.name, func(t *testing.T) {
				res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
					return convert.Input{
						HarnessVersion: "1.5.18",
						WorkDir:        workDir,
						Files: []convert.File{{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-unsupported.db",
							Kind:               sc.kind,
							SnapshotMethod:     sc.method,
							Generation:         0,
							Size:               int64(len(sc.data)),
							Reader:             bytes.NewReader(sc.data),
						}},
					}
				}, nil)
				if len(res.Usage) != 0 {
					t.Fatalf("expected 0 usage records for %s, got %d", sc.name, len(res.Usage))
				}
				if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
					t.Fatalf("expected stats.parse_error for %s, got %+v", sc.name, res.Metas[0].Stats)
				}
			})
		}
	})
}

func TestAntigravityConverter_UnknownAgyVersion(t *testing.T) {
	dbBytes := standardJoinedDB(t)
	for _, ver := range []string{"", "9.9.9", "agy 2.0.0"} {
		t.Run("ver_"+strings.ReplaceAll(ver, " ", "_"), func(t *testing.T) {
			workDir := t.TempDir()
			res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: ver,
					WorkDir:        workDir,
					Files: []convert.File{{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-unver.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Generation:         0,
						Size:               int64(len(dbBytes)),
						Reader:             bytes.NewReader(dbBytes),
					}},
				}
			}, nil)
			if len(res.Usage) != 2 {
				t.Fatalf("usage count = %d, want 2", len(res.Usage))
			}
			for _, u := range res.Usage {
				if u.TokenStatus != telemetrycontract.TokenStatusUnverified {
					t.Errorf("version=%q: token_status=%q, want unverified", ver, u.TokenStatus)
				}
			}
		})
	}
}

func TestAntigravityConverter_TranscriptAndDBDisagree(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 17, 0, 0, 0, time.UTC).Unix())

	// DB has step 1 (gemini-4-neon) + step 99 (claude-sonnet-4-5, NOT in transcript).
	dbBytes := buildSyntheticDBBytes(t, nil, []testStepRow{
		{
			idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
			primary: &testPBUsage{
				modelID: 1466, hasInput: true, input: 500, hasOutput: true, output: 50,
				id11: "req-disagree-1",
			},
		},
		{
			idx: 99, stepType: 15, modelID: 333, modelName: "claude-sonnet-4-5", startSecs: baseSec + 30,
			primary: &testPBUsage{
				modelID: 333, hasInput: true, input: 700, hasOutput: true, output: 70,
				id11: "req-disagree-db-only",
			},
		},
	})

	// Transcript has step 0 (USER_INPUT), step 1 (PLANNER_RESPONSE with a different
	// model label), and step 5 (PLANNER_RESPONSE with NO matching DB row).
	transcript := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-11-26T17:00:00Z","content":"Hello"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T17:00:01Z","model":"gemini-other","content":"Answer 1"}`,
		`{"step_index":5,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T17:00:10Z","model":"gemini-4-neon","content":"Answer 2 without DB row"}`,
	}, "\n") + "\n"

	workDir := t.TempDir()
	res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        workDir,
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-disagree.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         0,
					Size:               int64(len(dbBytes)),
					Reader:             bytes.NewReader(dbBytes),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/brain/conv-disagree/.system_generated/logs/transcript_full.jsonl",
					Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Generation:         0,
					Size:               int64(len(transcript)),
					Reader:             strings.NewReader(transcript),
				},
			},
		}
	}, nil)

	// DB is authoritative for usage_records: both DB calls must be emitted.
	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2", len(res.Usage))
	}
	// Transcript is authoritative for ATIF steps: all 3 steps must be emitted.
	if len(res.Steps) != 3 {
		t.Fatalf("step count = %d, want 3", len(res.Steps))
	}
	if res.Steps[1].Metrics == nil {
		t.Error("expected step 2 (idx 1) to receive DB metrics")
	}
	if res.Steps[2].Metrics != nil {
		t.Errorf("expected step 3 (idx 5, no DB row) to have nil metrics, got %+v", res.Steps[2].Metrics)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
	}
}

func TestAntigravityConverter_MultiGenTranscriptAndHostileInputs(t *testing.T) {
	longID := strings.Repeat("a", 300)
	gen0 := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":1795699999,"content":"First"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":1795700001000,"model":123,"content":["Part 1",{"text":"Part 2"}]}`,
		`not-valid-json`,
	}, "\n") + "\n"
	// Gen 1 repeats step 0 & 1 and adds step 2 with no timestamp (must not fabricate).
	gen1 := strings.Join([]string{
		`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":1795699999,"content":"First"}`,
		`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":1795700001000,"model":123,"content":["Part 1",{"text":"Part 2"}]}`,
		`{"step_index":2,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"not-a-ts","content":"No timestamp step"}`,
	}, "\n") + "\n"

	res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/brain/" + longID + "/.system_generated/logs/transcript_full.jsonl",
					Generation:         0,
					Reader:             strings.NewReader(gen0),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/brain/" + longID + "/.system_generated/logs/transcript_full.jsonl",
					Generation:         1,
					Reader:             strings.NewReader(gen1),
				},
			},
		}
	}, nil)

	// Steps 0, 1, 2 emitted once each (replayed gen 1 did not duplicate steps 0 and 1).
	if len(res.Steps) != 3 {
		t.Fatalf("step count = %d, want 3", len(res.Steps))
	}
	if res.Steps[2].Timestamp != nil {
		t.Errorf("step 3 with invalid timestamp should have nil Timestamp, got %q", *res.Steps[2].Timestamp)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
	}
	if len(res.Metas[0].SessionID) > 256 || !strings.HasPrefix(res.Metas[0].SessionID, "h:") {
		t.Errorf("expected hashed session_id <= 256 bytes, got %q", res.Metas[0].SessionID)
	}
}

func TestAntigravityConverter_RegisteredAndContextCancel(t *testing.T) {
	c, ok := convert.Lookup("antigravity", "antigravity-1")
	if !ok || c == nil {
		t.Fatal("convert.Lookup(antigravity, antigravity-1) = false, want true")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.Convert(ctx, convert.Input{
		Files: []convert.File{{
			NativeRelativePath: ".gemini/antigravity-cli/brain/s1/.system_generated/logs/transcript_full.jsonl",
			Reader:             strings.NewReader(`{"step_index":0,"type":"USER_INPUT","content":"hi"}` + "\n"),
		}},
	}, func(convert.Record) error { return nil })
	if err == nil {
		t.Fatal("expected error on canceled context")
	}
}

// TestAntigravityConverter_ForkedDBsGrowthDeltaAndBridging verifies cross-DB
// shared agydecode.DedupeState behaviour that kit.DedupeGuard alone cannot
// mask:
//   - growth_delta: same id11 in orig (in=100) and fork (in=150) must sum to
//     150 via agydecode's delta emission (without shared state, kit drops fork
//     and total is 100);
//   - identity_key_bridging: {id11, id12} in orig and {id12, id7} in fork must
//     merge via union-find to 200 (without shared state, fork emits under id12
//     and total doubles to 400);
//   - large_fork_over_4096_roots: orig with 4200 calls at in=100 + fork where
//     call-0 grows to in=150 must sum to 420050 (verifies no per-DB prune
//     eviction drops the delta).
func TestAntigravityConverter_ForkedDBsGrowthDeltaAndBridging(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 14, 30, 0, 0, time.UTC).Unix())

	t.Run("growth_delta", func(t *testing.T) {
		origDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 20,
					id11: "req-grow-1",
				},
			},
		})
		forkDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 150, hasOutput: true, output: 35,
					id11: "req-grow-1",
				},
			},
		})
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-orig.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(origDB)),
						Reader:             bytes.NewReader(origDB),
					},
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(forkDB)),
						Reader:             bytes.NewReader(forkDB),
					},
				},
			}
		}, nil)

		var totalIn, totalOut int64
		for _, u := range res.Usage {
			if u.Input != nil {
				totalIn += *u.Input
			}
			if u.Output != nil {
				totalOut += *u.Output
			}
		}
		if totalIn != 150 || totalOut != 35 {
			t.Fatalf("growth_delta totals = (in=%d, out=%d), want (150, 35)", totalIn, totalOut)
		}
	})

	t.Run("identity_key_bridging", func(t *testing.T) {
		origDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 30,
					id11: "req-b11", id12: "req-b12",
				},
			},
		})
		forkDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 30,
					id12: "req-b12", id7: "req-b7",
				},
			},
		})
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-orig.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(origDB)),
						Reader:             bytes.NewReader(origDB),
					},
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(forkDB)),
						Reader:             bytes.NewReader(forkDB),
					},
				},
			}
		}, nil)

		var totalIn, totalOut int64
		for _, u := range res.Usage {
			if u.Input != nil {
				totalIn += *u.Input
			}
			if u.Output != nil {
				totalOut += *u.Output
			}
		}
		if len(res.Usage) != 1 || totalIn != 200 || totalOut != 30 {
			t.Fatalf("identity_key_bridging got %d records (in=%d, out=%d), want 1 record (200, 30)", len(res.Usage), totalIn, totalOut)
		}
	})

	t.Run("large_fork_over_4096_roots", func(t *testing.T) {
		const nCalls = 4200
		dir := t.TempDir()
		origPath := filepath.Join(dir, "orig-4200.db")
		db, err := sql.Open("sqlite", origPath)
		if err != nil {
			t.Fatalf("open sqlite: %v", err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
			t.Fatalf("create schema: %v", err)
		}
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin tx: %v", err)
		}
		stmt, err := tx.Prepare(`INSERT INTO steps (idx, step_type, metadata) VALUES (?, 15, ?)`)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		for i := 0; i < nCalls; i++ {
			// Deterministic unique id11: "req-many-0000" .. "req-many-4199".
			blob := encodeTestStepMeta(testStepRow{
				idx: int64(i + 1), stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + uint64(i),
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 10,
					id11: formatManyID(i),
				},
			})
			if _, err := stmt.Exec(i+1, blob); err != nil {
				t.Fatalf("insert step %d: %v", i, err)
			}
		}
		if err := stmt.Close(); err != nil {
			t.Fatalf("close stmt: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
		origBytes, err := os.ReadFile(origPath)
		if err != nil {
			t.Fatalf("read orig: %v", err)
		}

		// Fork DB carries call-0 grown from in=100 to in=150.
		forkBytes := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5000,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 150, hasOutput: true, output: 10,
					id11: formatManyID(0),
				},
			},
		})

		var totalIn int64
		err = antigravity.New().Convert(context.Background(), convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        t.TempDir(),
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-4200.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Size:               int64(len(origBytes)),
					Reader:             bytes.NewReader(origBytes),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Size:               int64(len(forkBytes)),
					Reader:             bytes.NewReader(forkBytes),
				},
			},
		}, func(rec convert.Record) error {
			if rec.Type == convert.RecordTypeUsage && rec.Usage != nil && rec.Usage.Input != nil {
				totalIn += *rec.Usage.Input
			}
			return nil
		})
		if err != nil {
			t.Fatalf("Convert failed: %v", err)
		}
		if totalIn != 420050 {
			t.Fatalf("large_fork_over_4096_roots total input = %d, want 420050", totalIn)
		}
	})
}

func formatManyID(i int) string {
	digits := [4]byte{
		byte('0' + (i/1000)%10),
		byte('0' + (i/100)%10),
		byte('0' + (i/10)%10),
		byte('0' + i%10),
	}
	return "req-many-" + string(digits[:])
}

// TestAntigravityConverter_GenMetadataOnlyDoesNotMisattachATIFStep verifies
// that gen_metadata-only records (whose idx is a generation ordinal, not a
// transcript step_index) still emit usage_records but never attach to an
// unrelated transcript PLANNER_RESPONSE step.
func TestAntigravityConverter_GenMetadataOnlyDoesNotMisattachATIFStep(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 17, 30, 0, 0, time.UTC).Unix())

	// gen_metadata idx=0 (req-a, in=1000) and idx=1 (req-b, in=7, gen_metadata-only);
	// steps idx=1 (req-a, in=1000) and idx=4 (no usage).
	dbBytes := buildSyntheticDBBytes(t,
		[]testGenMetaRow{
			{
				idx: 0, modelID: 1466, modelName: "gemini-4-neon", tsSecs: baseSec,
				primary: &testPBUsage{modelID: 1466, hasInput: true, input: 1000, hasOutput: true, output: 10, id11: "req-a"},
			},
			{
				idx: 1, modelID: 1466, modelName: "gemini-4-neon", tsSecs: baseSec + 5,
				primary: &testPBUsage{modelID: 1466, hasInput: true, input: 7, hasOutput: true, output: 2, id11: "req-b"},
			},
		},
		[]testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{modelID: 1466, hasInput: true, input: 1000, hasOutput: true, output: 10, id11: "req-a"},
			},
			{idx: 4, stepType: 15},
		},
	)

	transcript := strings.Join([]string{
		`{"step_index":1,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T17:30:00Z","model":"gemini-4-neon","content":"Step 1"}`,
		`{"step_index":4,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T17:30:10Z","model":"gemini-4-neon","content":"Step 4"}`,
	}, "\n") + "\n"

	workDir := t.TempDir()
	res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        workDir,
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-genonly.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Size:               int64(len(dbBytes)),
					Reader:             bytes.NewReader(dbBytes),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/brain/conv-genonly/.system_generated/logs/transcript_full.jsonl",
					Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
					Size:               int64(len(transcript)),
					Reader:             strings.NewReader(transcript),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 2 {
		t.Fatalf("usage count = %d, want 2 (req-a + req-b)", len(res.Usage))
	}
	if len(res.Steps) != 2 {
		t.Fatalf("step count = %d, want 2", len(res.Steps))
	}
	if res.Steps[0].Metrics == nil || res.Steps[0].Metrics.PromptTokens == nil || *res.Steps[0].Metrics.PromptTokens != 1000 {
		t.Fatalf("step 1 prompt_tokens = %+v, want 1000 (must not sum gen_metadata-only req-b)", res.Steps[0].Metrics)
	}
	if res.Steps[1].Metrics != nil {
		t.Fatalf("step 4 metrics = %+v, want nil", res.Steps[1].Metrics)
	}
}

// TestAntigravityConverter_CorruptLatestGenFallsBackToEarlierValidGen verifies
// that when the latest snapshot generation fails integrity_check, the converter
// counts the corrupt generation in stats.parse_error and falls back to the
// latest valid earlier generation rather than silently dropping usage.
func TestAntigravityConverter_CorruptLatestGenFallsBackToEarlierValidGen(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 15, 30, 0, 0, time.UTC).Unix())

	gen0Valid := buildSyntheticDBBytes(t, nil, []testStepRow{
		{
			idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
			primary: &testPBUsage{
				modelID: 1466, hasInput: true, input: 420, hasOutput: true, output: 42,
				id11: "req-gen0-valid",
			},
		},
	})
	gen1Corrupt := append([]byte(nil), gen0Valid...)
	for i := 4096; i < len(gen1Corrupt); i++ {
		gen1Corrupt[i] ^= 0xFF
	}

	workDir := t.TempDir()
	res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
		return convert.Input{
			HarnessVersion: "1.5.18",
			WorkDir:        workDir,
			Files: []convert.File{
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-fallback.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         0,
					Size:               int64(len(gen0Valid)),
					Reader:             bytes.NewReader(gen0Valid),
				},
				{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-fallback.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Generation:         1,
					Size:               int64(len(gen1Corrupt)),
					Reader:             bytes.NewReader(gen1Corrupt),
				},
			},
		}
	}, nil)

	if len(res.Usage) != 1 || res.Usage[0].Input == nil || *res.Usage[0].Input != 420 {
		t.Fatalf("expected 1 usage record with input=420 from gen 0 fallback, got %+v", res.Usage)
	}
	if len(res.Metas) != 1 {
		t.Fatalf("expected 1 session_meta, got %d", len(res.Metas))
	}
	pe, ok := res.Metas[0].Stats["parse_error"].(map[string]any)
	if !ok || pe["count"] == nil {
		t.Fatalf("expected corrupt gen 1 counted in stats.parse_error, got %+v", res.Metas[0].Stats)
	}
}

// buildPAXSparseAmplificationTar constructs a small (~15 KiB) PAX-1.0 sparse
// tar archive whose GNU.sparse.realsize claims 256 MiB for member "db",
// wrapping validDB at offset 0. Go's archive/tar reports this as TypeReg,
// Name="db", Size=256 MiB, so any unpacker that does not reject PAX/sparse
// formats or check File.Size expands it 17,000x on disk.
func buildPAXSparseAmplificationTar(t testing.TB, validDB []byte) []byte {
	t.Helper()
	var buf bytes.Buffer

	// Build PAX 1.0 sparse map header + validDB data block.
	sparseMap := fmt.Sprintf("1\n0\n%d\n", len(validDB))
	mapPad := (512 - (len(sparseMap) % 512)) % 512
	var body bytes.Buffer
	body.WriteString(sparseMap)
	body.Write(make([]byte, mapPad))
	body.Write(validDB)

	// Build PAX extended header records.
	paxRecord := func(k, v string) string {
		rec := fmt.Sprintf(" %s=%s\n", k, v)
		n := len(rec) + 1
		for {
			s := fmt.Sprintf("%d%s", n, rec)
			if len(s) == n {
				return s
			}
			n = len(s)
		}
	}
	paxData := paxRecord("GNU.sparse.major", "1") +
		paxRecord("GNU.sparse.minor", "0") +
		paxRecord("GNU.sparse.name", "db") +
		paxRecord("GNU.sparse.realsize", "268435456")

	writeRawBlock := func(name string, typeflag byte, size int64, data []byte) {
		var blk [512]byte
		copy(blk[0:100], name)
		copy(blk[100:108], "0000600\x00")
		copy(blk[108:116], "0000000\x00")
		copy(blk[116:124], "0000000\x00")
		copy(blk[124:136], fmt.Sprintf("%011o\x00", size))
		copy(blk[136:148], "00000000000\x00")
		for i := 148; i < 156; i++ {
			blk[i] = ' '
		}
		blk[156] = typeflag
		copy(blk[257:263], "ustar\x00")
		copy(blk[263:265], "00")
		var sum int64
		for _, b := range blk {
			sum += int64(b)
		}
		copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
		buf.Write(blk[:])
		if len(data) > 0 {
			buf.Write(data)
			if rem := len(data) % 512; rem != 0 {
				buf.Write(make([]byte, 512-rem))
			}
		}
	}

	writeRawBlock("PaxHeaders.0/db", tar.TypeXHeader, int64(len(paxData)), []byte(paxData))
	writeRawBlock("GNUSparseFile.0/db", tar.TypeReg, int64(body.Len()), body.Bytes())
	buf.Write(make([]byte, 1024)) // EOF trailer
	return buf.Bytes()
}

// buildGNUSparseTar constructs a GNU 'S' (TypeGNUSparse) tar archive.
func buildGNUSparseTar(t testing.TB, validDB []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var blk [512]byte
	copy(blk[0:100], "db")
	copy(blk[100:108], "0000600\x00")
	copy(blk[108:116], "0000000\x00")
	copy(blk[116:124], "0000000\x00")
	copy(blk[124:136], fmt.Sprintf("%011o\x00", len(validDB)))
	copy(blk[136:148], "00000000000\x00")
	for i := 148; i < 156; i++ {
		blk[i] = ' '
	}
	blk[156] = tar.TypeGNUSparse
	copy(blk[257:265], "ustar  \x00") // GNU magic
	// First sparse entry: offset 0, numbytes len(validDB)
	copy(blk[386:398], fmt.Sprintf("%011o\x00", 0))
	copy(blk[398:410], fmt.Sprintf("%011o\x00", len(validDB)))
	// Real size = 256 MiB at offset 483..495
	copy(blk[483:495], fmt.Sprintf("%011o\x00", 268435456))
	var sum int64
	for _, b := range blk {
		sum += int64(b)
	}
	copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	buf.Write(blk[:])
	buf.Write(validDB)
	if rem := len(validDB) % 512; rem != 0 {
		buf.Write(make([]byte, 512-rem))
	}
	buf.Write(make([]byte, 1024))
	return buf.Bytes()
}

func TestAntigravityConverter_TarAmplificationAndSizeEnforcement(t *testing.T) {
	validDB := standardJoinedDB(t)

	t.Run("pax_sparse_amplification_refused", func(t *testing.T) {
		paxTar := buildPAXSparseAmplificationTar(t, validDB)
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-pax-sparse.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Size:               int64(len(paxTar)),
					Reader:             bytes.NewReader(paxTar),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage on PAX sparse tar, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error on PAX sparse tar, got %+v", res.Metas[0].Stats)
		}
		entries, _ := os.ReadDir(workDir)
		if len(entries) != 0 {
			t.Fatalf("expected WorkDir clean after refusal, found %d entries", len(entries))
		}
	})

	t.Run("gnu_sparse_refused", func(t *testing.T) {
		gnuTar := buildGNUSparseTar(t, validDB)
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-gnu-sparse.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Size:               int64(len(gnuTar)),
					Reader:             bytes.NewReader(gnuTar),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage on GNU sparse tar, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error on GNU sparse tar, got %+v", res.Metas[0].Stats)
		}
	})

	t.Run("ustar_member_exceeds_file_size_refused", func(t *testing.T) {
		tarBytes := buildSyntheticRawCopyTar(t, validDB, nil)
		workDir := t.TempDir()
		// Declare File.Size smaller than the actual tar / db member size.
		smallDeclared := int64(len(validDB) - 1024)
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-oversize-member.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Size:               smallDeclared,
					Reader:             bytes.NewReader(tarBytes),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage when tar member exceeds File.Size, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error when tar member exceeds File.Size, got %+v", res.Metas[0].Stats)
		}
	})

	t.Run("valid_db_with_symlink_wal_refused", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: "db", Size: int64(len(validDB)), Mode: 0o600,
			ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatUSTAR,
		}); err != nil {
			t.Fatalf("write db header: %v", err)
		}
		if _, err := tw.Write(validDB); err != nil {
			t.Fatalf("write db body: %v", err)
		}
		if err := tw.WriteHeader(&tar.Header{
			Typeflag: tar.TypeSymlink, Name: "wal", Linkname: "/etc/passwd", Mode: 0o600,
			ModTime: time.Unix(0, 0).UTC(), Format: tar.FormatUSTAR,
		}); err != nil {
			t.Fatalf("write wal symlink header: %v", err)
		}
		if err := tw.Close(); err != nil {
			t.Fatalf("close tar: %v", err)
		}
		tarBytes := buf.Bytes()
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-sym-wal.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
					Size:               int64(len(tarBytes)),
					Reader:             bytes.NewReader(tarBytes),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage when wal is symlink, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error when wal is symlink, got %+v", res.Metas[0].Stats)
		}
	})

	t.Run("vacuum_into_size_mismatch_refused", func(t *testing.T) {
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "1.5.18",
				WorkDir:        workDir,
				Files: []convert.File{{
					NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-vac-mismatch.db",
					Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
					SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
					Size:               int64(len(validDB) + 512),
					Reader:             bytes.NewReader(validDB),
				}},
			}
		}, nil)
		if len(res.Usage) != 0 {
			t.Fatalf("expected 0 usage on vacuum_into File.Size mismatch, got %d", len(res.Usage))
		}
		if _, ok := res.Metas[0].Stats["parse_error"].(map[string]any); !ok {
			t.Fatalf("expected stats.parse_error on vacuum_into File.Size mismatch, got %+v", res.Metas[0].Stats)
		}
	})
}

// hostilePendingTranscriptReader streams 64 distinct 2 MiB RUNNING planner
// lines followed by 1 tool-call PLANNER_RESPONSE and 64 x 2 MiB GENERIC
// observations (~256 MiB total) without materializing the full transcript.
type hostilePendingTranscriptReader struct {
	stage   int // 0=64 RUNNING lines, 1=tool_call PLANNER_RESPONSE, 2=64 GENERIC obs, 3=done
	idx     int
	payload string
	cur     []byte
	pos     int
}

func newHostilePendingTranscriptReader() *hostilePendingTranscriptReader {
	return &hostilePendingTranscriptReader{
		payload: strings.Repeat("A", 2<<20), // 2 MiB per line
	}
}

func (r *hostilePendingTranscriptReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.cur) {
		switch r.stage {
		case 0:
			if r.idx < 64 {
				r.cur = []byte(fmt.Sprintf(
					`{"step_index":%d,"type":"PLANNER_RESPONSE","source":"MODEL","status":"RUNNING","created_at":"2026-11-26T13:33:20Z","model":"gemini-4-neon","content":"%s"}`+"\n",
					r.idx, r.payload,
				))
				r.idx++
				r.pos = 0
			} else {
				r.stage = 1
				return r.Read(p)
			}
		case 1:
			r.cur = []byte(`{"step_index":100,"type":"PLANNER_RESPONSE","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:25Z","model":"gemini-4-neon","tool_calls":[{"name":"run_command","args":{"cmd":"echo"}}]}` + "\n")
			r.stage = 2
			r.idx = 0
			r.pos = 0
		case 2:
			if r.idx < 64 {
				r.cur = []byte(fmt.Sprintf(
					`{"step_index":%d,"type":"GENERIC","source":"MODEL","status":"DONE","created_at":"2026-11-26T13:33:26Z","content":"%s"}`+"\n",
					101+r.idx, r.payload,
				))
				r.idx++
				r.pos = 0
			} else {
				r.stage = 3
				return 0, io.EOF
			}
		default:
			return 0, io.EOF
		}
	}
	n := copy(p, r.cur[r.pos:])
	r.pos += n
	return n, nil
}

func TestAntigravityConverter_HostilePendingBufferByteBudget(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping hostile pending-buffer byte-budget test in -short mode")
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	var (
		peakHeap  uint64
		steps     int
		evictions int
	)
	err := antigravity.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.5.18",
		Files: []convert.File{{
			NativeRelativePath: ".gemini/antigravity-cli/brain/conv-hostile-buf/.system_generated/logs/transcript_full.jsonl",
			Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
			Reader:             newHostilePendingTranscriptReader(),
		}},
	}, func(rec convert.Record) error {
		switch rec.Type {
		case convert.RecordTypeATIFStep:
			steps++
			if steps%8 == 0 {
				runtime.GC()
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peakHeap {
					peakHeap = ms.HeapAlloc
				}
			}
		case convert.RecordTypeSessionMeta:
			if rec.SessionMeta != nil {
				if v, ok := rec.SessionMeta.Stats["pending_buffer_evictions"].(int); ok {
					evictions = v
				} else if v, ok := rec.SessionMeta.Stats["pending_buffer_evictions"].(float64); ok {
					evictions = int(v)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	if steps == 0 {
		t.Fatal("expected emitted steps")
	}
	if evictions == 0 {
		t.Fatalf("expected pending_buffer_evictions > 0 for 256 MiB hostile transcript, got %d", evictions)
	}
	peakMiB := float64(peakHeap) / (1 << 20)
	t.Logf("hostile 256 MiB pending-buffer test: steps=%d evictions=%d peak_live_heap=%.1f MiB", steps, evictions, peakMiB)
	if peakMiB > 64.0 {
		t.Fatalf("peak live heap %.1f MiB exceeded 64 MiB byte budget", peakMiB)
	}
}

// TestAntigravityConverter_UnverifiedForkDedupeAndTranscriptVersionIgnored verifies:
//   - when Input.HarnessVersion is empty, cross-DB growth-delta and
//     identity-key-bridging deduplication STILL work accurately while emitting
//     token_status="unverified";
//   - when Input.HarnessVersion is empty and a transcript line carries
//     version/agy_version keys, the converter ignores them so token_status
//     remains "unverified" and agent.version remains empty.
func TestAntigravityConverter_UnverifiedForkDedupeAndTranscriptVersionIgnored(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 14, 45, 0, 0, time.UTC).Unix())

	t.Run("empty_version_fork_growth_and_bridging", func(t *testing.T) {
		origDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 20,
					id11: "req-unv-grow",
				},
			},
			{
				idx: 2, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 5,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 30,
					id11: "req-unv-b11", id12: "req-unv-b12",
				},
			},
		})
		forkDB := buildSyntheticDBBytes(t, nil, []testStepRow{
			{
				idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 10,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 150, hasOutput: true, output: 35,
					id11: "req-unv-grow",
				},
			},
			{
				idx: 2, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 15,
				primary: &testPBUsage{
					modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 30,
					id12: "req-unv-b12", id7: "req-unv-b7",
				},
			},
		})
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "", // empty harness_version
				WorkDir:        workDir,
				Files: []convert.File{
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-orig.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(origDB)),
						Reader:             bytes.NewReader(origDB),
					},
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(forkDB)),
						Reader:             bytes.NewReader(forkDB),
					},
				},
			}
		}, nil)

		var totalIn, totalOut int64
		for _, u := range res.Usage {
			if u.TokenStatus != telemetrycontract.TokenStatusUnverified {
				t.Errorf("token_status = %q, want unverified", u.TokenStatus)
			}
			if u.Input != nil {
				totalIn += *u.Input
			}
			if u.Output != nil {
				totalOut += *u.Output
			}
		}
		if totalIn != 350 || totalOut != 65 {
			t.Fatalf("empty_version fork totals = (in=%d, out=%d), want (350, 65)", totalIn, totalOut)
		}
	})

	t.Run("empty_version_ignores_transcript_version_keys", func(t *testing.T) {
		dbBytes := standardJoinedDB(t)
		transcript := strings.Join([]string{
			`{"version":"1.5.18","agy_version":"1.5.18","cli_version":"1.5.18","harness_version":"1.5.18"}`,
			`{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT","status":"DONE","created_at":"2026-11-26T13:33:20Z","agy_version":"1.5.18","content":"hi"}`,
		}, "\n") + "\n"
		workDir := t.TempDir()
		res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
			return convert.Input{
				HarnessVersion: "", // empty must remain unverified regardless of transcript keys
				WorkDir:        workDir,
				Files: []convert.File{
					{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-verignore.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
						Size:               int64(len(dbBytes)),
						Reader:             bytes.NewReader(dbBytes),
					},
					{
						NativeRelativePath: ".gemini/antigravity-cli/brain/conv-verignore/.system_generated/logs/transcript_full.jsonl",
						Kind:               telemetrycontract.TrajectoryArtifactKindJSONLAppend,
						Size:               int64(len(transcript)),
						Reader:             strings.NewReader(transcript),
					},
				},
			}
		}, nil)

		if len(res.Usage) != 2 {
			t.Fatalf("usage count = %d, want 2", len(res.Usage))
		}
		for _, u := range res.Usage {
			if u.TokenStatus != telemetrycontract.TokenStatusUnverified {
				t.Errorf("token_status = %q, want unverified when HarnessVersion is empty", u.TokenStatus)
			}
		}
		if res.Metas[0].Agent.Version != "unknown" {
			t.Errorf("agent.version = %q, want %q when HarnessVersion is empty", res.Metas[0].Agent.Version, "unknown")
		}
	})
}

// buildSchemaDriftDBBytes creates a valid SQLite database with custom DDL that
// passes PRAGMA integrity_check(1) but fails agydecode schema queries.
func buildSchemaDriftDBBytes(t testing.TB, ddl string) []byte {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "drift.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open drift db: %v", err)
	}
	if _, err := db.Exec(ddl); err != nil {
		_ = db.Close()
		t.Fatalf("exec ddl %q: %v", ddl, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close drift db: %v", err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read drift db: %v", err)
	}
	return raw
}

// TestAntigravityConverter_SchemaDriftErrorDeterminism verifies that when a
// valid SQLite snapshot passes PRAGMA integrity_check but fails agydecode
// (e.g., schema drift with a missing steps.metadata or gen_metadata.data
// column), session_meta.stats.parse_error.first_error never embeds WorkDir or
// random agy-snap-* temp paths and conversion output is byte-identical across
// 20 distinct WorkDirs.
func TestAntigravityConverter_SchemaDriftErrorDeterminism(t *testing.T) {
	stepsMissingMetadata := buildSchemaDriftDBBytes(t, `CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER); INSERT INTO steps(idx, step_type) VALUES (1, 15);`)
	stepsMissingMetadataTar := buildSyntheticRawCopyTar(t, stepsMissingMetadata, nil)
	genMetaMissingData := buildSchemaDriftDBBytes(t, `CREATE TABLE gen_metadata(idx INTEGER PRIMARY KEY); INSERT INTO gen_metadata(idx) VALUES (1);`)

	cases := []struct {
		name   string
		method string
		data   []byte
	}{
		{
			name:   "steps_missing_metadata_vacuum_into",
			method: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
			data:   stepsMissingMetadata,
		},
		{
			name:   "steps_missing_metadata_raw_copy_tar",
			method: telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
			data:   stepsMissingMetadataTar,
		},
		{
			name:   "gen_metadata_missing_data_vacuum_into",
			method: telemetrycontract.TrajectorySnapshotMethodVacuumInto,
			data:   genMetaMissingData,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv := antigravity.New()
			var baseline []byte
			for run := 0; run < 20; run++ {
				workDir := t.TempDir()
				var buf bytes.Buffer
				var firstErr string
				err := conv.Convert(context.Background(), convert.Input{
					HarnessVersion: "1.5.18",
					WorkDir:        workDir,
					Files: []convert.File{{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-drift.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     tc.method,
						Size:               int64(len(tc.data)),
						Reader:             bytes.NewReader(tc.data),
					}},
				}, func(rec convert.Record) error {
					b, err := json.Marshal(rec)
					if err != nil {
						return err
					}
					buf.Write(b)
					buf.WriteByte('\n')
					if rec.Type == convert.RecordTypeSessionMeta && rec.SessionMeta != nil {
						if pe, ok := rec.SessionMeta.Stats["parse_error"].(map[string]any); ok {
							if s, ok := pe["first_error"].(string); ok {
								firstErr = s
							}
						}
					}
					return nil
				})
				if err != nil {
					t.Fatalf("run %d Convert failed: %v", run, err)
				}
				if firstErr == "" {
					t.Fatalf("run %d expected non-empty stats.parse_error.first_error", run)
				}
				if strings.Contains(firstErr, workDir) || strings.Contains(firstErr, "agy-snap-") {
					t.Fatalf("run %d first_error leaked temp path: %q (workDir=%q)", run, firstErr, workDir)
				}
				if run == 0 {
					baseline = append([]byte(nil), buf.Bytes()...)
				} else if !bytes.Equal(baseline, buf.Bytes()) {
					t.Fatalf("run %d output differed from run 0:\nrun 0: %s\nrun %d: %s", run, baseline, run, buf.Bytes())
				}
			}

			// Also verify full kit conformance with distinct WorkDirs per invocation.
			kittest.CheckConformance(t, conv, func() convert.Input {
				return convert.Input{
					HarnessVersion: "1.5.18",
					WorkDir:        t.TempDir(),
					Files: []convert.File{{
						NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-drift.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     tc.method,
						Size:               int64(len(tc.data)),
						Reader:             bytes.NewReader(tc.data),
					}},
				}
			}, nil)
		})
	}
}

// TestAntigravityConverter_K3GenerationsFallbackAndNoDoubleCount verifies K=3
// snapshot generations for the same .db path:
//   - all 3 valid: decodes only the newest (gen 2), no double counting, 0 parse errors;
//   - newest (gen 2) corrupt: counts 1 parse error and falls back to gen 1, no double counting;
//   - top two (gen 2 & gen 1) corrupt: counts 2 parse errors and falls back to gen 0.
func TestAntigravityConverter_K3GenerationsFallbackAndNoDoubleCount(t *testing.T) {
	baseSec := uint64(time.Date(2026, 11, 26, 15, 30, 0, 0, time.UTC).Unix())

	row0 := testStepRow{
		idx: 1, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec,
		primary: &testPBUsage{modelID: 1466, hasInput: true, input: 100, hasOutput: true, output: 10, id11: "req-k3-0"},
	}
	row1 := testStepRow{
		idx: 2, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 10,
		primary: &testPBUsage{modelID: 1466, hasInput: true, input: 200, hasOutput: true, output: 20, id11: "req-k3-1"},
	}
	row2 := testStepRow{
		idx: 3, stepType: 15, modelID: 1466, modelName: "gemini-4-neon", startSecs: baseSec + 20,
		primary: &testPBUsage{modelID: 1466, hasInput: true, input: 300, hasOutput: true, output: 30, id11: "req-k3-2"},
	}

	gen0Valid := buildSyntheticDBBytes(t, nil, []testStepRow{row0})
	gen1Valid := buildSyntheticDBBytes(t, nil, []testStepRow{row0, row1})
	gen2Valid := buildSyntheticDBBytes(t, nil, []testStepRow{row0, row1, row2})

	corruptCopy := func(src []byte) []byte {
		dst := append([]byte(nil), src...)
		for i := 4096; i < len(dst); i++ {
			dst[i] ^= 0xFF
		}
		return dst
	}
	gen1Corrupt := corruptCopy(gen1Valid)
	gen2Corrupt := corruptCopy(gen2Valid)

	cases := []struct {
		name           string
		gens           [3][]byte
		wantUsageCount int
		wantTotalIn    int64
		wantTotalOut   int64
		wantParseErrs  int
	}{
		{
			name:           "all_three_valid_uses_newest_only",
			gens:           [3][]byte{gen0Valid, gen1Valid, gen2Valid},
			wantUsageCount: 3,
			wantTotalIn:    600,
			wantTotalOut:   60,
			wantParseErrs:  0,
		},
		{
			name:           "newest_corrupt_falls_back_to_gen1",
			gens:           [3][]byte{gen0Valid, gen1Valid, gen2Corrupt},
			wantUsageCount: 2,
			wantTotalIn:    300,
			wantTotalOut:   30,
			wantParseErrs:  1,
		},
		{
			name:           "top_two_corrupt_falls_back_to_gen0",
			gens:           [3][]byte{gen0Valid, gen1Corrupt, gen2Corrupt},
			wantUsageCount: 1,
			wantTotalIn:    100,
			wantTotalOut:   10,
			wantParseErrs:  2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := kittest.CheckConformance(t, antigravity.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: "1.5.18",
					WorkDir:        t.TempDir(),
					Files: []convert.File{
						{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-k3.db",
							Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
							SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
							Generation:         0,
							Size:               int64(len(tc.gens[0])),
							Reader:             bytes.NewReader(tc.gens[0]),
						},
						{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-k3.db",
							Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
							SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
							Generation:         1,
							Size:               int64(len(tc.gens[1])),
							Reader:             bytes.NewReader(tc.gens[1]),
						},
						{
							NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-k3.db",
							Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
							SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
							Generation:         2,
							Size:               int64(len(tc.gens[2])),
							Reader:             bytes.NewReader(tc.gens[2]),
						},
					},
				}
			}, nil)

			if len(res.Usage) != tc.wantUsageCount {
				t.Fatalf("usage count = %d, want %d (usage=%+v)", len(res.Usage), tc.wantUsageCount, res.Usage)
			}
			var totalIn, totalOut int64
			for _, u := range res.Usage {
				if u.Input != nil {
					totalIn += *u.Input
				}
				if u.Output != nil {
					totalOut += *u.Output
				}
			}
			if totalIn != tc.wantTotalIn || totalOut != tc.wantTotalOut {
				t.Fatalf("totals = (in=%d, out=%d), want (%d, %d)", totalIn, totalOut, tc.wantTotalIn, tc.wantTotalOut)
			}
			if len(res.Metas) != 1 {
				t.Fatalf("session_meta count = %d, want 1", len(res.Metas))
			}
			pe, hasPE := res.Metas[0].Stats["parse_error"].(map[string]any)
			var gotErrs int
			if hasPE {
				switch v := pe["count"].(type) {
				case int:
					gotErrs = v
				case float64:
					gotErrs = int(v)
				}
			}
			if gotErrs != tc.wantParseErrs {
				t.Fatalf("stats.parse_error.count = %d, want %d (stats=%+v)", gotErrs, tc.wantParseErrs, res.Metas[0].Stats)
			}
		})
	}
}
