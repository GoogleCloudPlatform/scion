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

package handlers

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/sciontool/hooks/dialects"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	"github.com/GoogleCloudPlatform/scion/pkg/testutil"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode"
	_ "modernc.org/sqlite"
)

// TestOpencodeTrack1Track2PerModelParity drives equivalent OpenCode 2.5.0
// events (Anthropic, Vertex AI Gemini with reasoning, Vertex AI Claude
// @default, non-aborted 400 error, and background subagent child session)
// through:
//   - Track 1: harnesses/opencode/dialect.yaml -> TelemetryHandler -> analytics outbox
//   - Track 2: pkg/trajectory/convert/opencode (opencode-1) over an allowlist_copy SQLite DB
//
// Asserts exact per-(run, model) call and token parity across all 5 token channels.
func TestOpencodeTrack1Track2PerModelParity(t *testing.T) {
	scrubTelemetryEnv(t)
	t.Setenv("SCION_USAGE_SOURCE", "hooks")
	t.Setenv("SCION_HARNESS", "opencode")

	if got := telemetrycontract.NativeRequestIDHashForHarness("opencode", "msg_parity_1"); got != "" {
		t.Fatalf("NativeRequestIDHashForHarness(opencode) = %q, want empty", got)
	}

	md, err := dialects.LoadMappingDialect(testutil.HarnessDialectPath(t, "opencode"))
	if err != nil {
		t.Fatalf("LoadMappingDialect(opencode): %v", err)
	}

	analytics, outboxDir := hookAnalytics(t)
	h := NewTelemetryHandler(nil, nil, nil)
	h.Analytics = analytics

	// Track 1: scion-bridge.js session.step.ended / session.step.failed hook payloads.
	// Note: scion-bridge.js sums reasoning into output_tokens before emitting.
	bridgePayloads := []map[string]any{
		// 1. Anthropic main session step (raw output 35 + reasoning 10 = 45)
		{
			"hook_event_name":    "session.step.ended",
			"session_id":         "ses_main",
			"model":              "anthropic/claude-sonnet-4-6",
			"input_tokens":       float64(110),
			"output_tokens":      float64(45),
			"cached_tokens":      float64(25),
			"cache_write_tokens": float64(15),
			"reasoning_tokens":   float64(10),
		},
		// 2. Vertex AI Gemini step (raw output 45 + reasoning 25 = 70)
		{
			"hook_event_name":    "session.step.ended",
			"session_id":         "ses_main",
			"model":              "google-vertex/gemini-3-flash-preview",
			"input_tokens":       float64(180),
			"output_tokens":      float64(70),
			"cached_tokens":      float64(120),
			"cache_write_tokens": float64(0),
			"reasoning_tokens":   float64(25),
		},
		// 3. Vertex AI Claude @default step
		{
			"hook_event_name":    "session.step.ended",
			"session_id":         "ses_main",
			"model":              "google-vertex/claude-sonnet-4-6@default",
			"input_tokens":       float64(140),
			"output_tokens":      float64(42),
			"cached_tokens":      float64(60),
			"cache_write_tokens": float64(20),
			"reasoning_tokens":   float64(0),
		},
		// 4. Non-aborted 400 error step (no tokens)
		{
			"hook_event_name": "session.step.failed",
			"session_id":      "ses_main",
			"model":           "anthropic/claude-sonnet-4-6",
			"error":           "provider.invalid-request (status 400)",
		},
		// 5. Background subagent child session step (raw output 20 + reasoning 5 = 25)
		{
			"hook_event_name":    "session.step.ended",
			"session_id":         "ses_sub",
			"model":              "anthropic/claude-sonnet-4-6",
			"input_tokens":       float64(80),
			"output_tokens":      float64(25),
			"cached_tokens":      float64(0),
			"cache_write_tokens": float64(0),
			"reasoning_tokens":   float64(5),
		},
	}

	for i, raw := range bridgePayloads {
		ev, err := md.Parse(raw)
		if err != nil {
			t.Fatalf("Track 1 Parse[%d]: %v", i, err)
		}
		if err := h.Handle(ev); err != nil {
			t.Fatalf("Track 1 Handle[%d]: %v", i, err)
		}
	}

	type modelTotals struct {
		Calls      int64
		Input      int64
		Output     int64
		CacheRead  int64
		CacheWrite int64
		Reasoning  int64
	}

	t1ByModel := map[string]modelTotals{}
	for _, ev := range hookStagedEvents(t, outboxDir) {
		if ev.SourceIdentity == telemetrycontract.SourceIdentityRequestID {
			t.Errorf("Track 1 opencode event SourceIdentity = %q, must not be request_id", ev.SourceIdentity)
		}
		tot := t1ByModel[ev.Model]
		tot.Calls += ev.Calls
		if ev.Input != nil {
			tot.Input += *ev.Input
		}
		if ev.Output != nil {
			tot.Output += *ev.Output
		}
		if ev.CacheRead != nil {
			tot.CacheRead += *ev.CacheRead
		}
		if ev.CacheWrite != nil {
			tot.CacheWrite += *ev.CacheWrite
		}
		if ev.Reasoning != nil {
			tot.Reasoning += *ev.Reasoning
		}
		t1ByModel[ev.Model] = tot
	}

	// Track 2: matching OpenCode 2.5.0 allowlist_copy SQLite DB (including an
	// aborted step that both Track 1 and Track 2 skip).
	dbPath := filepath.Join(t.TempDir(), "parity.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`
		PRAGMA journal_mode = DELETE;
		CREATE TABLE project (id TEXT PRIMARY KEY, worktree TEXT NOT NULL, vcs TEXT, name TEXT, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, time_active INTEGER, sandboxes TEXT NOT NULL);
		CREATE TABLE session_v2 (id TEXT PRIMARY KEY, project_id TEXT NOT NULL, parent_id TEXT, fork_session_id TEXT, fork_boundary TEXT, slug TEXT NOT NULL, directory TEXT NOT NULL, title TEXT, version TEXT NOT NULL, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_reasoning INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, agent TEXT, model TEXT, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, idle_outcome TEXT);
		CREATE TABLE session_message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, type TEXT NOT NULL, seq INTEGER NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
		CREATE TABLE session_part (message_id TEXT NOT NULL, session_id TEXT NOT NULL, ordinal INTEGER NOT NULL, type TEXT NOT NULL, call_id TEXT, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL, PRIMARY KEY (message_id, ordinal));

		INSERT INTO session_v2 VALUES ('ses_main','p1',NULL,NULL,NULL,'main','/w','Main','2.5.0',0,0,0,0,0,0,'build','',1796863820000,1796863910000,'succeeded');
		INSERT INTO session_v2 VALUES ('ses_sub','p1','ses_main',NULL,NULL,'sub','/w','Sub','2.5.0',0,0,0,0,0,0,'general','',1796863850000,1796863860000,'succeeded');

		INSERT INTO session_message VALUES ('m1','ses_main','assistant',1,1796863821000,1796863822000,'{"time":{"created":1796863821000,"completed":1796863822000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":110,"output":35,"reasoning":10,"cache":{"read":25,"write":15}}}');
		INSERT INTO session_message VALUES ('m2','ses_main','assistant',2,1796863823000,1796863824000,'{"time":{"created":1796863823000,"completed":1796863824000},"model":{"id":"gemini-3-flash-preview","providerID":"google-vertex"},"finish":"stop","cost":0.0003,"tokens":{"input":180,"output":45,"reasoning":25,"cache":{"read":120,"write":0}}}');
		INSERT INTO session_message VALUES ('m3','ses_main','assistant',3,1796863825000,1796863826000,'{"time":{"created":1796863825000,"completed":1796863826000},"model":{"id":"claude-sonnet-4-6@default","providerID":"google-vertex"},"finish":"stop","cost":0.0011,"tokens":{"input":140,"output":42,"reasoning":0,"cache":{"read":60,"write":20}}}');
		INSERT INTO session_message VALUES ('m4','ses_main','assistant',4,1796863827000,1796863828000,'{"time":{"created":1796863827000,"completed":1796863828000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"error","error":{"type":"provider.invalid-request","status":400}}');
		INSERT INTO session_message VALUES ('m5','ses_main','assistant',5,1796863829000,1796863829500,'{"time":{"created":1796863829000,"completed":1796863829500},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"aborted","error":{"type":"aborted"}}');
		INSERT INTO session_message VALUES ('m6','ses_sub','assistant',1,1796863851000,1796863852000,'{"time":{"created":1796863851000,"completed":1796863852000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0005,"tokens":{"input":80,"output":20,"reasoning":5,"cache":{"read":0,"write":0}}}');
	`); err != nil {
		t.Fatalf("seed sqlite: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close sqlite: %v", err)
	}
	dbBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read sqlite: %v", err)
	}

	t2ByModel := map[string]modelTotals{}
	err = opencode.New().Convert(context.Background(), convert.Input{
		HarnessVersion: "2.5.0",
		RunID:          "run-oc-parity",
		AgentID:        "agent-oc-parity",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	}, func(rec convert.Record) error {
		if rec.Type != convert.RecordTypeUsage || rec.Usage == nil {
			return nil
		}
		u := rec.Usage
		tot := t2ByModel[u.Model]
		tot.Calls += u.Calls
		if u.Input != nil {
			tot.Input += *u.Input
		}
		if u.Output != nil {
			tot.Output += *u.Output
		}
		if u.CacheRead != nil {
			tot.CacheRead += *u.CacheRead
		}
		if u.CacheWrite != nil {
			tot.CacheWrite += *u.CacheWrite
		}
		if u.Reasoning != nil {
			tot.Reasoning += *u.Reasoning
		}
		t2ByModel[u.Model] = tot
		return nil
	})
	if err != nil {
		t.Fatalf("Track 2 Convert: %v", err)
	}

	if len(t1ByModel) != len(t2ByModel) {
		t.Fatalf("model count mismatch: Track 1=%+v Track 2=%+v", t1ByModel, t2ByModel)
	}
	for model, want := range t1ByModel {
		got, ok := t2ByModel[model]
		if !ok {
			t.Fatalf("Track 2 missing model %q", model)
		}
		if got != want {
			t.Fatalf("per-model parity mismatch for %q:\n  Track 1: %+v\n  Track 2: %+v", model, want, got)
		}
	}
}
