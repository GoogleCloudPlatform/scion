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

package opencode_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/kit/kittest"
	"github.com/GoogleCloudPlatform/scion/pkg/trajectory/convert/opencode"
	_ "modernc.org/sqlite"
)

const opencode250Schema = `
PRAGMA journal_mode = DELETE;
CREATE TABLE project (
	id TEXT PRIMARY KEY,
	worktree TEXT NOT NULL,
	vcs TEXT,
	name TEXT,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	time_active INTEGER,
	sandboxes TEXT NOT NULL
);
CREATE TABLE session_v2 (
	id TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	parent_id TEXT,
	fork_session_id TEXT,
	fork_boundary TEXT,
	slug TEXT NOT NULL,
	directory TEXT NOT NULL,
	title TEXT,
	version TEXT NOT NULL,
	cost REAL,
	tokens_input INTEGER,
	tokens_output INTEGER,
	tokens_reasoning INTEGER,
	tokens_cache_read INTEGER,
	tokens_cache_write INTEGER,
	agent TEXT,
	model TEXT,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	idle_outcome TEXT
);
CREATE TABLE session_message (
	id TEXT PRIMARY KEY,
	session_id TEXT NOT NULL,
	type TEXT NOT NULL,
	seq INTEGER NOT NULL,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL
);
CREATE TABLE session_part (
	message_id TEXT NOT NULL,
	session_id TEXT NOT NULL,
	ordinal INTEGER NOT NULL,
	type TEXT NOT NULL,
	call_id TEXT,
	time_created INTEGER NOT NULL,
	time_updated INTEGER NOT NULL,
	data TEXT NOT NULL,
	PRIMARY KEY (message_id, ordinal)
);
`

func createFixtureDB(tb testing.TB, populate func(tb testing.TB, db *sql.DB)) []byte {
	tb.Helper()
	dbPath := filepath.Join(tb.TempDir(), "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		tb.Fatalf("open sqlite: %v", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(opencode250Schema); err != nil {
		_ = db.Close()
		tb.Fatalf("create schema: %v", err)
	}
	populate(tb, db)
	if _, err := db.Exec(`VACUUM;`); err != nil {
		_ = db.Close()
		tb.Fatalf("vacuum: %v", err)
	}
	if err := db.Close(); err != nil {
		tb.Fatalf("close sqlite: %v", err)
	}
	b, err := os.ReadFile(dbPath)
	if err != nil {
		tb.Fatalf("read sqlite: %v", err)
	}
	return b
}

func mustExec(tb testing.TB, db *sql.DB, q string, args ...any) {
	tb.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		tb.Fatalf("exec %q: %v", q, err)
	}
}

func buildAnthropicFixtureBytes(tb testing.TB) []byte {
	return createFixtureDB(tb, func(tb testing.TB, db *sql.DB) {
		mustExec(tb, db, `INSERT INTO project VALUES ('proj_1','/workspace','git','scion',1796863820000,1796863825000,1796863825000,'[]')`)
		// Note: session_v2 totals intentionally exceed SUM(session_message) to simulate title-gen helper call.
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_anth_1','proj_1',NULL,NULL,NULL,'anthropic-demo','/workspace','Anthropic Demo','2.5.0',
			0.0025,500,120,20,80,40,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796863820000,1796863825000,'succeeded'
		)`)
		// Turn 1: user
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_anth_1','ses_anth_1','user',1,1796863820904,1796863820904,
			'{"time":{"created":1796863820904},"text":"List files and read missing.txt","files":[]}'
		)`)
		// Turn 2: assistant with reasoning (with native.signature), text, shell completed, read error
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_anth_2','ses_anth_1','assistant',2,1796863820937,1796863821086,
			'{"time":{"created":1796863820937,"firstToken":1796863821071,"streamed":1796863821080,"completed":1796863821086},"agent":"build","model":{"id":"claude-sonnet-4-6","providerID":"anthropic","variant":"default"},"content":[],"finish":"tool-calls","rawFinish":"tool_use","cost":0.00091875,"tokens":{"input":110,"output":35,"reasoning":10,"cache":{"read":25,"write":15}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_anth_2','ses_anth_1',0,'reasoning',NULL,1796863820940,1796863820950,
			'{"type":"reasoning","text":"Checking workspace files first.","native":{"signature":"CANARY_ANTHROPIC_SIG_DO_NOT_EMIT"}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_anth_2','ses_anth_1',1,'text',NULL,1796863820960,1796863820970,
			'{"type":"text","text":"Let me check the files."}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_anth_2','ses_anth_1',2,'tool','toolu_shell_1',1796863820980,1796863821020,
			'{"type":"tool","id":"toolu_shell_1","name":"shell","executed":false,"state":{"status":"completed","input":{"command":"ls -la"},"content":[{"type":"text","text":"README.md\ngo.mod"}],"metadata":{"status":"completed","truncated":false,"exit":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_anth_2','ses_anth_1',3,'tool','toolu_read_2',1796863821030,1796863821060,
			'{"type":"tool","id":"toolu_read_2","name":"read","executed":false,"state":{"status":"error","input":{"path":"missing.txt"},"error":{"type":"tool.execution","message":"File not found: missing.txt"}}}'
		)`)
		// Turn 3: assistant HTTP 400 error with secret canary in error.message and error.response.body
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_anth_3','ses_anth_1','assistant',3,1796863824164,1796863824200,
			'{"time":{"created":1796863824164,"completed":1796863824200},"agent":"build","model":{"id":"claude-sonnet-4-6","providerID":"anthropic","variant":"default"},"content":[],"finish":"error","error":{"type":"provider.invalid-request","message":"CANARY_SECRET_ERR_MSG_sk_test_12345","status":400,"response":{"body":"CANARY_SECRET_BODY_Bearer_xyz987"}}}'
		)`)
		// Turn 4: idle sentinel
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_anth_4','ses_anth_1','idle',4,1796863824210,1796863824210,
			'{"time":{"created":1796863824210},"outcome":"failed"}'
		)`)
	})
}

func buildVertexAIFixtureBytes(tb testing.TB) []byte {
	return createFixtureDB(tb, func(tb testing.TB, db *sql.DB) {
		mustExec(tb, db, `INSERT INTO project VALUES ('proj_v','/workspace','git','scion',1796863890000,1796863905000,1796863905000,'[]')`)
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_vertex_1','proj_v',NULL,NULL,NULL,'vertex-demo','/workspace','Vertex Demo','2.5.0',
			0.001449,320,87,25,180,20,'build','{"id":"gemini-3-flash-preview","providerID":"google-vertex"}',
			1796863899000,1796863905000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_v_1','ses_vertex_1','user',1,1796863899100,1796863899100,
			'{"time":{"created":1796863899100},"text":"Summarize architecture","files":[]}'
		)`)
		// Vertex AI Gemini: output=45, reasoning=25 -> canonical Output = 70; thoughtSignature excluded
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_v_2','ses_vertex_1','assistant',2,1796863899650,1796863899919,
			'{"time":{"created":1796863899650,"completed":1796863899919},"agent":"build","model":{"id":"gemini-3-flash-preview","providerID":"google-vertex","variant":"default"},"content":[],"finish":"stop","rawFinish":"STOP","cost":0.000306,"tokens":{"input":180,"output":45,"reasoning":25,"cache":{"read":120,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_v_2','ses_vertex_1',0,'reasoning',NULL,1796863899660,1796863899700,
			'{"type":"reasoning","text":"Analyzing Vertex Gemini response.","native":{"thoughtSignature":"CANARY_VERTEX_THOUGHT_SIG"}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_v_2','ses_vertex_1',1,'text',NULL,1796863899710,1796863899900,
			'{"type":"text","text":"Gemini summary complete."}'
		)`)
		// Vertex AI Claude (@default suffix)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_v_3','ses_vertex_1','assistant',3,1796863901000,1796863901500,
			'{"time":{"created":1796863901000,"completed":1796863901500},"agent":"build","model":{"id":"claude-sonnet-4-6@default","providerID":"google-vertex","variant":"default"},"content":[],"finish":"stop","rawFinish":"end_turn","cost":0.001143,"tokens":{"input":140,"output":42,"reasoning":0,"cache":{"read":60,"write":20}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_v_3','ses_vertex_1',0,'text',NULL,1796863901100,1796863901400,
			'{"type":"text","text":"Vertex Claude review complete."}'
		)`)
	})
}

func buildForkAndSubagentFixtureBytes(tb testing.TB) []byte {
	return createFixtureDB(tb, func(tb testing.TB, db *sql.DB) {
		mustExec(tb, db, `INSERT INTO project VALUES ('proj_fs','/workspace','git','scion',1796864000000,1796864100000,1796864100000,'[]')`)
		// 1. Origin session
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_origin','proj_fs',NULL,NULL,NULL,'origin','/workspace','Origin','2.5.0',
			0.001,100,30,0,10,5,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864000000,1796864020000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_orig_1','ses_origin','user',1,1796864001000,1796864001000,
			'{"time":{"created":1796864001000},"text":"Spawn child and continue"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_orig_2','ses_origin','assistant',2,1796864002000,1796864003000,
			'{"time":{"created":1796864002000,"completed":1796864003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"tool-calls","cost":0.001,"tokens":{"input":100,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_orig_2','ses_origin',0,'tool','call_sub_1',1796864002100,1796864002900,
			'{"type":"tool","id":"call_sub_1","name":"subagent","state":{"status":"completed","input":{"prompt":"Run child task"},"content":[{"type":"text","text":"Launched child"}],"metadata":{"sessionID":"ses_child"}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_orig_3','ses_origin','synthetic',3,1796864010000,1796864010000,
			'{"metadata":{"source":"subagent","childID":"ses_child","agent":"General","state":"completed"},"time":{"created":1796864010000},"text":"<background-result>Child done</background-result>","description":"Run child task"}'
		)`)

		// 2. Background subagent child session
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_child','proj_fs','ses_origin',NULL,NULL,'child','/workspace','Child','2.5.0',
			0.0005,80,20,5,0,0,'general','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864004000,1796864009000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_child_1','ses_child','user',1,1796864004100,1796864004100,
			'{"time":{"created":1796864004100},"text":"Run child task"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_child_2','ses_child','assistant',2,1796864005000,1796864008000,
			'{"time":{"created":1796864005000,"completed":1796864008000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0005,"tokens":{"input":80,"output":20,"reasoning":5,"cache":{"read":0,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_child_2','ses_child',0,'text',NULL,1796864006000,1796864008000,
			'{"type":"text","text":"Child task finished."}'
		)`)

		// 3. First-hop fork of ses_origin through msg_orig_2
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_fork1','proj_fs',NULL,'ses_origin','{"type":"through","messageID":"msg_orig_2"}','fork1','/workspace','Fork 1','2.5.0',
			0.002,250,60,0,20,10,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864030000,1796864050000,'succeeded'
		)`)
		// Copied pre-fork rows (new IDs, same seq 1 & 2!)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork1_copy_1','ses_fork1','user',1,1796864001000,1796864001000,
			'{"time":{"created":1796864001000},"text":"Spawn child and continue"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork1_copy_2','ses_fork1','assistant',2,1796864002000,1796864003000,
			'{"time":{"created":1796864002000,"completed":1796864003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"tool-calls","cost":0.001,"tokens":{"input":100,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
		)`)
		// Fork notice
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork_notice_ses_fork1','ses_fork1','synthetic',3,1796864030100,1796864030100,
			'{"time":{"created":1796864030100},"text":"<fork-notice>Forked from ses_origin</fork-notice>","description":"Fork notice"}'
		)`)
		// New post-fork turn (MUST emit usage_record)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork1_new_4','ses_fork1','user',4,1796864031000,1796864031000,
			'{"time":{"created":1796864031000},"text":"Post-fork question"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork1_new_5','ses_fork1','assistant',5,1796864032000,1796864033000,
			'{"time":{"created":1796864032000,"completed":1796864033000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0012,"tokens":{"input":150,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_fork1_new_5','ses_fork1',0,'text',NULL,1796864032500,1796864033000,
			'{"type":"text","text":"Post-fork answer."}'
		)`)
		// Aborted assistant turn (zero tokens -> no usage_record, ATIF step "[aborted]")
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork1_abort_6','ses_fork1','assistant',6,1796864035000,1796864035100,
			'{"time":{"created":1796864035000,"completed":1796864035100},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"aborted","error":{"type":"aborted"}}'
		)`)

		// 4. Second-hop fork of ses_fork1 through msg_fork1_new_5
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_fork2','proj_fs',NULL,'ses_fork1','{"type":"through","messageID":"msg_fork1_new_5"}','fork2','/workspace','Fork 2','2.5.0',
			0.003,400,90,0,30,15,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864060000,1796864080000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork2_copy_2','ses_fork2','assistant',2,1796864002000,1796864003000,
			'{"time":{"created":1796864002000,"completed":1796864003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"tool-calls","cost":0.001,"tokens":{"input":100,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork2_copy_5','ses_fork2','assistant',5,1796864032000,1796864033000,
			'{"time":{"created":1796864032000,"completed":1796864033000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0012,"tokens":{"input":150,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork_notice_ses_fork2','ses_fork2','synthetic',6,1796864060100,1796864060100,
			'{"time":{"created":1796864060100},"text":"<fork-notice>Forked from ses_fork1</fork-notice>","description":"Fork notice"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork2_new_7','ses_fork2','assistant',7,1796864062000,1796864063000,
			'{"time":{"created":1796864062000,"completed":1796864063000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0008,"tokens":{"input":90,"output":25,"reasoning":0,"cache":{"read":5,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_fork2_new_7','ses_fork2',0,'text',NULL,1796864062500,1796864063000,
			'{"type":"text","text":"Second-hop fork answer."}'
		)`)
	})
}

func buildResumedGen0Bytes(tb testing.TB) []byte {
	return createFixtureDB(tb, func(tb testing.TB, db *sql.DB) {
		mustExec(tb, db, `INSERT INTO project VALUES ('proj_r','/workspace','git','scion',1796865000000,1796865010000,1796865010000,'[]')`)
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_res_1','proj_r',NULL,NULL,NULL,'resumed-1','/workspace','Resumed 1','2.5.0',
			0.001,100,20,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796865000000,1796865010000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_1','ses_res_1','user',1,1796865001000,1796865001000,
			'{"time":{"created":1796865001000},"text":"Initial prompt"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_2','ses_res_1','assistant',2,1796865002000,1796865003000,
			'{"time":{"created":1796865002000,"completed":1796865003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_res_2','ses_res_1',0,'text',NULL,1796865002500,1796865003000,
			'{"type":"text","text":"Initial answer"}'
		)`)
	})
}

func buildResumedGen1Bytes(tb testing.TB) []byte {
	return createFixtureDB(tb, func(tb testing.TB, db *sql.DB) {
		mustExec(tb, db, `INSERT INTO project VALUES ('proj_r','/workspace','git','scion',1796865000000,1796865100000,1796865100000,'[]')`)
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_res_1','proj_r',NULL,NULL,NULL,'resumed-1','/workspace','Resumed 1','2.5.0',
			0.002,220,50,0,50,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796865000000,1796865050000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_1','ses_res_1','user',1,1796865001000,1796865001000,
			'{"time":{"created":1796865001000},"text":"Initial prompt"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_2','ses_res_1','assistant',2,1796865002000,1796865003000,
			'{"time":{"created":1796865002000,"completed":1796865003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_res_2','ses_res_1',0,'text',NULL,1796865002500,1796865003000,
			'{"type":"text","text":"Initial answer"}'
		)`)
		// Resumed turn appended via opencode run --continue
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_3','ses_res_1','user',3,1796865040000,1796865040000,
			'{"time":{"created":1796865040000},"text":"Continue prompt"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res_4','ses_res_1','assistant',4,1796865041000,1796865042000,
			'{"time":{"created":1796865041000,"completed":1796865042000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0011,"tokens":{"input":120,"output":30,"reasoning":0,"cache":{"read":50,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_res_4','ses_res_1',0,'text',NULL,1796865041500,1796865042000,
			'{"type":"text","text":"Continued answer"}'
		)`)
		// Second session created in the resumed invocation
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_res_2','proj_r',NULL,NULL,NULL,'resumed-2','/workspace','Resumed 2','2.5.0',
			0.0007,70,15,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796865080000,1796865090000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_res2_1','ses_res_2','assistant',1,1796865081000,1796865082000,
			'{"time":{"created":1796865081000,"completed":1796865082000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0007,"tokens":{"input":70,"output":15,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_part VALUES (
			'msg_res2_1','ses_res_2',0,'text',NULL,1796865081500,1796865082000,
			'{"type":"text","text":"Second session reply"}'
		)`)
	})
}

// TestWriteFixtures regenerates testdata/*.db when OC2_UPDATE_FIXTURES=1.
func TestWriteFixtures(t *testing.T) {
	if os.Getenv("OC2_UPDATE_FIXTURES") != "1" {
		return
	}
	dir := filepath.Join("testdata")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir testdata: %v", err)
	}
	fixtures := map[string][]byte{
		"anthropic_session.db": buildAnthropicFixtureBytes(t),
		"vertex_ai_session.db": buildVertexAIFixtureBytes(t),
		"fork_and_subagent.db": buildForkAndSubagentFixtureBytes(t),
		"resumed_gen0.db":      buildResumedGen0Bytes(t),
		"resumed_gen1.db":      buildResumedGen1Bytes(t),
	}
	for name, data := range fixtures {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
}

type collectedOutput struct {
	usages []telemetrycontract.UsageRecordInput
	steps  []struct {
		SessionID string
		Step      atifv18.Step
	}
	metas []convert.SessionMeta
	raw   string
}

func runConvert(t *testing.T, conv *opencode.Converter, in convert.Input) collectedOutput {
	t.Helper()
	var out collectedOutput
	var rawBuf strings.Builder
	err := conv.Convert(context.Background(), in, func(rec convert.Record) error {
		b, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		rawBuf.Write(b)
		rawBuf.WriteByte('\n')
		switch rec.Type {
		case convert.RecordTypeUsage:
			if rec.Usage != nil {
				out.usages = append(out.usages, *rec.Usage)
			}
		case convert.RecordTypeATIFStep:
			if rec.ATIFStep != nil {
				out.steps = append(out.steps, struct {
					SessionID string
					Step      atifv18.Step
				}{SessionID: rec.SessionID, Step: *rec.ATIFStep})
			}
		case convert.RecordTypeSessionMeta:
			if rec.SessionMeta != nil {
				out.metas = append(out.metas, *rec.SessionMeta)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Convert failed: %v", err)
	}
	out.raw = rawBuf.String()
	return out
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestAnthropicSessionFixture(t *testing.T) {
	dbBytes := readFixture(t, "anthropic_session.db")
	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Generation:         0,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})

	// Secret-safety assertions: neither native.signature nor error.message / error.response.body may ever appear.
	for _, canary := range []string{
		"CANARY_ANTHROPIC_SIG_DO_NOT_EMIT",
		"CANARY_SECRET_ERR_MSG_sk_test_12345",
		"CANARY_SECRET_BODY_Bearer_xyz987",
	} {
		if strings.Contains(out.raw, canary) {
			t.Fatalf("secret/signature canary %q leaked into converter output", canary)
		}
	}

	// 2 usage records (msg_anth_2 OK + msg_anth_3 400 error; idle skipped; title-gen helper NOT fabricated).
	if len(out.usages) != 2 {
		t.Fatalf("got %d usage records, want 2: %+v", len(out.usages), out.usages)
	}
	u0 := out.usages[0]
	if u0.Model != "anthropic/claude-sonnet-4-6" || u0.ModelSource != telemetrycontract.ModelSourceEvent {
		t.Fatalf("u0 model = (%q, %q), want (anthropic/claude-sonnet-4-6, event)", u0.Model, u0.ModelSource)
	}
	if u0.Status != telemetrycontract.UsageRecordStatusOK || u0.Calls != 1 {
		t.Fatalf("u0 status/calls = (%q, %d), want (ok, 1)", u0.Status, u0.Calls)
	}
	if u0.InputDerivation != telemetrycontract.InputDerivationReported || u0.TokenStatus != telemetrycontract.TokenStatusReported {
		t.Fatalf("u0 derivation/status = (%q, %q), want (reported, reported)", u0.InputDerivation, u0.TokenStatus)
	}
	if u0.Input == nil || *u0.Input != 110 || u0.Output == nil || *u0.Output != 45 || u0.Reasoning == nil || *u0.Reasoning != 10 || u0.CacheRead == nil || *u0.CacheRead != 25 || u0.CacheWrite == nil || *u0.CacheWrite != 15 {
		t.Fatalf("u0 tokens mismatch: in=%v out=%v reas=%v cr=%v cw=%v", u0.Input, u0.Output, u0.Reasoning, u0.CacheRead, u0.CacheWrite)
	}
	if u0.ReportedCostMicros == nil || *u0.ReportedCostMicros != 919 || u0.ReportedCostCurrency != "USD" || u0.ReportedCostSource != "harness" {
		t.Fatalf("u0 cost = (%v, %q, %q), want (919, USD, harness)", u0.ReportedCostMicros, u0.ReportedCostCurrency, u0.ReportedCostSource)
	}

	u1 := out.usages[1]
	if u1.Status != telemetrycontract.UsageRecordStatusError || u1.Calls != 1 || u1.TokenStatus != telemetrycontract.TokenStatusNotReported {
		t.Fatalf("u1 error usage = %+v", u1)
	}
	if u1.Input != nil || u1.Output != nil || u1.ReportedCostMicros != nil || u1.ReportedCostSource != "" {
		t.Fatalf("u1 expected nil tokens and omitted cost, got %+v", u1)
	}

	// 3 ATIF steps: user, assistant (reasoning + text + 2 tool calls + 2 observations), assistant error.
	if len(out.steps) != 3 {
		t.Fatalf("got %d steps, want 3", len(out.steps))
	}
	s1 := out.steps[1].Step
	if s1.Source != "agent" || s1.ReasoningContent == nil || *s1.ReasoningContent != "Checking workspace files first." {
		t.Fatalf("step 2 reasoning mismatch: %+v", s1)
	}
	if len(s1.ToolCalls) != 2 || s1.ToolCalls[0].FunctionName != "shell" || s1.ToolCalls[1].FunctionName != "read" {
		t.Fatalf("step 2 tool calls mismatch: %+v", s1.ToolCalls)
	}
	if s1.Observation == nil || len(s1.Observation.Results) != 2 {
		t.Fatalf("step 2 observations mismatch: %+v", s1.Observation)
	}
	if s1.Observation.Results[0].Content == nil || !strings.Contains(s1.Observation.Results[0].Content.Text, "README.md") {
		t.Fatalf("step 2 shell observation mismatch: %+v", s1.Observation.Results[0])
	}
	if s1.Observation.Results[1].Content == nil || s1.Observation.Results[1].Content.Text != "File not found: missing.txt" {
		t.Fatalf("step 2 read error observation mismatch: %+v", s1.Observation.Results[1])
	}
	if s1.Metrics == nil || s1.Metrics.PromptTokens == nil || *s1.Metrics.PromptTokens != 150 || s1.Metrics.CompletionTokens == nil || *s1.Metrics.CompletionTokens != 45 {
		t.Fatalf("step 2 metrics mismatch: %+v", s1.Metrics)
	}

	s2 := out.steps[2].Step
	if s2.Message.Text != "provider.invalid-request (status 400)" {
		t.Fatalf("step 3 sanitized error message = %q, want %q", s2.Message.Text, "provider.invalid-request (status 400)")
	}
	if s2.Extra["error"] != "provider.invalid-request (status 400)" || s2.Extra["finish"] != "error" {
		t.Fatalf("step 3 extra = %+v", s2.Extra)
	}
}

func TestVertexAISessionFixture(t *testing.T) {
	dbBytes := readFixture(t, "vertex_ai_session.db")
	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Generation:         0,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})

	if strings.Contains(out.raw, "CANARY_VERTEX_THOUGHT_SIG") {
		t.Fatal("thoughtSignature canary leaked into output")
	}
	if len(out.usages) != 2 {
		t.Fatalf("got %d usage records, want 2", len(out.usages))
	}
	gem := out.usages[0]
	if gem.Model != "google-vertex/gemini-3-flash-preview" {
		t.Fatalf("gemini model = %q", gem.Model)
	}
	// rawOutput=45 + reasoning=25 => canonical Output=70
	if gem.Input == nil || *gem.Input != 180 || gem.Output == nil || *gem.Output != 70 || gem.Reasoning == nil || *gem.Reasoning != 25 || gem.CacheRead == nil || *gem.CacheRead != 120 || gem.CacheWrite == nil || *gem.CacheWrite != 0 {
		t.Fatalf("gemini tokens mismatch: in=%v out=%v reas=%v cr=%v cw=%v", gem.Input, gem.Output, gem.Reasoning, gem.CacheRead, gem.CacheWrite)
	}
	if gem.ReportedCostMicros == nil || *gem.ReportedCostMicros != 306 || gem.ReportedCostSource != "harness" {
		t.Fatalf("gemini cost mismatch: %+v", gem)
	}

	cl := out.usages[1]
	if cl.Model != "google-vertex/claude-sonnet-4-6@default" {
		t.Fatalf("vertex claude model = %q", cl.Model)
	}
	if cl.Input == nil || *cl.Input != 140 || cl.Output == nil || *cl.Output != 42 || cl.CacheRead == nil || *cl.CacheRead != 60 || cl.CacheWrite == nil || *cl.CacheWrite != 20 {
		t.Fatalf("vertex claude tokens mismatch: %+v", cl)
	}
}

func TestForkAndSubagentFixture(t *testing.T) {
	dbBytes := readFixture(t, "fork_and_subagent.db")
	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Generation:         0,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})

	// Expect exactly 4 usage_records:
	//   1. ses_origin / msg_orig_2
	//   2. ses_child  / msg_child_2 (IsSubagent=true)
	//   3. ses_fork1  / msg_fork1_new_5 (copied msg_fork1_copy_2 suppressed; aborted msg_fork1_abort_6 suppressed)
	//   4. ses_fork2  / msg_fork2_new_7 (both copied msg_fork2_copy_2 and msg_fork2_copy_5 suppressed)
	if len(out.usages) != 4 {
		t.Fatalf("got %d usage records, want 4: %+v", len(out.usages), out.usages)
	}
	if !out.usages[1].IsSubagent || out.usages[1].SubagentID != "ses_child" {
		t.Fatalf("expected subagent usage on index 1, got %+v", out.usages[1])
	}

	// Verify session_meta for subagent and fork stats.
	metaByID := map[string]convert.SessionMeta{}
	for _, m := range out.metas {
		metaByID[m.SessionID] = m
	}
	if !metaByID["ses_child"].IsSubagent || metaByID["ses_child"].ParentSessionID == nil || *metaByID["ses_child"].ParentSessionID != "ses_origin" {
		t.Fatalf("child session_meta mismatch: %+v", metaByID["ses_child"])
	}
	if metaByID["ses_fork1"].Stats["copied_fork_usage_skipped"] != 1 {
		t.Fatalf("ses_fork1 copied_fork_usage_skipped = %v, want 1", metaByID["ses_fork1"].Stats["copied_fork_usage_skipped"])
	}
	if metaByID["ses_fork2"].Stats["copied_fork_usage_skipped"] != 2 {
		t.Fatalf("ses_fork2 copied_fork_usage_skipped = %v, want 2", metaByID["ses_fork2"].Stats["copied_fork_usage_skipped"])
	}

	// Verify parent's subagent tool observation has SubagentTrajectoryRef -> ses_child,
	// copied fork steps have IsCopiedContext=true and Metrics=nil,
	// and aborted step has Message="[aborted]" and Extra["finish"]="aborted".
	var foundSubRef, foundCopiedStep, foundAborted bool
	for _, st := range out.steps {
		if st.SessionID == "ses_origin" && st.Step.Observation != nil {
			for _, r := range st.Step.Observation.Results {
				if len(r.SubagentTrajectoryRef) == 1 && r.SubagentTrajectoryRef[0].SessionID != nil && *r.SubagentTrajectoryRef[0].SessionID == "ses_child" {
					foundSubRef = true
				}
			}
		}
		if st.SessionID == "ses_fork1" && st.Step.IsCopiedContext != nil && *st.Step.IsCopiedContext {
			foundCopiedStep = true
			if st.Step.Metrics != nil {
				t.Fatalf("copied fork step must omit Metrics to prevent FinalMetrics double-counting: %+v", st.Step)
			}
		}
		if st.SessionID == "ses_fork1" && st.Step.Message.Text == "[aborted]" && st.Step.Extra["finish"] == "aborted" {
			foundAborted = true
		}
	}
	if !foundSubRef {
		t.Fatal("missing SubagentTrajectoryRef on parent subagent tool observation")
	}
	if !foundCopiedStep {
		t.Fatal("missing IsCopiedContext=true step on ses_fork1")
	}
	if !foundAborted {
		t.Fatal("missing [aborted] ATIF step on ses_fork1")
	}
}

func TestForkPrunedOriginFallbackAndUnresolved(t *testing.T) {
	dbBytes := createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
		// Forked session whose origin session was pruned, relying on msg_fork_notice_<sid> fallback.
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_pruned_fork','proj_1',NULL,'ses_deleted_origin','{"type":"through","messageID":"msg_gone"}','pf','/workspace','PF','2.5.0',
			0.002,200,40,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864100000,1796864120000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_pf_copy','ses_pruned_fork','assistant',1,1796864001000,1796864002000,
			'{"time":{"created":1796864001000,"completed":1796864002000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_fork_notice_ses_pruned_fork','ses_pruned_fork','synthetic',2,1796864100100,1796864100100,
			'{"time":{"created":1796864100100},"text":"Forked","description":"Fork notice"}'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_pf_new','ses_pruned_fork','assistant',3,1796864105000,1796864106000,
			'{"time":{"created":1796864105000,"completed":1796864106000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":20,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)

		// Forked session with neither origin nor fork_notice -> unresolved stat, usage still emitted.
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_unresolved','proj_1',NULL,'ses_gone2','{"type":"through","messageID":"msg_missing"}','unres','/workspace','Unres','2.5.0',
			0.001,50,10,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796864200000,1796864210000,'succeeded'
		)`)
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_unres_1','ses_unresolved','assistant',1,1796864201000,1796864202000,
			'{"time":{"created":1796864201000,"completed":1796864202000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":50,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}'
		)`)
	})

	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})

	if len(out.usages) != 2 {
		t.Fatalf("got %d usages, want 2 (1 from pruned-origin post-fork + 1 from unresolved): %+v", len(out.usages), out.usages)
	}
	metaByID := map[string]convert.SessionMeta{}
	for _, m := range out.metas {
		metaByID[m.SessionID] = m
	}
	if metaByID["ses_pruned_fork"].Stats["copied_fork_usage_skipped"] != 1 {
		t.Fatalf("expected copied_fork_usage_skipped=1 on ses_pruned_fork, got %+v", metaByID["ses_pruned_fork"].Stats)
	}
	if metaByID["ses_unresolved"].Stats["fork_boundary_unresolved"] != 1 {
		t.Fatalf("expected fork_boundary_unresolved=1 on ses_unresolved, got %+v", metaByID["ses_unresolved"].Stats)
	}
}

func TestResumedMultiGenerationAndFallback(t *testing.T) {
	gen0 := readFixture(t, "resumed_gen0.db")
	gen1 := readFixture(t, "resumed_gen1.db")
	corruptGen2 := []byte("SQLite format 3\x00this-is-corrupt-truncated-gen2")

	// 1. Passing gen0 + gen1 selects only gen1 (3 usage records total, zero double-counting).
	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Generation:         0,
				Size:               int64(len(gen0)),
				Reader:             bytes.NewReader(gen0),
			},
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Generation:         1,
				Size:               int64(len(gen1)),
				Reader:             bytes.NewReader(gen1),
			},
		},
	})
	if len(out.usages) != 3 {
		t.Fatalf("gen0+gen1 got %d usages, want 3", len(out.usages))
	}

	// 2. Passing gen0 + gen1 + corrupt gen2 falls back to gen1 and records sanitized WorkDir-independent parse_error.
	workDir := t.TempDir()
	outFallback := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        workDir,
		Files: []convert.File{
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Generation:         2,
				Size:               int64(len(corruptGen2)),
				Reader:             bytes.NewReader(corruptGen2),
			},
			{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Generation:         1,
				Size:               int64(len(gen1)),
				Reader:             bytes.NewReader(gen1),
			},
		},
	})
	if len(outFallback.usages) != 3 {
		t.Fatalf("fallback got %d usages, want 3", len(outFallback.usages))
	}
	if strings.Contains(outFallback.raw, workDir) || strings.Contains(outFallback.raw, "oc-snap-") {
		t.Fatalf("fallback output leaked WorkDir or temp dir path")
	}
	if outFallback.metas[0].Stats["parse_error"] == nil {
		t.Fatalf("expected parse_error recorded for corrupt gen2, got stats=%+v", outFallback.metas[0].Stats)
	}
}

func TestSnapshotMethodValidationAndVersionGating(t *testing.T) {
	dbBytes := readFixture(t, "resumed_gen0.db")

	// Rejected snapshot methods must emit 0 usages and record parse_error.
	for _, method := range []string{
		telemetrycontract.TrajectorySnapshotMethodVacuumInto,
		telemetrycontract.TrajectorySnapshotMethodRawCopy,
		telemetrycontract.TrajectorySnapshotMethodRawCopyTar,
		"unknown_method",
	} {
		out := runConvert(t, opencode.New(), convert.Input{
			HarnessVersion: "2.5.0",
			WorkDir:        t.TempDir(),
			Files: []convert.File{{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     method,
				Size:               int64(len(dbBytes)),
				Reader:             bytes.NewReader(dbBytes),
			}},
		})
		if len(out.usages) != 0 {
			t.Fatalf("method %q: got %d usages, want 0", method, len(out.usages))
		}
		if len(out.metas) != 1 || out.metas[0].Stats["parse_error"] == nil {
			t.Fatalf("method %q: expected fallback session_meta with parse_error, got %+v", method, out.metas)
		}
	}

	// Empty SnapshotMethod with valid SQLite magic succeeds (unit/kittest convenience).
	outEmptyMethod := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     "",
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})
	if len(outEmptyMethod.usages) != 1 {
		t.Fatalf("empty method: got %d usages, want 1", len(outEmptyMethod.usages))
	}

	// Unknown major version (3.0.0) emits TokenStatusUnverified.
	outV3 := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "3.0.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})
	if len(outV3.usages) != 1 || outV3.usages[0].TokenStatus != telemetrycontract.TokenStatusUnverified {
		t.Fatalf("v3.0.0 token_status = %+v, want unverified", outV3.usages)
	}
}

func TestForkPrunedOriginMultiHop(t *testing.T) {
	t.Run("exact_id_notice_preferred", func(t *testing.T) {
		// Multi-hop fork (A -> B -> C) where B (ses_fork1) was pruned:
		// ses_fork2 contains copied assistant turns at seq=2 and seq=5,
		// ses_fork1's copied fork notice at seq=3, ses_fork2's own fork notice
		// at seq=6 (exact ID msg_fork_notice_ses_fork2), and a new turn at seq=7.
		dbBytes := createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
			mustExec(tb, db, `INSERT INTO session_v2 VALUES (
				'ses_fork2','proj_1',NULL,'ses_fork1','{"type":"through","messageID":"msg_fork1_new_5"}','f2','/workspace','Fork 2','2.5.0',
				0.003,340,85,0,25,10,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
				1796864060000,1796864080000,'succeeded'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_fork2_copy_2','ses_fork2','assistant',2,1796864002000,1796864003000,
				'{"time":{"created":1796864002000,"completed":1796864003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_fork2_copy_3','ses_fork2','synthetic',3,1796864030100,1796864030100,
				'{"time":{"created":1796864030100},"text":"<fork-notice>Forked from ses_origin</fork-notice>","description":"Fork notice"}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_fork2_copy_5','ses_fork2','assistant',5,1796864032000,1796864033000,
				'{"time":{"created":1796864032000,"completed":1796864033000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0012,"tokens":{"input":150,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_fork_notice_ses_fork2','ses_fork2','synthetic',6,1796864060100,1796864060100,
				'{"time":{"created":1796864060100},"text":"<fork-notice>Forked from ses_fork1</fork-notice>","description":"Fork notice"}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_fork2_new_7','ses_fork2','assistant',7,1796864062000,1796864063000,
				'{"time":{"created":1796864062000,"completed":1796864063000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0008,"tokens":{"input":90,"output":25,"reasoning":0,"cache":{"read":5,"write":0}}}'
			)`)
			mustExec(tb, db, `INSERT INTO session_part VALUES (
				'msg_fork2_new_7','ses_fork2',0,'text',NULL,1796864062500,1796864063000,
				'{"type":"text","text":"Post-fork multi-hop reply."}'
			)`)
		})

		out := runConvert(t, opencode.New(), convert.Input{
			HarnessVersion: "2.5.0",
			WorkDir:        t.TempDir(),
			Files: []convert.File{{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Size:               int64(len(dbBytes)),
				Reader:             bytes.NewReader(dbBytes),
			}},
		})

		if len(out.usages) != 1 || out.usages[0].Input == nil || *out.usages[0].Input != 90 {
			t.Fatalf("got usages=%+v, want exactly 1 post-fork usage (input=90)", out.usages)
		}
		if len(out.metas) != 1 || out.metas[0].Stats["copied_fork_usage_skipped"] != 2 {
			t.Fatalf("copied_fork_usage_skipped = %v, want 2", out.metas[0].Stats["copied_fork_usage_skipped"])
		}
		if len(out.steps) != 5 {
			t.Fatalf("got %d steps, want 5", len(out.steps))
		}
		// Steps 1..4 (seq 2, 3, 5, 6) are copied/fork-notice with IsCopiedContext=true and Metrics=nil.
		for i := 0; i < 4; i++ {
			st := out.steps[i].Step
			if st.IsCopiedContext == nil || !*st.IsCopiedContext {
				t.Fatalf("step %d expected IsCopiedContext=true, got %+v", i+1, st)
			}
			if st.Metrics != nil {
				t.Fatalf("step %d expected Metrics=nil on copied context, got %+v", i+1, st.Metrics)
			}
		}
		// Step 5 (seq 7) is post-fork with IsCopiedContext=nil and Metrics populated.
		last := out.steps[4].Step
		if last.IsCopiedContext != nil || last.Metrics == nil {
			t.Fatalf("post-fork step expected IsCopiedContext=nil and non-nil Metrics, got %+v", last)
		}
	})

	t.Run("description_only_notices_take_max_seq", func(t *testing.T) {
		dbBytes := createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
			mustExec(tb, db, `INSERT INTO session_v2 VALUES (
				'ses_fork2_desc','proj_1',NULL,'ses_pruned_parent','{"type":"through","messageID":"msg_gone"}','f2d','/workspace','Fork 2 Desc','2.5.0',
				0.003,340,85,0,25,10,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
				1796864060000,1796864080000,'succeeded'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_d_copy_2','ses_fork2_desc','assistant',2,1796864002000,1796864003000,
				'{"time":{"created":1796864002000,"completed":1796864003000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":100,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_d_notice_anc','ses_fork2_desc','synthetic',3,1796864030100,1796864030100,
				'{"time":{"created":1796864030100},"text":"Ancestor fork","description":"Fork notice"}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_d_copy_5','ses_fork2_desc','assistant',5,1796864032000,1796864033000,
				'{"time":{"created":1796864032000,"completed":1796864033000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0012,"tokens":{"input":150,"output":30,"reasoning":0,"cache":{"read":10,"write":5}}}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_d_notice_cur','ses_fork2_desc','synthetic',6,1796864060100,1796864060100,
				'{"time":{"created":1796864060100},"text":"Current fork","description":"Fork notice"}'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_d_new_7','ses_fork2_desc','assistant',7,1796864062000,1796864063000,
				'{"time":{"created":1796864062000,"completed":1796864063000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.0008,"tokens":{"input":90,"output":25,"reasoning":0,"cache":{"read":5,"write":0}}}'
			)`)
		})

		out := runConvert(t, opencode.New(), convert.Input{
			HarnessVersion: "2.5.0",
			WorkDir:        t.TempDir(),
			Files: []convert.File{{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Size:               int64(len(dbBytes)),
				Reader:             bytes.NewReader(dbBytes),
			}},
		})

		if len(out.usages) != 1 || out.usages[0].Input == nil || *out.usages[0].Input != 90 {
			t.Fatalf("got usages=%+v, want exactly 1 post-fork usage (input=90)", out.usages)
		}
		if len(out.metas) != 1 || out.metas[0].Stats["copied_fork_usage_skipped"] != 2 {
			t.Fatalf("copied_fork_usage_skipped = %v, want 2", out.metas[0].Stats["copied_fork_usage_skipped"])
		}
	})

	t.Run("min_int64_notice_no_underflow", func(t *testing.T) {
		dbBytes := createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
			mustExec(tb, db, `INSERT INTO session_v2 VALUES (
				'ses_minseq','proj_1',NULL,'ses_gone','{"type":"through","messageID":"msg_gone"}','ms','/workspace','MinSeq','2.5.0',
				0.001,50,10,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
				1796864100000,1796864110000,'succeeded'
			)`)
			mustExec(tb, db, `INSERT INTO session_message VALUES ('msg_fork_notice_ses_minseq','ses_minseq','synthetic',?,1796864100100,1796864100100,'{"time":{"created":1796864100100},"text":"Forked","description":"Fork notice"}')`, math.MinInt64)
			mustExec(tb, db, `INSERT INTO session_message VALUES (
				'msg_minseq_post','ses_minseq','assistant',1,1796864102000,1796864103000,
				'{"time":{"created":1796864102000,"completed":1796864103000},"model":{"id":"claude-sonnet-4-6","providerID":"anthropic"},"finish":"stop","cost":0.001,"tokens":{"input":50,"output":10,"reasoning":0,"cache":{"read":0,"write":0}}}'
			)`)
		})

		out := runConvert(t, opencode.New(), convert.Input{
			HarnessVersion: "2.5.0",
			WorkDir:        t.TempDir(),
			Files: []convert.File{{
				NativeRelativePath: ".local/share/opencode/opencode.db",
				Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
				SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
				Size:               int64(len(dbBytes)),
				Reader:             bytes.NewReader(dbBytes),
			}},
		})
		if len(out.usages) != 1 {
			t.Fatalf("min_int64 fork notice must not underflow and suppress post-fork usage; got %d usages", len(out.usages))
		}
	})
}

func TestEdgeCases(t *testing.T) {
	dbBytes := createFixtureDB(t, func(tb testing.TB, db *sql.DB) {
		// Empty session (no messages) must still emit session_meta.
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_empty','proj_1',NULL,NULL,NULL,'empty','/workspace','Empty','2.5.0',
			0,0,0,0,0,0,'build','',1796866000000,1796866000000,'succeeded'
		)`)
		// Session with model fallback, cost=0 omission, huge cost overflow, missing timestamp, incomplete streaming row, unknown msg type.
		mustExec(tb, db, `INSERT INTO session_v2 VALUES (
			'ses_edge','proj_1',NULL,NULL,NULL,'edge','/workspace','Edge','2.5.0',
			0,10,5,0,0,0,'build','{"id":"claude-sonnet-4-6","providerID":"anthropic"}',
			1796866001000,1796866010000,'succeeded'
		)`)
		// Fallback to session_v2.model (ModelSourceConfigured) + cost=0 omitted + partial tokens.
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_edge_1','ses_edge','assistant',1,1796866002000,1796866003000,
			'{"time":{"created":1796866002000,"completed":1796866003000},"finish":"stop","cost":0,"tokens":{"input":10,"output":5}}'
		)`)
		// Incomplete streaming row (empty finish, no tokens, no cost) -> ATIF step emitted, usage skipped.
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_edge_2','ses_edge','assistant',2,1796866004000,1796866004000,
			'{"time":{"created":1796866004000}}'
		)`)
		// Unknown message type -> counted in unknown_message_types.
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_edge_3','ses_edge','future_type',3,1796866005000,1796866005000,'{}'
		)`)
		// Overflowing float64 cost (1e308) -> cost fields omitted across all architectures.
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_edge_4','ses_edge','assistant',4,1796866006000,1796866007000,
			'{"time":{"created":1796866006000,"completed":1796866007000},"finish":"stop","cost":1e308,"tokens":{"input":12,"output":6}}'
		)`)
		// Missing/zero timestamp -> usage_record skipped with parse_error, ATIF step omits metrics.extra.scion.dedupe_key.
		mustExec(tb, db, `INSERT INTO session_message VALUES (
			'msg_edge_5','ses_edge','assistant',5,0,0,
			'{"finish":"stop","tokens":{"input":15,"output":7}}'
		)`)
	})

	out := runConvert(t, opencode.New(), convert.Input{
		HarnessVersion: "2.5.0",
		WorkDir:        t.TempDir(),
		Files: []convert.File{{
			NativeRelativePath: ".local/share/opencode/opencode.db",
			Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
			SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
			Size:               int64(len(dbBytes)),
			Reader:             bytes.NewReader(dbBytes),
		}},
	})
	if len(out.metas) != 2 {
		t.Fatalf("got %d session_metas, want 2 (empty + edge)", len(out.metas))
	}
	if len(out.usages) != 2 {
		t.Fatalf("got %d usages, want 2 (msg_edge_1 + msg_edge_4)", len(out.usages))
	}
	u := out.usages[0]
	if u.Model != "anthropic/claude-sonnet-4-6" || u.ModelSource != telemetrycontract.ModelSourceConfigured {
		t.Fatalf("fallback model = (%q, %q), want (anthropic/claude-sonnet-4-6, configured)", u.Model, u.ModelSource)
	}
	if u.TokenStatus != telemetrycontract.TokenStatusPartial {
		t.Fatalf("token_status = %q, want partial", u.TokenStatus)
	}
	if u.ReportedCostMicros != nil || u.ReportedCostCurrency != "" || u.ReportedCostSource != "" {
		t.Fatalf("cost=0 must omit all cost fields, got %+v", u)
	}
	uOverflow := out.usages[1]
	if uOverflow.ReportedCostMicros != nil || uOverflow.ReportedCostCurrency != "" || uOverflow.ReportedCostSource != "" {
		t.Fatalf("overflowing cost 1e308 must omit all cost fields, got %+v", uOverflow)
	}
	if out.metas[1].Stats["unknown_message_types"] != 1 {
		t.Fatalf("unknown_message_types = %v, want 1", out.metas[1].Stats["unknown_message_types"])
	}
	if out.metas[1].Stats["parse_error"] == nil {
		t.Fatalf("expected parse_error for missing timestamp on msg_edge_5, got stats=%+v", out.metas[1].Stats)
	}
	// Last step (msg_edge_5) must omit dedupe_key in metrics.extra.scion since usage_record was skipped.
	lastStep := out.steps[len(out.steps)-1].Step
	if lastStep.Metrics == nil {
		t.Fatalf("expected non-nil Metrics on msg_edge_5 step")
	}
	if scionExtra, ok := lastStep.Metrics.Extra["scion"].(map[string]any); ok {
		if _, hasDK := scionExtra["dedupe_key"]; hasDK {
			t.Fatalf("msg_edge_5 step must not carry dedupe_key when usage_record was skipped: %+v", scionExtra)
		}
	}
}

func TestConformance(t *testing.T) {
	fixtures := []string{
		"anthropic_session.db",
		"vertex_ai_session.db",
		"fork_and_subagent.db",
		"resumed_gen1.db",
	}
	for _, name := range fixtures {
		t.Run(name, func(t *testing.T) {
			dbBytes := readFixture(t, name)
			kittest.CheckConformance(t, opencode.New(), func() convert.Input {
				return convert.Input{
					HarnessVersion: "2.5.0",
					WorkDir:        t.TempDir(),
					Files: []convert.File{{
						NativeRelativePath: ".local/share/opencode/opencode.db",
						Kind:               telemetrycontract.TrajectoryArtifactKindSnapshot,
						SnapshotMethod:     telemetrycontract.TrajectorySnapshotMethodAllowlistCopy,
						Generation:         0,
						Size:               int64(len(dbBytes)),
						Reader:             bytes.NewReader(dbBytes),
					}},
				}
			}, nil)
		})
	}
}
