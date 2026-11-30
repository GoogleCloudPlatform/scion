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
	"os"
	"path/filepath"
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
