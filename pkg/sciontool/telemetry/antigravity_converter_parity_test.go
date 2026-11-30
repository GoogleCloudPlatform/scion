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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/antigravity"
	"google.golang.org/protobuf/encoding/protowire"
)

func encodeTestAgyUsageWithID12(u testAgyUsage, id12 string) []byte {
	b := encodeTestAgyUsage(u)
	if id12 != "" {
		b = protowire.AppendTag(b, 12, protowire.BytesType)
		b = protowire.AppendString(b, id12)
	}
	return b
}

func encodeTestGenMetaRawUsage(modelID uint64, modelName string, tsSecs uint64, usagePB []byte) []byte {
	var d []byte
	if modelID > 0 {
		d = protowire.AppendTag(d, 3, protowire.VarintType)
		d = protowire.AppendVarint(d, modelID)
	}
	if len(usagePB) > 0 {
		d = protowire.AppendTag(d, 4, protowire.BytesType)
		d = protowire.AppendBytes(d, usagePB)
	}
	if tsSecs > 0 {
		var ts []byte
		ts = protowire.AppendTag(ts, 1, protowire.VarintType)
		ts = protowire.AppendVarint(ts, tsSecs)
		var f9 []byte
		f9 = protowire.AppendTag(f9, 4, protowire.BytesType)
		f9 = protowire.AppendBytes(f9, ts)
		d = protowire.AppendTag(d, 9, protowire.BytesType)
		d = protowire.AppendBytes(d, f9)
	}
	if modelName != "" {
		d = protowire.AppendTag(d, 19, protowire.BytesType)
		d = protowire.AppendString(d, modelName)
	}
	var root []byte
	root = protowire.AppendTag(root, 1, protowire.BytesType)
	root = protowire.AppendBytes(root, d)
	return root
}

// TestAntigravityConverter_Track1Track2Parity drives the same synthetic
// Antigravity SQLite databases (including a forked-DB pair with BOTH a
// growth-delta shared call and an identity-key-bridged shared call) through:
//   - Track 1: the real AntigravitySQLiteTailer.PollOnce -> agyRecordToObservation
//     -> UsageAnalytics -> AnalyticsOutbox pipeline;
//   - Track 2: pkg/trajectory/convert/antigravity.New().Convert;
//
// and asserts exact per-model token parity across input, output, cache_read,
// cache_write, and reasoning, plus confirms RequestIDScope/RequestIDEvent stay
// unset on the antigravity registry spec.
//
// Because the fork includes both a growth-delta call (100 -> 150) and a
// key-bridged call ({id11, id12} vs {id12, id7}), this test FAILS if the
// converter's cross-DB shared agydecode.DedupeState is disabled.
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

	setTestAgyEnv(t)
	home := t.TempDir()
	outbox, err := OpenAnalyticsOutbox(HubAnalyticsOutboxDirFor(home))
	if err != nil {
		t.Fatalf("open outbox: %v", err)
	}
	analytics := NewUsageAnalytics(outbox, telemetrycontract.UsageSourceSQLiteNative)
	seedEmptyAgyState(t, home)

	tailer := NewAntigravitySQLiteTailer(AntigravitySQLiteConfig{
		AgentHome:         home,
		DisableWakeSocket: true,
		Analytics:         analytics,
		DetectVersion:     func(context.Context) (string, error) { return "1.5.18", nil },
	})

	// Baseline empty conversations dir before creating orig and fork DBs so
	// baselining does not swallow them.
	if err := tailer.PollOnce(context.Background()); err != nil {
		t.Fatalf("baseline PollOnce: %v", err)
	}

	baseSec := uint64(time.Date(2026, 11, 26, 18, 0, 0, 0, time.UTC).Unix())
	convDir := AgyConversationsDir(home)

	// 1. Original DB:
	//    - growth call (id11="req-parity-grow", in=100, out=20)
	//    - bridged call ({id11="req-b11", id12="req-b12"}, in=200, out=30, cacheRead=500)
	origPath := filepath.Join(convDir, "conv-a-orig.db")
	origDB := createTestAgyDB(t, origPath)
	growOrig := encodeTestGenMeta(1466, "gemini-4-neon", baseSec, testAgyUsage{
		modelID: 1466, input: 100, output: 20, reasoning: 5, id11: "req-parity-grow",
	})
	bridgeOrig := encodeTestGenMetaRawUsage(1466, "gemini-4-neon", baseSec+10, encodeTestAgyUsageWithID12(testAgyUsage{
		modelID: 1466, input: 200, output: 30, cacheRead: 500, id11: "req-b11",
	}, "req-b12"))
	if _, err := origDB.Exec(`INSERT INTO gen_metadata(idx, data, size) VALUES (0, ?, ?), (1, ?, ?)`,
		growOrig, len(growOrig), bridgeOrig, len(bridgeOrig)); err != nil {
		t.Fatalf("insert orig rows: %v", err)
	}
	if err := origDB.Close(); err != nil {
		t.Fatalf("close origDB: %v", err)
	}

	// 2. Forked DB:
	//    - growth call grown to in=150, out=35, reasoning=12 (same id11)
	//    - bridged call with {id12="req-b12", id7="req-b7"} (same counts, must merge!)
	//    - fork-only call on claude-sonnet-4-5
	forkPath := filepath.Join(convDir, "conv-b-fork.db")
	forkDB := createTestAgyDB(t, forkPath)
	growFork := encodeTestGenMeta(1466, "gemini-4-neon", baseSec+15, testAgyUsage{
		modelID: 1466, input: 150, output: 35, reasoning: 12, id11: "req-parity-grow",
	})
	bridgeFork := encodeTestGenMetaRawUsage(1466, "gemini-4-neon", baseSec+20, encodeTestAgyUsageWithID12(testAgyUsage{
		modelID: 1466, input: 200, output: 30, cacheRead: 500, id7: "req-b7",
	}, "req-b12"))
	forkOnly := encodeTestGenMeta(333, "claude-sonnet-4-5", baseSec+25, testAgyUsage{
		modelID: 333, input: 800, output: 120, cacheRead: 400, cacheWrite: 2400, reasoning: 30,
		id11: "req-parity-fork-only", id7: "req-parity-fork-only",
	})
	if _, err := forkDB.Exec(`INSERT INTO gen_metadata(idx, data, size) VALUES (0, ?, ?), (1, ?, ?), (2, ?, ?)`,
		growFork, len(growFork), bridgeFork, len(bridgeFork), forkOnly, len(forkOnly)); err != nil {
		t.Fatalf("insert fork rows: %v", err)
	}
	if err := forkDB.Close(); err != nil {
		t.Fatalf("close forkDB: %v", err)
	}

	// Drive real Track 1 tailer over both DBs.
	if err := tailer.PollOnce(context.Background()); err != nil {
		t.Fatalf("PollOnce: %v", err)
	}

	type modelTotals struct {
		Input      int64
		Output     int64
		CacheRead  int64
		CacheWrite int64
		Reasoning  int64
	}
	addPtr := func(dst *int64, p *int64) {
		if p != nil {
			*dst += *p
		}
	}

	t1ByModel := map[string]modelTotals{}
	events := drainOutboxEvents(t, outbox)
	if len(events) == 0 {
		t.Fatal("Track 1 tailer emitted 0 events")
	}
	for _, ev := range events {
		if ev.UsageSource != telemetrycontract.UsageSourceSQLiteNative {
			continue
		}
		tot := t1ByModel[ev.Model]
		addPtr(&tot.Input, ev.Input)
		addPtr(&tot.Output, ev.Output)
		addPtr(&tot.CacheRead, ev.CacheRead)
		addPtr(&tot.CacheWrite, ev.CacheWrite)
		addPtr(&tot.Reasoning, ev.Reasoning)
		t1ByModel[ev.Model] = tot
	}

	// Read exact on-disk bytes of both DBs for Track 2 conversion.
	origBytes, err := os.ReadFile(origPath)
	if err != nil {
		t.Fatalf("read origPath: %v", err)
	}
	forkBytes, err := os.ReadFile(forkPath)
	if err != nil {
		t.Fatalf("read forkPath: %v", err)
	}

	t2ByModel := map[string]modelTotals{}
	err = antigravity.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "1.5.18",
		RunID:          "run-parity",
		AgentID:        "agent-parity",
		WorkDir:        t.TempDir(),
		Files: []convert.File{
			{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-a-orig.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodVacuumInto,
				Generation:         0,
				Size:               int64(len(origBytes)),
				Reader:             bytes.NewReader(origBytes),
			},
			{
				NativeRelativePath: ".gemini/antigravity-cli/conversations/conv-b-fork.db",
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
		t2ByModel[u.Model] = tot
		return nil
	})
	if err != nil {
		t.Fatalf("Track 2 Convert: %v", err)
	}

	// Sanity-check exact expected totals so both tracks can't agree on a wrong number.
	wantGemini := modelTotals{Input: 350, Output: 65, CacheRead: 500, Reasoning: 12}
	wantClaude := modelTotals{Input: 800, Output: 120, CacheRead: 400, CacheWrite: 2400, Reasoning: 30}
	if t1ByModel["gemini-4-neon"] != wantGemini {
		t.Fatalf("Track 1 gemini-4-neon = %+v, want %+v", t1ByModel["gemini-4-neon"], wantGemini)
	}
	if t1ByModel["claude-sonnet-4-5"] != wantClaude {
		t.Fatalf("Track 1 claude-sonnet-4-5 = %+v, want %+v", t1ByModel["claude-sonnet-4-5"], wantClaude)
	}

	if len(t1ByModel) != len(t2ByModel) {
		t.Fatalf("model count mismatch: t1=%+v t2=%+v", t1ByModel, t2ByModel)
	}
	for model, want := range t1ByModel {
		got, ok := t2ByModel[model]
		if !ok {
			t.Fatalf("model %q missing from Track 2 totals", model)
		}
		if got != want {
			t.Errorf("model %q parity mismatch:\n  Track 1 (tailer): %+v\n  Track 2 (conv):   %+v", model, want, got)
		}
	}
}
