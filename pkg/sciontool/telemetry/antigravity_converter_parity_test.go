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

package telemetry

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/agydecode"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
)

// TestAntigravityConverter_Track1Track2Parity drives the same synthetic
// Antigravity SQLite databases (including a forked-DB pair sharing protobuf
// identities [11, 12, 7]) through both:
//   - Track 1: agydecode.DecodeFile with shared DedupeState -> agyRecordToObservation
//     (the exact AntigravitySQLiteTailer conversion path);
//   - Track 2: pkg/trajectory/convert/antigravity.New().Convert;
//
// and asserts exact per-model token parity across input, output, cache_read,
// cache_write, and reasoning, plus confirms RequestIDScope/RequestIDEvent stay
// unset on the antigravity registry spec.
func TestAntigravityConverter_Track1Track2Parity(t *testing.T) {
	spec, ok := telemetrycontract.HarnessTrajectorySpecFor("antigravity")
	if !ok {
		t.Fatal("HarnessTrajectorySpecFor(antigravity) = false, want true")
	}
	if spec.ConverterParserVersion != "antigravity-1" {
		t.Fatalf("antigravity ConverterParserVersion = %q, want antigravity-1", spec.ConverterParserVersion)
	}
	if spec.RequestIDScope != "" || spec.RequestIDEvent != "" {
		t.Fatalf("antigravity must not set RequestIDScope/RequestIDEvent, got %q/%q", spec.RequestIDScope, spec.RequestIDEvent)
	}

	dir := t.TempDir()
	baseSec := uint64(time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC).Unix())

	writeDB := func(name string, rows []struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}) (string, []byte) {
		dbPath := filepath.Join(dir, name)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatalf("open sqlite %s: %v", name, err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`CREATE TABLE gen_metadata (idx INTEGER PRIMARY KEY, data BLOB); CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_type INTEGER, metadata BLOB);`); err != nil {
			t.Fatalf("create schema: %v", err)
		}
		for _, r := range rows {
			blob := encodeTestGenMeta(r.modelID, r.modelName, r.tsSecs, r.usage)
			if _, err := db.Exec(`INSERT INTO gen_metadata (idx, data) VALUES (?, ?)`, r.idx, blob); err != nil {
				t.Fatalf("insert gen_metadata: %v", err)
			}
		}
		if err := db.Close(); err != nil {
			t.Fatalf("close sqlite: %v", err)
		}
		raw, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatalf("read sqlite %s: %v", name, err)
		}
		return dbPath, raw
	}

	sharedRow := struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}{
		idx: 0, modelID: 1466, modelName: "gemini-4-neon", tsSecs: baseSec,
		usage: testAgyUsage{
			modelID: 1466, input: 12000, output: 340, cacheRead: 8000, reasoning: 110,
			id11: "req-parity-shared", id7: "req-parity-shared",
		},
	}
	origOnlyRow := struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}{
		idx: 1, modelID: 1466, modelName: "gemini-4-neon", tsSecs: baseSec + 10,
		usage: testAgyUsage{
			modelID: 1466, input: 1500, output: 190, cacheRead: 10000, reasoning: 40,
			id11: "req-parity-orig-2", id7: "req-parity-orig-2",
		},
	}
	forkOnlyRow := struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}{
		idx: 1, modelID: 333, modelName: "claude-sonnet-4-5", tsSecs: baseSec + 25,
		usage: testAgyUsage{
			modelID: 333, input: 800, output: 120, cacheRead: 500, cacheWrite: 2400, reasoning: 30,
			id11: "req-parity-fork-only", id7: "req-parity-fork-only",
		},
	}

	origPath, origBytes := writeDB("conv-orig.db", []struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}{sharedRow, origOnlyRow})

	forkPath, forkBytes := writeDB("conv-fork.db", []struct {
		idx       int64
		modelID   uint64
		modelName string
		tsSecs    uint64
		usage     testAgyUsage
	}{sharedRow, forkOnlyRow})

	type modelTotals struct {
		Input      int64
		Output     int64
		CacheRead  int64
		CacheWrite int64
		Reasoning  int64
		Records    int
	}
	addPtr := func(dst *int64, p *int64) {
		if p != nil {
			*dst += *p
		}
	}

	// Track 1: shared DedupeState across both DBs -> agyRecordToObservation.
	t1Dedupe := agydecode.NewDedupeState()
	t1ByModel := map[string]modelTotals{}
	now := time.Date(2026, 11, 26, 19, 0, 0, 0, time.UTC)
	for _, p := range []string{origPath, forkPath} {
		res, err := agydecode.DecodeFile(context.Background(), p, agydecode.Options{
			AgyVersion: "1.5.18",
			Dedupe:     t1Dedupe,
		})
		if err != nil {
			t.Fatalf("Track 1 DecodeFile(%s): %v", p, err)
		}
		for _, rec := range res.Records {
			obs := agyRecordToObservation(rec, "1.5.18", now)
			tot := t1ByModel[obs.Model]
			addPtr(&tot.Input, obs.Input)
			addPtr(&tot.Output, obs.Output)
			addPtr(&tot.CacheRead, obs.CacheRead)
			addPtr(&tot.CacheWrite, obs.CacheWrite)
			addPtr(&tot.Reasoning, obs.Reasoning)
			tot.Records++
			t1ByModel[obs.Model] = tot
		}
	}

	// Track 2: antigravity.New().Convert on the exact same two DBs.
	t2ByModel := map[string]modelTotals{}
	err := antigravity.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.5.18",
		RunID:          "run-parity",
		AgentID:        "agent-parity",
		WorkDir:        t.TempDir(),
		Files: []convert.File{
			{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-orig.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
				Generation:         0,
				Size:               int64(len(origBytes)),
				Reader:             bytes.NewReader(origBytes),
			},
			{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-fork.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
				Generation:         0,
				Size:               int64(len(forkBytes)),
				Reader:             bytes.NewReader(forkBytes),
			},
		},
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
			return nil
		}
		u := rec.Usage
		tot := t2ByModel[u.Model]
		addPtr(&tot.Input, u.Input)
		addPtr(&tot.Output, u.Output)
		addPtr(&tot.CacheRead, u.CacheRead)
		addPtr(&tot.CacheWrite, u.CacheWrite)
		addPtr(&tot.Reasoning, u.Reasoning)
		tot.Records++
		t2ByModel[u.Model] = tot
		return nil
	})
	if err != nil {
		t.Fatalf("Track 2 Convert: %v", err)
	}

	if len(t1ByModel) != 2 || len(t2ByModel) != 2 {
		t.Fatalf("expected 2 models in both tracks; t1=%+v t2=%+v", t1ByModel, t2ByModel)
	}
	for model, want := range t1ByModel {
		got, ok := t2ByModel[model]
		if !ok {
			t.Fatalf("model %q missing from Track 2 totals", model)
		}
		if got != want {
			t.Errorf("model %q parity mismatch:\n  Track 1: %+v\n  Track 2: %+v", model, want, got)
		}
	}
}
