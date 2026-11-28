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

package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
)

type hardeningFile struct {
	key  string
	gen  int
	body string
}

func runHardeningConvert(t *testing.T, harnessVersion string, files []hardeningFile) (string, error) {
	t.Helper()
	dir := t.TempDir()
	var arts []trajectoryConvertArtifact
	for i, f := range files {
		p := filepath.Join(dir, fmt.Sprintf("%d.jsonl", i))
		if err := os.WriteFile(p, []byte(f.body), 0o600); err != nil {
			t.Fatal(err)
		}
		arts = append(arts, trajectoryConvertArtifact{
			Key:        f.key,
			Path:       p,
			Generation: f.gen,
			Kind:       "jsonl_append",
		})
	}
	req := trajectoryConvertRequest{
		InterfaceVersion: 1,
		Harness:          "claude",
		HarnessVersion:   harnessVersion,
		ParserVersion:    "claude-1",
		Artifacts:        arts,
	}
	b, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	cmd := newInternalTrajectoryConvertCmd()
	cmd.SetIn(bytes.NewReader(b))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"--harness", "claude", "--parser-version", "claude-1"})
	err = cmd.Execute()
	return out.String(), err
}

type hardeningSummary struct {
	usage     []telemetrycontract.UsageRecordInput
	dupKeys   []string
	invalid   []string
	oversize  int
	sessions  map[string]bool
	stepSess  map[string]int
	stepLines []string
	sumInput  int64
	sumOutput int64
}

func checkHardeningOutput(t *testing.T, out string) hardeningSummary {
	t.Helper()
	s := hardeningSummary{
		sessions: map[string]bool{},
		stepSess: map[string]int{},
	}
	seen := map[string]bool{}
	prev := map[string]int{}
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) > telemetrycontract.MaxNormalizerLineBytes {
			s.oversize++
		}
		var env struct {
			Type      string          `json:"type"`
			SessionID string          `json:"session_id"`
			Step      json.RawMessage `json:"step"`
		}
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			s.invalid = append(s.invalid, fmt.Sprintf("line %d json: %v", i, err))
			continue
		}
		switch env.Type {
		case "usage_record":
			u, _, err := telemetrycontract.ValidateUsageRecordLine([]byte(line), "claude")
			if err != nil {
				s.invalid = append(s.invalid, fmt.Sprintf("line %d usage: %v", i, err))
				continue
			}
			if seen[u.DedupeKey] {
				s.dupKeys = append(s.dupKeys, u.DedupeKey)
			}
			seen[u.DedupeKey] = true
			s.usage = append(s.usage, u)
			if u.Input != nil {
				s.sumInput += *u.Input
			}
			if u.Output != nil {
				s.sumOutput += *u.Output
			}
		case "atif_step":
			_, st, err := telemetrycontract.ValidateATIFStepLine([]byte(line), prev[env.SessionID])
			if err != nil {
				s.invalid = append(s.invalid, fmt.Sprintf("line %d step: %v", i, err))
				continue
			}
			prev[env.SessionID] = st.StepID
			s.stepSess[env.SessionID]++
			s.stepLines = append(s.stepLines, line)
			if err := atifv18.ValidateStepJSON(env.Step); err != nil {
				s.invalid = append(s.invalid, fmt.Sprintf("line %d step schema: %v", i, err))
			}
		case "session_meta":
			if _, _, err := telemetrycontract.ValidateSessionMetaLine([]byte(line), "claude"); err != nil {
				s.invalid = append(s.invalid, fmt.Sprintf("line %d meta: %v", i, err))
			}
			s.sessions[env.SessionID] = true
		case "parsed_offsets", "state":
			// Framing lines.
		default:
			s.invalid = append(s.invalid, fmt.Sprintf("line %d unknown type %q", i, env.Type))
		}
	}
	return s
}

const hardeningPathPrefix = ".claude/projects/-workspace/"

func hardeningAssistantLine(uuid, sess, msgID, req string, in, out int, extra string) string {
	return fmt.Sprintf(
		`{"type":"assistant","uuid":%q,"sessionId":%q,"version":"2.1.296","timestamp":"2026-11-28T10:00:01Z","requestId":%q%s,"message":{"id":%q,"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":%d,"output_tokens":%d}}}`,
		uuid, sess, req, extra, msgID, in, out,
	)
}

// TestInternalTrajectoryConvert_HostileIdentifierAndCountCaps verifies that
// oversized identifiers (sessionId, version, model, message.id, cwd,
// tool_use.name, subagent agentId, stop_sequence, media_type), non-boolean
// is_error payloads, and 12,000 tool calls on a single message all exit 0 with
// every emitted line <= 1 MiB, accepted by L1 + ATIF validators, and with
// token metrics preserved.
func TestInternalTrajectoryConvert_HostileIdentifierAndCountCaps(t *testing.T) {
	big := strings.Repeat("<", 400_000)
	cases := map[string][]hardeningFile{
		"huge_sessionId":        {{key: hardeningPathPrefix + "s1.jsonl", body: hardeningAssistantLine("a1", strings.Repeat("S", 600_000), "msg_1", "req_01AAAAAAAAAAAAAAAA", 10, 5, "") + "\n"}},
		"huge_version":          {{key: hardeningPathPrefix + "s1.jsonl", body: strings.Replace(hardeningAssistantLine("a1", "s1", "msg_1", "req_01AAAAAAAAAAAAAAAA", 10, 5, ""), `"version":"2.1.296"`, `"version":"`+strings.Repeat("9", 1_100_000)+`"`, 1) + "\n"}},
		"huge_model":            {{key: hardeningPathPrefix + "s1.jsonl", body: strings.Replace(hardeningAssistantLine("a1", "s1", "msg_1", "req_01AAAAAAAAAAAAAAAA", 10, 5, ""), `"model":"claude-sonnet-4-6"`, `"model":"`+big+`"`, 1) + "\n"}},
		"huge_msgid":            {{key: hardeningPathPrefix + "s1.jsonl", body: hardeningAssistantLine("a1", "s1", strings.Repeat("m", 1_100_000), "req_01AAAAAAAAAAAAAAAA", 10, 5, "") + "\n"}},
		"huge_cwd":              {{key: hardeningPathPrefix + "s1.jsonl", body: hardeningAssistantLine("a1", "s1", "msg_1", "req_01AAAAAAAAAAAAAAAA", 10, 5, `,"cwd":"`+big+`"`) + "\n"}},
		"huge_toolname":         {{key: hardeningPathPrefix + "s1.jsonl", body: fmt.Sprintf(`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"t1","name":"%s","input":{}}],"usage":{"input_tokens":10,"output_tokens":5}}}`, big) + "\n"}},
		"huge_subagent_agentId": {{key: hardeningPathPrefix + "s1/subagents/agent-x.jsonl", body: hardeningAssistantLine("a1", "s1", "msg_1", "req_01AAAAAAAAAAAAAAAA", 10, 5, `,"agentId":"`+strings.Repeat("A", 600_000)+`","isSidechain":true`) + "\n"}},
		"huge_stop_sequence":    {{key: hardeningPathPrefix + "s1.jsonl", body: fmt.Sprintf(`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"m","stop_sequence":"%s","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":5}}}`, big) + "\n"}},
		"huge_media_type":       {{key: hardeningPathPrefix + "s1.jsonl", body: fmt.Sprintf(`{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"m","content":[{"type":"image","source":{"type":"base64","media_type":"%s","data":"AAAA"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`, big) + "\n"}},
		"huge_nonbool_is_error": {
			{
				key: hardeningPathPrefix + "s1.jsonl",
				body: `{"type":"assistant","uuid":"a1","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{}}],"usage":{"input_tokens":10,"output_tokens":5}}}` + "\n" +
					fmt.Sprintf(`{"type":"user","uuid":"u1","sessionId":"s1","timestamp":"2026-11-28T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":"%s","content":"err"}]}}`, big) + "\n",
			},
		},
	}

	// 12,000 tool calls on one message.id across streaming chunk lines.
	var sb strings.Builder
	for i := 0; i < 12000; i++ {
		fmt.Fprintf(&sb,
			`{"type":"assistant","uuid":"c%d","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","requestId":"req_01AAAAAAAAAAAAAAAA","message":{"id":"m1","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_%060d","name":"Bash_%040d","input":{"c":"<<<<<<<<<<"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`+"\n",
			i, i, i,
		)
	}
	cases["many_toolcalls"] = []hardeningFile{{key: hardeningPathPrefix + "s1.jsonl", body: sb.String()}}

	for name, files := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := runHardeningConvert(t, "2.1.296", files)
			if err != nil {
				t.Fatalf("%s: command failed: %v", name, err)
			}
			s := checkHardeningOutput(t, out)
			if s.oversize != 0 {
				t.Fatalf("%s: %d lines exceeded MaxNormalizerLineBytes", name, s.oversize)
			}
			if len(s.invalid) != 0 {
				t.Fatalf("%s: %d invalid lines, first: %s", name, len(s.invalid), s.invalid[0])
			}
			if len(s.dupKeys) != 0 {
				t.Fatalf("%s: duplicate dedupe_keys: %v", name, s.dupKeys)
			}
			if s.sumInput != 10 || s.sumOutput != 5 {
				t.Fatalf("%s: token metrics not preserved: sumInput=%d sumOutput=%d, want 10 and 5", name, s.sumInput, s.sumOutput)
			}
			for sid := range s.stepSess {
				if !s.sessions[sid] {
					t.Fatalf("%s: session %q emitted steps without session_meta", name, sid)
				}
			}
			if name == "many_toolcalls" {
				if len(s.stepLines) != 1 || !strings.Contains(s.stepLines[0], `"truncated_tool_calls"`) {
					t.Fatalf("many_toolcalls: expected 1 step with truncated_tool_calls marker, got %d steps", len(s.stepLines))
				}
			}
		})
	}
}

// TestInternalTrajectoryConvert_DedupeInjectivityAndReplays verifies dedupe_key
// injectivity (no ':iter:' collision, id-less API errors get deterministic
// ordinals) and run-wide uniqueness across files, generations, and late chunks.
func TestInternalTrajectoryConvert_DedupeInjectivityAndReplays(t *testing.T) {
	iterLine := `{"type":"assistant","uuid":"%s","sessionId":"%s","timestamp":"2026-11-28T10:00:06Z","requestId":"req_01ITERAAAAAAAAAAAAAA","message":{"id":"msg_IT","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"y"}],"usage":{"input_tokens":200,"output_tokens":60,"iterations":[{"type":"advisor_message","model":"claude-opus-4-6","input_tokens":80,"output_tokens":20},{"type":"message","input_tokens":120,"output_tokens":40}]}}}`
	plain := hardeningAssistantLine("p1", "s1", "msg_IT", "req_01ITERAAAAAAAAAAAAAA", 200, 60, "")

	t.Run("colon_collision", func(t *testing.T) {
		body := hardeningAssistantLine("c1", "s1", "m", "r:iter:1", 5, 5, "") + "\n" +
			strings.Replace(fmt.Sprintf(iterLine, "c2", "s1"), `"requestId":"req_01ITERAAAAAAAAAAAAAA","message":{"id":"msg_IT"`, `"requestId":"r","message":{"id":"m"`, 1) + "\n"
		out, err := runHardeningConvert(t, "2.1.296", []hardeningFile{{key: hardeningPathPrefix + "a.jsonl", body: body}})
		if err != nil {
			t.Fatalf("colon_collision failed: %v", err)
		}
		s := checkHardeningOutput(t, out)
		if len(s.invalid) != 0 || len(s.dupKeys) != 0 {
			t.Fatalf("invalid=%v dupKeys=%v", s.invalid, s.dupKeys)
		}
		if len(s.usage) != 3 {
			t.Fatalf("expected 3 distinct usage rows (r:iter:1 + 2 real iterations), got %d", len(s.usage))
		}
		if s.sumInput != 205 || s.sumOutput != 65 {
			t.Fatalf("sumIn=%d sumOut=%d, want 205 and 65", s.sumInput, s.sumOutput)
		}
	})

	t.Run("errors_without_ids", func(t *testing.T) {
		body := `{"type":"api_error","sessionId":"s1","timestamp":"2026-11-28T10:00:01Z","error":{"type":"x"}}` + "\n" +
			`{"type":"api_error","sessionId":"s1","timestamp":"2026-11-28T10:00:09Z","error":{"type":"y"}}` + "\n"
		out1, err := runHardeningConvert(t, "2.1.296", []hardeningFile{{key: hardeningPathPrefix + "a.jsonl", body: body}})
		if err != nil {
			t.Fatalf("errors_without_ids failed: %v", err)
		}
		out2, err := runHardeningConvert(t, "2.1.296", []hardeningFile{{key: hardeningPathPrefix + "a.jsonl", body: body}})
		if err != nil {
			t.Fatalf("errors_without_ids run 2 failed: %v", err)
		}
		if out1 != out2 {
			t.Fatalf("errors_without_ids output not deterministic across runs")
		}
		s := checkHardeningOutput(t, out1)
		if len(s.invalid) != 0 || len(s.dupKeys) != 0 {
			t.Fatalf("invalid=%v dupKeys=%v", s.invalid, s.dupKeys)
		}
		if len(s.usage) != 2 {
			t.Fatalf("expected 2 distinct error rows for 2 id-less API errors, got %d", len(s.usage))
		}
	})

	replayCases := map[string][]hardeningFile{
		"agg_then_iter_across_files": {
			{key: hardeningPathPrefix + "a.jsonl", body: plain + "\n"},
			{key: hardeningPathPrefix + "b.jsonl", body: fmt.Sprintf(iterLine, "i1", "s2") + "\n"},
		},
		"replay_generations": {
			{key: hardeningPathPrefix + "a.jsonl", gen: 0, body: plain + "\n"},
			{key: hardeningPathPrefix + "a.jsonl", gen: 1, body: plain + "\n"},
		},
		"late_chunk_after_window": func() []hardeningFile {
			var sb strings.Builder
			sb.WriteString(hardeningAssistantLine("first", "s1", "msg_LATE", "req_01LATEAAAAAAAAAAAAA", 10, 1, "") + "\n")
			for i := 0; i < 300; i++ {
				sb.WriteString(hardeningAssistantLine(fmt.Sprintf("o%d", i), "s1", fmt.Sprintf("msg_o%d", i), fmt.Sprintf("req_01O%015d", i), 1, 1, "") + "\n")
			}
			sb.WriteString(hardeningAssistantLine("late", "s1", "msg_LATE", "req_01LATEAAAAAAAAAAAAA", 10, 99, "") + "\n")
			return []hardeningFile{{key: hardeningPathPrefix + "a.jsonl", body: sb.String()}}
		}(),
		"late_iter_after_window": func() []hardeningFile {
			var sb strings.Builder
			sb.WriteString(plain + "\n")
			for i := 0; i < 300; i++ {
				sb.WriteString(hardeningAssistantLine(fmt.Sprintf("o%d", i), "s1", fmt.Sprintf("msg_o%d", i), fmt.Sprintf("req_01O%015d", i), 1, 1, "") + "\n")
			}
			sb.WriteString(fmt.Sprintf(iterLine, "i9", "s1") + "\n")
			return []hardeningFile{{key: hardeningPathPrefix + "a.jsonl", body: sb.String()}}
		}(),
	}
	for name, files := range replayCases {
		t.Run(name, func(t *testing.T) {
			out, err := runHardeningConvert(t, "2.1.296", files)
			if err != nil {
				t.Fatalf("%s failed: %v", name, err)
			}
			s := checkHardeningOutput(t, out)
			if s.oversize != 0 || len(s.invalid) != 0 || len(s.dupKeys) != 0 {
				t.Fatalf("%s: oversize=%d invalid=%v dupKeys=%v", name, s.oversize, s.invalid, s.dupKeys)
			}
		})
	}
}

// TestInternalTrajectoryConvert_SessionIDChangeMidFile verifies that a mid-file
// sessionId switch flushes open turns under the old session before switching
// and emits session_meta for every session id seen.
func TestInternalTrajectoryConvert_SessionIDChangeMidFile(t *testing.T) {
	body := `{"type":"user","uuid":"u1","sessionId":"sA","timestamp":"2026-11-28T10:00:00Z","message":{"role":"user","content":"hi"}}` + "\n" +
		hardeningAssistantLine("a1", "sA", "m1", "req_01AAAAAAAAAAAAAAAA", 1, 1, "") + "\n" +
		`{"type":"user","uuid":"u2","sessionId":"sB","timestamp":"2026-11-28T10:00:02Z","message":{"role":"user","content":"hi2"}}` + "\n" +
		hardeningAssistantLine("a2", "sB", "m2", "req_01BBBBBBBBBBBBBBBB", 1, 1, "") + "\n"

	out, err := runHardeningConvert(t, "2.1.296", []hardeningFile{{key: hardeningPathPrefix + "sA.jsonl", body: body}})
	if err != nil {
		t.Fatalf("mid-file session switch failed: %v", err)
	}
	s := checkHardeningOutput(t, out)
	if s.oversize != 0 || len(s.invalid) != 0 || len(s.dupKeys) != 0 {
		t.Fatalf("oversize=%d invalid=%v dupKeys=%v", s.oversize, s.invalid, s.dupKeys)
	}
	if !s.sessions["sA"] || !s.sessions["sB"] {
		t.Fatalf("expected session_meta for both sA and sB, got %v", s.sessions)
	}
	if s.stepSess["sA"] != 2 || s.stepSess["sB"] != 2 {
		t.Fatalf("expected 2 steps each for sA and sB, got %v", s.stepSess)
	}
}

// TestInternalTrajectoryConvert_VersionGateTranscriptFallback verifies that
// when request harness_version is empty, the version gate falls back to the
// first transcript version field.
func TestInternalTrajectoryConvert_VersionGateTranscriptFallback(t *testing.T) {
	untestedBody := strings.Replace(
		hardeningAssistantLine("a1", "s1", "m1", "req_01AAAAAAAAAAAAAAAA", 10, 5, ""),
		`"version":"2.1.296"`, `"version":"3.0.1"`, 1,
	) + "\n"
	out, err := runHardeningConvert(t, "", []hardeningFile{{key: hardeningPathPrefix + "s1.jsonl", body: untestedBody}})
	if err != nil {
		t.Fatalf("untested transcript version fallback failed: %v", err)
	}
	s := checkHardeningOutput(t, out)
	if len(s.invalid) != 0 || len(s.usage) != 1 {
		t.Fatalf("invalid=%v usage=%d", s.invalid, len(s.usage))
	}
	if s.usage[0].TokenStatus != telemetrycontract.TokenStatusUnverified {
		t.Fatalf("token_status = %q, want %q for untested transcript version 3.0.1", s.usage[0].TokenStatus, telemetrycontract.TokenStatusUnverified)
	}

	testedBody := hardeningAssistantLine("a2", "s2", "m2", "req_01BBBBBBBBBBBBBBBB", 10, 5, "") + "\n"
	out2, err := runHardeningConvert(t, "", []hardeningFile{{key: hardeningPathPrefix + "s2.jsonl", body: testedBody}})
	if err != nil {
		t.Fatalf("tested transcript version fallback failed: %v", err)
	}
	s2 := checkHardeningOutput(t, out2)
	if len(s2.invalid) != 0 || len(s2.usage) != 1 {
		t.Fatalf("invalid=%v usage=%d", s2.invalid, len(s2.usage))
	}
	if s2.usage[0].TokenStatus != telemetrycontract.TokenStatusReported {
		t.Fatalf("token_status = %q, want %q for tested transcript version 2.1.296", s2.usage[0].TokenStatus, telemetrycontract.TokenStatusReported)
	}
}
