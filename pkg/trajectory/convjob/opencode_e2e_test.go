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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	_ "github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode" // register built-in opencode converter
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
