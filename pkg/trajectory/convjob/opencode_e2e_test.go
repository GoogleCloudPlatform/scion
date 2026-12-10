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
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode" // register built-in opencode converter
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/shipper"
	_ "modernc.org/sqlite"
)

// TestOpencodeEndToEnd_AllowlistCopyAndMultiGenFallback drives convjob.Run end
// to end over LocalStorage with real OpenCode 2.5.0 allowlist_copy SQLite
// fixtures:
//   - run-oc-anthropic: single allowlist_copy generation split across 2 chunks
//     (2 usage records: 1 ok + 1 400 error)
//   - run-oc-multigen: gen 0 (resumed_gen0.db) + gen 1 (resumed_gen1.db) +
//     corrupt gen 2 -> falls back cleanly to gen 1 (3 usage records, zero
//     double-counting from gen 0).
func TestOpencodeEndToEnd_AllowlistCopyAndMultiGenFallback(t *testing.T) {
	const hubID = "hub-oc-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}

	anthDB, err := os.ReadFile(filepath.Join("..", "convert", "opencode", "testdata", "anthropic_session.db"))
	if err != nil {
		t.Fatalf("read anthropic_session.db: %v", err)
	}
	gen0DB, err := os.ReadFile(filepath.Join("..", "convert", "opencode", "testdata", "resumed_gen0.db"))
	if err != nil {
		t.Fatalf("read resumed_gen0.db: %v", err)
	}
	gen1DB, err := os.ReadFile(filepath.Join("..", "convert", "opencode", "testdata", "resumed_gen1.db"))
	if err != nil {
		t.Fatalf("read resumed_gen1.db: %v", err)
	}
	corruptGen2 := []byte("SQLite format 3\x00truncated-corrupt-gen2")

	tCommit := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)

	// 1. Single-generation Anthropic run (split into 2 chunks).
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID:          hubID,
		projectID:      "proj-oc",
		agentID:        "agent-oc-1",
		runID:          "run-oc-anthropic",
		harness:        "opencode",
		relPath:        ".local/share/opencode/opencode.db",
		generation:     0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		fullPayload:    anthDB,
		chunkSize:      len(anthDB)/2 + 1,
		committedAt:    tCommit,
	})

	// 2. Multi-generation resumed run with corrupt latest generation (gen 2).
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID:          hubID,
		projectID:      "proj-oc",
		agentID:        "agent-oc-2",
		runID:          "run-oc-multigen",
		harness:        "opencode",
		relPath:        ".local/share/opencode/opencode.db",
		generation:     0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		fullPayload:    gen0DB,
		chunkSize:      len(gen0DB),
		committedAt:    tCommit.Add(time.Minute),
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID:          hubID,
		projectID:      "proj-oc",
		agentID:        "agent-oc-2",
		runID:          "run-oc-multigen",
		harness:        "opencode",
		relPath:        ".local/share/opencode/opencode.db",
		generation:     1,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		fullPayload:    gen1DB,
		chunkSize:      len(gen1DB)/2 + 1,
		committedAt:    tCommit.Add(2 * time.Minute),
	})
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID:          hubID,
		projectID:      "proj-oc",
		agentID:        "agent-oc-2",
		runID:          "run-oc-multigen",
		harness:        "opencode",
		relPath:        ".local/share/opencode/opencode.db",
		generation:     2,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		fullPayload:    corruptGen2,
		chunkSize:      len(corruptGen2),
		committedAt:    tCommit.Add(3 * time.Minute),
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
	if sum.DiscoveredRuns != 2 || sum.ConvertedRuns != 2 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary counts: discovered=%d converted=%d failed=%d runs=%+v",
			sum.DiscoveredRuns, sum.ConvertedRuns, sum.ParseFailedRuns, sum.Runs)
	}

	byRun := map[string]RunOutcome{}
	for _, r := range sum.Runs {
		byRun[r.RunID] = r
	}

	anthOut := byRun["run-oc-anthropic"]
	if anthOut.Status != RunStatusConverted || anthOut.Harness != "opencode" || anthOut.ParserVersion != "opencode-1" || anthOut.UsageRecordCount != 2 {
		t.Fatalf("unexpected anthropic outcome: %+v", anthOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-oc", "agent-oc-1", "run-oc-anthropic", "opencode", "opencode-1", anthOut.InventorySeq, anthOut.DT)

	multiOut := byRun["run-oc-multigen"]
	if multiOut.Status != RunStatusConverted || multiOut.Harness != "opencode" || multiOut.ParserVersion != "opencode-1" || multiOut.UsageRecordCount != 3 {
		t.Fatalf("unexpected multigen outcome: %+v", multiOut)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-oc", "agent-oc-2", "run-oc-multigen", "opencode", "opencode-1", multiOut.InventorySeq, multiOut.DT)
}

// TestOpencodeEndToEnd_ShipperAllowlistCopyToConverter exercises the full
// shipper allowlist -> snapshot -> converter round-trip: a real OpenCode 2.x
// fixture DB (which includes a project table plus an injected extra table) and
// a non-allowlisted sibling DB file are discovered via HarnessSpecFor("opencode"),
// filtered with VacuumSQLiteSnapshotInCurrentProcess, verified to exclude both
// the extra file and non-allowlisted tables, and converted end-to-end by
// opencode-1.
func TestOpencodeEndToEnd_ShipperAllowlistCopyToConverter(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	opencodeDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(opencodeDir, 0o755); err != nil {
		t.Fatalf("mkdir opencode dir: %v", err)
	}

	rawFixture, err := os.ReadFile(filepath.Join("..", "convert", "opencode", "testdata", "anthropic_session.db"))
	if err != nil {
		t.Fatalf("read anthropic_session.db: %v", err)
	}
	srcDBPath := filepath.Join(opencodeDir, "opencode.db")
	if err := os.WriteFile(srcDBPath, rawFixture, 0o600); err != nil {
		t.Fatalf("write opencode.db: %v", err)
	}

	// Add an unexpected extra table alongside the fixture's existing project table.
	const extraSentinel = "SENTINEL_EXTRA_TABLE_E2E_11547"
	srcDB, err := sql.Open("sqlite", srcDBPath)
	if err != nil {
		t.Fatalf("open opencode.db: %v", err)
	}
	if _, err := srcDB.Exec(`
		CREATE TABLE extra_unlisted (id TEXT PRIMARY KEY, val TEXT);
		INSERT INTO extra_unlisted VALUES ('x1', '` + extraSentinel + `');
	`); err != nil {
		_ = srcDB.Close()
		t.Fatalf("insert extra_unlisted: %v", err)
	}
	if err := srcDB.Close(); err != nil {
		t.Fatalf("close opencode.db: %v", err)
	}

	// Add a non-allowlisted sibling DB file in the same directory.
	extraDBPath := filepath.Join(opencodeDir, "opencode-extra.db")
	if err := os.WriteFile(extraDBPath, rawFixture, 0o600); err != nil {
		t.Fatalf("write opencode-extra.db: %v", err)
	}

	spec, ok := shipper.HarnessSpecFor("opencode")
	if !ok {
		t.Fatal("HarnessSpecFor(opencode) = false")
	}
	disc, err := shipper.Discover(home, spec)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(disc.Artifacts) != 1 || disc.Artifacts[0].NativeRelativePath != ".local/share/opencode/opencode.db" {
		t.Fatalf("unexpected discovered artifacts: %+v", disc.Artifacts)
	}

	snapPath := filepath.Join(t.TempDir(), "allowlist.db")
	snapCtx := shipper.WithSnapshotAllowedTables(ctx, disc.Artifacts[0].AllowedTables)
	if err := shipper.VacuumSQLiteSnapshotInCurrentProcess(snapCtx, disc.Artifacts[0].AbsPath, snapPath); err != nil {
		t.Fatalf("VacuumSQLiteSnapshotInCurrentProcess: %v", err)
	}
	snapBytes, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	if bytes.Contains(snapBytes, []byte(extraSentinel)) {
		t.Fatal("extra_unlisted sentinel leaked into allowlist_copy snapshot")
	}

	checkDB, err := sql.Open("sqlite", snapPath)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	rows, err := checkDB.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name ASC`)
	if err != nil {
		_ = checkDB.Close()
		t.Fatalf("query sqlite_master: %v", err)
	}
	var gotTables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			_ = checkDB.Close()
			t.Fatalf("scan table name: %v", err)
		}
		gotTables = append(gotTables, name)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = checkDB.Close()
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	_ = rows.Close()
	_ = checkDB.Close()
	wantTables := []string{"session_message", "session_part", "session_v2"}
	if !reflect.DeepEqual(gotTables, wantTables) {
		t.Fatalf("snapshot tables = %v, want %v", gotTables, wantTables)
	}

	const hubID = "hub-oc-allowlist-e2e"
	rootDir := t.TempDir()
	loc, err := storage.NewLocal(storage.Config{Provider: storage.ProviderLocal, LocalPath: rootDir})
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	tCommit := time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC)
	writeSnapshotArtifact(t, loc, snapshotSegmentWriteSpec{
		hubID:          hubID,
		projectID:      "proj-oc",
		agentID:        "agent-oc-rt",
		runID:          "run-oc-roundtrip",
		harness:        "opencode",
		relPath:        disc.Artifacts[0].NativeRelativePath,
		generation:     0,
		snapshotMethod: telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
		fullPayload:    snapBytes,
		chunkSize:      len(snapBytes),
		committedAt:    tCommit,
	})

	sum, err := Run(ctx, Options{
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
	if sum.ExitCode() != ExitCodeOK {
		t.Fatalf("ExitCode = %d, want 0 (summary=%+v)", sum.ExitCode(), sum)
	}
	if sum.DiscoveredRuns != 1 || sum.ConvertedRuns != 1 || sum.ParseFailedRuns != 0 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	out := sum.Runs[0]
	if out.Status != RunStatusConverted || out.Harness != "opencode" || out.ParserVersion != "opencode-1" || out.UsageRecordCount != 2 {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	verifyStampedUsageAndATIF(t, loc, hubID, "proj-oc", "agent-oc-rt", "run-oc-roundtrip", "opencode", "opencode-1", out.InventorySeq, out.DT)
}
